package model

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	VolcAssetResourceTypeAsset   = "asset"
	VolcAssetResourceTypeGroup   = "group"
	VolcAssetResourceTypeSession = "session"

	VolcAssetBindingStatusDeleted  = "deleted"
	volcAssetBindingQueryBatchSize = 200
)

var (
	ErrVolcAssetChannelPresent    = errors.New("asset channel and credential still exist")
	ErrVolcAssetInvalidBinding    = errors.New("volc asset binding requires resource_type, resource_id, channel_id and user_id")
	ErrVolcAssetOwnershipConflict = errors.New("volc asset resource is already owned by another user")
)

// VolcAssetBinding tracks tenant ownership and channel affinity for Ark assets,
// asset groups, and liveness validation sessions. All reads and writes go
// directly to the primary DB to avoid read-replica lag right after creation.
type VolcAssetBinding struct {
	Id            int64  `json:"id" gorm:"primaryKey"`
	ResourceType  string `json:"resource_type" gorm:"type:varchar(16);not null;uniqueIndex:idx_volc_asset_res,priority:1;index:idx_volc_asset_user_type,priority:2"`
	ResourceId    string `json:"resource_id" gorm:"type:varchar(128);not null;uniqueIndex:idx_volc_asset_res,priority:2"`
	ChannelId     int    `json:"channel_id" gorm:"index;not null"`
	UserId        int    `json:"user_id" gorm:"index:idx_volc_asset_user_type,priority:1;not null"`
	TokenId       int    `json:"token_id" gorm:"index"`
	ParentGroupId string `json:"parent_group_id" gorm:"type:varchar(128);index"`
	Name          string `json:"name" gorm:"type:varchar(128)"`
	AssetType     string `json:"asset_type" gorm:"type:varchar(32)"`
	Status        string `json:"status" gorm:"type:varchar(32)"`
	CreatedTime   int64  `json:"created_time" gorm:"bigint"`
	UpdatedTime   int64  `json:"updated_time" gorm:"bigint"`
}

func (VolcAssetBinding) TableName() string {
	return "volc_asset_bindings"
}

// CreateVolcAssetBinding inserts an ownership record using cross-DB DoNothing
// conflict handling (never overwriting user_id) and reads back the stored row
// from the primary DB to verify ownership.
func CreateVolcAssetBinding(binding *VolcAssetBinding) (*VolcAssetBinding, error) {
	if binding == nil {
		return nil, ErrVolcAssetInvalidBinding
	}
	binding.ResourceType = strings.TrimSpace(binding.ResourceType)
	binding.ResourceId = strings.TrimSpace(binding.ResourceId)
	if binding.ResourceType == "" || binding.ResourceId == "" || binding.ChannelId <= 0 || binding.UserId <= 0 {
		return nil, ErrVolcAssetInvalidBinding
	}

	now := common.GetTimestamp()
	if binding.CreatedTime == 0 {
		binding.CreatedTime = now
	}
	binding.UpdatedTime = now

	if err := DB.Clauses(clause.OnConflict{DoNothing: true}).Create(binding).Error; err != nil {
		return nil, err
	}

	existing, err := GetVolcAssetBinding(binding.ResourceType, binding.ResourceId)
	if err != nil {
		return nil, err
	}
	if existing.UserId != binding.UserId {
		return nil, ErrVolcAssetOwnershipConflict
	}
	return existing, nil
}

// GetVolcAssetBinding fetches a single binding from the primary database.
func GetVolcAssetBinding(resourceType, resourceId string) (*VolcAssetBinding, error) {
	resourceType = strings.TrimSpace(resourceType)
	resourceId = strings.TrimSpace(resourceId)
	var binding VolcAssetBinding
	if err := DB.Where("resource_type = ? AND resource_id = ?", resourceType, resourceId).First(&binding).Error; err != nil {
		return nil, err
	}
	return &binding, nil
}

// GetVolcAssetBindingsByResourceIds loads bindings matching resourceType and any
// of resourceIds from the primary database, chunking IN clauses to stay safely
// within SQLite (<=999) and PostgreSQL (<=65535) bind-parameter limits.
func GetVolcAssetBindingsByResourceIds(resourceType string, resourceIds []string) ([]*VolcAssetBinding, error) {
	resourceType = strings.TrimSpace(resourceType)
	if resourceType == "" || len(resourceIds) == 0 {
		return nil, nil
	}
	bindings := make([]*VolcAssetBinding, 0, min(len(resourceIds), volcAssetBindingQueryBatchSize))
	for start := 0; start < len(resourceIds); start += volcAssetBindingQueryBatchSize {
		end := min(start+volcAssetBindingQueryBatchSize, len(resourceIds))
		var batch []*VolcAssetBinding
		if err := DB.Where("resource_type = ? AND resource_id IN ?", resourceType, resourceIds[start:end]).Find(&batch).Error; err != nil {
			return nil, err
		}
		bindings = append(bindings, batch...)
	}
	return bindings, nil
}

// ListVolcAssetBindingsByUser returns paginated bindings owned by userId from
// the primary database for tenant-isolated local ListAssets / ListAssetGroups.
func ListVolcAssetBindingsByUser(
	userId int,
	resourceType string,
	channelId int,
	parentGroupId string,
	pageNumber int,
	pageSize int,
) ([]*VolcAssetBinding, int64, error) {
	if pageNumber < 1 {
		pageNumber = 1
	}
	if pageSize <= 0 {
		pageSize = 50
	} else if pageSize > 200 {
		pageSize = 200
	}

	query := DB.Model(&VolcAssetBinding{}).
		Where("user_id = ? AND resource_type = ? AND status <> ?", userId, strings.TrimSpace(resourceType), VolcAssetBindingStatusDeleted)
	if channelId > 0 {
		query = query.Where("channel_id = ?", channelId)
	}
	if parentGroupId = strings.TrimSpace(parentGroupId); parentGroupId != "" {
		query = query.Where("parent_group_id = ?", parentGroupId)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []*VolcAssetBinding{}, 0, nil
	}

	var items []*VolcAssetBinding
	offset := (pageNumber - 1) * pageSize
	if err := query.Order("id DESC").Offset(offset).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// UpdateVolcAssetBindingStatus updates the status of a user-owned binding on the primary DB.
func UpdateVolcAssetBindingStatus(resourceType, resourceId string, userId int, status string) error {
	return DB.Model(&VolcAssetBinding{}).
		Where("resource_type = ? AND resource_id = ? AND user_id = ?", strings.TrimSpace(resourceType), strings.TrimSpace(resourceId), userId).
		Updates(map[string]any{
			"status":       strings.TrimSpace(status),
			"updated_time": common.GetTimestamp(),
		}).Error
}

// UpdateVolcAssetBindingMetadata updates mutable metadata fields of a user-owned
// binding on the primary DB.
func UpdateVolcAssetBindingMetadata(resourceType, resourceId string, userId int, updates map[string]any) error {
	if len(updates) == 0 {
		return nil
	}
	fields := make(map[string]any, len(updates)+1)
	for k, v := range updates {
		switch k {
		case "name", "status", "parent_group_id", "asset_type":
			fields[k] = v
		}
	}
	if len(fields) == 0 {
		return nil
	}
	fields["updated_time"] = common.GetTimestamp()
	return DB.Model(&VolcAssetBinding{}).
		Where("resource_type = ? AND resource_id = ? AND user_id = ?", strings.TrimSpace(resourceType), strings.TrimSpace(resourceId), userId).
		Updates(fields).Error
}

// DeleteOwnedVolcAsset removes the exact binding authorized by the caller. A
// delayed upstream response must not delete a replacement with the same ID.
func DeleteOwnedVolcAsset(binding *VolcAssetBinding, orphanOnly bool) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if orphanOnly {
			var channel Channel
			err := lockForUpdate(tx).Select("id").First(&channel, binding.ChannelId).Error
			if err == nil {
				var credential VolcAssetCredential
				err = lockForUpdate(tx).Select("id").Where("channel_id = ?", binding.ChannelId).First(&credential).Error
				if err == nil {
					return ErrVolcAssetChannelPresent
				}
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		query := tx.Where("id = ? AND resource_type = ? AND resource_id = ? AND user_id = ? AND channel_id = ?",
			binding.Id, binding.ResourceType, binding.ResourceId, binding.UserId, binding.ChannelId)
		if binding.TokenId == 0 {
			query = query.Where("(token_id = 0 OR token_id IS NULL)")
		} else {
			query = query.Where("token_id = ?", binding.TokenId)
		}
		res := query.Delete(&VolcAssetBinding{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrVolcAssetOwnershipConflict
		}
		if binding.ResourceType != VolcAssetResourceTypeGroup {
			return nil
		}
		return tx.Where("resource_type = ? AND parent_group_id = ? AND user_id = ? AND channel_id = ?", VolcAssetResourceTypeAsset, binding.ResourceId, binding.UserId, binding.ChannelId).Delete(&VolcAssetBinding{}).Error
	})
}

// DeleteVolcAssetBindingsByChannelId removes all bindings associated with a single channel.
func DeleteVolcAssetBindingsByChannelId(channelId int) error {
	if channelId <= 0 {
		return nil
	}
	return DB.Where("channel_id = ?", channelId).Delete(&VolcAssetBinding{}).Error
}

// DeleteVolcAssetBindingsByChannelIds removes all bindings associated with any of channelIds.
func DeleteVolcAssetBindingsByChannelIds(channelIds []int) error {
	if len(channelIds) == 0 {
		return nil
	}
	for start := 0; start < len(channelIds); start += volcAssetBindingQueryBatchSize {
		end := min(start+volcAssetBindingQueryBatchSize, len(channelIds))
		if err := DB.Where("channel_id IN ?", channelIds[start:end]).Delete(&VolcAssetBinding{}).Error; err != nil {
			return err
		}
	}
	return nil
}
