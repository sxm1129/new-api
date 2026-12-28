package model

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Ability struct {
	Group     string  `json:"group" gorm:"type:varchar(64);primaryKey;autoIncrement:false"`
	Model     string  `json:"model" gorm:"type:varchar(255);primaryKey;autoIncrement:false"`
	ChannelId int     `json:"channel_id" gorm:"primaryKey;autoIncrement:false;index"`
	Enabled   bool    `json:"enabled"`
	Priority  *int64  `json:"priority" gorm:"bigint;default:0;index"`
	Weight    uint    `json:"weight" gorm:"default:0;index"`
	Tag       *string `json:"tag" gorm:"index"`
}

type AbilityWithChannel struct {
	Ability
	ChannelType int     `json:"channel_type"`
	TaskSetting *string `json:"-"`
}

func GetAllEnableAbilityWithChannels() ([]AbilityWithChannel, error) {
	var abilities []AbilityWithChannel
	err := DB.Table("abilities").
		// Read bindings in the same snapshot as enabled groups. A later
		// channel-cache lookup can miss a just-enabled provider.
		Select("abilities.*, channels.type as channel_type, CASE WHEN channels.type IN (?, ?) THEN channels.setting END as task_setting",
			constant.ChannelTypeTaskPlugin, constant.ChannelTypeNewAPI).
		Joins("left join channels on abilities.channel_id = channels.id").
		Where("abilities.enabled = ?", true).
		Scan(&abilities).Error
	return abilities, err
}

func GetGroupEnabledModels(group string) []string {
	if group == "" {
		return []string{}
	}
	if common.MemoryCacheEnabled && channelCacheFailures.Load() == 0 {
		if models, ok := getGroupEnabledModelsFromCache(group); ok {
			return models
		}
	}
	var models []string
	// Find distinct models
	DB.Table("abilities").Where(commonGroupCol+" = ? and enabled = ?", group, true).Distinct("model").Pluck("model", &models)
	slices.Sort(models)
	return models
}

func getGroupEnabledModelsFromCache(group string) ([]string, bool) {
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	if group2model2channels == nil {
		return nil, false
	}
	modelMap := group2model2channels[group]
	if len(modelMap) == 0 {
		return []string{}, true
	}
	models := make([]string, 0, len(modelMap))
	for modelName, channelIDs := range modelMap {
		for _, id := range channelIDs {
			if ch := channelsIDM[id]; ch != nil && ch.Status == common.ChannelStatusEnabled {
				models = append(models, modelName)
				break
			}
		}
	}
	slices.Sort(models)
	return models, true
}

// GroupModelRoute is one enabled channel route behind a group model. Channel
// secrets and upstream addresses are intentionally absent; Setting and
// ModelMapping are used internally to inspect task-plugin bindings and channel
// aliases and are never returned to clients.
type GroupModelRoute struct {
	Model        string
	ChannelType  int
	ChannelID    int
	Setting      *string
	ModelMapping *string
}

// FollowChannelModelMapping resolves modelName through a channel's JSON
// model_mapping chain, returning modelName when mappingJSON is empty,
// invalid, unmapped, or cyclic.
func FollowChannelModelMapping(mappingJSON, modelName string) string {
	if modelName == "" || mappingJSON == "" || mappingJSON == "{}" {
		return modelName
	}
	modelMap := make(map[string]string)
	if err := common.UnmarshalJsonStr(mappingJSON, &modelMap); err != nil {
		return modelName
	}
	tail, cyclic := followChannelModelMapping(modelMap, modelName)
	if cyclic || tail == "" {
		return modelName
	}
	return tail
}

// LookupMappedModel is the exported mapping lookup used by relay mapping.
func LookupMappedModel(modelMap map[string]string, name string) (string, bool) {
	return lookupMappedModel(modelMap, name)
}

func GetGroupModelRoutes(group string) ([]GroupModelRoute, error) {
	if group == "" {
		return nil, nil
	}
	if common.MemoryCacheEnabled && channelCacheFailures.Load() == 0 {
		if routes, ok := getGroupModelRoutesFromCache(group, ""); ok {
			return routes, nil
		}
	}
	var routes []GroupModelRoute
	err := DB.Table("abilities").
		Select("abilities.model as model, channels.type as channel_type, abilities.channel_id as channel_id, channels.setting as setting, channels.model_mapping as model_mapping").
		Joins("join channels on channels.id = abilities.channel_id").
		Where("abilities."+commonGroupCol+" = ? AND abilities.enabled = ? AND channels.status = ?", group, true, common.ChannelStatusEnabled).
		Scan(&routes).Error
	if err != nil {
		return nil, channelSelectionDatabaseError(err)
	}
	return routes, nil
}

// SimulatedCandidateChannel pairs an enabled channel matching group+modelName
// under runtime filters with the matched ability model spelling.
type SimulatedCandidateChannel struct {
	Channel      *Channel
	MatchedModel string
}

// GetFilteredCandidateChannels resolves enabled channels serving modelName in
// group by applying filters and excludeChannelIDs at each tier (exact ->
// RoutingMatchModelName -> ASCII case-fold) before falling back to the next
// tier, mirroring runtime GetCandidateChannels without loading channel keys in
// DB mode or mutating cache state.
func GetFilteredCandidateChannels(
	group, modelName string,
	filters []dto.ChannelFilter,
	excludeChannelIDs map[int]bool,
) ([]SimulatedCandidateChannel, error) {
	if group == "" || modelName == "" {
		return nil, nil
	}
	if common.MemoryCacheEnabled && channelCacheFailures.Load() == 0 {
		if candidates, ok := getFilteredCandidateChannelsFromCache(group, modelName, filters, excludeChannelIDs); ok {
			return candidates, nil
		}
	}
	return getFilteredCandidateChannelsFromDB(group, modelName, filters, excludeChannelIDs)
}

func getFilteredCandidateChannelsFromCache(
	group, modelName string,
	filters []dto.ChannelFilter,
	excludeChannelIDs map[int]bool,
) ([]SimulatedCandidateChannel, bool) {
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	if group2model2channels == nil {
		return nil, false
	}
	modelMap := group2model2channels[group]
	if len(modelMap) == 0 {
		return nil, true
	}
	collectTier := func(entries []struct {
		name string
		ids  []int
	}) []SimulatedCandidateChannel {
		seen := make(map[int]struct{})
		out := make([]SimulatedCandidateChannel, 0)
		for _, entry := range entries {
			if len(entry.ids) == 0 {
				continue
			}
			matchedIDs, _ := filterCandidateIDs(entry.ids, modelName, filters)
			for _, id := range matchedIDs {
				if excludeChannelIDs[id] {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				ch := channelsIDM[id]
				if ch == nil || ch.Status != common.ChannelStatusEnabled {
					continue
				}
				seen[id] = struct{}{}
				out = append(out, SimulatedCandidateChannel{
					Channel:      ch,
					MatchedModel: entry.name,
				})
			}
		}
		return out
	}

	if exact := collectTier([]struct {
		name string
		ids  []int
	}{{name: modelName, ids: modelMap[modelName]}}); len(exact) > 0 {
		return exact, true
	}
	normalized := ratio_setting.RoutingMatchModelName(modelName)
	if normalized != "" && normalized != modelName {
		if norm := collectTier([]struct {
			name string
			ids  []int
		}{{name: normalized, ids: modelMap[normalized]}}); len(norm) > 0 {
			return norm, true
		}
	}
	foldedModel := jsplugin.ASCIIFold(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	cachedNames := make([]string, 0)
	for cachedModel := range modelMap {
		foldedCached := jsplugin.ASCIIFold(cachedModel)
		if foldedCached == foldedModel || (foldedNormalized != "" && foldedCached == foldedNormalized) {
			cachedNames = append(cachedNames, cachedModel)
		}
	}
	slices.Sort(cachedNames)
	entries := make([]struct {
		name string
		ids  []int
	}, 0, len(cachedNames))
	for _, name := range cachedNames {
		entries = append(entries, struct {
			name string
			ids  []int
		}{name: name, ids: modelMap[name]})
	}
	return collectTier(entries), true
}

func getFilteredCandidateChannelsFromDB(
	group, modelName string,
	filters []dto.ChannelFilter,
	excludeChannelIDs map[int]bool,
) ([]SimulatedCandidateChannel, error) {
	loadFilteredTier := func(abilities []Ability) ([]SimulatedCandidateChannel, error) {
		if len(abilities) == 0 {
			return nil, nil
		}
		channelIDs := make([]int, 0, len(abilities))
		matchedByID := make(map[int]string, len(abilities))
		seenID := make(map[int]struct{}, len(abilities))
		for _, ab := range abilities {
			if excludeChannelIDs[ab.ChannelId] {
				continue
			}
			if _, dup := seenID[ab.ChannelId]; dup {
				continue
			}
			seenID[ab.ChannelId] = struct{}{}
			channelIDs = append(channelIDs, ab.ChannelId)
			matchedByID[ab.ChannelId] = ab.Model
		}
		if len(channelIDs) == 0 {
			return nil, nil
		}
		var loaded []*Channel
		if err := DB.Omit("key").Where("id IN ? AND status = ?", channelIDs, common.ChannelStatusEnabled).Find(&loaded).Error; err != nil {
			return nil, channelSelectionDatabaseError(err)
		}
		channelsByID := make(map[int]*Channel, len(loaded))
		for _, ch := range loaded {
			if ch != nil {
				channelsByID[ch.Id] = ch
			}
		}
		out := make([]SimulatedCandidateChannel, 0, len(loaded))
		for _, id := range channelIDs {
			ch := channelsByID[id]
			if ch == nil {
				continue
			}
			if ok, _ := ChannelSatisfiesFilters(ch, modelName, filters); !ok {
				continue
			}
			out = append(out, SimulatedCandidateChannel{
				Channel:      ch,
				MatchedModel: matchedByID[id],
			})
		}
		return out, nil
	}

	var abilities []Ability
	if err := DB.Where(commonGroupCol+" = ? AND model = ? AND enabled = ?", group, modelName, true).Order("priority DESC, weight DESC").Find(&abilities).Error; err != nil {
		return nil, channelSelectionDatabaseError(err)
	}
	if candidates, err := loadFilteredTier(abilities); err != nil || len(candidates) > 0 {
		return candidates, err
	}

	normalized := ratio_setting.RoutingMatchModelName(modelName)
	if normalized != "" && normalized != modelName {
		abilities = nil
		if err := DB.Where(commonGroupCol+" = ? AND model = ? AND enabled = ?", group, normalized, true).Order("priority DESC, weight DESC").Find(&abilities).Error; err != nil {
			return nil, channelSelectionDatabaseError(err)
		}
		if candidates, err := loadFilteredTier(abilities); err != nil || len(candidates) > 0 {
			return candidates, err
		}
	}

	lowerTargets := []string{strings.ToLower(modelName)}
	foldedModel := jsplugin.ASCIIFold(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		lowerTargets = append(lowerTargets, strings.ToLower(normalized))
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	abilities = nil
	if err := DB.Where(commonGroupCol+" = ? AND LOWER(model) IN ? AND enabled = ?", group, lowerTargets, true).Order("priority DESC, weight DESC").Find(&abilities).Error; err != nil {
		return nil, channelSelectionDatabaseError(err)
	}
	foldedAbilities := make([]Ability, 0, len(abilities))
	for _, ab := range abilities {
		folded := jsplugin.ASCIIFold(ab.Model)
		if folded == foldedModel || (foldedNormalized != "" && folded == foldedNormalized) {
			foldedAbilities = append(foldedAbilities, ab)
		}
	}
	return loadFilteredTier(foldedAbilities)
}

// GetGroupModelRoutesForModel returns enabled routes serving modelName in group,
// matching exact name, RoutingMatchModelName fallback, and then ASCII case-fold.
func GetGroupModelRoutesForModel(group, modelName string) ([]GroupModelRoute, error) {
	if group == "" || modelName == "" {
		return nil, nil
	}
	if common.MemoryCacheEnabled && channelCacheFailures.Load() == 0 {
		if routes, ok := getGroupModelRoutesFromCache(group, modelName); ok {
			return routes, nil
		}
	}
	queryRoutes := func(condition string, args ...any) ([]GroupModelRoute, error) {
		var routes []GroupModelRoute
		err := DB.Table("abilities").
			Select("abilities.model as model, channels.type as channel_type, abilities.channel_id as channel_id, channels.setting as setting, channels.model_mapping as model_mapping").
			Joins("join channels on channels.id = abilities.channel_id").
			Where("abilities."+commonGroupCol+" = ? AND abilities.enabled = ? AND channels.status = ? AND "+condition, append([]any{group, true, common.ChannelStatusEnabled}, args...)...).
			Scan(&routes).Error
		if err != nil {
			return nil, channelSelectionDatabaseError(err)
		}
		return routes, nil
	}
	routes, err := queryRoutes("abilities.model = ?", modelName)
	if err != nil || len(routes) > 0 {
		return routes, err
	}
	normalized := ratio_setting.RoutingMatchModelName(modelName)
	if normalized != "" && normalized != modelName {
		routes, err = queryRoutes("abilities.model = ?", normalized)
		if err != nil || len(routes) > 0 {
			return routes, err
		}
	}
	lowerTargets := []string{strings.ToLower(modelName)}
	foldedModel := jsplugin.ASCIIFold(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		lowerTargets = append(lowerTargets, strings.ToLower(normalized))
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	routes, err = queryRoutes("LOWER(abilities.model) IN ?", lowerTargets)
	if err != nil || len(routes) == 0 {
		return routes, err
	}
	filtered := make([]GroupModelRoute, 0, len(routes))
	for _, route := range routes {
		foldedRoute := jsplugin.ASCIIFold(route.Model)
		if foldedRoute == foldedModel || (foldedNormalized != "" && foldedRoute == foldedNormalized) {
			filtered = append(filtered, route)
		}
	}
	return filtered, nil
}

func getGroupModelRoutesFromCache(group, modelName string) ([]GroupModelRoute, bool) {
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	if group2model2channels == nil {
		return nil, false
	}
	modelMap := group2model2channels[group]
	if len(modelMap) == 0 {
		return nil, true
	}
	appendModelRoutes := func(dst []GroupModelRoute, name string, ids []int) []GroupModelRoute {
		seen := make(map[int]struct{}, len(ids))
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ch := channelsIDM[id]
			if ch == nil || ch.Status != common.ChannelStatusEnabled {
				continue
			}
			dst = append(dst, GroupModelRoute{
				Model:        name,
				ChannelType:  ch.Type,
				ChannelID:    ch.Id,
				Setting:      ch.Setting,
				ModelMapping: ch.ModelMapping,
			})
		}
		return dst
	}
	if modelName == "" {
		routes := make([]GroupModelRoute, 0)
		for name, ids := range modelMap {
			routes = appendModelRoutes(routes, name, ids)
		}
		return routes, true
	}
	if routes := appendModelRoutes(nil, modelName, modelMap[modelName]); len(routes) > 0 {
		return routes, true
	}
	normalized := ratio_setting.RoutingMatchModelName(modelName)
	if normalized != "" && normalized != modelName {
		if routes := appendModelRoutes(nil, normalized, modelMap[normalized]); len(routes) > 0 {
			return routes, true
		}
	}
	foldedModel := jsplugin.ASCIIFold(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	var routes []GroupModelRoute
	for cachedModel, ids := range modelMap {
		foldedCached := jsplugin.ASCIIFold(cachedModel)
		if foldedCached == foldedModel || (foldedNormalized != "" && foldedCached == foldedNormalized) {
			routes = appendModelRoutes(routes, cachedModel, ids)
		}
	}
	return routes, true
}

// PluginReadChannels retains the channel and group behind each visible
// model. A model name alone cannot establish which plugin or project owns it.
func PluginReadChannels(ctx context.Context, groups []string, pinnedID int) ([]Channel, map[int][]Ability, error) {
	if len(groups) == 0 {
		return nil, nil, nil
	}
	db := DB.WithContext(ctx)
	channels := db.Model(&Channel{}).Where("type = ? AND status = ?", constant.ChannelTypeTaskPlugin, common.ChannelStatusEnabled)
	if pinnedID != 0 {
		channels = channels.Where("id = ?", pinnedID)
	}
	var abilities []Ability
	err := db.Select("group", "model", "channel_id").
		Where(map[string]any{"group": groups, "enabled": true}).
		Where("channel_id IN (?)", channels.Select("id")).Find(&abilities).Error
	if err != nil {
		return nil, nil, err
	}
	byChannel := make(map[int][]Ability)
	var ids []int
	for _, ability := range abilities {
		// Some database collations compare group names case-insensitively.
		if !slices.Contains(groups, ability.Group) {
			continue
		}
		if _, seen := byChannel[ability.ChannelId]; !seen {
			ids = append(ids, ability.ChannelId)
		}
		byChannel[ability.ChannelId] = append(byChannel[ability.ChannelId], ability)
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	// Load credentials only for a selected upstream, never for discovery.
	var result []Channel
	err = channels.Select("id", "type", "base_url", "setting", "settings", "group", "models", "priority", "weight").
		Where("id IN ?", ids).Find(&result).Error
	return result, byChannel, err
}

// IsModelConfiguredForGroups checks enabled and disabled channel abilities for
// the requested model and its routing name.
func IsModelConfiguredForGroups(groups []string, modelName string) (bool, error) {
	if len(groups) == 0 {
		return false, nil
	}
	normalized := ratio_setting.RoutingMatchModelName(modelName)
	names := []string{modelName}
	if normalized != "" && normalized != modelName {
		names = append(names, normalized)
	}
	var abilities []Ability
	if err := DB.Select("group", "model").Where(map[string]any{"group": groups, "model": names}).Find(&abilities).Error; err != nil {
		return false, err
	}
	foldedModel := jsplugin.ASCIIFold(modelName)
	foldedNormalized := ""
	if normalized != "" && normalized != modelName {
		foldedNormalized = jsplugin.ASCIIFold(normalized)
	}
	for _, ability := range abilities {
		if !slices.Contains(groups, ability.Group) {
			continue
		}
		folded := jsplugin.ASCIIFold(ability.Model)
		if folded == foldedModel || (foldedNormalized != "" && folded == foldedNormalized) {
			return true, nil
		}
	}

	lowerTargets := []string{strings.ToLower(modelName)}
	if normalized != "" && normalized != modelName {
		lowerTargets = append(lowerTargets, strings.ToLower(normalized))
	}
	abilities = nil
	if err := DB.Select("group", "model").
		Where(map[string]any{"group": groups}).
		Where("LOWER(model) IN ?", lowerTargets).
		Find(&abilities).Error; err != nil {
		return false, err
	}
	for _, ability := range abilities {
		if !slices.Contains(groups, ability.Group) {
			continue
		}
		folded := jsplugin.ASCIIFold(ability.Model)
		if folded == foldedModel || (foldedNormalized != "" && folded == foldedNormalized) {
			return true, nil
		}
	}
	return false, nil
}

func GetEnabledModels() []string {
	var models []string
	// Find distinct models
	DB.Table("abilities").Where("enabled = ?", true).Distinct("model").Pluck("model", &models)
	return models
}

func GetAllEnableAbilities() []Ability {
	var abilities []Ability
	DB.Find(&abilities, "enabled = ?", true)
	return abilities
}

func getPriority(group string, model string, retry int) (int, error) {

	var priorities []int
	err := DB.Model(&Ability{}).
		Select("DISTINCT(priority)").
		Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true).
		Order("priority DESC").              // 按优先级降序排序
		Pluck("priority", &priorities).Error // Pluck用于将查询的结果直接扫描到一个切片中

	if err != nil {
		return 0, channelSelectionDatabaseError(err)
	}

	if len(priorities) == 0 {
		// 如果没有查询到优先级，则返回错误
		return 0, errors.New("database consistency is broken")
	}

	// 确定要使用的优先级
	var priorityToUse int
	if retry >= len(priorities) {
		// 如果重试次数大于优先级数，则使用最小的优先级
		priorityToUse = priorities[len(priorities)-1]
	} else {
		priorityToUse = priorities[retry]
	}
	return priorityToUse, nil
}

func getChannelQuery(group string, model string, retry int) (*gorm.DB, error) {
	maxPrioritySubQuery := DB.Model(&Ability{}).Select("MAX(priority)").Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true)
	channelQuery := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = (?)", group, model, true, maxPrioritySubQuery)
	if retry != 0 {
		priority, err := getPriority(group, model, retry)
		if err != nil {
			return nil, err
		} else {
			channelQuery = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = ?", group, model, true, priority)
		}
	}

	return channelQuery, nil
}

func GetChannel(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
) (*Channel, error) {
	var abilities []Ability
	err := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true).Order("priority DESC, weight DESC").Find(&abilities).Error
	if err != nil {
		return nil, channelSelectionDatabaseError(err)
	}
	abilities = filterAbilitiesByConstraints(abilities, model, filters)
	// Like the memory cache, retry with the routing name (for example without
	// @ modifiers) when no channel serves the exact name.
	if normalized := ratio_setting.RoutingMatchModelName(model); len(abilities) == 0 && normalized != "" && normalized != model {
		err = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, normalized, true).Order("priority DESC, weight DESC").Find(&abilities).Error
		if err != nil {
			return nil, channelSelectionDatabaseError(err)
		}
		abilities = filterAbilitiesByConstraints(abilities, model, filters)
	}
	if len(abilities) > 0 {
		priorities := make([]int64, 0)
		seen := make(map[int64]bool)
		for _, ability := range abilities {
			priority := int64(0)
			if ability.Priority != nil {
				priority = *ability.Priority
			}
			if !seen[priority] {
				seen[priority] = true
				priorities = append(priorities, priority)
			}
		}
		sort.Slice(priorities, func(i, j int) bool { return priorities[i] > priorities[j] })
		if retry >= len(priorities) {
			retry = len(priorities) - 1
		}
		targetPriority := priorities[retry]
		abilities = lo.Filter(abilities, func(ability Ability, _ int) bool {
			return ability.Priority == nil && targetPriority == 0 || ability.Priority != nil && *ability.Priority == targetPriority
		})
	}
	channel := Channel{}
	if len(abilities) > 0 {
		// Randomly choose one
		weightSum := uint(0)
		for _, ability_ := range abilities {
			weightSum += ability_.Weight + 10
		}
		// Randomly choose one
		weight := common.GetRandomInt(int(weightSum))
		for _, ability_ := range abilities {
			weight -= int(ability_.Weight) + 10
			//log.Printf("weight: %d, ability weight: %d", weight, *ability_.Weight)
			if weight <= 0 {
				channel.Id = ability_.ChannelId
				break
			}
		}
	} else {
		return nil, nil
	}
	err = DB.First(&channel, "id = ?", channel.Id).Error
	return &channel, channelSelectionDatabaseError(err)
}

func channelSelectionDatabaseError(err error) error {
	if err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	common.SysError(common.LogText("channel selection database error: %s", err.Error()))
	return ErrDatabase
}

func GetCandidateChannelsDB(
	group string,
	modelName string,
	retry int,
	filters []dto.ChannelFilter,
	excludeChannelIDs map[int]struct{},
) ([]*Channel, error) {
	var abilities []Ability
	err := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, modelName, true).Order("priority DESC, weight DESC").Find(&abilities).Error
	if err != nil {
		return nil, channelSelectionDatabaseError(err)
	}
	abilities = filterAbilitiesByConstraints(abilities, modelName, filters)
	if normalized := ratio_setting.RoutingMatchModelName(modelName); len(abilities) == 0 && normalized != "" && normalized != modelName {
		err = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, normalized, true).Order("priority DESC, weight DESC").Find(&abilities).Error
		if err != nil {
			return nil, channelSelectionDatabaseError(err)
		}
		abilities = filterAbilitiesByConstraints(abilities, modelName, filters)
	}
	if len(abilities) == 0 {
		lowerTargets := []string{strings.ToLower(modelName)}
		foldedModel := jsplugin.ASCIIFold(modelName)
		foldedNormalized := ""
		if normalized := ratio_setting.RoutingMatchModelName(modelName); normalized != "" && normalized != modelName {
			lowerTargets = append(lowerTargets, strings.ToLower(normalized))
			foldedNormalized = jsplugin.ASCIIFold(normalized)
		}
		err = DB.Where(commonGroupCol+" = ? and LOWER(model) IN ? and enabled = ?", group, lowerTargets, true).Order("priority DESC, weight DESC").Find(&abilities).Error
		if err != nil {
			return nil, channelSelectionDatabaseError(err)
		}
		filtered := make([]Ability, 0, len(abilities))
		for _, ability := range abilities {
			folded := jsplugin.ASCIIFold(ability.Model)
			if folded == foldedModel || (foldedNormalized != "" && folded == foldedNormalized) {
				filtered = append(filtered, ability)
			}
		}
		abilities = filterAbilitiesByConstraints(filtered, modelName, filters)
	}
	if len(abilities) == 0 {
		return nil, nil
	}

	excluding := false
	if len(excludeChannelIDs) > 0 {
		filtered := make([]Ability, 0, len(abilities))
		for _, ability := range abilities {
			if _, excluded := excludeChannelIDs[ability.ChannelId]; !excluded {
				filtered = append(filtered, ability)
			}
		}
		if len(filtered) > 0 {
			abilities = filtered
			excluding = true
		}
	}

	priorities := make([]int64, 0)
	seen := make(map[int64]struct{})
	for _, ability := range abilities {
		priority := int64(0)
		if ability.Priority != nil {
			priority = *ability.Priority
		}
		if _, ok := seen[priority]; !ok {
			seen[priority] = struct{}{}
			priorities = append(priorities, priority)
		}
	}
	slices.SortFunc(priorities, func(a, b int64) int {
		return cmp.Compare(b, a)
	})
	var targetPriority int64
	if excluding {
		// Previously attempted channels are already excluded (or may have been
		// auto-disabled mid-retry), so always pick the highest remaining tier.
		targetPriority = priorities[0]
	} else {
		retry = max(0, min(retry, len(priorities)-1))
		targetPriority = priorities[retry]
	}

	channelIDs := make([]int, 0, len(abilities))
	seenIDs := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		priority := int64(0)
		if ability.Priority != nil {
			priority = *ability.Priority
		}
		if priority != targetPriority {
			continue
		}
		if _, ok := seenIDs[ability.ChannelId]; ok {
			continue
		}
		seenIDs[ability.ChannelId] = struct{}{}
		channelIDs = append(channelIDs, ability.ChannelId)
	}
	if len(channelIDs) == 0 {
		return nil, nil
	}

	var channels []*Channel
	if err := DB.Where("id IN ?", channelIDs).Find(&channels).Error; err != nil {
		return nil, channelSelectionDatabaseError(err)
	}
	channelsByID := make(map[int]*Channel, len(channels))
	for _, ch := range channels {
		channelsByID[ch.Id] = ch
	}
	ordered := make([]*Channel, 0, len(channelIDs))
	for _, id := range channelIDs {
		if ch, ok := channelsByID[id]; ok {
			ordered = append(ordered, ch)
		}
	}
	return ordered, nil
}

// filterAbilitiesByConstraints applies the same ChannelSatisfiesFilters
// predicate used by the memory-cache path. A failed channel lookup fails
// closed when a task-plugin identity is required and fails open otherwise.
func filterAbilitiesByConstraints(abilities []Ability, modelName string, filters []dto.ChannelFilter) []Ability {
	if len(abilities) == 0 {
		return nil
	}

	channelIds := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIds = append(channelIds, ability.ChannelId)
	}

	var channels []*Channel
	if err := DB.Where("id IN ?", channelIds).Find(&channels).Error; err != nil {
		if identityFilterRequiresKey(filters) {
			return nil
		}
		return abilities
	}

	channelsByID := make(map[int]*Channel, len(channels))
	for _, channel := range channels {
		channelsByID[channel.Id] = channel
	}

	filtered := make([]Ability, 0, len(abilities))
	for _, ability := range abilities {
		channel := channelsByID[ability.ChannelId]
		if ok, _ := ChannelSatisfiesFilters(channel, modelName, filters); ok {
			filtered = append(filtered, ability)
		}
	}
	return filtered
}

func identityFilterRequiresKey(filters []dto.ChannelFilter) bool {
	for _, filter := range filters {
		if filter.Kind == dto.FilterTaskPluginIdentity && filter.TaskPluginKey != "" {
			return true
		}
	}
	return false
}

func (channel *Channel) AddAbilities(tx *gorm.DB) error {
	models_ := channel.GetModels()
	groups_ := channel.GetGroups()
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled,
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}
	if len(abilities) == 0 {
		return nil
	}
	// choose DB or provided tx
	useDB := DB
	if tx != nil {
		useDB = tx
	}
	for _, chunk := range lo.Chunk(abilities, 50) {
		err := useDB.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func (channel *Channel) DeleteAbilities() error {
	return DB.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
}

// UpdateAbilities updates abilities of this channel.
// Make sure the channel is completed before calling this function.
func (channel *Channel) UpdateAbilities(tx *gorm.DB) error {
	isNewTx := false
	// 如果没有传入事务，创建新的事务
	if tx == nil {
		tx = DB.Begin()
		if tx.Error != nil {
			return tx.Error
		}
		isNewTx = true
		defer func() {
			if r := recover(); r != nil {
				tx.Rollback()
			}
		}()
	}

	// First delete all abilities of this channel
	err := tx.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
	if err != nil {
		if isNewTx {
			tx.Rollback()
		}
		return err
	}

	// Then add new abilities
	models_ := channel.GetModels()
	groups_ := channel.GetGroups()
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled,
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}

	if len(abilities) > 0 {
		for _, chunk := range lo.Chunk(abilities, 50) {
			err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
			if err != nil {
				if isNewTx {
					tx.Rollback()
				}
				return err
			}
		}
	}

	// 如果是新创建的事务，需要提交
	if isNewTx {
		return tx.Commit().Error
	}

	return nil
}

func UpdateAbilityStatus(channelId int, status bool) error {
	return updateAbilityStatus(DB, channelId, status)
}

func updateAbilityStatus(tx *gorm.DB, channelID int, enabled bool) error {
	return tx.Model(&Ability{}).Where("channel_id = ?", channelID).Update("enabled", enabled).Error
}

func UpdateAbilityStatusByTag(tag string, status bool) error {
	return DB.Model(&Ability{}).Where("tag = ?", tag).Select("enabled").Update("enabled", status).Error
}

var fixLock = sync.Mutex{}

func FixAbility() (int, int, error) {
	lock := fixLock.TryLock()
	if !lock {
		return 0, 0, common.NewMessage("A repair task is already running. Please try again later")
	}
	defer fixLock.Unlock()

	// truncate abilities table
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		err := DB.Exec("DELETE FROM abilities").Error
		if err != nil {
			common.SysLog(common.LogText("Delete abilities failed: %s", err.Error()))
			return 0, 0, err
		}
	} else {
		err := DB.Exec("TRUNCATE TABLE abilities").Error
		if err != nil {
			common.SysLog(common.LogText("Truncate abilities failed: %s", err.Error()))
			return 0, 0, err
		}
	}
	var channels []*Channel
	// Find all channels
	err := DB.Model(&Channel{}).Find(&channels).Error
	if err != nil {
		return 0, 0, err
	}
	if len(channels) == 0 {
		return 0, 0, nil
	}
	successCount := 0
	failCount := 0
	for _, chunk := range lo.Chunk(channels, 50) {
		ids := lo.Map(chunk, func(c *Channel, _ int) int { return c.Id })
		// Delete all abilities of this channel
		err = DB.Where("channel_id IN ?", ids).Delete(&Ability{}).Error
		if err != nil {
			common.SysLog(common.LogText("Delete abilities failed: %s", err.Error()))
			failCount += len(chunk)
			continue
		}
		// Then add new abilities
		for _, channel := range chunk {
			err = channel.AddAbilities(nil)
			if err != nil {
				common.SysLog(common.LogText("Add abilities for channel %d failed: %s", channel.Id, err.Error()))
				failCount++
			} else {
				successCount++
			}
		}
	}
	InitChannelCache()
	BumpSyncTopic(SyncTopicChannels)
	return successCount, failCount, nil
}
