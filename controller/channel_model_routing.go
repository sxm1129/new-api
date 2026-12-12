package controller

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

type ModelRoutingChannel struct {
	ID             int     `json:"id"`
	Name           string  `json:"name"`
	Tag            string  `json:"tag"`
	Type           int     `json:"type"`
	TaskPluginKey  string  `json:"task_plugin_key,omitempty"`
	Status         int     `json:"status"`
	StatusReason   string  `json:"status_reason,omitempty"`
	Priority       int64   `json:"priority"`
	Weight         int     `json:"weight"`
	CostMultiplier float64 `json:"cost_multiplier"`
	Group          string  `json:"group"`
	ResponseTime   int     `json:"response_time"`
	TestTime       int64   `json:"test_time"`
	UpstreamModel  string  `json:"upstream_model,omitempty"`
	TierRank       int     `json:"tier_rank"`
	TierRole       string  `json:"tier_role"`
	EstimatedShare float64 `json:"estimated_share"`
	PoolId         int     `json:"pool_id"`
}

type ModelRoutingItem struct {
	Model             string                `json:"model"`
	EnabledCount      int                   `json:"enabled_count"`
	TotalCount        int                   `json:"total_count"`
	MinCostMultiplier float64               `json:"min_cost_multiplier"`
	SinglePoint       bool                  `json:"single_point"`
	Groups            []string              `json:"groups"`
	Channels          []ModelRoutingChannel `json:"channels"`
}

type ModelRoutingSummary struct {
	TotalModels        int `json:"total_models"`
	ActiveModels       int `json:"active_models"`
	SinglePointModels  int `json:"single_point_models"`
	DisabledOnlyModels int `json:"disabled_only_models"`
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
		if strategy != operation_setting.SmartRoutingStrategyCostFirst {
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
			if strategy == operation_setting.SmartRoutingStrategyCostFirst {
				wBase := float64(max(ch.Weight, 100))
				cost := effectiveChannelCostMultiplier(ch.CostMultiplier)
				scores[k] = wBase / cost
			} else if useRawWeight {
				scores[k] = float64(max(ch.Weight, 0))
			} else {
				scores[k] = 1.0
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

func assignRoutingTiers(channels []ModelRoutingChannel, strategy string, groupScoped bool) bool {
	enabledIdx := make([]int, 0, len(channels))
	for i := range channels {
		if channels[i].Status != common.ChannelStatusEnabled {
			channels[i].TierRank = 0
			channels[i].TierRole = "disabled"
			channels[i].EstimatedShare = 0
			channels[i].PoolId = 0
			continue
		}
		enabledIdx = append(enabledIdx, i)
	}

	singlePoint := false
	if len(enabledIdx) > 0 {
		var pools [][]int
		if groupScoped || len(enabledIdx) <= 1 {
			assignRoutingTiersForPool(channels, enabledIdx, strategy)
			pools = [][]int{enabledIdx}
		} else {
			// When viewing all groups, partition enabled channels into connected
			// components by shared group so disjoint-group channels do not collapse
			// into misleading cross-group primary/backup tiers.
			groupSets := make([]map[string]struct{}, len(enabledIdx))
			for i, chIdx := range enabledIdx {
				groupSets[i] = splitRoutingChannelGroups(channels[chIdx].Group)
			}
			visited := make([]bool, len(enabledIdx))
			for start := range enabledIdx {
				if visited[start] {
					continue
				}
				visited[start] = true
				queue := []int{start}
				comp := make([]int, 0, 4)
				for len(queue) > 0 {
					cur := queue[0]
					queue = queue[1:]
					comp = append(comp, enabledIdx[cur])
					for next := range enabledIdx {
						if visited[next] {
							continue
						}
						if channelGroupsOverlap(groupSets[cur], groupSets[next]) {
							visited[next] = true
							queue = append(queue, next)
						}
					}
				}
				assignRoutingTiersForPool(channels, comp, strategy)
				pools = append(pools, comp)
			}
			slices.SortFunc(pools, func(a, b []int) int {
				return compareRoutingChannelsByStrategy(channels[a[0]], channels[b[0]], strategy)
			})
		}

		for poolIdx, comp := range pools {
			poolID := poolIdx + 1
			if len(comp) == 1 {
				singlePoint = true
			}
			for _, chIdx := range comp {
				channels[chIdx].PoolId = poolID
			}
		}
	}

	slices.SortFunc(channels, func(a, b ModelRoutingChannel) int {
		aEnabled := a.Status == common.ChannelStatusEnabled
		bEnabled := b.Status == common.ChannelStatusEnabled
		if aEnabled != bEnabled {
			if aEnabled {
				return -1
			}
			return 1
		}
		if aEnabled {
			if c := cmp.Compare(a.PoolId, b.PoolId); c != 0 {
				return c
			}
			if c := cmp.Compare(a.TierRank, b.TierRank); c != 0 {
				return c
			}
		}
		return compareRoutingChannelsByStrategy(a, b, strategy)
	})
	return singlePoint
}

func GetChannelModelRouting(c *gin.Context) {
	keyword := strings.TrimSpace(c.Query("keyword"))
	lowerKeyword := strings.ToLower(keyword)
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
			if lowerKeyword == "" ||
				channelMatchesKeyword ||
				strings.Contains(strings.ToLower(modelName), lowerKeyword) ||
				(upstreamModel != "" && strings.Contains(strings.ToLower(upstreamModel), lowerKeyword)) {
				bucket.matched = true
			}

			for rawGroup := range strings.SplitSeq(ch.Group, ",") {
				g := strings.TrimSpace(rawGroup)
				if g != "" {
					bucket.groups[g] = struct{}{}
				}
			}

			bucket.channels = append(bucket.channels, ModelRoutingChannel{
				ID:             ch.Id,
				Name:           ch.Name,
				Tag:            tag,
				Type:           ch.Type,
				TaskPluginKey:  setting.TaskPluginKey,
				Status:         ch.Status,
				StatusReason:   statusReason,
				Priority:       ch.GetPriority(),
				Weight:         ch.GetWeight(),
				CostMultiplier: setting.CostMultiplier,
				Group:          ch.Group,
				ResponseTime:   ch.ResponseTime,
				TestTime:       ch.TestTime,
				UpstreamModel:  upstreamModel,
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
		hasSinglePointPool := assignRoutingTiers(bucket.channels, strategy, groupFilter != "")

		enabledCount := 0
		minCost := math.MaxFloat64
		for _, ch := range bucket.channels {
			if ch.Status == common.ChannelStatusEnabled {
				enabledCount++
				effCost := effectiveChannelCostMultiplier(ch.CostMultiplier)
				if effCost < minCost {
					minCost = effCost
				}
			}
		}
		if minCost == math.MaxFloat64 {
			minCost = 0
		}

		singlePoint := enabledCount > 0 && (enabledCount == 1 || hasSinglePointPool)

		summary.TotalModels++
		if enabledCount > 0 {
			summary.ActiveModels++
			if singlePoint {
				summary.SinglePointModels++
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

		itemChannels := bucket.channels
		itemEnabledCount := enabledCount
		itemMinCost := minCost
		itemGroupsMap := bucket.groups
		if statusFilter == common.ChannelStatusEnabled || statusFilter == 0 {
			filtered := make([]ModelRoutingChannel, 0, len(bucket.channels))
			filteredGroups := make(map[string]struct{})
			for _, ch := range bucket.channels {
				if statusFilter == common.ChannelStatusEnabled && ch.Status != common.ChannelStatusEnabled {
					continue
				}
				if statusFilter == 0 && ch.Status == common.ChannelStatusEnabled {
					continue
				}
				filtered = append(filtered, ch)
				for rawGroup := range strings.SplitSeq(ch.Group, ",") {
					g := strings.TrimSpace(rawGroup)
					if g != "" {
						filteredGroups[g] = struct{}{}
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
		slices.SortFunc(groups, func(a, b string) int {
			if a == "default" && b != "default" {
				return -1
			}
			if b == "default" && a != "default" {
				return 1
			}
			return cmp.Compare(a, b)
		})

		items = append(items, ModelRoutingItem{
			Model:             modelName,
			EnabledCount:      itemEnabledCount,
			TotalCount:        len(itemChannels),
			MinCostMultiplier: itemMinCost,
			SinglePoint:       singlePoint,
			Groups:            groups,
			Channels:          itemChannels,
		})
	}

	common.ApiSuccess(c, gin.H{
		"summary": summary,
		"items":   items,
	})
}
