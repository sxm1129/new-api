package controller

import (
	"cmp"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	appdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/helper"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

type ModelRoutingChannel struct {
	ID              int             `json:"id"`
	Name            string          `json:"name"`
	Tag             string          `json:"tag"`
	Type            int             `json:"type"`
	TaskPluginKey   string          `json:"task_plugin_key,omitempty"`
	PluginRoutes    map[string]bool `json:"plugin_routes,omitempty"`
	Status          int             `json:"status"`
	StatusReason    string          `json:"status_reason,omitempty"`
	Priority        int64           `json:"priority"`
	Weight          int             `json:"weight"`
	WeightDefaulted bool            `json:"weight_defaulted,omitempty"`
	CostMultiplier  float64         `json:"cost_multiplier"`
	Group           string          `json:"group"`
	ResponseTime    int             `json:"response_time"`
	TestTime        int64           `json:"test_time"`
	UpstreamModel   string          `json:"upstream_model,omitempty"`
	TierRank        int             `json:"tier_rank"`
	TierRole        string          `json:"tier_role"`
	EstimatedShare  float64         `json:"estimated_share"`
	PoolId          int             `json:"pool_id"`
	PoolGroup       string          `json:"pool_group,omitempty"`
}

type ModelRoutingItem struct {
	Model             string                `json:"model"`
	EnabledCount      int                   `json:"enabled_count"`
	TotalCount        int                   `json:"total_count"`
	MinCostMultiplier float64               `json:"min_cost_multiplier"`
	SinglePoint       bool                  `json:"single_point"`
	SinglePointGroups []string              `json:"single_point_groups,omitempty"`
	UnavailableGroups []string              `json:"unavailable_groups,omitempty"`
	Groups            []string              `json:"groups"`
	Channels          []ModelRoutingChannel `json:"channels"`
}

type ModelRoutingSummary struct {
	TotalModels         int `json:"total_models"`
	ActiveModels        int `json:"active_models"`
	SinglePointModels   int `json:"single_point_models"`
	PartialOutageModels int `json:"partial_outage_models"`
	DisabledOnlyModels  int `json:"disabled_only_models"`
}

func effectiveChannelCostMultiplier(cost float64) float64 {
	if cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return 1.0
	}
	return min(max(cost, model.ChannelCostMultiplierMin), model.ChannelCostMultiplierMax)
}

func parseChannelModelMapping(raw string) map[string]string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var parsed map[string]string
	if err := common.UnmarshalJsonStr(trimmed, &parsed); err != nil {
		return nil
	}
	return parsed
}

func extractChannelStatusReason(ch *model.Channel) string {
	if ch == nil || ch.Status == common.ChannelStatusEnabled {
		return ""
	}
	info := ch.GetOtherInfo()
	if reason, ok := info["status_reason"].(string); ok {
		return strings.TrimSpace(reason)
	}
	return ""
}

func splitRoutingChannelGroups(raw string) map[string]struct{} {
	groups := make(map[string]struct{})
	for g := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(g)
		if trimmed != "" {
			groups[trimmed] = struct{}{}
		}
	}
	return groups
}

func channelGroupsOverlap(a, b map[string]struct{}) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	for g := range a {
		if _, ok := b[g]; ok {
			return true
		}
	}
	return false
}

func sameChannelGroupSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for g := range a {
		if _, ok := b[g]; !ok {
			return false
		}
	}
	return true
}

func compareRoutingGroupNames(a, b string) int {
	if a == b {
		return 0
	}
	if a == "default" {
		return -1
	}
	if b == "default" {
		return 1
	}
	return cmp.Compare(a, b)
}

func compareRoutingChannelsByStrategy(a, b ModelRoutingChannel, strategy string) int {
	if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
		return c
	}
	if strategy == operation_setting.SmartRoutingStrategyCostFirst {
		if c := cmp.Compare(effectiveChannelCostMultiplier(a.CostMultiplier), effectiveChannelCostMultiplier(b.CostMultiplier)); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}
	} else {
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}
		if c := cmp.Compare(effectiveChannelCostMultiplier(a.CostMultiplier), effectiveChannelCostMultiplier(b.CostMultiplier)); c != 0 {
			return c
		}
	}
	return cmp.Compare(a.ID, b.ID)
}

func assignRoutingTiersForPool(channels []ModelRoutingChannel, indices []int, strategy string) {
	slices.SortFunc(indices, func(ia, ib int) int {
		return compareRoutingChannelsByStrategy(channels[ia], channels[ib], strategy)
	})

	tierRank := 0
	for i := 0; i < len(indices); {
		tierRank++
		tierPriority := channels[indices[i]].Priority
		j := i + 1
		for j < len(indices) && channels[indices[j]].Priority == tierPriority {
			j++
		}
		tierSize := j - i
		role := "fallback"
		if tierRank == 1 {
			if tierSize == 1 {
				role = "primary"
			} else {
				role = "co_primary"
			}
		} else if tierRank == 2 {
			role = "backup"
		}

		useRawWeight := false
		if strategy == operation_setting.SmartRoutingStrategyWeightedRandom || strategy == "" {
			for k := range tierSize {
				if channels[indices[i+k]].Weight > 0 {
					useRawWeight = true
					break
				}
			}
		}

		totalScore := 0.0
		scores := make([]float64, tierSize)
		for k := range tierSize {
			ch := channels[indices[i+k]]
			switch strategy {
			case operation_setting.SmartRoutingStrategyCostFirst:
				wBase := float64(max(ch.Weight, 100))
				cost := effectiveChannelCostMultiplier(ch.CostMultiplier)
				scores[k] = wBase / cost
			case operation_setting.SmartRoutingStrategyAdaptiveEWMA:
				scores[k] = float64(max(ch.Weight, 100))
			case operation_setting.SmartRoutingStrategyLatencyP2C:
				scores[k] = 1.0
			default:
				if useRawWeight {
					scores[k] = float64(max(ch.Weight, 0))
				} else {
					scores[k] = 1.0
				}
			}
			totalScore += scores[k]
		}
		for k := range tierSize {
			share := 0.0
			if totalScore > 0 {
				share = math.Round((scores[k]/totalScore)*10000) / 10000
			}
			idx := indices[i+k]
			channels[idx].TierRank = tierRank
			channels[idx].TierRole = role
			channels[idx].EstimatedShare = share
		}
		i = j
	}
}

func assignRoutingTiers(channels []ModelRoutingChannel, strategy string, groupScoped bool) []ModelRoutingChannel {
	enabled := make([]ModelRoutingChannel, 0, len(channels))
	disabled := make([]ModelRoutingChannel, 0, len(channels))
	for _, ch := range channels {
		if ch.Status != common.ChannelStatusEnabled {
			ch.TierRank = 0
			ch.TierRole = "disabled"
			ch.EstimatedShare = 0
			ch.PoolId = 0
			ch.PoolGroup = ""
			disabled = append(disabled, ch)
			continue
		}
		ch.PoolGroup = ""
		enabled = append(enabled, ch)
	}
	slices.SortFunc(disabled, func(a, b ModelRoutingChannel) int {
		return compareRoutingChannelsByStrategy(a, b, strategy)
	})
	if len(enabled) == 0 {
		return disabled
	}

	type routingPool struct {
		poolGroup string
		channels  []ModelRoutingChannel
	}
	buildSortedPool := func(poolChans []ModelRoutingChannel, poolGroup string) routingPool {
		idx := make([]int, len(poolChans))
		for i := range poolChans {
			poolChans[i].PoolGroup = poolGroup
			idx[i] = i
		}
		assignRoutingTiersForPool(poolChans, idx, strategy)
		ordered := make([]ModelRoutingChannel, len(idx))
		for i, k := range idx {
			ordered[i] = poolChans[k]
		}
		return routingPool{
			poolGroup: poolGroup,
			channels:  ordered,
		}
	}

	var pools []routingPool
	if groupScoped || len(enabled) <= 1 {
		pools = append(pools, buildSortedPool(slices.Clone(enabled), ""))
	} else {
		// Partition enabled channels into connected components by overlapping groups.
		// When every channel in a component serves the exact same group set, keep a
		// single deduplicated pool (PoolGroup=""). When group sets differ across an
		// overlapping bridge (e.g. {default} + {default, internal}), selectively
		// expand that component into one pool per distinct group so single-point
		// secondary groups and per-group tier shares are never masked.
		groupSets := make([]map[string]struct{}, len(enabled))
		for i := range enabled {
			groupSets[i] = splitRoutingChannelGroups(enabled[i].Group)
		}
		visited := make([]bool, len(enabled))
		for start := range enabled {
			if visited[start] {
				continue
			}
			visited[start] = true
			queue := []int{start}
			comp := make([]int, 0, 4)
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				comp = append(comp, cur)
				for next := range enabled {
					if visited[next] {
						continue
					}
					if channelGroupsOverlap(groupSets[cur], groupSets[next]) {
						visited[next] = true
						queue = append(queue, next)
					}
				}
			}

			homogeneous := true
			firstSet := groupSets[comp[0]]
			for _, idx := range comp[1:] {
				if !sameChannelGroupSet(firstSet, groupSets[idx]) {
					homogeneous = false
					break
				}
			}

			if homogeneous {
				poolChans := make([]ModelRoutingChannel, len(comp))
				for i, idx := range comp {
					poolChans[i] = enabled[idx]
				}
				pools = append(pools, buildSortedPool(poolChans, ""))
			} else {
				compGroupMap := make(map[string]struct{})
				for _, idx := range comp {
					for g := range groupSets[idx] {
						compGroupMap[g] = struct{}{}
					}
				}
				compGroups := make([]string, 0, len(compGroupMap))
				for g := range compGroupMap {
					compGroups = append(compGroups, g)
				}
				slices.SortFunc(compGroups, compareRoutingGroupNames)
				for _, g := range compGroups {
					poolChans := make([]ModelRoutingChannel, 0, len(comp))
					for _, idx := range comp {
						if _, ok := groupSets[idx][g]; ok {
							poolChans = append(poolChans, enabled[idx])
						}
					}
					if len(poolChans) > 0 {
						pools = append(pools, buildSortedPool(poolChans, g))
					}
				}
			}
		}
		slices.SortFunc(pools, func(a, b routingPool) int {
			if c := compareRoutingChannelsByStrategy(a.channels[0], b.channels[0], strategy); c != 0 {
				return c
			}
			return compareRoutingGroupNames(a.poolGroup, b.poolGroup)
		})
	}

	totalOut := len(disabled)
	for i := range pools {
		totalOut += len(pools[i].channels)
	}
	result := make([]ModelRoutingChannel, 0, totalOut)
	for poolIdx := range pools {
		poolID := poolIdx + 1
		for i := range pools[poolIdx].channels {
			pools[poolIdx].channels[i].PoolId = poolID
		}
		result = append(result, pools[poolIdx].channels...)
	}
	result = append(result, disabled...)
	return result
}

func GetChannelModelRouting(c *gin.Context) {
	keyword, ok := channelSearchKeyword(c)
	if !ok {
		return
	}
	keyword = strings.TrimSpace(keyword)
	lowerKeyword := strings.ToLower(keyword)
	exactModel := strings.TrimSpace(c.Query("model"))
	groupFilter := model.NormalizeChannelGroupFilter(c.Query("group"))
	statusFilter := parseStatusFilter(c.Query("status"))
	singlePointOnly, _ := strconv.ParseBool(c.Query("single_point_only"))
	disabledOnly, _ := strconv.ParseBool(c.Query("disabled_only"))

	typeFilter := -1
	if typeStr := strings.TrimSpace(c.Query("type")); typeStr != "" {
		if tp, err := strconv.Atoi(typeStr); err == nil {
			typeFilter = tp
		}
	}

	strategy := operation_setting.SmartRoutingStrategyWeightedRandom
	if routingSetting := operation_setting.GetSmartRoutingSetting(); routingSetting != nil && routingSetting.Strategy != "" {
		strategy = routingSetting.Strategy
	}

	var channels []*model.Channel
	if err := buildChannelListQuery(groupFilter, -1, typeFilter).Omit("key").Find(&channels).Error; err != nil {
		common.SysError(common.LogText("failed to fetch channels for model routing: %s", err.Error()))
		common.ApiErrorT(c, "Failed to fetch channels. Please try again later")
		return
	}

	type modelBucket struct {
		channels []ModelRoutingChannel
		groups   map[string]struct{}
		matched  bool
	}
	buckets := make(map[string]*modelBucket)

	for _, ch := range channels {
		if ch == nil {
			continue
		}
		setting := ch.GetSetting()
		var pluginRoutes map[string]bool
		if ch.Type == constant.ChannelTypeTaskPlugin {
			pluginRoutes = ch.GetOtherSettings().PluginRoutes
		}
		mapping := parseChannelModelMapping(ch.GetModelMapping())
		tag := strings.TrimSpace(ch.GetTag())
		statusReason := extractChannelStatusReason(ch)
		channelMatchesKeyword := lowerKeyword != "" && (strings.Contains(strings.ToLower(ch.Name), lowerKeyword) ||
			strings.Contains(strings.ToLower(tag), lowerKeyword))

		seenModels := make(map[string]struct{})
		for rawModel := range strings.SplitSeq(ch.Models, ",") {
			modelName := strings.TrimSpace(rawModel)
			if modelName == "" {
				continue
			}
			if _, dup := seenModels[modelName]; dup {
				continue
			}
			seenModels[modelName] = struct{}{}

			upstreamModel := ""
			if mapping != nil {
				if mapped := strings.TrimSpace(mapping[modelName]); mapped != "" && mapped != modelName {
					upstreamModel = mapped
				}
			}

			bucket, ok := buckets[modelName]
			if !ok {
				bucket = &modelBucket{
					groups: make(map[string]struct{}),
				}
				buckets[modelName] = bucket
			}
			modelMatches := exactModel == "" || strings.EqualFold(modelName, exactModel)
			keywordMatches := lowerKeyword == "" ||
				channelMatchesKeyword ||
				strings.Contains(strings.ToLower(modelName), lowerKeyword) ||
				(upstreamModel != "" && strings.Contains(strings.ToLower(upstreamModel), lowerKeyword))
			if modelMatches && keywordMatches {
				bucket.matched = true
			}

			for rawGroup := range strings.SplitSeq(ch.Group, ",") {
				g := strings.TrimSpace(rawGroup)
				if g != "" {
					bucket.groups[g] = struct{}{}
				}
			}

			bucket.channels = append(bucket.channels, ModelRoutingChannel{
				ID:              ch.Id,
				Name:            ch.Name,
				Tag:             tag,
				Type:            ch.Type,
				TaskPluginKey:   setting.TaskPluginKey,
				PluginRoutes:    pluginRoutes,
				Status:          ch.Status,
				StatusReason:    statusReason,
				Priority:        ch.GetPriority(),
				Weight:          ch.GetWeight(),
				WeightDefaulted: ch.Weight == nil,
				CostMultiplier:  setting.CostMultiplier,
				Group:           ch.Group,
				ResponseTime:    ch.ResponseTime,
				TestTime:        ch.TestTime,
				UpstreamModel:   upstreamModel,
			})
		}
	}

	modelNames := make([]string, 0, len(buckets))
	for name, bucket := range buckets {
		if bucket.matched {
			modelNames = append(modelNames, name)
		}
	}
	slices.SortFunc(modelNames, func(a, b string) int {
		if c := cmp.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})

	summary := ModelRoutingSummary{}
	items := make([]ModelRoutingItem, 0, len(modelNames))
	for _, modelName := range modelNames {
		bucket := buckets[modelName]
		totalCount := len(bucket.channels)
		enabledCount := 0
		emptyGroupEnabledCount := 0
		groupEnabledCounts := make(map[string]int)
		minCost := math.MaxFloat64
		for _, ch := range bucket.channels {
			if ch.Status == common.ChannelStatusEnabled {
				enabledCount++
				effCost := effectiveChannelCostMultiplier(ch.CostMultiplier)
				if effCost < minCost {
					minCost = effCost
				}
				gSet := splitRoutingChannelGroups(ch.Group)
				if len(gSet) == 0 {
					emptyGroupEnabledCount++
				} else {
					for g := range gSet {
						groupEnabledCounts[g]++
					}
				}
			}
		}
		if minCost == math.MaxFloat64 {
			minCost = 0
		}

		var singlePoint bool
		var singlePointGroups []string
		if groupFilter != "" {
			singlePoint = enabledCount == 1
			if singlePoint {
				singlePointGroups = []string{groupFilter}
			}
		} else {
			for g, count := range groupEnabledCounts {
				if count == 1 {
					singlePointGroups = append(singlePointGroups, g)
				}
			}
			slices.SortFunc(singlePointGroups, compareRoutingGroupNames)
			singlePoint = enabledCount > 0 && (enabledCount == 1 || len(singlePointGroups) > 0 || emptyGroupEnabledCount == 1)
		}

		var unavailableGroups []string
		if groupFilter == "" && enabledCount > 0 {
			for g := range bucket.groups {
				if groupEnabledCounts[g] == 0 {
					unavailableGroups = append(unavailableGroups, g)
				}
			}
			slices.SortFunc(unavailableGroups, compareRoutingGroupNames)
		}

		summary.TotalModels++
		if enabledCount > 0 {
			summary.ActiveModels++
			if singlePoint {
				summary.SinglePointModels++
			}
			if len(unavailableGroups) > 0 {
				summary.PartialOutageModels++
			}
		} else {
			summary.DisabledOnlyModels++
		}

		if singlePointOnly && !singlePoint {
			continue
		}
		if disabledOnly && enabledCount != 0 {
			continue
		}

		tieredChannels := assignRoutingTiers(bucket.channels, strategy, groupFilter != "")
		itemChannels := tieredChannels
		itemGroupsMap := bucket.groups
		if statusFilter == common.ChannelStatusEnabled || statusFilter == 0 {
			filtered := make([]ModelRoutingChannel, 0, len(tieredChannels))
			filteredGroups := make(map[string]struct{})
			for _, ch := range tieredChannels {
				if statusFilter == common.ChannelStatusEnabled && ch.Status != common.ChannelStatusEnabled {
					continue
				}
				if statusFilter == 0 && ch.Status == common.ChannelStatusEnabled {
					continue
				}
				filtered = append(filtered, ch)
				if ch.PoolGroup != "" {
					filteredGroups[ch.PoolGroup] = struct{}{}
				} else {
					for rawGroup := range strings.SplitSeq(ch.Group, ",") {
						g := strings.TrimSpace(rawGroup)
						if g != "" {
							filteredGroups[g] = struct{}{}
						}
					}
				}
			}
			if len(filtered) == 0 {
				continue
			}
			itemChannels = filtered
			itemGroupsMap = filteredGroups
		}

		groups := make([]string, 0, len(itemGroupsMap))
		for g := range itemGroupsMap {
			groups = append(groups, g)
		}
		slices.SortFunc(groups, compareRoutingGroupNames)

		items = append(items, ModelRoutingItem{
			Model:             modelName,
			EnabledCount:      enabledCount,
			TotalCount:        totalCount,
			MinCostMultiplier: minCost,
			SinglePoint:       singlePoint,
			SinglePointGroups: singlePointGroups,
			UnavailableGroups: unavailableGroups,
			Groups:            groups,
			Channels:          itemChannels,
		})
	}

	common.ApiSuccess(c, gin.H{
		"strategy": strategy,
		"summary":  summary,
		"items":    items,
	})
}

type RoutingSimulationGroupResult struct {
	Group         string                `json:"group"`
	GroupRatio    float64               `json:"group_ratio"`
	Selected      bool                  `json:"selected"`
	ChatSupported bool                  `json:"chat_supported"`
	EligibleCount int                   `json:"eligible_count"`
	Channels      []ModelRoutingChannel `json:"channels"`
}

type RoutingSimulationResult struct {
	Allowed            bool                           `json:"allowed"`
	BlockedStage       string                         `json:"blocked_stage,omitempty"`
	BlockedReason      string                         `json:"blocked_reason,omitempty"`
	Strategy           string                         `json:"strategy"`
	UserGroup          string                         `json:"user_group"`
	TokenGroup         string                         `json:"token_group"`
	EffectiveGroup     string                         `json:"effective_group"`
	SelectedGroup      string                         `json:"selected_group,omitempty"`
	SelectedGroupRatio *float64                       `json:"selected_group_ratio,omitempty"`
	Model              string                         `json:"model"`
	Endpoint           string                         `json:"endpoint"`
	PricingReady       bool                           `json:"pricing_ready"`
	SelfUseMode        bool                           `json:"self_use_mode"`
	UsableGroups       []string                       `json:"usable_groups"`
	ResolvedGroups     []string                       `json:"resolved_groups"`
	Groups             []RoutingSimulationGroupResult `json:"groups"`
}

func parseSimulationCSVList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for part := range strings.SplitSeq(raw, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

// SimulateChannelModelRouting performs a strictly read-only dry-run of how a
// user group, token group (including "auto"), optional model limits, and
// endpoint path resolve against live group permissions, pricing, capability
// guards, and enabled channel priority tiers.
func SimulateChannelModelRouting(c *gin.Context) {
	c.Header("Cache-Control", "no-store")

	modelName := strings.TrimSpace(c.Query("model"))
	if modelName == "" {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Model name is required"))
		return
	}
	userGroup := strings.TrimSpace(c.Query("user_group"))
	if userGroup == "" {
		userGroup = "default"
	}
	tokenGroup := strings.TrimSpace(c.Query("token_group"))
	endpointRaw := strings.TrimSpace(c.Query("endpoint"))
	if endpointRaw == "" {
		endpointRaw = "/v1/chat/completions"
	}
	if !strings.HasPrefix(endpointRaw, "/") {
		endpointRaw = "/" + endpointRaw
	}
	endpoint := common.NormalizeRelayPath(endpointRaw)

	strategy := operation_setting.SmartRoutingStrategyWeightedRandom
	if routingSetting := operation_setting.GetSmartRoutingSetting(); routingSetting != nil && routingSetting.Strategy != "" {
		strategy = routingSetting.Strategy
	}

	usableMap := service.GetUserUsableGroups(userGroup)
	usableGroups := make([]string, 0, len(usableMap))
	for g := range usableMap {
		usableGroups = append(usableGroups, g)
	}
	slices.SortFunc(usableGroups, compareRoutingGroupNames)

	effectiveGroup := userGroup
	if tokenGroup != "" {
		effectiveGroup = tokenGroup
	}

	filters := middleware.BuildSimulationChannelFilters(endpoint, modelName)
	pricingReady := initialSimulationPricingReady(endpoint, modelName, filters)
	selfUseMode := operation_setting.SelfUseModeEnabled

	result := RoutingSimulationResult{
		Strategy:       strategy,
		UserGroup:      userGroup,
		TokenGroup:     tokenGroup,
		EffectiveGroup: effectiveGroup,
		Model:          modelName,
		Endpoint:       endpoint,
		PricingReady:   pricingReady,
		SelfUseMode:    selfUseMode,
		UsableGroups:   usableGroups,
		ResolvedGroups: []string{},
		Groups:         []RoutingSimulationGroupResult{},
	}

	// 1. Token group authorization (mirrors middleware/auth.go TokenAuth).
	if tokenGroup != "" {
		if _, ok := usableMap[tokenGroup]; !ok {
			result.BlockedStage = "token_group_auth"
			result.BlockedReason = "token_group_forbidden"
			common.ApiSuccess(c, result)
			return
		}
		if tokenGroup != "auto" && !ratio_setting.ContainsGroupRatio(tokenGroup) {
			result.BlockedStage = "token_group_auth"
			result.BlockedReason = "token_group_deprecated"
			common.ApiSuccess(c, result)
			return
		}
	}

	// 2. Token model limits check (mirrors middleware/distributor.go).
	if limits := parseSimulationCSVList(c.Query("model_limits")); len(limits) > 0 {
		limitMap := make(map[string]bool, len(limits))
		for _, allowedModel := range limits {
			limitMap[allowedModel] = true
		}
		if !middleware.TokenModelLimitAllows(limitMap, modelName) {
			result.BlockedStage = "model_limits"
			result.BlockedReason = "model_not_in_token_limits"
			common.ApiSuccess(c, result)
			return
		}
	}

	// 3. Resolve ordered candidate groups (single group vs auto expansion).
	var resolvedGroups []string
	if effectiveGroup == "auto" {
		customAutoGroups := parseSimulationCSVList(c.Query("token_auto_groups"))
		if len(customAutoGroups) > 0 {
			resolvedGroups = service.FilterUserTokenAutoGroups(userGroup, customAutoGroups)
		} else {
			resolvedGroups = service.GetUserAutoGroup(userGroup)
		}
		if len(resolvedGroups) == 0 {
			result.BlockedStage = "group_resolution"
			result.BlockedReason = "no_usable_auto_groups"
			common.ApiSuccess(c, result)
			return
		}
	} else {
		resolvedGroups = []string{effectiveGroup}
	}
	result.ResolvedGroups = resolvedGroups

	// 4. Evaluate each resolved group against live enabled routes, path/plugin filters, and chat/video guards.
	isChatPath := service.IsChatCapabilityPath(endpoint)
	sawVideoOnlyBlock := false
	sawChatCapableRoute := false
	selectedIdx := -1
	channelSettingsByID := make(map[int]kitdto.ChannelSettings)

	for _, group := range resolvedGroups {
		groupRatio := service.GetUserGroupRatio(userGroup, group)
		chatSupported := true
		var videoOnlyIDs map[int]bool
		if isChatPath {
			hasOp, hasChat, excludedVideoIDs, capErr := service.EvaluateGroupChatCapability(group, modelName)
			if capErr != nil {
				common.SysError(common.LogText("failed to simulate chat capability for group %s model %s: %s", group, modelName, capErr.Error()))
				common.ApiErrorT(c, "Failed to simulate routing. Please try again later")
				return
			}
			chatSupported = !hasOp || hasChat
			if hasOp && hasChat {
				sawChatCapableRoute = true
				videoOnlyIDs = excludedVideoIDs
			} else if hasOp && !hasChat {
				sawVideoOnlyBlock = true
			}
		}

		groupChannels := make([]ModelRoutingChannel, 0)
		if chatSupported {
			candidates, routeErr := model.GetFilteredCandidateChannels(group, modelName, filters, videoOnlyIDs)
			if routeErr != nil {
				common.SysError(common.LogText("failed to simulate routes for group %s model %s: %s", group, modelName, routeErr.Error()))
				common.ApiErrorT(c, "Failed to simulate routing. Please try again later")
				return
			}
			groupChannels = make([]ModelRoutingChannel, 0, len(candidates))
			for _, candidate := range candidates {
				ch := candidate.Channel
				if ch == nil {
					continue
				}
				chSetting := ch.GetSetting()
				channelSettingsByID[ch.Id] = chSetting
				var pluginRoutes map[string]bool
				if ch.Type == constant.ChannelTypeTaskPlugin {
					pluginRoutes = ch.GetOtherSettings().PluginRoutes
				}
				mapping := parseChannelModelMapping(ch.GetModelMapping())
				matchedName := candidate.MatchedModel
				if matchedName == "" {
					matchedName = modelName
				}
				upstreamModel := ""
				if mapping != nil {
					if mapped := strings.TrimSpace(mapping[matchedName]); mapped != "" && mapped != matchedName {
						upstreamModel = mapped
					} else if mappedExact := strings.TrimSpace(mapping[modelName]); mappedExact != "" && mappedExact != modelName {
						upstreamModel = mappedExact
					}
				}
				groupChannels = append(groupChannels, ModelRoutingChannel{
					ID:              ch.Id,
					Name:            ch.Name,
					Tag:             strings.TrimSpace(ch.GetTag()),
					Type:            ch.Type,
					TaskPluginKey:   chSetting.TaskPluginKey,
					PluginRoutes:    pluginRoutes,
					Status:          ch.Status,
					StatusReason:    extractChannelStatusReason(ch),
					Priority:        ch.GetPriority(),
					Weight:          ch.GetWeight(),
					WeightDefaulted: ch.Weight == nil,
					CostMultiplier:  chSetting.CostMultiplier,
					Group:           ch.Group,
					ResponseTime:    ch.ResponseTime,
					TestTime:        ch.TestTime,
					UpstreamModel:   upstreamModel,
				})
			}
		}

		tiered := assignRoutingTiers(groupChannels, strategy, true)
		entry := RoutingSimulationGroupResult{
			Group:         group,
			GroupRatio:    groupRatio,
			ChatSupported: chatSupported,
			EligibleCount: len(tiered),
			Channels:      tiered,
		}
		if selectedIdx < 0 && chatSupported && len(tiered) > 0 {
			entry.Selected = true
			selectedIdx = len(result.Groups)
			result.SelectedGroup = group
			ratioCopy := groupRatio
			result.SelectedGroupRatio = &ratioCopy
		}
		result.Groups = append(result.Groups, entry)
	}

	if selectedIdx < 0 {
		if sawVideoOnlyBlock && !sawChatCapableRoute {
			result.BlockedStage = "capability_guard"
			result.BlockedReason = "video_model_chat_unsupported"
		} else {
			configured, err := model.IsModelConfiguredForGroups(resolvedGroups, modelName)
			if err != nil {
				common.SysError(common.LogText("failed to check model configuration during routing simulation: %s", err.Error()))
				common.ApiErrorT(c, "Failed to simulate routing. Please try again later")
				return
			}
			result.BlockedStage = "channel_selection"
			if configured {
				result.BlockedReason = "no_available_channel"
			} else {
				result.BlockedReason = "model_not_found"
			}
		}
		common.ApiSuccess(c, result)
		return
	}

	pricingReady = evaluateSelectedGroupPricingReady(
		endpoint,
		modelName,
		filters,
		result.Groups[selectedIdx].Channels,
		channelSettingsByID,
	)
	result.PricingReady = pricingReady

	if !pricingReady && !selfUseMode {
		result.Allowed = false
		result.BlockedStage = "pricing"
		result.BlockedReason = "model_price_not_configured"
		common.ApiSuccess(c, result)
		return
	}

	result.Allowed = true
	common.ApiSuccess(c, result)
}

func initialSimulationPricingReady(endpoint, modelName string, filters []appdto.ChannelFilter) bool {
	for _, filter := range filters {
		switch filter.Kind {
		case appdto.FilterTaskPluginIdentity:
			if filter.TaskPluginKey != "" {
				return hasTaskSimulationBillingConfig(filter.TaskPluginKey, modelName, "")
			}
		case appdto.FilterTaskPluginEndpoint:
			if hasOrdinarySimulationBillingConfig(modelName) {
				return true
			}
			for _, key := range filter.TaskPluginKeys {
				if hasTaskSimulationBillingConfig(key, modelName, "") {
					return true
				}
			}
			return false
		}
	}
	if endpoint == "/v1/videos" {
		return hasTaskSimulationBillingConfig("", modelName, "")
	}
	return hasOrdinarySimulationBillingConfig(modelName)
}

func evaluateSelectedGroupPricingReady(
	endpoint, modelName string,
	filters []appdto.ChannelFilter,
	channels []ModelRoutingChannel,
	settingsByID map[int]kitdto.ChannelSettings,
) bool {
	sawPrimary := false
	for _, ch := range channels {
		if ch.TierRank != 1 {
			continue
		}
		sawPrimary = true
		if simulationChannelPricingReady(endpoint, modelName, filters, ch, settingsByID[ch.ID]) {
			return true
		}
	}
	if !sawPrimary {
		return initialSimulationPricingReady(endpoint, modelName, filters)
	}
	return false
}

func simulationChannelPricingReady(
	endpoint, modelName string,
	filters []appdto.ChannelFilter,
	ch ModelRoutingChannel,
	setting kitdto.ChannelSettings,
) bool {
	for _, filter := range filters {
		switch filter.Kind {
		case appdto.FilterTaskPluginIdentity:
			if filter.TaskPluginKey != "" {
				pluginKey := filter.TaskPluginKey
				if ch.TaskPluginKey != "" && (ch.TaskPluginKey == filter.TaskPluginKey || slices.Contains(filter.TaskPluginKeys, ch.TaskPluginKey)) {
					pluginKey = ch.TaskPluginKey
				} else if ch.Type == constant.ChannelTypeNewAPI {
					for _, candidateKey := range filter.TaskPluginKeys {
						if setting.BindsTaskPlugin(candidateKey) {
							pluginKey = candidateKey
							break
						}
					}
				}
				return hasTaskSimulationBillingConfig(pluginKey, modelName, ch.UpstreamModel)
			}
		case appdto.FilterTaskPluginEndpoint:
			if ch.Type == constant.ChannelTypeTaskPlugin || ch.Type == constant.ChannelTypeNewAPI {
				for _, candidateKey := range filter.TaskPluginKeys {
					if setting.BindsTaskPlugin(candidateKey) {
						return hasTaskSimulationBillingConfig(candidateKey, modelName, ch.UpstreamModel)
					}
				}
			} else if slices.Contains(filter.TaskPluginChannelTypes, ch.Type) && len(filter.TaskPluginKeys) > 0 {
				return hasTaskSimulationBillingConfig(filter.TaskPluginKeys[0], modelName, ch.UpstreamModel)
			}
			return hasOrdinarySimulationBillingConfig(modelName)
		}
	}
	if endpoint == "/v1/videos" {
		return hasTaskSimulationBillingConfig(ch.TaskPluginKey, modelName, ch.UpstreamModel)
	}
	return hasOrdinarySimulationBillingConfig(modelName)
}

func resolveSimulationBillingModelName(origin string) string {
	var candidates []string
	if !reasoning.ParseModelModifiers(origin).HasModifiers() {
		candidates = append(candidates, origin)
	}
	candidates = append(candidates, hostreasoning.CanonicalBillingModelNames(origin)...)
	base := hostreasoning.BaseModelName(origin)
	if deepSeekBase, _, _, ok := reasoning.ParseDeepSeekV4ThinkingSuffix(base); ok && !model_setting.ShouldPreserveThinkingSuffix(base) {
		candidates = append(candidates, deepSeekBase)
	}
	if origin == "SparkDesk" || base == "SparkDesk" {
		candidates = append(candidates, "SparkDesk-v1.1")
	}
	candidates = append(candidates, base)

	seen := make(map[string]struct{}, len(candidates))
	for _, name := range candidates {
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if helper.HasPriceOrRatioEntry(name) {
			return name
		}
	}
	return base
}

func hasDirectOrdinaryBillingConfig(name string) bool {
	if _, ok := ratio_setting.GetModelPrice(name, false); ok {
		return true
	}
	if ratio_setting.HasConfiguredModelRatio(name) {
		return true
	}
	if billing_setting.GetBillingMode(name) != billing_setting.BillingModeTieredExpr {
		return false
	}
	expr, ok := billing_setting.GetBillingExpr(name)
	if !ok || strings.TrimSpace(expr) == "" {
		return false
	}
	if _, err := billingexpr.CompileFromCache(expr); err != nil {
		return false
	}
	return !billingexpr.UsedVars(expr)["u"]
}

func hasOrdinarySimulationBillingConfig(modelName string) bool {
	if hasDirectOrdinaryBillingConfig(modelName) {
		return true
	}
	billingName := resolveSimulationBillingModelName(modelName)
	return billingName != "" && billingName != modelName && hasDirectOrdinaryBillingConfig(billingName)
}

func hasTaskSimulationBillingConfig(pluginKey, modelName, upstreamModel string) bool {
	if strings.HasPrefix(pluginKey, "\x00") {
		return false
	}
	generation := jsplugin.DefaultRegistry.Generation()
	var plugin *jsplugin.LoadedPlugin
	if generation != nil && pluginKey != "" {
		plugin, _ = generation.Get(pluginKey)
	}
	effectiveModel := modelName
	if plugin != nil && !slices.Contains(plugin.Meta.Models, modelName) {
		if declared, ok := generation.CanonicalModel(modelName); ok && slices.Contains(plugin.Meta.Models, declared) {
			effectiveModel = declared
		}
	}
	effectiveUpstream := upstreamModel
	if effectiveUpstream == "" {
		effectiveUpstream = effectiveModel
	}

	exprStr, overridden, exists := billing_setting.ResolveTaskBillingExpr(pluginKey, effectiveModel, effectiveUpstream)
	useTiered := exists || billing_setting.GetBillingMode(effectiveModel) == billing_setting.BillingModeTieredExpr
	relaysModel := plugin != nil && plugin.Meta.RelaysModel(effectiveModel)
	if exists && !billing_setting.TaskPriceExpr(exprStr, overridden, relaysModel) {
		return false
	}
	if useTiered {
		if !exists || strings.TrimSpace(exprStr) == "" {
			return false
		}
		if plugin != nil && generation != nil && (generation.SharedModel(effectiveModel) || generation.SharedModel(effectiveUpstream)) {
			schema, _ := plugin.Meta.UsageForModels(effectiveUpstream, effectiveModel)
			return billing_setting.TaskExprCompatible(exprStr, schema)
		}
		if _, err := billingexpr.CompileFromCache(exprStr); err != nil {
			return false
		}
		return !billingexpr.UsesFixedPricing(exprStr) && !billingexpr.UsesChatQuantities(exprStr)
	}

	if _, ok := ratio_setting.GetModelPrice(effectiveModel, false); ok {
		return true
	}
	if _, ok := ratio_setting.GetDefaultModelPriceMap()[effectiveModel]; ok {
		return true
	}
	if relaysModel {
		return false
	}
	return ratio_setting.HasConfiguredModelRatio(effectiveModel)
}
