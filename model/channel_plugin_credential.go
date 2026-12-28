package model

import (
	"context"
	"errors"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Fixed reasons the host records when it disables a task plugin channel, or
// one of its keys, for a credential only a login can restore. A successful
// login re-enables what was disabled for one of them; a manual disable stays.
const (
	ChannelStatusReasonPluginLoginRequired = "Plugin credential login required"
	ChannelStatusReasonPluginNeedsLogin    = "Plugin credential needs a new login"
)

// ErrChannelKeyChanged reports a channel key that changed while a locked
// update waited, which only a write outside UpdateChannelLocked can do.
var ErrChannelKeyChanged = errors.New("channel key changed during the credential update")

// PluginReadSnapshot loads the selected channel's keys and their statuses
// together. The cache shares a mutable multi-key status map and can lag a
// credential refresh on another node. Only the authorized binding may be used.
func (candidate *Channel) PluginReadSnapshot(ctx context.Context) (*Channel, error) {
	var channel Channel
	if err := DB.WithContext(ctx).First(&channel, "id = ?", candidate.Id).Error; err != nil {
		return nil, err
	}
	if channel.Type != constant.ChannelTypeTaskPlugin || channel.Status != common.ChannelStatusEnabled ||
		channel.Setting == nil || candidate.Setting == nil || *channel.Setting != *candidate.Setting ||
		channel.OtherSettings != candidate.OtherSettings || channel.GetBaseURL() != candidate.GetBaseURL() ||
		channel.Group != candidate.Group || channel.Models != candidate.Models {
		return nil, errors.New("plugin channel changed during read")
	}
	return &channel, nil
}

// SQLite serves one node, so process locks stand in for its row locks.
var (
	sqliteChannelKeyLocks sync.Map // channel id -> *sync.Mutex
	sqlitePluginLoginLock sync.Mutex
)

func sqliteChannelKeyLock(channelID int) *sync.Mutex {
	lock, _ := sqliteChannelKeyLocks.LoadOrStore(channelID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// UpdateChannelLocked lets update change a channel's key while no other node
// or goroutine can: MySQL and PostgreSQL hold the channel row lock across
// update, and SQLite holds a process lock. update must not wait on the
// network, because every request of a multi-key channel waits on this lock.
// Channel.UpdateWithKeys uses the same implementation. Plugin login takes
// the same locks in UpdateTaskPluginChannelLocked.
// update receives the stored channel and may change its Key, Status,
// OtherInfo and ChannelInfo; the changed ones are written together. The
// stored channel afterwards is returned, a new key is published to this
// node's channel cache, and a new status to the channel's abilities.
func UpdateChannelLocked(channelID int, update func(channel *Channel) error) (*Channel, error) {
	return updateChannelLocked(channelID, update, nil)
}

func updateChannelLocked(channelID int, update func(*Channel) error, edit *Channel) (*Channel, error) {
	var channel Channel
	var keyChanged, infoChanged, statusChanged, written bool
	// changes runs update on channel and returns the columns it changed.
	changes := func() (map[string]any, error) {
		if update == nil {
			return nil, nil
		}
		key, status, otherInfo := channel.Key, channel.Status, channel.OtherInfo
		info, err := common.Marshal(channel.ChannelInfo)
		if err != nil {
			return nil, err
		}
		if err := update(&channel); err != nil {
			return nil, err
		}
		channel.Keys = nil
		updates := map[string]any{}
		if channel.Key != key {
			updates["key"], keyChanged = channel.Key, true
		}
		if channel.Status != status {
			updates["status"], statusChanged = channel.Status, true
		}
		if channel.OtherInfo != otherInfo {
			updates["other_info"] = channel.OtherInfo
		}
		if next, err := common.Marshal(channel.ChannelInfo); err != nil {
			return nil, err
		} else if string(next) != string(info) {
			updates["channel_info"], infoChanged = channel.ChannelInfo, true
		}
		return updates, nil
	}
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		lock := sqliteChannelKeyLock(channelID)
		lock.Lock()
		defer lock.Unlock()
		if err := DB.Where("id = ?", channelID).First(&channel).Error; err != nil {
			return nil, err
		}
		stored := channel.Key
		updates, err := changes()
		if err != nil {
			return nil, err
		}
		if len(updates) > 0 || edit != nil {
			err = DB.Transaction(func(tx *gorm.DB) error {
				if len(updates) > 0 {
					result := tx.Model(&Channel{}).Where("id = ?", channelID).Where(map[string]any{"key": stored}).Updates(updates)
					if result.Error != nil {
						return result.Error
					}
					if result.RowsAffected != 1 {
						return ErrChannelKeyChanged
					}
				}
				if edit != nil {
					return edit.updateRouting(tx, &channel)
				}
				if statusChanged {
					return updateAbilityStatus(tx, channelID, channel.Status == common.ChannelStatusEnabled)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			written = true
		}
	} else {
		err := DB.Transaction(func(tx *gorm.DB) error {
			if err := lockForUpdate(tx).Where("id = ?", channelID).First(&channel).Error; err != nil {
				return err
			}
			updates, err := changes()
			if err != nil || (len(updates) == 0 && edit == nil) {
				return err
			}
			written = true
			if len(updates) > 0 {
				if err := tx.Model(&Channel{}).Where("id = ?", channelID).Updates(updates).Error; err != nil {
					return err
				}
			}
			if edit != nil {
				return edit.updateRouting(tx, &channel)
			}
			if statusChanged {
				return updateAbilityStatus(tx, channelID, channel.Status == common.ChannelStatusEnabled)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if written {
		defer BumpSyncTopic(SyncTopicChannels)
	}
	if edit != nil && keyChanged {
		// A routing edit can change the endpoint together with the key.
		// Retire the old route until the complete generation is loaded.
		evictDeletedChannels([]int{channelID})
	} else if keyChanged || infoChanged || statusChanged {
		cacheUpdateChannelStatusInMemory(channelID, channel.Status, &channel)
	}
	return &channel, nil
}

// UpdateTaskPluginChannelLocked runs update on a task plugin channel while
// every other task plugin channel is locked too, so a check across channels,
// such as one account per plugin, cannot interleave with another login's
// write. update may change Key, Status, OtherInfo and ChannelInfo and must not
// wait on the network. The caller reloads the channel cache.
func UpdateTaskPluginChannelLocked(channelID int, update func(channel *Channel, others []*Channel) error) error {
	// Key status and the polling cursor share channel_info; see UpdateChannelStatus.
	pollingLock := GetChannelPollingLock(channelID)
	pollingLock.Lock()
	defer pollingLock.Unlock()
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		sqlitePluginLoginLock.Lock()
		defer sqlitePluginLoginLock.Unlock()
		keyLock := sqliteChannelKeyLock(channelID)
		keyLock.Lock()
		defer keyLock.Unlock()
	}
	var target *Channel
	err := DB.Transaction(func(tx *gorm.DB) error {
		var channels []*Channel
		if err := lockForUpdate(tx).Where("type = ?", constant.ChannelTypeTaskPlugin).Order("id").Find(&channels).Error; err != nil {
			return err
		}
		others := make([]*Channel, 0, len(channels))
		for _, channel := range channels {
			if channel.Id == channelID {
				target = channel
				continue
			}
			others = append(others, channel)
		}
		if target == nil {
			return gorm.ErrRecordNotFound
		}
		status := target.Status
		if err := update(target, others); err != nil {
			return err
		}
		statusChanged := target.Status != status
		target.Keys = nil
		updates := map[string]any{
			"key":          target.Key,
			"status":       target.Status,
			"other_info":   target.OtherInfo,
			"channel_info": target.ChannelInfo,
		}
		if err := tx.Model(&Channel{}).Where("id = ?", channelID).Updates(updates).Error; err != nil {
			return err
		}
		if statusChanged {
			return updateAbilityStatus(tx, channelID, target.Status == common.ChannelStatusEnabled)
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer BumpSyncTopic(SyncTopicChannels)
	cacheUpdateChannelStatusInMemory(channelID, target.Status, target)
	return nil
}

// CacheUpdateChannelKey publishes a new key for a cached channel. The cached
// channel is replaced by a copy, so a request holding the previous one keeps
// reading a consistent key.
func CacheUpdateChannelKey(id int, key string) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	cached, ok := channelsIDM[id]
	if !ok {
		return
	}
	updated := *cached
	updated.Key = key
	updated.Keys = nil
	updated.Keys = updated.GetKeys()
	channelsIDM[id] = &updated
}

// channelRelayConfig returns the relay routes of a task plugin channel's
// plugin that are on for the channel, nil for any other channel. It reads the
// settings without GetSetting or GetOtherSettings, which clear a stored
// setting when it is invalid, so a pricing read never writes the channel.
func channelRelayConfig(ch *Channel) *dto.AdvancedCustomConfig {
	var setting dto.ChannelSettings
	if ch.Type != constant.ChannelTypeTaskPlugin || ch.Setting == nil || common.UnmarshalJsonStr(*ch.Setting, &setting) != nil {
		return nil
	}
	plugin, ok := jsplugin.DefaultRegistry.Get(setting.TaskPluginKey)
	if !ok {
		return nil
	}
	var otherSettings dto.ChannelOtherSettings
	if ch.OtherSettings != "" {
		_ = common.UnmarshalJsonStr(ch.OtherSettings, &otherSettings)
	}
	return plugin.Meta.ChannelRelayConfig(nil, otherSettings.PluginRoutes)
}

// UpdateScheduledChannelLocked persists a completed scheduled result. update
// only compares the prepared key and applies validated data to the current row;
// it must not run JavaScript or perform network I/O. The polling/key locks and
// database transaction therefore cover only the short persistence step.
func UpdateScheduledChannelLocked(ctx context.Context, channelID int, update func(channel *Channel) error) (*Channel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pollingLock := GetChannelPollingLock(channelID)
	pollingLock.Lock()
	defer pollingLock.Unlock()
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		keyLock := sqliteChannelKeyLock(channelID)
		keyLock.Lock()
		defer keyLock.Unlock()
	}
	var channel Channel
	var statusChanged, written bool
	// Failed SQL must not include a credential, including in debug mode.
	db := DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Discard})
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Where("id = ?", channelID).First(&channel).Error; err != nil {
			return err
		}
		key, status, otherInfo := channel.Key, channel.Status, channel.OtherInfo
		info, err := common.Marshal(channel.ChannelInfo)
		if err != nil {
			return err
		}
		if err := update(&channel); err != nil {
			return err
		}
		channel.Keys = nil
		updates := map[string]any{}
		if channel.Key != key {
			updates["key"] = channel.Key
		}
		if channel.Status != status {
			updates["status"], statusChanged = channel.Status, true
		}
		if channel.OtherInfo != otherInfo {
			updates["other_info"] = channel.OtherInfo
		}
		if next, err := common.Marshal(channel.ChannelInfo); err != nil {
			return err
		} else if string(next) != string(info) {
			updates["channel_info"] = channel.ChannelInfo
		}
		if len(updates) == 0 {
			return nil
		}
		written = true
		if err := tx.Model(&Channel{}).Where("id = ?", channelID).Updates(updates).Error; err != nil {
			return err
		}
		if statusChanged {
			return updateAbilityStatus(tx, channelID, channel.Status == common.ChannelStatusEnabled)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !written {
		return &channel, nil
	}
	defer BumpSyncTopic(SyncTopicChannels)
	if cacheUpdateChannelStatusInMemory(channelID, channel.Status, &channel) {
		InitChannelCache()
	}
	return &channel, nil
}

// SetScheduledChannelKeyStatus applies an automatic status transition to the
// stored key. Call it only inside UpdateScheduledChannelLocked, after locating
// the key again; a manual disable can never be undone by a plugin.
func SetScheduledChannelKeyStatus(channel *Channel, keyIndex, status int, reason string) bool {
	if channel.Status != common.ChannelStatusEnabled && channel.Status != common.ChannelStatusAutoDisabled {
		return false
	}
	channel.Keys = nil
	keys := []string{channel.Key}
	if channel.ChannelInfo.IsMultiKey {
		keys = channel.GetKeys()
	}
	if keyIndex < 0 || keyIndex >= len(keys) {
		return false
	}
	current := channel.Status
	if channel.ChannelInfo.IsMultiKey {
		current = common.ChannelStatusEnabled
		if stored, ok := channel.ChannelInfo.MultiKeyStatusList[keyIndex]; ok {
			current = stored
		}
	} else if keyIndex != 0 {
		return false
	}
	switch status {
	case common.ChannelStatusEnabled:
		if current != common.ChannelStatusAutoDisabled {
			return false
		}
	case common.ChannelStatusAutoDisabled:
		if current != common.ChannelStatusEnabled || !channel.GetAutoBan() {
			return false
		}
	default:
		return false
	}
	if channel.ChannelInfo.IsMultiKey {
		handlerMultiKeyUpdate(channel, keys[keyIndex], status, reason)
		if status == common.ChannelStatusEnabled {
			delete(channel.ChannelInfo.MultiKeyDisabledReason, keyIndex)
			delete(channel.ChannelInfo.MultiKeyDisabledTime, keyIndex)
		}
	} else {
		channel.Status = status
		info := channel.GetOtherInfo()
		info["status_reason"] = reason
		info["status_time"] = common.GetTimestamp()
		channel.SetOtherInfo(info)
	}
	return true
}
