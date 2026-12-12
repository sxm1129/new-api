package controller

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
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
}

type ModelRoutingItem struct {
	Model             string                `json:"model"`
	EnabledCount      int                   `json:"enabled_count"`
	TotalCount        int                   `json:"total_count"`
	MinCostMultiplier float64               `json:"min_cost_multiplier"`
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

func assignRoutingTiers(channels []ModelRoutingChannel) {
	slices.SortFunc(channels, func(a, b ModelRoutingChannel) int {
		aEnabled := a.Status == common.ChannelStatusEnabled
		bEnabled := b.Status == common.ChannelStatusEnabled
		if aEnabled != bEnabled {
			if aEnabled {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
		if c := cmp.Compare(effectiveChannelCostMultiplier(a.CostMultiplier), effectiveChannelCostMultiplier(b.CostMultiplier)); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	tierRank := 0
	for i := 0; i < len(channels); {
		if channels[i].Status != common.ChannelStatusEnabled {
			channels[i].TierRank = 0
			channels[i].TierRole = "disabled"
			channels[i].EstimatedShare = 0
			i++
			continue
		}
		tierRank++
		tierPriority := channels[i].Priority
		j := i + 1
		for j < len(channels) &&
			channels[j].Status == common.ChannelStatusEnabled &&
			channels[j].Priority == tierPriority {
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

		totalScore := 0.0
		scores := make([]float64, tierSize)
		for k := range tierSize {
			ch := channels[i+k]
			wBase := float64(max(ch.Weight, 100))
			cost := effectiveChannelCostMultiplier(ch.CostMultiplier)
			scores[k] = wBase / cost
			totalScore += scores[k]
		}
		for k := range tierSize {
			share := 0.0
			if totalScore > 0 {
				share = math.Round((scores[k]/totalScore)*10000) / 10000
			}
			channels[i+k].TierRank = tierRank
			channels[i+k].TierRole = role
			channels[i+k].EstimatedShare = share
		}
		i = j
	}
}

func GetChannelModelRouting(c *gin.Context) {
	keyword := strings.TrimSpace(c.Query("keyword"))
	lowerKeyword := strings.ToLower(keyword)
	groupFilter := model.NormalizeChannelGroupFilter(c.Query("group"))
	statusFilter := parseStatusFilter(c.Query("status"))
	singlePointOnly, _ := strconv.ParseBool(c.Query("single_point_only"))

	typeFilter := -1
	if typeStr := strings.TrimSpace(c.Query("type")); typeStr != "" {
		if tp, err := strconv.Atoi(typeStr); err == nil {
			typeFilter = tp
		}
	}

	var channels []*model.Channel
	if err := buildChannelListQuery(groupFilter, statusFilter, typeFilter).Omit("key").Find(&channels).Error; err != nil {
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
		assignRoutingTiers(bucket.channels)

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

		summary.TotalModels++
		if enabledCount > 0 {
			summary.ActiveModels++
			if enabledCount == 1 {
				summary.SinglePointModels++
			}
		} else {
			summary.DisabledOnlyModels++
		}

		if singlePointOnly && enabledCount != 1 {
			continue
		}

		groups := make([]string, 0, len(bucket.groups))
		for g := range bucket.groups {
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
			EnabledCount:      enabledCount,
			TotalCount:        len(bucket.channels),
			MinCostMultiplier: minCost,
			Groups:            groups,
			Channels:          bucket.channels,
		})
	}

	common.ApiSuccess(c, gin.H{
		"summary": summary,
		"items":   items,
	})
}
