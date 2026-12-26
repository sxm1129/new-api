package service

import (
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

const (
	VideoOperationChat        = "chat"
	VideoOperationOpenAIVideo = "openai_video.create"
)

// GroupModelCapability is the caller's safe view of one enabled model.
// It names operations the current channels can actually execute.
type GroupModelCapability struct {
	Model      string   `json:"model"`
	Operations []string `json:"operations"`
	Available  bool     `json:"available"`
	ReasonCode string   `json:"reason_code,omitempty"`
}

// GroupModelCapabilities projects enabled channels and the current plugin
// generation into operations according to each channel's actual plugin
// binding (task_plugin_key for type 61, bound new_api plugins for type 60, and
// matching channelTypes plugins for native vendor channels).
func GroupModelCapabilities(group string) ([]GroupModelCapability, error) {
	routes, err := model.GetGroupModelRoutes(group)
	if err != nil {
		return nil, err
	}
	generation := jsplugin.DefaultRegistry.Generation()
	byModel := map[string]*GroupModelCapability{}
	order := make([]string, 0)
	for _, route := range routes {
		capability := byModel[route.Model]
		if capability == nil {
			capability = &GroupModelCapability{Model: route.Model}
			byModel[route.Model] = capability
			order = append(order, route.Model)
		}
		for _, operation := range routeOperations(generation, route) {
			if !slices.Contains(capability.Operations, operation) {
				capability.Operations = append(capability.Operations, operation)
			}
		}
	}
	result := make([]GroupModelCapability, 0, len(order))
	for _, modelName := range order {
		capability := byModel[modelName]
		slices.Sort(capability.Operations)
		capability.Available = len(capability.Operations) > 0
		if !capability.Available {
			capability.ReasonCode = "no_supported_operation"
		}
		result = append(result, *capability)
	}
	return result, nil
}

func routeOperations(generation *jsplugin.RoutingGeneration, route model.GroupModelRoute) []string {
	effectiveModel := route.Model
	if route.ModelMapping != nil && *route.ModelMapping != "" {
		effectiveModel = model.FollowChannelModelMapping(*route.ModelMapping, route.Model)
	}
	switch route.ChannelType {
	case constant.ChannelTypeTaskPlugin:
		if generation == nil || route.Setting == nil || *route.Setting == "" {
			return nil
		}
		var setting kitdto.ChannelSettings
		if err := common.UnmarshalJsonStr(*route.Setting, &setting); err != nil {
			return nil
		}
		plugin, ok := generation.Get(setting.TaskPluginKey)
		if !ok || plugin == nil {
			return nil
		}
		var operations []string
		if pluginClaimsVideo(plugin, effectiveModel) {
			operations = append(operations, VideoOperationOpenAIVideo)
		}
		if pluginRelaysModel(plugin, effectiveModel) {
			operations = append(operations, VideoOperationChat)
		}
		return operations
	case constant.ChannelTypeNewAPI:
		if generation == nil {
			return []string{VideoOperationChat}
		}
		var setting kitdto.ChannelSettings
		if route.Setting == nil || *route.Setting == "" || common.UnmarshalJsonStr(*route.Setting, &setting) != nil {
			return []string{VideoOperationChat}
		}
		var matched []*jsplugin.LoadedPlugin
		for _, key := range setting.TaskPluginBindings() {
			plugin, ok := generation.Get(key)
			if !ok || plugin == nil || !plugin.Meta.SupportsUpstream(jsplugin.UpstreamKindNewAPI) || !pluginDeclaresModel(plugin, effectiveModel) {
				continue
			}
			matched = append(matched, plugin)
		}
		return projectChannelPluginOperations(matched, effectiveModel)
	case constant.ChannelTypeJina:
		if strings.Contains(strings.ToLower(effectiveModel), "rerank") {
			return []string{"jina.rerank"}
		}
		return []string{"jina.embeddings"}
	case constant.ChannelTypeMokaAI:
		return []string{"embeddings"}
	case constant.ChannelTypeJimeng:
		return []string{"image"}
	case constant.ChannelTypeDeepSeek:
		foldedModel := strings.ToLower(effectiveModel)
		if foldedModel == constant.DeepSeekSearchModel || foldedModel == constant.DeepSeekFetchModel {
			return []string{"deepseek.tools"}
		}
		fallthrough
	default:
		if common.IsRerankModel(effectiveModel) {
			return []string{"rerank"}
		}
		if common.IsEmbeddingModel(effectiveModel) {
			return []string{"embeddings"}
		}
		if generation == nil {
			return []string{VideoOperationChat}
		}
		var matched []*jsplugin.LoadedPlugin
		for _, plugin := range generation.PluginsByChannelType(route.ChannelType) {
			if plugin == nil || !plugin.Meta.HasTaskPart() || !pluginDeclaresModel(plugin, effectiveModel) {
				continue
			}
			matched = append(matched, plugin)
		}
		return projectChannelPluginOperations(matched, effectiveModel)
	}
}

func projectChannelPluginOperations(plugins []*jsplugin.LoadedPlugin, modelName string) []string {
	if len(plugins) == 0 {
		return []string{VideoOperationChat}
	}
	hasVideo := false
	hasChat := false
	for _, plugin := range plugins {
		claimsVideo := pluginClaimsVideo(plugin, modelName)
		if claimsVideo {
			hasVideo = true
		}
		if !claimsVideo || pluginRelaysModel(plugin, modelName) {
			hasChat = true
		}
	}
	var operations []string
	if hasChat {
		operations = append(operations, VideoOperationChat)
	}
	if hasVideo {
		operations = append(operations, VideoOperationOpenAIVideo)
	}
	return operations
}

func modelInListFold(models []string, modelName string) bool {
	folded := jsplugin.ASCIIFold(modelName)
	normalized := ratio_setting.RoutingMatchModelName(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	for _, declared := range models {
		foldedDeclared := jsplugin.ASCIIFold(declared)
		if foldedDeclared == folded || (foldedNormalized != "" && foldedDeclared == foldedNormalized) {
			return true
		}
	}
	return false
}

func pluginDeclaresModel(plugin *jsplugin.LoadedPlugin, modelName string) bool {
	if plugin == nil {
		return false
	}
	return modelInListFold(plugin.Meta.Models, modelName)
}

func pluginClaimsVideo(plugin *jsplugin.LoadedPlugin, modelName string) bool {
	if plugin == nil || !plugin.Meta.HasTaskPart() {
		return false
	}
	for _, claim := range plugin.Meta.Protocols {
		if claim.Name != "openai_video" {
			continue
		}
		models := claim.Models
		if len(models) == 0 {
			models = plugin.Meta.Models
		}
		if modelInListFold(models, modelName) {
			return true
		}
	}
	return false
}

func pluginRelaysModel(plugin *jsplugin.LoadedPlugin, modelName string) bool {
	if plugin == nil || !plugin.Meta.HasProviderPart() {
		return false
	}
	relaysChat := func(name string) bool {
		for _, p := range []string{
			"/v1/chat/completions",
			"/v1/completions",
			"/v1/messages",
			"/v1beta/models/" + name + ":generateContent",
			"/v1beta/models/" + name + ":streamGenerateContent",
		} {
			if _, ok := plugin.Meta.RelayRoute(p, name); ok {
				return true
			}
		}
		return false
	}
	if relaysChat(modelName) {
		return true
	}
	folded := jsplugin.ASCIIFold(modelName)
	normalized := ratio_setting.RoutingMatchModelName(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	for _, declared := range plugin.Meta.Models {
		foldedDeclared := jsplugin.ASCIIFold(declared)
		if (foldedDeclared == folded || (foldedNormalized != "" && foldedDeclared == foldedNormalized)) && relaysChat(declared) {
			return true
		}
	}
	return false
}

func generationHasVideoClaimForModel(generation *jsplugin.RoutingGeneration, modelName string) bool {
	if generation == nil || modelName == "" {
		return false
	}
	candidates := model.ResolveTaskModelAliasTargets(generation, modelName)
	if len(candidates) == 0 {
		if normalized := ratio_setting.RoutingMatchModelName(modelName); normalized != "" && normalized != modelName {
			candidates = model.ResolveTaskModelAliasTargets(generation, normalized)
		}
	}
	for _, plugin := range generation.Plugins() {
		if pluginClaimsVideo(plugin, modelName) {
			return true
		}
		for _, target := range candidates {
			if target.Declared != "" && pluginClaimsVideo(plugin, target.Declared) {
				return true
			}
		}
	}
	return false
}

// ChannelSupportsChatForModel reports whether ch can execute ordinary chat for modelName.
func ChannelSupportsChatForModel(ch *model.Channel, modelName string) bool {
	if ch == nil || modelName == "" {
		return false
	}
	generation := jsplugin.DefaultRegistry.Generation()
	route := model.GroupModelRoute{
		Model:        modelName,
		ChannelType:  ch.Type,
		ChannelID:    ch.Id,
		Setting:      ch.Setting,
		ModelMapping: ch.ModelMapping,
	}
	return slices.Contains(routeOperations(generation, route), VideoOperationChat)
}

func videoOnlyChannelIDs(generation *jsplugin.RoutingGeneration, routes []model.GroupModelRoute) map[int]bool {
	var excluded map[int]bool
	for _, route := range routes {
		ops := routeOperations(generation, route)
		if len(ops) > 0 && !slices.Contains(ops, VideoOperationChat) {
			if excluded == nil {
				excluded = make(map[int]bool)
			}
			excluded[route.ChannelID] = true
		}
	}
	return excluded
}

// ChatOperationAvailable reports whether ordinary chat may proceed in group.
// Only a model whose every enabled route is video-only is rejected. A missing
// model, "auto" without request context, and legacy text routes fail open to
// keep the existing distributor and pricing behavior.
func ChatOperationAvailable(group, modelName string) (bool, error) {
	hasOp, hasChat, _, err := EvaluateGroupChatCapability(group, modelName)
	if err != nil {
		return false, err
	}
	return !hasOp || hasChat, nil
}

// EvaluateGroupChatCapability reports whether a loaded video plugin claims
// modelName and, if so, inspects group's enabled routes to identify whether any
// operation exists, whether chat is supported, and which channel IDs are
// video-only and must be excluded on chat endpoints. When no plugin claims
// modelName for video, it fails open with (false, true, nil, nil).
func EvaluateGroupChatCapability(group, modelName string) (hasOp bool, hasChat bool, videoOnlyIDs map[int]bool, err error) {
	if group == "" || group == "auto" || modelName == "" {
		return false, true, nil, nil
	}
	generation := jsplugin.DefaultRegistry.Generation()
	if !generationHasVideoClaimForModel(generation, modelName) {
		return false, true, nil, nil
	}
	routes, err := model.GetGroupModelRoutesForModel(group, modelName)
	if err != nil {
		return false, false, nil, err
	}
	hasOp, hasChat = inspectRoutesChatSupport(generation, routes)
	if hasChat {
		videoOnlyIDs = videoOnlyChannelIDs(generation, routes)
	}
	return hasOp, hasChat, videoOnlyIDs, nil
}

// ChatOperationAvailableForRequest resolves "auto" tokens via the selected
// ContextKeyAutoGroup when present, or across the token's usable auto groups
// before rejecting a video-only model from ordinary chat completions.
func ChatOperationAvailableForRequest(c *gin.Context, usingGroup, userGroup, modelName string) (bool, error) {
	if usingGroup == "" || modelName == "" {
		return true, nil
	}
	if usingGroup != "auto" {
		return ChatOperationAvailable(usingGroup, modelName)
	}
	if c == nil {
		return true, nil
	}
	if autoGroup := common.GetContextKeyString(c, constant.ContextKeyAutoGroup); autoGroup != "" && autoGroup != "auto" {
		return ChatOperationAvailable(autoGroup, modelName)
	}
	generation := jsplugin.DefaultRegistry.Generation()
	if !generationHasVideoClaimForModel(generation, modelName) {
		return true, nil
	}
	if userGroup == "" {
		userGroup = common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	}
	seen := make(map[string]struct{})
	hasOp := false
	for _, group := range GetRequestAutoGroups(c, userGroup) {
		if group == "" || group == "auto" {
			continue
		}
		if _, dup := seen[group]; dup {
			continue
		}
		seen[group] = struct{}{}
		routes, err := model.GetGroupModelRoutesForModel(group, modelName)
		if err != nil {
			return false, err
		}
		groupHasOp, groupHasChat := inspectRoutesChatSupport(generation, routes)
		if groupHasChat {
			return true, nil
		}
		if groupHasOp {
			hasOp = true
		}
	}
	return !hasOp, nil
}

func inspectRoutesChatSupport(generation *jsplugin.RoutingGeneration, routes []model.GroupModelRoute) (hasOp, hasChat bool) {
	for _, route := range routes {
		ops := routeOperations(generation, route)
		if len(ops) > 0 {
			hasOp = true
		}
		if slices.Contains(ops, VideoOperationChat) {
			return true, true
		}
	}
	return hasOp, false
}
