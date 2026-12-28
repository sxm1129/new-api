package service

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const (
	ginKeySmartRouteDecision       = "smart_route_decision"
	ginKeySmartRouteAffinityBroken = "smart_route_affinity_broken"
	maxCircuitBreakerTierDescent   = 64
	DefaultMaxCrossGroupAttempts   = 8
)

// MaxCrossGroupAttempts returns the total upstream attempt cap for an "auto"
// token with cross-group retry enabled, preventing multi-group fallback from
// multiplying RetryTimes unboundedly across many groups while keeping room for
// at least two groups to exhaust RetryTimes+1 attempts.
func MaxCrossGroupAttempts(retryTimes int) int {
	if retryTimes < 0 {
		retryTimes = 0
	}
	const maxSafeRetryTimes = math.MaxInt/2 - 1
	if retryTimes > maxSafeRetryTimes {
		return math.MaxInt
	}
	return max(DefaultMaxCrossGroupAttempts, (retryTimes+1)*2)
}

func GetChannelConstraints(c *gin.Context) *dto.ChannelConstraints {
	if c == nil {
		return &dto.ChannelConstraints{}
	}
	if existing, ok := common.GetContextKeyType[*dto.ChannelConstraints](c, constant.ContextKeyChannelConstraints); ok && existing != nil {
		return existing
	}
	constraints := &dto.ChannelConstraints{}
	common.SetContextKey(c, constant.ContextKeyChannelConstraints, constraints)
	return constraints
}

func AppendTaskPluginIdentityFilter(c *gin.Context, pluginKey string) {
	if c == nil {
		return
	}
	channelTypes, pluginKeys := pinnedTaskPluginIdentities(c, pluginKey)
	filter := dto.ChannelFilter{
		Kind:                   dto.FilterTaskPluginIdentity,
		TaskPluginKey:          pluginKey,
		TaskPluginChannelTypes: channelTypes,
		TaskPluginKeys:         pluginKeys,
	}
	if c.Request != nil && c.Request.URL != nil {
		// An ordinary request may run on a plugin channel whose relay routes serve its path.
		filter.RequestPath = common.NormalizeRelayPath(c.Request.URL.Path)
	}
	GetChannelConstraints(c).AddFilter(filter)
}

type RetryParam struct {
	Ctx              *gin.Context
	TokenGroup       string
	ModelName        string
	RequestPath      string
	Retry            *int
	TotalAttempts    int
	MaxTotalAttempts int
	resetNextTry     bool
}

func (p *RetryParam) effectiveMaxCrossGroupAttempts() int {
	if p != nil && p.MaxTotalAttempts > 0 {
		return p.MaxTotalAttempts
	}
	return MaxCrossGroupAttempts(common.RetryTimes)
}

func (p *RetryParam) currentCrossGroupAttempts() int {
	if p == nil {
		return 0
	}
	attempts := p.TotalAttempts
	if p.Ctx != nil {
		if recorded := RequestPolicy(p.Ctx).Attempts; recorded > attempts {
			attempts = recorded
		}
	}
	return attempts
}

func (p *RetryParam) GetRetry() int {
	if p.Retry == nil {
		return 0
	}
	return *p.Retry
}

func (p *RetryParam) SetRetry(retry int) {
	p.Retry = &retry
}

func (p *RetryParam) IncreaseRetry() {
	if p.resetNextTry {
		p.resetNextTry = false
		return
	}
	if p.Retry == nil {
		p.Retry = new(int)
	}
	*p.Retry++
}

func (p *RetryParam) ResetRetryNextTry() {
	p.resetNextTry = true
}

// ChannelSelectionClientDetail is safe to place in a client response.
// Driver and SQL text is logged and replaced with a fixed sentence.
func ChannelSelectionClientDetail(detail string) string {
	if channelSelectionDetailIsPublic(detail) {
		return detail
	}
	common.SysError(common.LogText("channel selection database error: %s", detail))
	return model.ErrDatabase.Error()
}

func channelSelectionDetailIsPublic(detail string) bool {
	switch detail {
	case model.ErrDatabase.Error(), "auto groups is not enabled", "channel authorization could not be verified":
		return true
	default:
		return strings.HasPrefix(detail, "database consistency error:")
	}
}

// CacheGetRandomSatisfiedChannel tries to get a random channel that satisfies the requirements.
// 尝试获取一个满足要求的随机渠道。
//
// For "auto" tokenGroup with cross-group Retry enabled:
// 对于启用了跨分组重试的 "auto" tokenGroup：
//
//   - Each group will exhaust all its priorities before moving to the next group.
//     每个分组会用完所有优先级后才会切换到下一个分组。
//
//   - Uses ContextKeyAutoGroupIndex to track current group index.
//     使用 ContextKeyAutoGroupIndex 跟踪当前分组索引。
//
//   - Uses ContextKeyAutoGroupRetryIndex to track the global Retry count when current group started.
//     使用 ContextKeyAutoGroupRetryIndex 跟踪当前分组开始时的全局重试次数。
//
//   - priorityRetry = Retry - startRetryIndex, represents the priority level within current group.
//     priorityRetry = Retry - startRetryIndex，表示当前分组内的优先级级别。
//
//   - When GetRandomSatisfiedChannel returns nil (priorities exhausted), moves to next group.
//     当 GetRandomSatisfiedChannel 返回 nil（优先级用完）时，切换到下一个分组。
//
// Example flow (2 groups, each with 2 priorities, RetryTimes=3):
// 示例流程（2个分组，每个有2个优先级，RetryTimes=3）：
//
//	Retry=0: GroupA, priority0 (startRetryIndex=0, priorityRetry=0)
//	         分组A, 优先级0
//
//	Retry=1: GroupA, priority1 (startRetryIndex=0, priorityRetry=1)
//	         分组A, 优先级1
//
//	Retry=2: GroupA exhausted → GroupB, priority0 (startRetryIndex=2, priorityRetry=0)
//	         分组A用完 → 分组B, 优先级0
//
//	Retry=3: GroupB, priority1 (startRetryIndex=2, priorityRetry=1)
//	         分组B, 优先级1
func CacheGetRandomSatisfiedChannel(param *RetryParam) (*model.Channel, string, error) {
	if param != nil && param.Ctx != nil {
		ReleasePendingHalfOpenProbeForContext(param.Ctx)
	}
	var channel *model.Channel
	var err error
	selectGroup := param.TokenGroup
	userGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyUserGroup)
	filters := GetChannelConstraints(param.Ctx).Filters
	affinityRetryOffset := param.Ctx.GetInt(ginKeyChannelAffinityRetryOffset)
	var excludeIDs map[int]struct{}
	if operation_setting.GetSmartRoutingSetting().ExcludeFailedChannels && param.Ctx != nil {
		if used := param.Ctx.GetStringSlice("use_channel"); len(used) > 0 {
			excludeIDs = make(map[int]struct{}, len(used))
			for _, raw := range used {
				if id, convErr := strconv.Atoi(raw); convErr == nil && id > 0 {
					excludeIDs[id] = struct{}{}
				}
			}
		}
	}

	chatCapGeneration := chatVideoCapabilityGeneration(param.Ctx, param.RequestPath, param.ModelName)
	if param.TokenGroup == "auto" {
		autoGroups := GetRequestAutoGroups(param.Ctx, userGroup)
		if len(autoGroups) == 0 {
			return nil, param.TokenGroup, errors.New("auto groups is not enabled")
		}

		// startGroupIndex: the group index to start searching from
		// startGroupIndex: 开始搜索的分组索引
		startGroupIndex := 0
		crossGroupRetry := common.GetContextKeyBool(param.Ctx, constant.ContextKeyTokenCrossGroupRetry)
		maxCrossGroupAttempts := param.effectiveMaxCrossGroupAttempts()
		currentAttempts := param.currentCrossGroupAttempts()
		if crossGroupRetry && currentAttempts >= maxCrossGroupAttempts {
			logger.LogDebug(param.Ctx, "Cross-group retry attempt cap reached (%d/%d) before selecting next group", currentAttempts, maxCrossGroupAttempts)
			param.SetRetry(common.RetryTimes)
			if param.Ctx != nil {
				RequestPolicy(param.Ctx).AddEvent(PolicyEvent{
					Group:    common.GetContextKeyString(param.Ctx, constant.ContextKeyAutoGroup),
					Decision: PolicyDecision{Action: "stop", Reason: "cross_group_attempt_cap_reached", Source: "system"},
				})
			}
			return nil, param.TokenGroup, nil
		}

		if lastGroupIndex, exists := common.GetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex); exists {
			if idx, ok := lastGroupIndex.(int); ok {
				startGroupIndex = idx
			}
		}

		initialRetry := param.GetRetry()
		fallbackVideoGroupIdx := -1
		fallbackFailedGroupIdx := -1
		var fallbackFailedVideoOnlyIDs map[int]bool
		sawChatRoute := false
		// A later group can still serve the model after an earlier lookup fails.
		var lookupErr error
		for i := startGroupIndex; i < len(autoGroups); i++ {
			autoGroup := autoGroups[i]
			groupExcludeIDs := excludeIDs
			var videoOnlyIDs map[int]bool
			if chatCapGeneration != nil {
				routes, capErr := model.GetGroupModelRoutesForModel(autoGroup, param.ModelName)
				if capErr != nil {
					ChannelSelectionClientDetail(capErr.Error())
					return nil, selectGroup, model.ErrDatabase
				}
				hasOp, hasChat := inspectRoutesChatSupport(chatCapGeneration, routes)
				if hasChat {
					sawChatRoute = true
					videoOnlyIDs = videoOnlyChannelIDs(chatCapGeneration, routes)
					groupExcludeIDs = mergeExcludedChannelIDs(excludeIDs, videoOnlyIDs)
				} else if hasOp {
					if fallbackVideoGroupIdx < 0 {
						fallbackVideoGroupIdx = i
					}
					logger.LogDebug(param.Ctx, "Skipping video-only auto group %s for chat model %s", autoGroup, param.ModelName)
					common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i+1)
					common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupRetryIndex, 0)
					affinityRetryOffset = 0
					if param.Ctx != nil {
						param.Ctx.Set(ginKeyChannelAffinityRetryOffset, 0)
					}
					continue
				}
			}
			// Calculate priorityRetry for current group
			// 计算当前分组的 priorityRetry
			groupRetry := param.GetRetry()
			// A new group starts from its highest priority without the affinity offset.
			if i > startGroupIndex {
				groupRetry = 0
			}
			priorityRetry := max(groupRetry-affinityRetryOffset, 0)
			logger.LogDebug(param.Ctx, "Auto selecting group: %s, priorityRetry: %d", autoGroup, priorityRetry)

			var routeDecision string
			var probeID uint64
			var groupErr error
			channel, routeDecision, probeID, groupErr = selectChannelWithCircuitBreakerDescent(
				autoGroup,
				param.ModelName,
				priorityRetry,
				filters,
				groupExcludeIDs,
			)
			if groupErr != nil {
				lookupErr = groupErr
			}
			if channel != nil {
				_, alreadyExcluded := excludeIDs[channel.Id]
				if videoOnlyIDs[channel.Id] || (len(videoOnlyIDs) > 0 && alreadyExcluded) || (crossGroupRetry && alreadyExcluded) {
					if (len(videoOnlyIDs) > 0 || crossGroupRetry) && len(excludeIDs) > 0 && fallbackFailedGroupIdx < 0 {
						fallbackFailedGroupIdx = i
						fallbackFailedVideoOnlyIDs = videoOnlyIDs
					}
					ReleaseHalfOpenProbeWithID(channel.Id, param.ModelName, probeID)
					channel = nil
					routeDecision = ""
					probeID = 0
				}
			}
			if channel != nil && param.Ctx != nil {
				setContextSmartRouteDecision(param.Ctx, channel.Id, param.ModelName, routeDecision, probeID)
			}
			if groupErr != nil || channel == nil {
				// First selection may scan later auto groups for a model the
				// current group cannot serve. A retry with CrossGroupRetry off
				// must stay in the group that already handled the request.
				servedGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyAutoGroup)
				if !crossGroupRetry && param.GetRetry() > 0 && servedGroup != "" && servedGroup == autoGroup {
					break
				}
				// Current group has no available channel for this model, try next group
				// 当前分组没有该模型的可用渠道，尝试下一个分组
				logger.LogDebug(param.Ctx, "No available channel in group %s for model %s at priorityRetry %d, trying next group", autoGroup, param.ModelName, priorityRetry)
				// 重置状态以尝试下一个分组
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i+1)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupRetryIndex, 0)
				// Reset retry counter so outer loop can continue for next group
				// 重置重试计数器，以便外层循环可以为下一个分组继续
				param.SetRetry(0)
				affinityRetryOffset = 0
				param.Ctx.Set(ginKeyChannelAffinityRetryOffset, 0)
				continue
			}
			common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroup, autoGroup)
			selectGroup = autoGroup
			logger.LogDebug(param.Ctx, "Auto selected group: %s", autoGroup)
			param.TotalAttempts = currentAttempts + 1

			// Prepare state for next retry
			// 为下一次重试准备状态
			if crossGroupRetry && param.TotalAttempts >= maxCrossGroupAttempts {
				logger.LogDebug(param.Ctx, "Cross-group retry attempt cap reached (%d/%d) in group %s", param.TotalAttempts, maxCrossGroupAttempts, autoGroup)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i)
				param.SetRetry(common.RetryTimes)
				if param.Ctx != nil {
					RequestPolicy(param.Ctx).CrossGroupCapReached = true
				}
			} else if crossGroupRetry && groupRetry >= common.RetryTimes {
				// Current group has exhausted all retries, prepare to switch to next group
				// This request still uses current group, but next retry will use next group
				// 当前分组已用完所有重试次数，准备切换到下一个分组
				// 本次请求仍使用当前分组，但下次重试将使用下一个分组
				logger.LogDebug(param.Ctx, "Current group %s retries exhausted (groupRetry=%d >= RetryTimes=%d), preparing switch to next group for next retry", autoGroup, groupRetry, common.RetryTimes)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i+1)
				// Reset retry counter so outer loop can continue for next group
				// 重置重试计数器，以便外层循环可以为下一个分组继续
				param.SetRetry(0)
				param.ResetRetryNextTry()
				param.Ctx.Set(ginKeyChannelAffinityRetryOffset, 0)
			} else {
				// Stay in current group, save current state
				// 保持在当前分组，保存当前状态
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i)
			}
			break
		}
		// If every auto group only had already-tried chat channels alongside
		// video-only channels, fall back to the first chat-capable group while
		// still strictly excluding its video-only channels and preserving Retry
		// so retries terminate at common.RetryTimes instead of looping.
		if channel == nil && fallbackFailedGroupIdx >= 0 {
			fallbackGroup := autoGroups[fallbackFailedGroupIdx]
			fallbackCh, fallbackDecision, fallbackProbeID, _ := selectChannelWithCircuitBreakerDescent(
				fallbackGroup,
				param.ModelName,
				0,
				filters,
				mergeExcludedChannelIDs(nil, fallbackFailedVideoOnlyIDs),
			)
			if fallbackCh != nil && fallbackFailedVideoOnlyIDs[fallbackCh.Id] {
				ReleaseHalfOpenProbeWithID(fallbackCh.Id, param.ModelName, fallbackProbeID)
				fallbackCh = nil
			}
			if fallbackCh != nil {
				channel = fallbackCh
				selectGroup = fallbackGroup
				param.TotalAttempts = currentAttempts + 1
				if crossGroupRetry && param.TotalAttempts >= maxCrossGroupAttempts {
					param.SetRetry(common.RetryTimes)
					if param.Ctx != nil {
						RequestPolicy(param.Ctx).CrossGroupCapReached = true
					}
				} else {
					param.SetRetry(initialRetry)
				}
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroup, fallbackGroup)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, fallbackFailedGroupIdx)
				if param.Ctx != nil {
					setContextSmartRouteDecision(param.Ctx, fallbackCh.Id, param.ModelName, fallbackDecision, fallbackProbeID)
				}
			}
		}
		// Preserve the video-only 400 rejection path when no auto group can serve chat
		// on the initial full-list selection.
		if channel == nil && lookupErr == nil && fallbackVideoGroupIdx >= 0 && !sawChatRoute && startGroupIndex == 0 {
			fallbackGroup := autoGroups[fallbackVideoGroupIdx]
			fallbackCh, fallbackDecision, fallbackProbeID, _ := selectChannelWithCircuitBreakerDescent(
				fallbackGroup,
				param.ModelName,
				0,
				filters,
				excludeIDs,
			)
			if fallbackCh != nil {
				channel = fallbackCh
				selectGroup = fallbackGroup
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroup, fallbackGroup)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, fallbackVideoGroupIdx)
				if param.Ctx != nil {
					setContextSmartRouteDecision(param.Ctx, fallbackCh.Id, param.ModelName, fallbackDecision, fallbackProbeID)
				}
			}
		}
		if channel == nil && lookupErr != nil {
			return nil, param.TokenGroup, lookupErr
		}
	} else {
		groupExcludeIDs := excludeIDs
		var videoOnlyIDs map[int]bool
		if chatCapGeneration != nil {
			routes, capErr := model.GetGroupModelRoutesForModel(param.TokenGroup, param.ModelName)
			if capErr != nil {
				ChannelSelectionClientDetail(capErr.Error())
				return nil, param.TokenGroup, model.ErrDatabase
			}
			if _, hasChat := inspectRoutesChatSupport(chatCapGeneration, routes); hasChat {
				videoOnlyIDs = videoOnlyChannelIDs(chatCapGeneration, routes)
				groupExcludeIDs = mergeExcludedChannelIDs(excludeIDs, videoOnlyIDs)
			}
		}
		var routeDecision string
		var probeID uint64
		channel, routeDecision, probeID, err = selectChannelWithCircuitBreakerDescent(
			param.TokenGroup,
			param.ModelName,
			max(param.GetRetry()-affinityRetryOffset, 0),
			filters,
			groupExcludeIDs,
		)
		if err != nil {
			detail := ChannelSelectionClientDetail(err.Error())
			if detail != err.Error() {
				return nil, param.TokenGroup, model.ErrDatabase
			}
			return nil, param.TokenGroup, err
		}
		if channel != nil && videoOnlyIDs[channel.Id] {
			ReleaseHalfOpenProbeWithID(channel.Id, param.ModelName, probeID)
			channel = nil
			routeDecision = ""
			probeID = 0
			if len(excludeIDs) > 0 {
				channel, routeDecision, probeID, err = selectChannelWithCircuitBreakerDescent(
					param.TokenGroup,
					param.ModelName,
					max(param.GetRetry()-affinityRetryOffset, 0),
					filters,
					mergeExcludedChannelIDs(nil, videoOnlyIDs),
				)
				if err != nil {
					detail := ChannelSelectionClientDetail(err.Error())
					if detail != err.Error() {
						return nil, param.TokenGroup, model.ErrDatabase
					}
					return nil, param.TokenGroup, err
				}
				if channel != nil && videoOnlyIDs[channel.Id] {
					ReleaseHalfOpenProbeWithID(channel.Id, param.ModelName, probeID)
					channel = nil
					routeDecision = ""
					probeID = 0
				}
			}
		}
		if channel != nil && param.Ctx != nil {
			setContextSmartRouteDecision(param.Ctx, channel.Id, param.ModelName, routeDecision, probeID)
		}
	}

	return channel, selectGroup, nil
}

// IsChatCapabilityPath reports whether a relay request path targets an ordinary
// chat/generation endpoint governed by the video-only chat guard.
func IsChatCapabilityPath(requestPath string) bool {
	path, _, _ := strings.Cut(requestPath, "?")
	mode := relayconstant.Path2RelayMode(path)
	if mode == relayconstant.RelayModeChatCompletions || mode == relayconstant.RelayModeCompletions {
		return true
	}
	if path == "/v1/messages" || (strings.HasPrefix(path, "/v1/messages/") && !strings.HasSuffix(path, "/count_tokens")) {
		return true
	}
	if mode == relayconstant.RelayModeGemini {
		action := relayconstant.GeminiAction(path)
		return action != "embedcontent" &&
			action != "batchembedcontents" &&
			action != "predictlongrunning" &&
			action != "predict" &&
			!strings.HasSuffix(strings.ToLower(path), "/embeddings")
	}
	return false
}

func chatVideoCapabilityGeneration(c *gin.Context, requestPath, modelName string) *jsplugin.RoutingGeneration {
	if requestPath == "" && c != nil && c.Request != nil && c.Request.URL != nil {
		requestPath = c.Request.URL.Path
	}
	if !IsChatCapabilityPath(requestPath) {
		return nil
	}
	gen := jsplugin.DefaultRegistry.Generation()
	if !generationHasVideoClaimForModel(gen, modelName) {
		return nil
	}
	return gen
}

func mergeExcludedChannelIDs(base map[int]struct{}, extra map[int]bool) map[int]struct{} {
	if len(extra) == 0 {
		return base
	}
	merged := make(map[int]struct{}, len(base)+len(extra))
	maps.Copy(merged, base)
	for id, excluded := range extra {
		if excluded {
			merged[id] = struct{}{}
		}
	}
	return merged
}

// selectChannelWithCircuitBreakerDescent selects from the target priority tier and,
// when circuit breaking is enabled and the entire tier is cooling down (fail_open),
// iteratively excludes the open tier's channels to descend to the next healthy priority
// tier. If every priority tier is open or exhausted, it falls back to the original
// fail_open channel.
func selectChannelWithCircuitBreakerDescent(
	group string,
	modelName string,
	priorityRetry int,
	filters []dto.ChannelFilter,
	baseExcludeIDs map[int]struct{},
) (*model.Channel, string, uint64, error) {
	candidates, err := model.GetCandidateChannels(group, modelName, priorityRetry, filters, baseExcludeIDs)
	if err != nil || len(candidates) == 0 {
		return nil, "", 0, err
	}
	selected, decision, probeID := SelectSmartChannelWithProbe(candidates, modelName)
	if selected == nil || !operation_setting.GetSmartRoutingSetting().CircuitBreakerEnabled || decision != smartRouteTagFailOpen {
		return selected, decision, probeID, nil
	}

	fallbackChannel, fallbackDecision := selected, decision
	visited := make(map[int]struct{}, len(baseExcludeIDs)+len(candidates))
	maps.Copy(visited, baseExcludeIDs)
	for _, cand := range candidates {
		if cand != nil {
			visited[cand.Id] = struct{}{}
		}
	}

	// When baseExcludeIDs is empty, passing a non-empty exclude map to GetCandidateChannels
	// resets retry to 0 and jumps UP to Tier 0 instead of descending below priorityRetry.
	// Advance retry explicitly in that case so descent strictly moves to lower priority tiers.
	descendByRetry := len(baseExcludeIDs) == 0
	for step := range maxCircuitBreakerTierDescent {
		var (
			nextCandidates []*model.Channel
			nextErr        error
		)
		if descendByRetry {
			nextCandidates, nextErr = model.GetCandidateChannels(group, modelName, priorityRetry+step+1, filters, nil)
		} else {
			nextCandidates, nextErr = model.GetCandidateChannels(group, modelName, 0, filters, visited)
		}
		if nextErr != nil || len(nextCandidates) == 0 {
			break
		}
		// GetCandidateChannels falls back to the full candidate set once every channel
		// is excluded (or clamps retry to the lowest tier); stop once no unvisited channel remains.
		hasFresh := false
		for _, cand := range nextCandidates {
			if cand == nil {
				continue
			}
			if _, seen := visited[cand.Id]; !seen {
				hasFresh = true
				break
			}
		}
		if !hasFresh {
			break
		}

		nextCh, nextDecision, nextProbeID := SelectSmartChannelWithProbe(nextCandidates, modelName)
		if nextCh == nil {
			break
		}
		if nextDecision != smartRouteTagFailOpen {
			return nextCh, nextDecision, nextProbeID, nil
		}

		added := false
		for _, cand := range nextCandidates {
			if cand == nil {
				continue
			}
			if _, exists := visited[cand.Id]; !exists {
				visited[cand.Id] = struct{}{}
				added = true
			}
		}
		if !added {
			break
		}
	}

	return fallbackChannel, fallbackDecision, 0, nil
}

func pinnedTaskPluginIdentities(c *gin.Context, expected string) ([]int, []string) {
	if c == nil || expected == "" {
		return nil, nil
	}
	// A shared host endpoint and a native route several plugins declare both
	// admit a channel of any candidate.
	var generation *jsplugin.RoutingGeneration
	var candidates []*jsplugin.LoadedPlugin
	if value, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := value.(jsplugin.PinnedEndpoint); ok && len(pinned.Candidates) > 1 {
			generation = pinned.Generation
			for _, candidate := range pinned.Candidates {
				candidates = append(candidates, candidate.Plugin)
			}
		}
	} else if value, exists := c.Get(jsplugin.ContextKeyPinnedRoute); exists {
		if pinned, ok := value.(jsplugin.PinnedRoute); ok && len(pinned.Candidates) > 1 {
			generation = pinned.Generation
			for _, candidate := range pinned.Candidates {
				candidates = append(candidates, candidate.Plugin)
			}
		}
	}
	if generation != nil {
		expectedFound := false
		channelTypes := make([]int, 0, len(candidates))
		pluginKeys := make([]string, 0, len(candidates))
		seen := make(map[int]struct{}, len(candidates))
		for _, candidate := range candidates {
			if candidate == nil {
				continue
			}
			if candidate.Meta.Key == expected {
				expectedFound = true
			}
			pluginKeys = append(pluginKeys, candidate.Meta.Key)
			for _, channelType := range candidate.Meta.ChannelTypes {
				if _, duplicate := seen[channelType]; duplicate {
					continue
				}
				seen[channelType] = struct{}{}
				channelTypes = append(channelTypes, channelType)
			}
		}
		if expectedFound {
			return channelTypes, pluginKeys
		}
	}
	value, exists := c.Get(jsplugin.ContextKeyPinnedPlugin)
	pinned, ok := value.(jsplugin.PinnedPlugin)
	if !exists || !ok || pinned.Generation == nil || pinned.Plugin == nil || pinned.Plugin.Meta.Key != expected {
		return nil, nil
	}
	channelTypes := make([]int, 0, len(pinned.Plugin.Meta.ChannelTypes))
	for _, channelType := range pinned.Plugin.Meta.ChannelTypes {
		if channelType == 0 || channelType == constant.ChannelTypeTaskPlugin {
			continue
		}
		channelTypes = append(channelTypes, channelType)
	}
	return channelTypes, []string{expected}
}

// ChannelSelectError explains why SelectChannelForRequest found no channel.
// Callers render it for their transport: the HTTP distributor localizes
// MessageID with its own helpers and the Responses WebSocket relay wraps it in
// a NewAPIError. Message is set instead of MessageID when the text is a fixed
// error code that clients match on.
type ChannelSelectError struct {
	StatusCode int
	Code       types.ErrorCode
	MessageID  string
	Params     map[string]any
	Message    string
	// FilterKind and Channel identify a candidate rejected by request filters.
	FilterKind dto.ChannelFilterKind
	Channel    *model.Channel
	// NoAvailableChannel lets the distributor log any plugins claiming the model.
	NoAvailableChannel bool
}

// SelectChannelForRequest resolves the channel for one attempt with the rules
// shared by the HTTP distributor and the Responses WebSocket relay: a pinned
// channel wins, then session affinity (first attempt only), then a random
// eligible channel; every candidate must satisfy the request's channel
// filters. The group the channel was chosen from is returned for auto-group
// callers. The caller still applies SetupContextForSelectedChannel.
func SelectChannelForRequest(c *gin.Context, modelName string, retry *RetryParam) (*model.Channel, string, *ChannelSelectError) {
	ReleasePendingHalfOpenProbeForContext(c)
	constraints := GetChannelConstraints(c)
	if pin, found, overridden := constraints.ResolvedPin(); found {
		volcAssetPinned := constraints.HasPinSource(dto.PinSourceVolcAsset)
		if volcAssetPinned && len(overridden) > 0 {
			return nil, "", &ChannelSelectError{
				StatusCode: http.StatusBadRequest,
				Code:       "volc_asset_channel_conflict",
				Message:    "referenced asset channel conflicts with another channel constraint",
			}
		}
		for _, lost := range overridden {
			logger.LogWarn(c, common.LogText(
				"channel pin overridden: winning_source=%s winning_channel_id=%d overridden_source=%s overridden_channel_id=%d",
				pin.Source, pin.ChannelId, lost.Source, lost.ChannelId,
			))
		}
		channel, err := model.ChannelForRelay(pin.ChannelId)
		if err != nil {
			return nil, "", pinnedChannelUnavailable(pin, http.StatusBadRequest, i18n.MsgDistributorInvalidChannelId)
		}
		if channel.Status != common.ChannelStatusEnabled {
			return nil, "", pinnedChannelUnavailable(pin, http.StatusForbidden, i18n.MsgDistributorChannelDisabled)
		}
		selectGroup := ""
		if volcAssetPinned {
			usingGroup := ""
			if retry != nil {
				usingGroup = retry.TokenGroup
			}
			if usingGroup == "" {
				usingGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
			}
			var allowed bool
			selectGroup, allowed = MatchPinnedChannelGroupModel(c, usingGroup, modelName, channel.Id)
			if !allowed {
				return nil, "", &ChannelSelectError{
					StatusCode: http.StatusForbidden,
					Code:       "volc_asset_channel_forbidden",
					Message:    "referenced asset channel is not enabled for the requested group or model",
				}
			}
		}
		if ok, kind := model.ChannelSatisfiesFilters(channel, modelName, constraints.Filters); !ok {
			return nil, "", &ChannelSelectError{
				StatusCode: http.StatusBadRequest, Code: types.ErrorCode(kind), MessageID: i18n.MsgDistributorNoAvailableChannel,
				Params:     map[string]any{"Group": common.GetContextKeyString(c, constant.ContextKeyUsingGroup), "Model": modelName},
				FilterKind: kind, Channel: channel,
			}
		}
		return channel, selectGroup, nil
	}

	usingGroup := retry.TokenGroup
	var channel *model.Channel
	var selectGroup string
	if retry.GetRetry() == 0 {
		if preferredChannelID, found := GetPreferredChannelByAffinity(c, modelName, usingGroup); found {
			affinityUsable := false
			preferred, err := model.ChannelForRelay(preferredChannelID)
			affinitySatisfied := false
			if err == nil && preferred != nil && preferred.Status == common.ChannelStatusEnabled {
				affinitySatisfied, _ = model.ChannelSatisfiesFilters(preferred, modelName, constraints.Filters)
				if affinitySatisfied && RequestPolicy(c).SessionMode != "strict" && !IsChannelHealthyForAffinity(preferred.Id, modelName) {
					affinitySatisfied = false
					if c != nil {
						c.Set(ginKeySmartRouteAffinityBroken, true)
					}
				}
			}
			if affinitySatisfied {
				chatCapGeneration := chatVideoCapabilityGeneration(c, retry.RequestPath, modelName)
				if chatCapGeneration != nil && !ChannelSupportsChatForModel(preferred, modelName) {
					// Never lock chat affinity onto a video-only channel in a mixed group.
				} else if usingGroup == "auto" {
					userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
					for i, g := range GetRequestAutoGroups(c, userGroup) {
						if !model.IsChannelEnabledForGroupModel(g, modelName, preferred.Id) {
							continue
						}
						if chatCapGeneration != nil {
							routes, capErr := model.GetGroupModelRoutesForModel(g, modelName)
							if capErr != nil {
								ChannelSelectionClientDetail(capErr.Error())
								break
							}
							if hasOp, hasChat := inspectRoutesChatSupport(chatCapGeneration, routes); hasOp && !hasChat {
								continue
							}
						}
						selectGroup = g
						common.SetContextKey(c, constant.ContextKeyAutoGroup, g)
						common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, i)
						channel = preferred
						affinityUsable = true
						MarkChannelAffinityUsed(c, g, preferred.Id)
						break
					}
				} else if model.IsChannelEnabledForGroupModel(usingGroup, modelName, preferred.Id) {
					channel = preferred
					selectGroup = usingGroup
					affinityUsable = true
					MarkChannelAffinityUsed(c, usingGroup, preferred.Id)
				}
			}
			if !affinityUsable && !ShouldKeepChannelAffinityOnChannelDisabled() {
				ClearCurrentChannelAffinityCache(c)
			}
			if !affinityUsable && RequestPolicy(c).SessionMode == "strict" {
				return nil, "", &ChannelSelectError{StatusCode: http.StatusServiceUnavailable, Message: "strict_session_binding_unavailable"}
			}
		}
	}

	if channel == nil {
		var err error
		var configured bool
		channel, selectGroup, err = CacheGetRandomSatisfiedChannel(retry)
		if channel == nil && err == nil {
			groups := []string{usingGroup}
			if usingGroup == "auto" {
				groups = GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
			}
			configured, err = model.IsModelConfiguredForGroups(groups, modelName)
		}
		if err != nil {
			showGroup := usingGroup
			if usingGroup == "auto" {
				showGroup = fmt.Sprintf("auto(%s)", selectGroup)
			}
			return nil, selectGroup, &ChannelSelectError{
				StatusCode: http.StatusServiceUnavailable, Code: types.ErrorCodeModelNotFound, MessageID: i18n.MsgDistributorGetChannelFailed,
				Params: map[string]any{"Group": showGroup, "Model": modelName, "Error": ChannelSelectionClientDetail(err.Error())},
			}
		}
		if channel == nil {
			status, messageID := http.StatusNotFound, i18n.MsgDistributorModelNotFound
			if configured {
				status, messageID = http.StatusServiceUnavailable, i18n.MsgDistributorNoAvailableChannel
			}
			return nil, selectGroup, &ChannelSelectError{
				StatusCode: status, Code: types.ErrorCodeModelNotFound, MessageID: messageID,
				Params: map[string]any{"Group": usingGroup, "Model": modelName}, NoAvailableChannel: true,
			}
		}
	}
	if ok, kind := model.ChannelSatisfiesFilters(channel, modelName, constraints.Filters); !ok {
		ReleaseHalfOpenProbeForContext(c, channel.Id, modelName)
		return nil, selectGroup, &ChannelSelectError{
			StatusCode: http.StatusServiceUnavailable, Code: types.ErrorCodeModelNotFound, MessageID: i18n.MsgDistributorNoAvailableChannel,
			Params:     map[string]any{"Group": common.GetContextKeyString(c, constant.ContextKeyUsingGroup), "Model": modelName},
			FilterKind: kind, Channel: channel, NoAvailableChannel: true,
		}
	}
	return channel, selectGroup, nil
}

// MatchPinnedChannelGroupModel checks whether channelID is enabled and permitted
// for usingGroup (including "auto" group expansion) and modelName.
func MatchPinnedChannelGroupModel(c *gin.Context, usingGroup, modelName string, channelID int) (string, bool) {
	if modelName == "" || channelID <= 0 {
		return "", false
	}
	if usingGroup == "auto" {
		userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
		for i, g := range GetRequestAutoGroups(c, userGroup) {
			if model.IsChannelEnabledForGroupModel(g, modelName, channelID) {
				common.SetContextKey(c, constant.ContextKeyAutoGroup, g)
				common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, i)
				return g, true
			}
		}
		return "", false
	}
	if model.IsChannelEnabledForGroupModel(usingGroup, modelName, channelID) {
		return usingGroup, true
	}
	return "", false
}

// Origin-task pins report a fixed code so task polling can tell a retired
// channel from a malformed request.
func pinnedChannelUnavailable(pin dto.ChannelPin, statusCode int, messageID string) *ChannelSelectError {
	if pin.Source == dto.PinSourceOriginTask {
		return &ChannelSelectError{StatusCode: http.StatusBadRequest, Code: "origin_task_channel_disabled", Message: "origin_task_channel_disabled"}
	}
	if pin.Source == dto.PinSourceVolcAsset {
		return &ChannelSelectError{StatusCode: http.StatusBadRequest, Code: "asset_channel_unavailable", Message: "asset_channel_unavailable"}
	}
	return &ChannelSelectError{StatusCode: statusCode, MessageID: messageID}
}

// AppendUsedChannel records an attempted channel in the request's channel
// trail, which the retry log and the consume log's admin_info both read.
func AppendUsedChannel(c *gin.Context, channelID int) {
	c.Set("use_channel", append(c.GetStringSlice("use_channel"), fmt.Sprintf("%d", channelID)))
}
