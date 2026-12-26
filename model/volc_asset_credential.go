package model

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	VolcAssetProviderFlavorVolcengine = "volcengine"
	VolcAssetProviderFlavorShanhai    = "shanhai"
)

var (
	ErrVolcAssetInvalidChannel         = errors.New("invalid channel id for volc asset credential")
	ErrVolcAssetSecretKeyMissing       = errors.New("volc asset secret_key is required when creating credential")
	ErrVolcAssetSecretRequiredOnChange = errors.New("volc asset secret_key must be re-entered when changing base_url or access_key_id")

	volcAssetCredCacheMu     sync.RWMutex
	volcAssetCredChannelIDs  map[int]struct{}
	volcAssetCredCacheLoaded bool
	volcAssetCredCacheDB     *gorm.DB
	volcAssetCredCacheGen    uint64
)

// InvalidateVolcAssetCredentialCache clears the in-memory set of channels with
// VolcAsset credentials so the next lookup reloads from the primary database.
func InvalidateVolcAssetCredentialCache() {
	volcAssetCredCacheMu.Lock()
	volcAssetCredChannelIDs = nil
	volcAssetCredCacheLoaded = false
	volcAssetCredCacheDB = nil
	volcAssetCredCacheGen++
	volcAssetCredCacheMu.Unlock()
}

// HasVolcAssetCredentialForChannel reports whether channelId has a stored
// VolcAssetCredential. When MemoryCacheEnabled is true it uses an in-memory
// cache loaded lazily via Pluck; when MemoryCacheEnabled is false it queries
// the primary database directly so multi-replica clusters without local cache
// never serve stale state. Any DB error returns (false, err) so callers fail closed.
func HasVolcAssetCredentialForChannel(channelId int) (bool, error) {
	db := DB
	if channelId <= 0 || db == nil {
		return false, nil
	}

	if !common.MemoryCacheEnabled {
		var ids []int64
		if err := db.Model(&VolcAssetCredential{}).Where("channel_id = ?", channelId).Limit(1).Pluck("id", &ids).Error; err != nil {
			return false, err
		}
		return len(ids) > 0, nil
	}

	for attempt := range 2 {
		volcAssetCredCacheMu.RLock()
		if volcAssetCredCacheLoaded && volcAssetCredCacheDB == db {
			_, ok := volcAssetCredChannelIDs[channelId]
			volcAssetCredCacheMu.RUnlock()
			return ok, nil
		}
		gen := volcAssetCredCacheGen
		volcAssetCredCacheMu.RUnlock()

		var channelIDs []int
		if err := db.Model(&VolcAssetCredential{}).Pluck("channel_id", &channelIDs).Error; err != nil {
			return false, err
		}
		set := make(map[int]struct{}, len(channelIDs))
		for _, id := range channelIDs {
			if id > 0 {
				set[id] = struct{}{}
			}
		}

		volcAssetCredCacheMu.Lock()
		if volcAssetCredCacheGen == gen && DB == db {
			volcAssetCredChannelIDs = set
			volcAssetCredCacheLoaded = true
			volcAssetCredCacheDB = db
			_, ok := volcAssetCredChannelIDs[channelId]
			volcAssetCredCacheMu.Unlock()
			return ok, nil
		}
		if volcAssetCredCacheLoaded && volcAssetCredCacheDB == db {
			_, ok := volcAssetCredChannelIDs[channelId]
			volcAssetCredCacheMu.Unlock()
			return ok, nil
		}
		volcAssetCredCacheMu.Unlock()
		if attempt == 1 {
			_, ok := set[channelId]
			return ok, nil
		}
	}
	return false, nil
}

// NormalizeVolcAssetBaseURLForCompare canonicalizes a VolcAsset base URL for
// equality checks (lowercased scheme/host, default :443/:80 stripped, trailing
// slashes trimmed) so secret-preservation checks treat equivalent URLs alike.
func NormalizeVolcAssetBaseURLForCompare(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return strings.TrimRight(trimmed, "/")
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Host)
	if h, port, splitErr := net.SplitHostPort(host); splitErr == nil {
		if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
			if strings.Contains(h, ":") {
				host = "[" + h + "]"
			} else {
				host = h
			}
		}
	}
	p := strings.TrimRight(parsed.Path, "/")
	return scheme + "://" + host + p
}

// VolcAssetCredential stores channel-scoped Volcengine/Ark control-plane AK/SK
// credentials in an isolated main-DB table, decoupled from channels.settings
// and relaykit DTOs.
type VolcAssetCredential struct {
	Id             int64  `json:"id" gorm:"primaryKey"`
	ChannelId      int    `json:"channel_id" gorm:"uniqueIndex;not null"`
	BaseURL        string `json:"base_url" gorm:"type:varchar(255);not null"`
	AccessKeyID    string `json:"access_key_id" gorm:"type:varchar(255);not null"`
	SecretKey      string `json:"-" gorm:"type:text;not null"`
	ProjectName    string `json:"project_name" gorm:"type:varchar(128)"`
	DefaultGroup   string `json:"default_group" gorm:"type:varchar(128)"`
	ProviderFlavor string `json:"provider_flavor" gorm:"type:varchar(32)"`
	UpdatedTime    int64  `json:"updated_time" gorm:"bigint"`
}

func (VolcAssetCredential) TableName() string {
	return "volc_asset_credentials"
}

// GetVolcAssetCredentialByChannelId reads a channel's VolcAsset credential from
// the primary database.
func GetVolcAssetCredentialByChannelId(channelId int) (*VolcAssetCredential, error) {
	if channelId <= 0 {
		return nil, ErrVolcAssetInvalidChannel
	}
	var cred VolcAssetCredential
	if err := DB.Where("channel_id = ?", channelId).First(&cred).Error; err != nil {
		return nil, err
	}
	return &cred, nil
}

// UpsertVolcAssetCredential creates or updates a channel's VolcAsset credential
// on the primary database. When updating an existing record, an empty SecretKey
// preserves the stored SecretKey only when normalized BaseURL and AccessKeyID
// are unchanged; changing either requires supplying a non-empty SecretKey.
func UpsertVolcAssetCredential(cred *VolcAssetCredential) (*VolcAssetCredential, error) {
	if cred == nil || cred.ChannelId <= 0 {
		return nil, ErrVolcAssetInvalidChannel
	}

	now := common.GetTimestamp()
	baseURL := strings.TrimSpace(cred.BaseURL)
	accessKeyID := strings.TrimSpace(cred.AccessKeyID)
	secretKey := strings.TrimSpace(cred.SecretKey)
	projectName := strings.TrimSpace(cred.ProjectName)
	defaultGroup := strings.TrimSpace(cred.DefaultGroup)
	providerFlavor := strings.ToLower(strings.TrimSpace(cred.ProviderFlavor))

	var saved VolcAssetCredential
	err := DB.Transaction(func(tx *gorm.DB) error {
		if secretKey != "" {
			// Insert-first avoids taking an InnoDB gap lock on an absent unique key
			// before INSERT, preventing concurrent first-insert deadlocks.
			row := VolcAssetCredential{
				ChannelId:      cred.ChannelId,
				BaseURL:        baseURL,
				AccessKeyID:    accessKeyID,
				SecretKey:      secretKey,
				ProjectName:    projectName,
				DefaultGroup:   defaultGroup,
				ProviderFlavor: providerFlavor,
				UpdatedTime:    now,
			}
			res := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "channel_id"}},
				DoNothing: true,
			}).Create(&row)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 1 && row.Id != 0 {
				saved = row
				return nil
			}
		}

		var existing VolcAssetCredential
		findErr := lockForUpdate(tx).Where("channel_id = ?", cred.ChannelId).First(&existing).Error
		if findErr != nil {
			if errors.Is(findErr, gorm.ErrRecordNotFound) && secretKey == "" {
				return ErrVolcAssetSecretKeyMissing
			}
			return findErr
		}

		effectiveSecret := secretKey
		if effectiveSecret == "" {
			if NormalizeVolcAssetBaseURLForCompare(baseURL) != NormalizeVolcAssetBaseURLForCompare(existing.BaseURL) ||
				accessKeyID != strings.TrimSpace(existing.AccessKeyID) {
				return ErrVolcAssetSecretRequiredOnChange
			}
			effectiveSecret = existing.SecretKey
		}
		if effectiveSecret == "" {
			return ErrVolcAssetSecretKeyMissing
		}

		updates := map[string]any{
			"base_url":        baseURL,
			"access_key_id":   accessKeyID,
			"secret_key":      effectiveSecret,
			"project_name":    projectName,
			"default_group":   defaultGroup,
			"provider_flavor": providerFlavor,
			"updated_time":    now,
		}
		if err := tx.Model(&VolcAssetCredential{}).Where("id = ?", existing.Id).Updates(updates).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", existing.Id).First(&saved).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	InvalidateVolcAssetCredentialCache()
	BumpSyncTopic(SyncTopicChannels)
	return &saved, nil
}

// DeleteVolcAssetCredentialByChannelId removes the credential bound to a single channel.
func DeleteVolcAssetCredentialByChannelId(channelId int) error {
	if channelId <= 0 {
		return nil
	}
	if err := DB.Where("channel_id = ?", channelId).Delete(&VolcAssetCredential{}).Error; err != nil {
		return err
	}
	InvalidateVolcAssetCredentialCache()
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

// DeleteVolcAssetCredentialsByChannelIds removes credentials bound to any of channelIds.
func DeleteVolcAssetCredentialsByChannelIds(channelIds []int) error {
	if len(channelIds) == 0 {
		return nil
	}
	for start := 0; start < len(channelIds); start += volcAssetBindingQueryBatchSize {
		end := min(start+volcAssetBindingQueryBatchSize, len(channelIds))
		if err := DB.Where("channel_id IN ?", channelIds[start:end]).Delete(&VolcAssetCredential{}).Error; err != nil {
			return err
		}
	}
	InvalidateVolcAssetCredentialCache()
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

// ListVolcAssetCredentialsByChannelIds loads credentials for the given channel IDs
// from the primary database.
func ListVolcAssetCredentialsByChannelIds(channelIds []int) ([]*VolcAssetCredential, error) {
	if len(channelIds) == 0 {
		return nil, nil
	}
	creds := make([]*VolcAssetCredential, 0, min(len(channelIds), volcAssetBindingQueryBatchSize))
	for start := 0; start < len(channelIds); start += volcAssetBindingQueryBatchSize {
		end := min(start+volcAssetBindingQueryBatchSize, len(channelIds))
		var batch []*VolcAssetCredential
		if err := DB.Where("channel_id IN ?", channelIds[start:end]).Find(&batch).Error; err != nil {
			return nil, err
		}
		creds = append(creds, batch...)
	}
	return creds, nil
}

// ListAllVolcAssetCredentials loads all configured VolcAsset credentials from
// the primary database.
func ListAllVolcAssetCredentials() ([]*VolcAssetCredential, error) {
	var creds []*VolcAssetCredential
	if err := DB.Order("id ASC").Find(&creds).Error; err != nil {
		return nil, err
	}
	return creds, nil
}

// IsVolcAssetDefaultGroup reports whether groupId is configured as the shared
// DefaultGroup on any channel's VolcAsset credential.
func IsVolcAssetDefaultGroup(groupId string) (bool, error) {
	groupId = strings.TrimSpace(groupId)
	if groupId == "" {
		return false, nil
	}
	var count int64
	if err := DB.Model(&VolcAssetCredential{}).Where("default_group = ?", groupId).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}
