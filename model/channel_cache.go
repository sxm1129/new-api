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
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/samber/lo"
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
		group := strings.TrimSpace(ability.Group)
		if group == "" {
			continue
		}
		if s.routes[group] == nil {
			s.routes[group] = make(map[string][]int)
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
		for _, group := range channel.GetGroups() {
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
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					common.SysError(common.LogText("periodic channel cache refresh panicked: %v", recovered))
				}
			}()
			if err := ReloadChannelCache(); err != nil {
				common.SysError(common.LogText("periodic channel cache refresh failed: %v", err))
			}
		}()
	}
}

func GetCandidateChannels(
	group string,
	modelName string,
	retry int,
	filters []dto.ChannelFilter,
	excludeChannelIDs map[int]struct{},
) ([]*Channel, error) {
	retry = max(retry, 0)
	if !common.MemoryCacheEnabled {
		return GetCandidateChannelsDB(group, modelName, retry, filters, excludeChannelIDs)
	}

	candidates, err := cachedChannelCandidates(group, modelName, filters)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	// On a failed refresh the old routing table can still serve unaffected
	// channels. Verify them against the primary before choosing a priority tier.
	if channelCacheFailures.Load() > 0 {
		ids := make([]int, len(candidates))
		for i, ch := range candidates {
			ids[i] = ch.Id
		}
		var stored []*Channel
		if err := DB.Where("id IN ? AND status = ?", ids, common.ChannelStatusEnabled).Find(&stored).Error; err != nil {
			return nil, errChannelAuthorizationUnavailable
		}
		byID := make(map[int]*Channel, len(stored))
		for _, ch := range stored {
			byID[ch.Id] = ch
		}
		candidates = slices.DeleteFunc(candidates, func(ch *Channel) bool { return !ch.sameRelayAuthorization(byID[ch.Id]) })
		if len(candidates) == 0 {
			return nil, nil
		}
	}

	excluding := false
	if len(excludeChannelIDs) > 0 {
		filtered := make([]*Channel, 0, len(candidates))
		for _, channel := range candidates {
			if _, excluded := excludeChannelIDs[channel.Id]; !excluded {
				filtered = append(filtered, channel)
			}
		}
		if len(filtered) > 0 {
			candidates = filtered
			excluding = true
		}
	}

	if len(candidates) == 1 {
		return candidates, nil
	}
	// When attempted channels are already excluded, use the highest remaining tier.
	if excluding {
		retry = 0
	}
	// Cached lists are maintained in descending priority order. Walk once to
	// locate the retry-th distinct priority band without allocating or sorting.
	sorted := true
	var prevPriority int64
	distinctCount := 0
	bandStart, bandEnd := 0, 0
	curStart := 0
	for i, ch := range candidates {
		priority := ch.GetPriority()
		if i == 0 {
			prevPriority = priority
			distinctCount = 1
			continue
		}
		if priority > prevPriority {
			sorted = false
			break
		}
		if priority == prevPriority {
			continue
		}
		if distinctCount-1 == retry {
			bandStart, bandEnd = curStart, i
		}
		prevPriority = priority
		distinctCount++
		curStart = i
	}
	if sorted {
		if retry >= distinctCount-1 {
			bandStart, bandEnd = curStart, len(candidates)
		}
		return candidates[bandStart:bandEnd], nil
	}

	priorities := make([]int64, 0, len(candidates))
	for _, channel := range candidates {
		priorities = append(priorities, channel.GetPriority())
	}
	slices.SortFunc(priorities, func(a, b int64) int {
		return cmp.Compare(b, a)
	})
	priorities = slices.Compact(priorities)
	targetPriority := priorities[min(retry, len(priorities)-1)]
	return slices.DeleteFunc(candidates, func(channel *Channel) bool { return channel.GetPriority() != targetPriority }), nil
}

func cachedChannelCandidates(group, modelName string, filters []dto.ChannelFilter) ([]*Channel, error) {
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// First, try to find channels with the exact model name.
	channels, _ := filterCandidateIDs(group2model2channels[group][modelName], modelName, filters)

	// If no channels found, try to find channels with the normalized model name.
	if normalizedModel := ratio_setting.RoutingMatchModelName(modelName); len(channels) == 0 && normalizedModel != "" && normalizedModel != modelName {
		channels, _ = filterCandidateIDs(group2model2channels[group][normalizedModel], modelName, filters)
	}

	// Fallback: case-insensitive match, including a normalized thinking/base name.
	if len(channels) == 0 {
		foldedModel := jsplugin.ASCIIFold(modelName)
		foldedNormalized := ""
		if normalizedModel := ratio_setting.RoutingMatchModelName(modelName); normalizedModel != "" && normalizedModel != modelName {
			foldedNormalized = jsplugin.ASCIIFold(normalizedModel)
		}
		for cachedModel, ids := range group2model2channels[group] {
			foldedCached := jsplugin.ASCIIFold(cachedModel)
			if foldedCached != foldedModel && (foldedNormalized == "" || foldedCached != foldedNormalized) {
				continue
			}
			matched, _ := filterCandidateIDs(ids, modelName, filters)
			channels = append(channels, matched...)
		}
	}

	if len(channels) == 0 {
		return nil, nil
	}

	candidates := make([]*Channel, 0, len(channels))
	seen := make(map[int]struct{}, len(channels))
	for _, id := range channels {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ch := channelsIDM[id]
		if ch == nil {
			return nil, fmt.Errorf("database consistency error: channel #%d does not exist, please contact the administrator", id)
		}
		if ch.Status == common.ChannelStatusEnabled {
			candidates = append(candidates, ch)
		}
	}
	return candidates, nil
}

func selectWeightedRandomChannel(targetChannels []*Channel) (*Channel, error) {
	if len(targetChannels) == 0 {
		return nil, nil
	}
	if len(targetChannels) == 1 {
		return targetChannels[0], nil
	}
	return PickWeightedChannel(targetChannels)
}

// PickWeightedChannel selects among channels at the same priority. A set
// with only zero weights is distributed uniformly.
func PickWeightedChannel(targetChannels []*Channel) (*Channel, error) {
	if len(targetChannels) == 0 {
		return nil, errors.New("no channel found")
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

var errChannelAuthorizationUnavailable = errors.New("channel authorization could not be verified")

// ChannelForRelay returns a pinned or affinity channel, including for an
// existing WebSocket. A stale routing generation must not supply a revoked
// credential or send a replacement credential through old upstream settings.
func ChannelForRelay(id int) (*Channel, error) {
	channel, err := CacheGetChannel(id)
	if err != nil || !common.MemoryCacheEnabled || channelCacheFailures.Load() == 0 {
		return channel, err
	}
	stored, err := GetChannelById(id, true)
	if err != nil || !channel.sameRelayAuthorization(stored) {
		return nil, errChannelAuthorizationUnavailable
	}
	return channel, nil
}

func (channel *Channel) sameRelayRoute(other *Channel) bool {
	if other == nil {
		return false
	}
	if channel == other {
		return true
	}
	return channel.Status == other.Status && channel.Type == other.Type &&
		channel.ChannelInfo.IsMultiKey == other.ChannelInfo.IsMultiKey &&
		channel.ChannelInfo.MultiKeyMode == other.ChannelInfo.MultiKeyMode &&
		channel.Group == other.Group && channel.Models == other.Models &&
		channel.Other == other.Other && channel.OtherSettings == other.OtherSettings &&
		channel.GetBaseURL() == other.GetBaseURL() && channel.GetModelMapping() == other.GetModelMapping() &&
		lo.FromPtr(channel.Setting) == lo.FromPtr(other.Setting) &&
		lo.FromPtr(channel.HeaderOverride) == lo.FromPtr(other.HeaderOverride) &&
		lo.FromPtr(channel.OpenAIOrganization) == lo.FromPtr(other.OpenAIOrganization) &&
		lo.FromPtr(channel.ParamOverride) == lo.FromPtr(other.ParamOverride) &&
		subtle.ConstantTimeCompare([]byte(channel.Key), []byte(other.Key)) == 1
}

func (channel *Channel) sameRelayAuthorization(other *Channel) bool {
	return channel.sameRelayRoute(other) && maps.Equal(channel.ChannelInfo.MultiKeyStatusList, other.ChannelInfo.MultiKeyStatusList)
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
		query := DB.Where("id = ?", id)
		if channel == nil {
			query = query.Select("status")
		}
		var current Channel
		err = query.Take(&current).Error
		if err == nil {
			if current.Status != common.ChannelStatusEnabled {
				return nil, ErrPollingChannelDisabled
			}
			if channel == nil {
				return nil, ErrPollingChannelUnavailable
			}
			if !channel.sameRelayAuthorization(&current) {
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

// RecheckPollingCredentials verifies that the adaptor initialized for an
// earlier request may still use the same channel and credentials.
func (channel *Channel) RecheckPollingCredentials() error {
	current, err := ChannelForTaskPolling(channel.Id)
	if err != nil {
		return err
	}
	if channel != current && !channel.sameRelayAuthorization(current) {
		return ErrPollingKeyRevoked
	}
	return nil
}

// TaskPollingKey preserves the submitting identity across key rotation.
// A revoked key must never fall back to another account.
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
	if original := task.PrivateData.SubmissionChannelType; original != 0 && original != channel.Type {
		return "", ErrPollingKeyRevoked
	}
	if ref := task.PrivateData.StaticKeyRef; ref != "" {
		if channel.Type != constant.ChannelTypeTaskPlugin {
			return "", ErrPollingKeyRevoked
		}
		keys := []string{channel.Key}
		if channel.ChannelInfo.IsMultiKey {
			keys = channel.GetKeys()
		}
		var matched string
		for index, key := range keys {
			if subtle.ConstantTimeCompare([]byte(staticTaskKeyRef(key)), []byte(ref)) != 1 {
				continue
			}
			if matched != "" || !channel.keyEnabled(index) {
				return "", ErrPollingKeyRevoked
			}
			matched = key
		}
		if matched == "" {
			return "", ErrPollingKeyRevoked
		}
		return matched, nil
	}
	pinned := task.PrivateData.Key
	if pinned == "" {
		account := task.PrivateData.CredentialAccount
		if account != "" && channel.Type != constant.ChannelTypeTaskPlugin {
			return "", ErrPollingKeyRevoked
		}
		if channel.Type == constant.ChannelTypeNewAPI {
			// Older gateway tasks may lack the submitting token. Only a
			// single-token channel has an unambiguous fallback. The adapter
			// exposes the supplied value to hooks and uses it as a bearer token.
			token := strings.TrimSpace(channel.Key)
			if channel.ChannelInfo.IsMultiKey || token == "" || strings.ContainsAny(channel.Key, "\r\n") || strings.HasPrefix(token, "[") {
				return "", ErrPollingKeyRevoked
			}
			return channel.Key, nil
		}
		if channel.Type == constant.ChannelTypeTaskPlugin && (account != "" || strings.Contains(channel.Key, jsplugin.CredentialType)) {
			var settings kitdto.ChannelSettings
			if channel.Setting == nil || common.UnmarshalJsonStr(*channel.Setting, &settings) != nil {
				return "", ErrPollingKeyRevoked
			}
			// Match the adapter's account, or its first credential for older
			// tasks. Preserve the full key so refresh keeps the original index.
			for index, line := range strings.Split(strings.Trim(channel.Key, "\n"), "\n") {
				credential, ok := jsplugin.ParseCredential(line)
				if !ok || credential.Plugin != settings.TaskPluginKey || (account != "" && credential.AccountID != account) {
					continue
				}
				if credential.NeedsLogin || !channel.keyEnabled(index) {
					return "", ErrPollingKeyRevoked
				}
				return channel.Key, nil
			}
			return "", ErrPollingKeyRevoked
		}
		// A legacy static plugin task with several possible submitters has
		// no trustworthy fallback. Keep it out of the upstream failure budget.
		if channel.Type == constant.ChannelTypeTaskPlugin && (channel.ChannelInfo.IsMultiKey || strings.ContainsAny(channel.Key, "\r\n")) {
			return "", ErrPollingKeyRevoked
		}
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
		if !channel.keyEnabled(index) {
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
