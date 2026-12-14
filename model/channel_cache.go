package model

import (
	"cmp"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
)

var group2model2channels map[string]map[string][]int // enabled channel
var channelsIDM map[int]*Channel                     // all channels include disabled
// channel2advancedCustomConfig caches parsed Advanced Custom (type 58) configs so
// path-aware selection avoids re-parsing JSON per request. Refreshed on full sync.
var channel2advancedCustomConfig map[int]*kitdto.AdvancedCustomConfig

// A full reload must not overwrite an intervening local write. Counting
// exclusive sections also covers credential rotation and scheduled updates.
// The polling cursor is carried forward at publication, not a route change.
type channelCacheMutex struct {
	sync.RWMutex
	revision uint64
}

func (m *channelCacheMutex) Unlock() {
	m.revision++
	m.RWMutex.Unlock()
}

var channelSyncLock channelCacheMutex

// Serialize full reloads and the health information reported for them.
var channelCacheReloadLock sync.Mutex
var channelCacheLastSuccess time.Time
var channelCacheFailures atomic.Uint64

// InitChannelCache is used after an already committed write. A failed reload
// must not make a caller repeat the write.
func InitChannelCache() {
	if err := ReloadChannelCache(); err != nil {
		common.SysError(common.LogText("failed to refresh channel cache: %v", err))
	}
}

// ReloadChannelCache reports failures to startup and node sync. Keep recovery
// inside each attempt so a periodic worker can continue after an unexpected panic.
func ReloadChannelCache() (err error) {
	channelCacheReloadLock.Lock()
	defer channelCacheReloadLock.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("channel cache reload panicked (%T)", recovered)
		}
		if err == nil {
			channelCacheFailures.Store(0)
			channelCacheLastSuccess = time.Now()
			return
		}
		failures := channelCacheFailures.Add(1)
		lastSuccess, age := "never", "unknown"
		if !channelCacheLastSuccess.IsZero() {
			lastSuccess = channelCacheLastSuccess.Format(time.RFC3339)
			age = time.Since(channelCacheLastSuccess).Round(time.Second).String()
		}
		err = fmt.Errorf("last_success=%s age=%s consecutive_failures=%d: %w", lastSuccess, age, failures, err)
	}()
	// Credential revocations must not wait for a successful routing refresh.
	defer InvalidateVolcAssetCredentialCache()
	if common.MemoryCacheEnabled {
		for attempt := range 2 {
			channelSyncLock.RLock()
			revision := channelSyncLock.revision
			channelSyncLock.RUnlock()

			var next channelCacheSnapshot
			loadErr := next.load()
			if loadErr != nil {
				channelSyncLock.RLock()
				stale := revision != channelSyncLock.revision
				channelSyncLock.RUnlock()
				if stale && attempt == 0 {
					continue
				}
				return loadErr
			}
			if next.publish(revision) {
				break
			}
			if attempt == 1 {
				return errors.New("channels changed during both reload attempts")
			}
		}
	}
	// GetPricing holds updatePricingLock and takes channelSyncLock.RLock.
	// Never invalidate pricing while holding the cache publication lock.
	InvalidatePricingCache()
	rebuildTaskAliasView()
	if common.MemoryCacheEnabled {
		common.SysLog(common.LogText("channels synced from database"))
	}
	return nil
}

type channelCacheSnapshot struct {
	channels map[int]*Channel
	routes   map[string]map[string][]int
	advanced map[int]*kitdto.AdvancedCustomConfig
}

func (s *channelCacheSnapshot) load() error {
	var channels []*Channel
	if err := DB.Find(&channels).Error; err != nil {
		return fmt.Errorf("load channels: %w", err)
	}
	var abilities []Ability
	if err := DB.Find(&abilities).Error; err != nil {
		return fmt.Errorf("load abilities: %w", err)
	}
	// The memory router uses abilities for the set of groups and channels
	// for the model list. Missing individual model rows do not remove routes.
	s.routes = make(map[string]map[string][]int)
	for _, ability := range abilities {
		if s.routes[ability.Group] == nil {
			s.routes[ability.Group] = make(map[string][]int)
		}
	}

	s.channels = make(map[int]*Channel, len(channels))
	s.advanced = make(map[int]*kitdto.AdvancedCustomConfig)
	for _, channel := range channels {
		s.channels[channel.Id] = channel
		if channel.ChannelInfo.IsMultiKey {
			channel.Keys = channel.GetKeys()
		}
		if channel.Type == constant.ChannelTypeAdvancedCustom && channel.OtherSettings != "" {
			// GetOtherSettings clears invalid JSON in the database. A reload
			// must leave the source intact and reject a malformed snapshot.
			var settings kitdto.ChannelOtherSettings
			if err := common.UnmarshalJsonStr(channel.OtherSettings, &settings); err != nil {
				return fmt.Errorf("invalid advanced settings for channel #%d: %w", channel.Id, err)
			}
			if settings.AdvancedCustom != nil {
				s.advanced[channel.Id] = settings.AdvancedCustom
			}
		}
		if channel.Status != common.ChannelStatusEnabled {
			continue
		}
		models := channel.GetModels()
		for group := range strings.SplitSeq(channel.Group, ",") {
			routes := s.routes[group]
			if routes == nil && len(models) > 0 {
				return fmt.Errorf("missing ability group %q for channel #%d", group, channel.Id)
			}
			for _, model := range models {
				routes[model] = append(routes[model], channel.Id)
			}
		}
	}
	for _, routes := range s.routes {
		for _, ids := range routes {
			sort.Slice(ids, func(i, j int) bool {
				return s.channels[ids[i]].GetPriority() > s.channels[ids[j]].GetPriority()
			})
		}
	}
	return nil
}

func (s *channelCacheSnapshot) publish(revision uint64) bool {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	if channelSyncLock.revision != revision {
		return false
	}
	for id, channel := range s.channels {
		if !channel.ChannelInfo.IsMultiKey || channel.ChannelInfo.MultiKeyMode != constant.MultiKeyModePolling {
			continue
		}
		old := channelsIDM[id]
		if old != nil && old.ChannelInfo.IsMultiKey && old.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
			channel.ChannelInfo.MultiKeyPollingIndex = old.ChannelInfo.MultiKeyPollingIndex
		}
	}
	group2model2channels, channelsIDM, channel2advancedCustomConfig = s.routes, s.channels, s.advanced
	return true
}

func SyncChannelCache(frequency int) {
	for {
		time.Sleep(time.Duration(frequency) * time.Second)
		common.SysLog(common.LogText("syncing channels from database"))
		if err := ReloadChannelCache(); err != nil {
			common.SysError(common.LogText("periodic channel cache refresh failed: %v", err))
		}
	}
}

func GetCandidateChannels(
	group string,
	modelName string,
	retry int,
	filters []dto.ChannelFilter,
	excludeChannelIDs map[int]struct{},
) ([]*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetCandidateChannelsDB(group, modelName, retry, filters, excludeChannelIDs)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// First, try to find channels with the exact model name.
	channels, _ := filterCandidateIDs(group2model2channels[group][modelName], modelName, filters)

	// If no channels found, try to find channels with the normalized model name.
	if normalizedModel := ratio_setting.RoutingMatchModelName(modelName); len(channels) == 0 && normalizedModel != "" && normalizedModel != modelName {
		channels, _ = filterCandidateIDs(group2model2channels[group][normalizedModel], modelName, filters)
	}

	// Fallback: case-insensitive match when a channel stores uppercase model variants.
	if len(channels) == 0 {
		for cachedModel, ids := range group2model2channels[group] {
			if strings.EqualFold(cachedModel, modelName) {
				matched, _ := filterCandidateIDs(ids, modelName, filters)
				channels = append(channels, matched...)
			}
		}
	}

	if len(channels) == 0 {
		return nil, nil
	}

	excluding := false
	if len(excludeChannelIDs) > 0 {
		filtered := make([]int, 0, len(channels))
		for _, channelID := range channels {
			if _, excluded := excludeChannelIDs[channelID]; !excluded {
				filtered = append(filtered, channelID)
			}
		}
		if len(filtered) > 0 {
			channels = filtered
			excluding = true
		}
	}

	if len(channels) == 1 {
		if channel, ok := channelsIDM[channels[0]]; ok {
			return []*Channel{channel}, nil
		}
		return nil, fmt.Errorf("database consistency error: channel #%d does not exist, please contact the administrator", channels[0])
	}

	uniquePriorities := make(map[int64]struct{})
	for _, channelID := range channels {
		channel, ok := channelsIDM[channelID]
		if !ok {
			return nil, fmt.Errorf("database consistency error: channel #%d does not exist, please contact the administrator", channelID)
		}
		uniquePriorities[channel.GetPriority()] = struct{}{}
	}
	sortedUniquePriorities := make([]int64, 0, len(uniquePriorities))
	for priority := range uniquePriorities {
		sortedUniquePriorities = append(sortedUniquePriorities, priority)
	}
	slices.SortFunc(sortedUniquePriorities, func(a, b int64) int {
		return cmp.Compare(b, a)
	})

	var targetPriority int64
	if excluding {
		// Previously attempted channels are already excluded (or may have been
		// auto-disabled mid-retry), so always pick the highest remaining tier.
		targetPriority = sortedUniquePriorities[0]
	} else {
		retry = max(0, min(retry, len(sortedUniquePriorities)-1))
		targetPriority = sortedUniquePriorities[retry]
	}

	targetChannels := make([]*Channel, 0, len(channels))
	seenIDs := make(map[int]struct{}, len(channels))
	for _, channelID := range channels {
		if _, ok := seenIDs[channelID]; ok {
			continue
		}
		channel, ok := channelsIDM[channelID]
		if !ok {
			return nil, fmt.Errorf("database consistency error: channel #%d does not exist, please contact the administrator", channelID)
		}
		if channel.GetPriority() == targetPriority {
			seenIDs[channelID] = struct{}{}
			targetChannels = append(targetChannels, channel)
		}
	}

	if len(targetChannels) == 0 {
		return nil, fmt.Errorf("no channel found, group: %s, model: %s, priority: %d", group, modelName, targetPriority)
	}

	return targetChannels, nil
}

func selectWeightedRandomChannel(targetChannels []*Channel) (*Channel, error) {
	if len(targetChannels) == 0 {
		return nil, nil
	}
	if len(targetChannels) == 1 {
		return targetChannels[0], nil
	}

	sumWeight := 0
	for _, channel := range targetChannels {
		sumWeight += channel.GetWeight()
	}

	// smoothing factor and adjustment
	smoothingFactor := 1
	smoothingAdjustment := 0

	if sumWeight == 0 {
		// when all channels have weight 0, set sumWeight to the number of channels and set smoothing adjustment to 100
		// each channel's effective weight = 100
		sumWeight = len(targetChannels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(targetChannels) < 10 {
		// when the average weight is less than 10, set smoothing factor to 100
		smoothingFactor = 100
	}

	// Calculate the total weight of all channels
	totalWeight := sumWeight * smoothingFactor

	// Generate a random value in the range [0, totalWeight)
	randomWeight := rand.Intn(totalWeight)

	// Find a channel based on its weight
	for _, channel := range targetChannels {
		randomWeight -= channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return channel, nil
		}
	}
	// return null if no channel is not found
	return nil, errors.New("channel not found")
}

func GetRandomSatisfiedChannel(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
) (*Channel, error) {
	targetChannels, err := GetCandidateChannels(group, model, retry, filters, nil)
	if err != nil {
		return nil, err
	}
	return selectWeightedRandomChannel(targetChannels)
}

func CacheGetChannel(id int) (*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetChannelById(id, true)
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("channel #%d no longer exists", id)
	}
	return c, nil
}

var (
	ErrPollingChannelMissing     = errors.New("polling channel does not exist")
	ErrPollingChannelDisabled    = errors.New("polling channel is disabled")
	ErrPollingChannelUnavailable = errors.New("polling channel is unavailable")
	ErrPollingKeyRevoked         = errors.New("task polling credential is no longer enabled")
)

// ChannelForTaskPolling never replaces a missing cache entry with a database
// credential. During a failed reload only use a snapshot whose authorization
// still matches the primary. A polling cursor change does not affect access.
func ChannelForTaskPolling(id int) (*Channel, error) {
	channel, err := CacheGetChannel(id)
	if channel != nil && channel.Status != common.ChannelStatusEnabled {
		return nil, ErrPollingChannelDisabled
	}
	if common.MemoryCacheEnabled && (err != nil || channelCacheFailures.Load() > 0) {
		fields := []string{"status"}
		if channel != nil {
			fields = append(fields, "type", "key", "channel_info", "base_url")
		}
		var current Channel
		err = DB.Select(fields).Where("id = ?", id).Take(&current).Error
		if err == nil {
			if current.Status != common.ChannelStatusEnabled {
				return nil, ErrPollingChannelDisabled
			}
			if channel == nil {
				return nil, ErrPollingChannelUnavailable
			}
			if !channel.samePollingCredentials(&current) {
				return nil, ErrPollingKeyRevoked
			}
		}
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrPollingChannelMissing
	}
	if err != nil || channel == nil {
		return nil, ErrPollingChannelUnavailable
	}
	return channel, nil
}

func (channel *Channel) samePollingCredentials(other *Channel) bool {
	return channel.Type == other.Type && channel.GetBaseURL() == other.GetBaseURL() &&
		subtle.ConstantTimeCompare([]byte(channel.Key), []byte(other.Key)) == 1 &&
		channel.ChannelInfo.IsMultiKey == other.ChannelInfo.IsMultiKey &&
		maps.Equal(channel.ChannelInfo.MultiKeyStatusList, other.ChannelInfo.MultiKeyStatusList)
}

// RecheckPollingCredentials verifies that the adaptor initialized for an
// earlier request may still use the same channel and credentials.
func (channel *Channel) RecheckPollingCredentials() error {
	current, err := ChannelForTaskPolling(channel.Id)
	if err != nil {
		return err
	}
	if channel != current && !channel.samePollingCredentials(current) {
		return ErrPollingKeyRevoked
	}
	return nil
}

// TaskPollingKey preserves the submitting identity for Gemini, Vertex AI
// and New API. A revoked key must never fall back to another account.
func (channel *Channel) TaskPollingKey(task *Task) (string, error) {
	if channel.Status != common.ChannelStatusEnabled {
		return "", ErrPollingChannelDisabled
	}
	// A pass can wait between tasks. Check for local revocation again before
	// handing the credential to the adaptor, which may still hold the old key.
	if common.MemoryCacheEnabled {
		if err := channel.RecheckPollingCredentials(); err != nil {
			return "", err
		}
	}
	pinned := task.PrivateData.Key
	if pinned == "" {
		// Account-based credentials are resolved by the adaptor.
		return channel.Key, nil
	}
	keys := []string{channel.Key}
	if channel.ChannelInfo.IsMultiKey {
		keys = channel.GetKeys()
	}
	for index, key := range keys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(pinned)) != 1 {
			continue
		}
		if status, ok := channel.ChannelInfo.MultiKeyStatusList[index]; channel.ChannelInfo.IsMultiKey && ok && status != common.ChannelStatusEnabled {
			return "", ErrPollingKeyRevoked
		}
		return key, nil
	}
	return "", ErrPollingKeyRevoked
}

func CacheGetChannelInfo(id int) (*ChannelInfo, error) {
	if !common.MemoryCacheEnabled {
		channel, err := GetChannelById(id, true)
		if err != nil {
			return nil, err
		}
		return &channel.ChannelInfo, nil
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("channel #%d no longer exists", id)
	}
	return &c.ChannelInfo, nil
}

// Do not let a subsequent database read failure keep revoked credentials
// selectable. Only remove rows after their deletion has committed.
func evictDeletedChannels(ids []int) {
	if !common.MemoryCacheEnabled || len(ids) == 0 {
		return
	}
	removed := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		removed[id] = struct{}{}
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	for id := range removed {
		delete(channelsIDM, id)
		delete(channel2advancedCustomConfig, id)
	}
	removeCachedRoutesLocked(removed)
}

func removeCachedRoutesLocked(removed map[int]struct{}) {
	for _, routes := range group2model2channels {
		for model, ids := range routes {
			routes[model] = slices.DeleteFunc(ids, func(id int) bool {
				_, match := removed[id]
				return match
			})
		}
	}
}

func cacheUpdateChannelStatusInMemory(id int, status int, stored *Channel) (transitionedToEnabled bool) {
	if !common.MemoryCacheEnabled {
		return false
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	if channel, ok := channelsIDM[id]; ok {
		transitionedToEnabled = channel.Status != common.ChannelStatusEnabled && status == common.ChannelStatusEnabled
		updated := *channel
		updated.Status = status
		if stored != nil {
			if stored.Key != updated.Key {
				updated.Key, updated.Keys = stored.Key, nil
				updated.Keys = updated.GetKeys()
			}
			updated.ChannelInfo = stored.ChannelInfo
			updated.ChannelInfo.MultiKeyPollingIndex = channel.ChannelInfo.MultiKeyPollingIndex
			updated.OtherInfo = stored.OtherInfo
		}
		channelsIDM[id] = &updated
	} else if status == common.ChannelStatusEnabled {
		transitionedToEnabled = true
	}
	if status != common.ChannelStatusEnabled {
		removeCachedRoutesLocked(map[int]struct{}{id: {}})
	}
	return transitionedToEnabled
}

func CacheUpdateChannelStatus(id int, status int) {
	if cacheUpdateChannelStatusInMemory(id, status, nil) {
		InitChannelCache()
	}
}

func CacheUpdateChannel(channel *Channel) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	if channel == nil {
		channelSyncLock.Unlock()
		return
	}

	if channelsIDM == nil {
		channelsIDM = make(map[int]*Channel)
	}
	if oldChannel, ok := channelsIDM[channel.Id]; ok {
		logger.LogDebug(nil, "CacheUpdateChannel before: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, oldChannel.ChannelInfo.MultiKeyPollingIndex)
	}
	channelsIDM[channel.Id] = channel
	if channel2advancedCustomConfig == nil {
		channel2advancedCustomConfig = make(map[int]*kitdto.AdvancedCustomConfig)
	}
	delete(channel2advancedCustomConfig, channel.Id)
	if channel.Type == constant.ChannelTypeAdvancedCustom {
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
			channel2advancedCustomConfig[channel.Id] = config
		}
	}
	logger.LogDebug(nil, "CacheUpdateChannel after: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, channel.ChannelInfo.MultiKeyPollingIndex)
	// Lock ordering: do NOT hold channelSyncLock while calling
	// InvalidatePricingCache. GetPricing acquires updatePricingLock first and then
	// channelSyncLock.RLock (via loadPricingAdvancedCustomConfigs); acquiring
	// updatePricingLock while holding channelSyncLock would be an AB-BA deadlock.
	channelSyncLock.Unlock()
	InvalidatePricingCache()
}
