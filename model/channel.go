package model

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"
)

const (
	ChannelCostMultiplierMin = 0.001
	ChannelCostMultiplierMax = 10000.0
)

type Channel struct {
	Id                 int     `json:"id"`
	Type               int     `json:"type" gorm:"default:0"`
	Key                string  `json:"key" gorm:"not null"`
	OpenAIOrganization *string `json:"openai_organization"`
	TestModel          *string `json:"test_model"`
	Status             int     `json:"status" gorm:"default:1"`
	Name               string  `json:"name" gorm:"index"`
	Weight             *uint   `json:"weight" gorm:"default:0"`
	CreatedTime        int64   `json:"created_time" gorm:"bigint"`
	TestTime           int64   `json:"test_time" gorm:"bigint"`
	ResponseTime       int     `json:"response_time"` // in milliseconds
	BaseURL            *string `json:"base_url" gorm:"column:base_url;type:text"`
	Other              string  `json:"other"`
	Balance            float64 `json:"balance"` // in USD
	BalanceUpdatedTime int64   `json:"balance_updated_time" gorm:"bigint"`
	Models             string  `json:"models"`
	Group              string  `json:"group" gorm:"type:text"`
	UsedQuota          int64   `json:"used_quota" gorm:"bigint;default:0"`
	ModelMapping       *string `json:"model_mapping" gorm:"type:text"`
	//MaxInputTokens     *int    `json:"max_input_tokens" gorm:"default:0"`
	StatusCodeMapping *string `json:"status_code_mapping" gorm:"type:varchar(1024);default:''"`
	Priority          *int64  `json:"priority" gorm:"bigint;default:0"`
	AutoBan           *int    `json:"auto_ban" gorm:"default:1"`
	OtherInfo         string  `json:"other_info"`
	Tag               *string `json:"tag" gorm:"index"`
	Setting           *string `json:"setting" gorm:"type:text"` // 渠道额外设置
	ParamOverride     *string `json:"param_override" gorm:"type:text"`
	HeaderOverride    *string `json:"header_override" gorm:"type:text"`
	Remark            *string `json:"remark" gorm:"type:varchar(255)" validate:"max=255"`
	// add after v0.8.5
	ChannelInfo ChannelInfo `json:"channel_info" gorm:"type:json"`

	OtherSettings string `json:"settings" gorm:"column:settings"` // 其他设置，存储azure版本等不需要检索的信息，详见dto.ChannelOtherSettings

	// FieldBaseline is the value the editor last read for a field it is changing.
	// ClearOther writes an explicit empty other. Neither is a column.
	FieldBaseline *ChannelFieldBaseline `json:"-" gorm:"-"`
	ClearOther    bool                  `json:"-" gorm:"-"`

	// cache info
	Keys []string `json:"-" gorm:"-"`
	// BalanceDetail is the last balance query in channel responses; see
	// GetBalanceDetail.
	BalanceDetail *ChannelBalanceDetail `json:"balance_detail,omitempty" gorm:"-"`
}

const ChannelStatusReasonAllKeysDisabled = "All keys are disabled"

// ChannelFieldConflictMessage is the fixed console sentence for a stale channel edit.
const ChannelFieldConflictMessage = "This channel changed while you were editing. Refresh and try again."

// ChannelFieldBaseline is the value the editor last read for a field it is changing.
// A nil member means the editor is not changing that field.
type ChannelFieldBaseline struct {
	Models             *string `json:"models"`
	Group              *string `json:"group"`
	ModelMapping       *string `json:"model_mapping"`
	BaseURL            *string `json:"base_url"`
	ParamOverride      *string `json:"param_override"`
	Settings           *string `json:"settings"`
	Setting            *string `json:"setting"`
	Name               *string `json:"name"`
	Type               *string `json:"type"`
	AutoBan            *string `json:"auto_ban"`
	HeaderOverride     *string `json:"header_override"`
	StatusCodeMapping  *string `json:"status_code_mapping"`
	Tag                *string `json:"tag"`
	Remark             *string `json:"remark"`
	TestModel          *string `json:"test_model"`
	OpenAIOrganization *string `json:"openai_organization"`
	Other              *string `json:"other"`
}

// ChannelFieldConflict names fields that changed after the editor read them.
type ChannelFieldConflict struct {
	Fields []string
}

func (e *ChannelFieldConflict) Error() string {
	return ChannelFieldConflictMessage
}

type ChannelInfo struct {
	IsMultiKey             bool                  `json:"is_multi_key"`                        // 是否多Key模式
	MultiKeySize           int                   `json:"multi_key_size"`                      // 多Key模式下的Key数量
	MultiKeyStatusList     map[int]int           `json:"multi_key_status_list"`               // key状态列表，key index -> status
	MultiKeyDisabledReason map[int]string        `json:"multi_key_disabled_reason,omitempty"` // key禁用原因列表，key index -> reason
	MultiKeyDisabledTime   map[int]int64         `json:"multi_key_disabled_time,omitempty"`   // key禁用时间列表，key index -> time
	MultiKeyPollingIndex   int                   `json:"multi_key_polling_index"`             // 多Key模式下轮询的key索引
	MultiKeyMode           constant.MultiKeyMode `json:"multi_key_mode"`
}

type ChannelSortOptions struct {
	SortBy    string
	SortOrder string
	IDSort    bool
}

var channelSortColumns = map[string]string{
	"id":            "id",
	"name":          "name",
	"priority":      "priority",
	"balance":       "balance",
	"response_time": "response_time",
	"test_time":     "test_time",
}

func NewChannelSortOptions(sortBy string, sortOrder string, idSort bool) ChannelSortOptions {
	normalizedSortBy := strings.ToLower(strings.TrimSpace(sortBy))
	normalizedSortOrder := strings.ToLower(strings.TrimSpace(sortOrder))
	if _, ok := channelSortColumns[normalizedSortBy]; !ok {
		normalizedSortBy = ""
		normalizedSortOrder = ""
	} else if normalizedSortOrder != "asc" {
		normalizedSortOrder = "desc"
	}

	return ChannelSortOptions{
		SortBy:    normalizedSortBy,
		SortOrder: normalizedSortOrder,
		IDSort:    idSort,
	}
}

func (options ChannelSortOptions) Apply(query *gorm.DB) *gorm.DB {
	if columnName, ok := channelSortColumns[options.SortBy]; ok {
		column := clause.Column{Name: columnName}
		if columnName == "priority" {
			// Routing treats a missing priority as zero on every database.
			column = clause.Column{Name: "COALESCE(priority, 0)", Raw: true}
		}
		return query.Order(clause.OrderByColumn{
			Column: column,
			Desc:   options.SortOrder != "asc",
		}).Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}, Desc: true})
	}
	if options.IDSort {
		return query.Order(clause.OrderByColumn{
			Column: clause.Column{Name: "id"},
			Desc:   true,
		})
	}
	return query.Order(clause.OrderByColumn{
		Column: clause.Column{Name: "COALESCE(priority, 0)", Raw: true},
		Desc:   true,
	}).Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}, Desc: true})
}

func resolveChannelSortOptions(idSort bool, sortOptions []ChannelSortOptions) ChannelSortOptions {
	if len(sortOptions) == 0 {
		return NewChannelSortOptions("", "", idSort)
	}
	options := sortOptions[0]
	options.IDSort = options.IDSort || idSort
	return options
}

func NormalizeChannelGroupFilter(group string) string {
	group = strings.TrimSpace(group)
	if group == "" || strings.EqualFold(group, "all") || strings.EqualFold(group, "null") {
		return ""
	}
	return group
}

func channelGroupFilterPattern(group string) string {
	group = strings.NewReplacer(
		"!", "!!",
		"%", "!%",
		"_", "!_",
	).Replace(group)
	return "%," + group + ",%"
}

func ApplyChannelGroupFilter(query *gorm.DB, group string) *gorm.DB {
	group = NormalizeChannelGroupFilter(group)
	if group == "" {
		return query
	}
	// Let the active GORM dialect quote the reserved column name.
	condition := `(',' || ? || ',') LIKE ? ESCAPE '!'`
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		condition = `CONCAT(',', ?, ',') LIKE ? ESCAPE '!'`
	}
	return query.Where(condition, clause.Column{Name: "group"}, channelGroupFilterPattern(group))
}

// Value implements driver.Valuer interface
// 必须返回 string 而非 []byte:PG simple protocol 下 []byte 参数按 bytea
// 编码,写 json 列会触发 SQLSTATE 22P02。
func (c ChannelInfo) Value() (driver.Value, error) {
	b, err := common.Marshal(&c)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan implements sql.Scanner interface
func (c *ChannelInfo) Scan(value any) error {
	return common.Unmarshal(jsonScanBytes(value), c)
}

func (channel *Channel) GetKeys() []string {
	if channel.Key == "" {
		return []string{}
	}
	if len(channel.Keys) > 0 {
		return channel.Keys
	}
	trimmed := strings.TrimSpace(channel.Key)
	// If the key starts with '[', try to parse it as a JSON array (e.g., for Vertex AI scenarios)
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if err := common.Unmarshal([]byte(trimmed), &arr); err == nil {
			res := make([]string, len(arr))
			for i, v := range arr {
				res[i] = string(v)
			}
			return res
		}
	}
	// Otherwise, fall back to splitting by newline
	keys := strings.Split(strings.Trim(channel.Key, "\n"), "\n")
	return keys
}

func (channel *Channel) GetNextEnabledKey() (string, int, *types.NewAPIError) {
	// An unsaved preview or a keyless placeholder has no shared cursor.
	if channel.Id <= 0 || (channel.Status == common.ChannelStatusUnknown && channel.Key == "") {
		return channel.nextEnabledKey()
	}
	if channel.ChannelInfo.IsMultiKey {
		lock := GetChannelPollingLock(channel.Id)
		lock.Lock()
		defer lock.Unlock()
	}

	if !common.MemoryCacheEnabled && channel.ChannelInfo.IsMultiKey && channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
		if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			lock := sqliteChannelKeyLock(channel.Id)
			lock.Lock()
			defer lock.Unlock()
		}
		var key string
		var index int
		var keyErr *types.NewAPIError
		// The cursor shares a JSON column with disabled key state. Read and
		// advance the current row under the same lock as status writers.
		err := DB.Transaction(func(tx *gorm.DB) error {
			var current Channel
			if err := lockForUpdate(tx).Where("id = ?", channel.Id).First(&current).Error; err != nil {
				return err
			}
			if !channel.sameRelayRoute(&current) {
				return ErrChannelKeyChanged
			}
			current.Keys = current.GetKeys()
			key, index, keyErr = current.nextEnabledKey()
			if keyErr != nil {
				return nil
			}
			current.ChannelInfo.MultiKeyPollingIndex = (index + 1) % len(current.Keys)
			return tx.Model(&current).Update("channel_info", current.ChannelInfo).Error
		})
		if err != nil {
			return "", 0, types.NewError(errors.New("channel key selection failed"), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
		}
		return key, index, keyErr
	}

	current, err := ChannelForRelay(channel.Id)
	if err != nil || !channel.sameRelayRoute(current) {
		return "", 0, types.NewError(errors.New("channel authorization changed"), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	key, index, keyErr := current.nextEnabledKey()
	if keyErr != nil || !current.ChannelInfo.IsMultiKey || current.ChannelInfo.MultiKeyMode != constant.MultiKeyModePolling {
		return key, index, keyErr
	}
	// Publish an immutable snapshot, without treating a cursor movement as
	// a routing change. A full reload preserves this cursor under the same lock.
	channelSyncLock.RWMutex.Lock()
	defer channelSyncLock.RWMutex.Unlock()
	live := channelsIDM[channel.Id]
	if !current.sameRelayAuthorization(live) {
		return "", 0, types.NewError(errors.New("channel authorization changed"), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	updated := *live
	updated.ChannelInfo.MultiKeyPollingIndex = (index + 1) % len(current.GetKeys())
	channelsIDM[channel.Id] = &updated
	return key, index, nil
}

func (channel *Channel) keyEnabled(index int) bool {
	status, ok := channel.ChannelInfo.MultiKeyStatusList[index]
	return !channel.ChannelInfo.IsMultiKey || !ok || status == common.ChannelStatusEnabled
}

func (channel *Channel) nextEnabledKey() (string, int, *types.NewAPIError) {
	if !channel.ChannelInfo.IsMultiKey {
		return channel.Key, 0, nil
	}
	keys := channel.GetKeys()
	if len(keys) == 0 {
		return "", 0, types.NewError(errors.New("no keys available"), types.ErrorCodeChannelNoAvailableKey)
	}
	start := 0
	if channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling && channel.ChannelInfo.MultiKeyPollingIndex >= 0 && channel.ChannelInfo.MultiKeyPollingIndex < len(keys) {
		start = channel.ChannelInfo.MultiKeyPollingIndex
	}
	var enabled []int
	for i := range keys {
		index := (start + i) % len(keys)
		if !channel.keyEnabled(index) {
			continue
		}
		if channel.ChannelInfo.MultiKeyMode != constant.MultiKeyModeRandom {
			return keys[index], index, nil
		}
		enabled = append(enabled, index)
	}
	if len(enabled) == 0 {
		return "", 0, types.NewError(errors.New("no enabled keys"), types.ErrorCodeChannelNoAvailableKey)
	}
	index := enabled[rand.Intn(len(enabled))]
	return keys[index], index, nil
}

func splitCSVTrimmed(value string) []string {
	if value == "" {
		return []string{}
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func (channel *Channel) GetModels() []string {
	return splitCSVTrimmed(channel.Models)
}

func (channel *Channel) GetGroups() []string {
	return splitCSVTrimmed(channel.Group)
}

func (channel *Channel) normalizeRoutingLists() {
	channel.Models = strings.Join(channel.GetModels(), ",")
	channel.Group = strings.Join(channel.GetGroups(), ",")
}

func (channel *Channel) defaultEmptyGroup() {
	if channel.Group == "" {
		channel.Group = "default"
	}
}

func (channel *Channel) GetOtherInfo() map[string]any {
	otherInfo := make(map[string]any)
	if channel.OtherInfo != "" {
		err := common.Unmarshal([]byte(channel.OtherInfo), &otherInfo)
		if err != nil {
			common.SysLog(common.LogText("failed to unmarshal other info: channel_id=%d, tag=%s, name=%s, error=%v", channel.Id, channel.GetTag(), channel.Name, err))
		}
	}
	return otherInfo
}

func (channel *Channel) SetOtherInfo(otherInfo map[string]any) {
	otherInfoBytes, err := common.Marshal(otherInfo)
	if err != nil {
		common.SysLog(common.LogText("failed to marshal other info: channel_id=%d, tag=%s, name=%s, error=%v", channel.Id, channel.GetTag(), channel.Name, err))
		return
	}
	channel.OtherInfo = string(otherInfoBytes)
}

func (channel *Channel) GetTag() string {
	if channel.Tag == nil {
		return ""
	}
	return *channel.Tag
}

func (channel *Channel) SetTag(tag string) {
	channel.Tag = &tag
}

func (channel *Channel) GetAutoBan() bool {
	if channel.AutoBan == nil {
		return false
	}
	return *channel.AutoBan == 1
}

// ErrChannelOtherInfoBusy reports a channel whose other_info other writers
// kept changing through every attempt of UpdateChannelOtherInfo.
var ErrChannelOtherInfoBusy = errors.New("channel other_info kept changing during the update")

const channelOtherInfoAttempts = 5

// UpdateChannelOtherInfo runs update on the stored channel and writes the
// other_info it leaves, with the columns update returns, only while the
// stored other_info is still the one read. When another writer, on any node,
// changed it in between, the channel is read again and update runs on that,
// so neither change is lost: update may run more than once and must not wait
// on the network. It returns nil to write nothing, and written reports a
// write. Only the returned columns and other_info are written, so a stale
// read never puts back the key, counters or settings. On SQLite, which serves
// one node, the channel's key lock also keeps the locked updates of this
// process out.
func UpdateChannelOtherInfo(channelID int, update func(channel *Channel) (map[string]any, error)) (written bool, err error) {
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		lock := sqliteChannelKeyLock(channelID)
		lock.Lock()
		defer lock.Unlock()
	}
	for range channelOtherInfoAttempts {
		var channel Channel
		if err := DB.First(&channel, "id = ?", channelID).Error; err != nil {
			return false, err
		}
		read, previousStatus := channel.OtherInfo, channel.Status
		updates, err := update(&channel)
		if err != nil || updates == nil {
			return false, err
		}
		updates["other_info"] = channel.OtherInfo
		query := DB.Where("id = ?", channelID)
		if read == "" {
			query = query.Where("(other_info IS NULL OR other_info = ?)", "")
		} else {
			query = query.Where("other_info = ?", read)
		}
		if status, ok := updates["status"].(int); ok {
			// Keep the optimistic read outside the transaction. A stale writer
			// must retry both the status change and its routing permissions.
			err := DB.Transaction(func(tx *gorm.DB) error {
				result := tx.Model(&Channel{}).Where(query).Where("status = ?", previousStatus).Updates(updates)
				if result.Error != nil || result.RowsAffected == 0 {
					return result.Error
				}
				written = true
				return updateAbilityStatus(tx, channelID, status == common.ChannelStatusEnabled)
			})
			if err != nil || written {
				return err == nil && written, err
			}
			continue
		}
		result := query.Model(&Channel{}).Updates(updates)
		if result.Error != nil {
			return false, result.Error
		}
		if result.RowsAffected > 0 {
			return true, nil
		}
		// MySQL counts changed rows only: when other_info is still the one
		// read, the row matched and already held every value written.
		if common.UsingMainDatabase(common.DatabaseTypeMySQL) && channel.OtherInfo == read {
			var stored Channel
			if err := DB.Select("other_info").First(&stored, "id = ?", channelID).Error; err != nil {
				return false, err
			}
			if stored.OtherInfo == read {
				return true, nil
			}
		}
	}
	return false, ErrChannelOtherInfoBusy
}

func GetAllChannels(startIdx int, num int, selectAll bool, idSort bool, sortOptions ...ChannelSortOptions) ([]*Channel, error) {
	var channels []*Channel
	var err error
	order := resolveChannelSortOptions(idSort, sortOptions)
	if selectAll {
		err = order.Apply(DB).Find(&channels).Error
	} else {
		err = order.Apply(DB).Limit(num).Offset(startIdx).Omit("key").Find(&channels).Error
	}
	return channels, err
}

func GetChannelsByTag(tag string, idSort bool, selectAll bool, sortOptions ...ChannelSortOptions) ([]*Channel, error) {
	var channels []*Channel
	order := resolveChannelSortOptions(idSort, sortOptions)
	query := order.Apply(DB.Where("tag = ?", tag))
	if !selectAll {
		query = query.Omit("key")
	}
	err := query.Find(&channels).Error
	return channels, err
}

func ApplyChannelSearchFilter(query *gorm.DB, keyword, model string, tagMode bool) *gorm.DB {
	baseURLCol := "`base_url`"
	tagCol := "`tag`"
	modelsCol := "`models`"
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		baseURLCol = `"base_url"`
		tagCol = `"tag"`
		modelsCol = `"models"`
	}
	escapeLike := func(s string) string {
		s = strings.ReplaceAll(s, "!", "!!")
		s = strings.ReplaceAll(s, "%", "!%")
		s = strings.ReplaceAll(s, "_", "!_")
		return s
	}
	escapedKeyword := "%" + escapeLike(keyword) + "%"
	escapedModel := "%" + escapeLike(model) + "%"
	condition := "(id = ? OR name LIKE ? ESCAPE '!' OR " + tagCol + " LIKE ? ESCAPE '!' OR " + baseURLCol + " LIKE ? ESCAPE '!') AND " + modelsCol + " LIKE ? ESCAPE '!'"
	// A credential may be pasted here by mistake. Keep free text out of SQL logs
	// and never match against the stored channel key.
	matches := query.Session(&gorm.Session{Logger: gormlogger.Discard}).
		Where(condition, common.String2Int(keyword), escapedKeyword, escapedKeyword, escapedKeyword, escapedModel)
	if !tagMode {
		return matches
	}
	// A keyword or model match selects the tag, including its other channels in this group.
	return query.Session(&gorm.Session{Logger: gormlogger.Discard}).
		Where(tagCol+" IN (?)", matches.Select(tagCol).Where(tagCol+" IS NOT NULL AND "+tagCol+" != ''"))
}

func SearchChannels(keyword string, group string, model string, idSort bool, sortOptions ...ChannelSortOptions) ([]*Channel, error) {
	var channels []*Channel
	order := resolveChannelSortOptions(idSort, sortOptions)
	baseQuery := ApplyChannelGroupFilter(DB.Session(&gorm.Session{Logger: gormlogger.Discard}).Model(&Channel{}).Omit("key"), group)
	baseQuery = ApplyChannelSearchFilter(baseQuery, keyword, model, false)
	if err := order.Apply(baseQuery).Find(&channels).Error; err != nil {
		return nil, err
	}
	return channels, nil
}

// GetChannelById loads a channel directly from the database, bypassing the
// in-memory channel cache.
//
// WARNING: do NOT call this on request hot paths (middleware, distribution,
// relay submit/retry, polling). Every call is a synchronous DB query and will
// not see cache-only state. Use CacheGetChannel instead: it serves from the
// in-memory cache and falls back to this function automatically when
// MemoryCacheEnabled is false. Direct use is appropriate only where fresh DB
// state is required, e.g. admin CRUD, channel testing, or cache (re)building.
func GetChannelById(id int, selectAll bool) (*Channel, error) {
	channel := &Channel{Id: id}
	var err error = nil
	if selectAll {
		err = DB.First(channel, "id = ?", id).Error
	} else {
		err = DB.Omit("key").First(channel, "id = ?", id).Error
	}
	if err != nil {
		return nil, err
	}
	return channel, nil
}

func BatchInsertChannels(channels []Channel) error {
	if len(channels) == 0 {
		return nil
	}
	for i := range channels {
		if err := ValidateChannelRouting(channels[i].Priority, channels[i].Weight, nil); err != nil {
			return err
		}
		channels[i].normalizeRoutingLists()
		channels[i].defaultEmptyGroup()
	}
	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
	}()

	// Keep each chunk backed by channels so generated IDs reach the caller.
	for chunk := range slices.Chunk(channels, 50) {
		if err := tx.Create(&chunk).Error; err != nil {
			tx.Rollback()
			return err
		}
		for _, channel_ := range chunk {
			if err := channel_.AddAbilities(tx); err != nil {
				tx.Rollback()
				return err
			}
		}
	}
	if err := tx.Commit().Error; err != nil {
		return err
	}
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

func BatchDeleteChannels(ids []int) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	hasCredTable := DB.Migrator().HasTable(&VolcAssetCredential{})
	hasBindingTable := DB.Migrator().HasTable(&VolcAssetBinding{})

	var deletedCount int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		for _, chunk := range lo.Chunk(ids, 200) {
			result := tx.Where("id IN ?", chunk).Delete(&Channel{})
			if result.Error != nil {
				return result.Error
			}
			deletedCount += result.RowsAffected
			if err := tx.Where("channel_id IN ?", chunk).Delete(&Ability{}).Error; err != nil {
				return err
			}
			if hasCredTable {
				if err := tx.Where("channel_id IN ?", chunk).Delete(&VolcAssetCredential{}).Error; err != nil {
					return err
				}
			}
			if hasBindingTable {
				if err := tx.Where("channel_id IN ?", chunk).Delete(&VolcAssetBinding{}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	evictDeletedChannels(ids)
	InvalidateVolcAssetCredentialCache()
	BumpSyncTopic(SyncTopicChannels)
	return deletedCount, nil
}

func (channel *Channel) GetPriority() int64 {
	if channel.Priority == nil {
		return 0
	}
	return *channel.Priority
}

func (channel *Channel) GetWeight() int {
	if channel.Weight == nil {
		return 0
	}
	return int(*channel.Weight)
}

func (channel *Channel) GetBaseURL() string {
	url := ""
	if channel.BaseURL != nil {
		url = *channel.BaseURL
	}
	if url == "" {
		url = constant.GetChannelBaseURL(channel.Type)
	}
	return normalizeChannelRelayBaseURL(channel.Type, rewriteRetiredChannelBaseURL(channel.Type, url))
}

// normalizeChannelRelayBaseURL drops a provider path suffix that adaptors and
// model discovery append again. Operators commonly paste the OpenAI-compatible
// or vendor documentation URL, which already includes that suffix.
func normalizeChannelRelayBaseURL(channelType int, raw string) string {
	switch channelType {
	case constant.ChannelTypeCustom, constant.ChannelTypeXunfei, constant.ChannelTypeAws:
		return raw
	}

	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return trimmed
	}
	if _, special := constant.ChannelSpecialBases[trimmed]; special {
		return trimmed
	}
	if planKey := specialPlanKeyForBaseURL(trimmed); planKey != "" {
		return planKey
	}

	switch channelType {
	case constant.ChannelTypeAli:
		if index := strings.Index(trimmed, "/api/v1/services/aigc/"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/services/rerank/text-rerank/text-rerank")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode/v1/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode/v1/completions")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/apps/anthropic/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/apps/anthropic/v1")
		trimmed = strings.TrimSuffix(trimmed, "/apps/anthropic")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode/v1")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode")
		return strings.TrimSuffix(trimmed, "/api/v1")
	case constant.ChannelTypeZhipu:
		if index := strings.Index(trimmed, "/api/paas/v3"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeZhipu_v4:
		trimmed = strings.TrimSuffix(trimmed, "/api/paas/v4/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/api/paas/v4/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/api/paas/v4/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/api/paas/v4/models")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/api/anthropic/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/api/anthropic/v1")
		trimmed = strings.TrimSuffix(trimmed, "/api/anthropic")
		return strings.TrimSuffix(trimmed, "/api/paas/v4")
	case constant.ChannelTypeMiniMax:
		trimmed = strings.TrimSuffix(trimmed, "/v1/text/chatcompletion_v2")
		trimmed = strings.TrimSuffix(trimmed, "/v1/image_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v1/t2a_v2")
		trimmed = strings.TrimSuffix(trimmed, "/v1/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v1/query/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v2/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v2/query/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		if index := strings.Index(trimmed, "/v1/query/video_generation/"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v2/query/video_generation/"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/tasks/"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/files/retrieve"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/anthropic/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic/v1")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic")
		trimmed = strings.TrimSuffix(trimmed, "/v2")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeDeepSeek:
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/v1/tools/search")
		trimmed = strings.TrimSuffix(trimmed, "/v1/tools/fetch")
		trimmed = strings.TrimSuffix(trimmed, "/beta/completions")
		trimmed = strings.TrimSuffix(trimmed, "/responses")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic/v1")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic")
		trimmed = strings.TrimSuffix(trimmed, "/beta")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeMoonshot:
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/v1/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic/v1")
		trimmed = strings.TrimSuffix(trimmed, "/anthropic")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeOllama:
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses/compact")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/api/chat")
		trimmed = strings.TrimSuffix(trimmed, "/api/embed")
		trimmed = strings.TrimSuffix(trimmed, "/api/generate")
		trimmed = strings.TrimSuffix(trimmed, "/api/tags")
		trimmed = strings.TrimSuffix(trimmed, "/api/pull")
		trimmed = strings.TrimSuffix(trimmed, "/api/delete")
		trimmed = strings.TrimSuffix(trimmed, "/api/version")
		trimmed = strings.TrimSuffix(trimmed, "/v1/messages")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeDify:
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat-messages")
		trimmed = strings.TrimSuffix(trimmed, "/v1/completion-messages")
		trimmed = strings.TrimSuffix(trimmed, "/v1/workflows/run")
		trimmed = strings.TrimSuffix(trimmed, "/v1/files/upload")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeCodex:
		trimmed = strings.TrimSuffix(trimmed, "/backend-api/codex/responses/compact")
		trimmed = strings.TrimSuffix(trimmed, "/backend-api/codex/responses")
		trimmed = strings.TrimSuffix(trimmed, "/backend-api/codex/alpha/search")
		trimmed = strings.TrimSuffix(trimmed, "/backend-api/codex/models")
		return strings.TrimSuffix(trimmed, "/backend-api/codex")
	case constant.ChannelTypeReplicate:
		if index := strings.Index(trimmed, "/v1/models/"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1/predictions")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeFastGPT:
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v2")
		if strings.HasSuffix(trimmed, "/api/v1") {
			trimmed = strings.TrimSuffix(trimmed, "/v1")
		}
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeBaidu:
		if index := strings.Index(trimmed, "/rpc/2.0"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeVolcEngine, constant.ChannelTypeDoubaoVideo:
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/bots/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/responses")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3/models")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/speech")
		if index := strings.Index(trimmed, "/api/v3/contents/generations/tasks"); index > 0 {
			return trimmed[:index]
		}
		return strings.TrimSuffix(trimmed, "/api/v3")
	case constant.ChannelTypeBaiduV2:
		trimmed = strings.TrimSuffix(trimmed, "/v2/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v2/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/v2/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v2/images/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v2/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/v2/models")
		return strings.TrimSuffix(trimmed, "/v2")
	case constant.ChannelTypeGemini:
		if index := strings.Index(trimmed, "/v1beta/models"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/models"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1beta/openai/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1beta/openai/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/v1beta/models")
		trimmed = strings.TrimSuffix(trimmed, "/v1beta/openai")
		trimmed = strings.TrimSuffix(trimmed, "/openai")
		trimmed = strings.TrimSuffix(trimmed, "/v1beta")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeCoze:
		trimmed = strings.TrimSuffix(trimmed, "/v3/chat")
		return strings.TrimSuffix(trimmed, "/v3")
	case constant.ChannelTypeOpenRouter:
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/completions")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1")
		trimmed = strings.TrimSuffix(trimmed, "/v1")
		if trimmed == "https://openrouter.ai" || trimmed == "http://openrouter.ai" {
			return trimmed + "/api"
		}
		return trimmed
	case constant.ChannelCloudflare:
		if index := strings.Index(trimmed, "/client/v4"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeCohere:
		trimmed = strings.TrimSuffix(trimmed, "/v2/chat")
		trimmed = strings.TrimSuffix(trimmed, "/v1/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/v2")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeAzure:
		if index := strings.Index(trimmed, "/openai/"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeVertexAi:
		if index := strings.Index(trimmed, "/v1/projects/"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta1/projects/"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/publishers/"); index > 0 {
			return trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta1/publishers/"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1beta1")
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeKling:
		if index := strings.Index(trimmed, "/v1/videos/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/text-to-video/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/image-to-video/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/omni-video/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/kling/"); index > 0 {
			return trimmed[:index]
		}
		return strings.TrimSuffix(trimmed, "/kling")
	case constant.ChannelTypeVidu:
		if index := strings.Index(trimmed, "/ent/v2"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeJimeng:
		if index := strings.Index(trimmed, "?"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/jimeng/"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/api/common/v3/submit_task_v2")
		trimmed = strings.TrimSuffix(trimmed, "/api/common/v3/get_result_v2")
		trimmed = strings.TrimSuffix(trimmed, "/jimeng")
		return strings.TrimRight(trimmed, "/")
	case constant.ChannelTypeSunoAPI:
		if index := strings.Index(trimmed, "/suno/"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeMidjourney, constant.ChannelTypeMidjourneyPlus:
		if index := strings.Index(trimmed, "/mj/"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeMokaAI:
		trimmed = strings.TrimSuffix(trimmed, "/chat/")
		trimmed = strings.TrimSuffix(trimmed, "/chat")
		return strings.TrimSuffix(trimmed, "/embeddings")
	case constant.ChannelTypePaLM:
		if index := strings.Index(trimmed, "/v1beta2/models/"); index > 0 {
			return trimmed[:index]
		}
		return trimmed
	case constant.ChannelTypeAdvancedCustom, constant.ChannelTypeTaskPlugin:
		if index := strings.Index(trimmed, "?"); index > 0 {
			trimmed = strings.TrimRight(trimmed[:index], "/")
		}
		if index := strings.Index(trimmed, "/v1/projects/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta1/projects/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/publishers/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta1/publishers/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/api/v1/services/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/compatible-mode/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/api/v3/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/compatible-mode/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/open/v1/"); index > 0 {
			return trimmed[:index+len("/open/v1")]
		}
		if index := strings.Index(trimmed, "/v1/videos/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/ent/v2"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/suno/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/mj/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta/models"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/tasks/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/extract/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/3d/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/query/video_generation"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v2/query/video_generation"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/files/retrieve"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/query/image-generation"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/images/generations/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/text-to-video/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/image-to-video/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/omni-video/"); index > 0 {
			trimmed = trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses/compact")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v1/image-generation")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/speech")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/transcriptions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/translations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/v1/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/v1/alpha/search")
		trimmed = strings.TrimSuffix(trimmed, "/v1/jobs/json")
		trimmed = strings.TrimSuffix(trimmed, "/v1/jobs")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos")
		trimmed = strings.TrimSuffix(trimmed, "/v1/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v2/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/v2/query/video_generation")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1")
		if strings.HasSuffix(trimmed, "/open/v1") {
			return trimmed
		}
		return strings.TrimSuffix(trimmed, "/v1")
	case constant.ChannelTypeNewAPI:
		if index := strings.Index(trimmed, "?"); index > 0 {
			trimmed = strings.TrimRight(trimmed[:index], "/")
		}
		if index := strings.Index(trimmed, "/v1/projects/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta1/projects/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/publishers/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta1/publishers/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1beta/models"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/query/video_generation"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v2/query/video_generation"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/v1/files/retrieve"); index > 0 {
			trimmed = trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses/compact")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/speech")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/transcriptions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/translations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/v1/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/v1/alpha/search")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos/extensions")
		if index := strings.Index(trimmed, "/v1/videos/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/ent/v2"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/api/v3/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/api/v1/services/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/compatible-mode/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/jimeng/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/vertex-ai/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/google/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/hailuo/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/doubao/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/kling/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/vidu/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/xai/"); index > 0 {
			trimmed = trimmed[:index]
		}
		if index := strings.Index(trimmed, "/ali/"); index > 0 {
			trimmed = trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos")
		trimmed = strings.TrimSuffix(trimmed, "/compatible-mode")
		trimmed = strings.TrimSuffix(trimmed, "/api/v3")
		trimmed = strings.TrimSuffix(trimmed, "/api/v1")
		trimmed = strings.TrimSuffix(trimmed, "/v1")
		trimmed = strings.TrimSuffix(trimmed, "/vertex-ai")
		trimmed = strings.TrimSuffix(trimmed, "/hailuo")
		trimmed = strings.TrimSuffix(trimmed, "/jimeng")
		trimmed = strings.TrimSuffix(trimmed, "/doubao")
		trimmed = strings.TrimSuffix(trimmed, "/kling")
		trimmed = strings.TrimSuffix(trimmed, "/vidu")
		trimmed = strings.TrimSuffix(trimmed, "/google")
		trimmed = strings.TrimSuffix(trimmed, "/xai")
		return strings.TrimSuffix(trimmed, "/ali")
	default:
		trimmed = strings.TrimSuffix(trimmed, "/v1/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/completions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/embeddings")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses/compact")
		trimmed = strings.TrimSuffix(trimmed, "/v1/responses")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/images/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/speech")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/transcriptions")
		trimmed = strings.TrimSuffix(trimmed, "/v1/audio/translations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/models")
		trimmed = strings.TrimSuffix(trimmed, "/v1/messages")
		trimmed = strings.TrimSuffix(trimmed, "/v1/rerank")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos/generations")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos/edits")
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos/extensions")
		if index := strings.Index(trimmed, "/v1/videos/"); index > 0 {
			return trimmed[:index]
		}
		trimmed = strings.TrimSuffix(trimmed, "/v1/videos")
		return strings.TrimSuffix(trimmed, "/v1")
	}
}

func specialPlanKeyForBaseURL(trimmed string) string {
	for key, plan := range constant.ChannelSpecialBases {
		if trimmed == strings.TrimRight(plan.OpenAIBaseURL, "/") {
			return key
		}
		claudeBase := strings.TrimRight(plan.ClaudeBaseURL, "/")
		if claudeBase == "" || trimmed != claudeBase {
			continue
		}
		// Regular Zhipu Anthropic docs use the same Claude URL as GLM Coding Plan.
		// Matching that URL would send pay-as-you-go chat traffic to the coding path.
		if key == "glm-coding-plan" || key == "glm-coding-plan-international" {
			continue
		}
		return key
	}
	switch trimmed {
	case "https://coding.dashscope.aliyuncs.com", "http://coding.dashscope.aliyuncs.com",
		"https://coding.dashscope.aliyuncs.com/apps/anthropic/v1", "http://coding.dashscope.aliyuncs.com/apps/anthropic/v1",
		"https://coding.dashscope.aliyuncs.com/apps/anthropic/v1/messages", "http://coding.dashscope.aliyuncs.com/apps/anthropic/v1/messages":
		return "ali-coding-plan"
	case "https://coding-intl.dashscope.aliyuncs.com", "http://coding-intl.dashscope.aliyuncs.com",
		"https://coding-intl.dashscope.aliyuncs.com/apps/anthropic/v1", "http://coding-intl.dashscope.aliyuncs.com/apps/anthropic/v1",
		"https://coding-intl.dashscope.aliyuncs.com/apps/anthropic/v1/messages", "http://coding-intl.dashscope.aliyuncs.com/apps/anthropic/v1/messages":
		return "ali-coding-plan-international"
	}
	for _, suffix := range []string{"/chat/completions", "/embeddings", "/completions", "/responses", "/messages"} {
		if next, ok := strings.CutSuffix(trimmed, suffix); ok {
			if key := specialPlanKeyForBaseURL(strings.TrimRight(next, "/")); key != "" {
				return key
			}
		}
	}
	return ""
}

func rewriteRetiredChannelBaseURL(channelType int, url string) string {
	if channelType != constant.ChannelTypeFastGPT {
		return url
	}
	switch strings.TrimRight(url, "/") {
	case "https://fastgpt.run/api/openapi", "http://fastgpt.run/api/openapi":
		return constant.GetChannelBaseURL(constant.ChannelTypeFastGPT)
	default:
		return url
	}
}

func (channel *Channel) GetModelMapping() string {
	if channel.ModelMapping == nil {
		return ""
	}
	return *channel.ModelMapping
}

func (channel *Channel) GetStatusCodeMapping() string {
	if channel.StatusCodeMapping == nil {
		return ""
	}
	return *channel.StatusCodeMapping
}

func (channel *Channel) Insert() error {
	if err := ValidateChannelRouting(channel.Priority, channel.Weight, nil); err != nil {
		return err
	}
	channel.normalizeRoutingLists()
	channel.defaultEmptyGroup()
	if err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(channel).Error; err != nil {
			return err
		}
		return channel.AddAbilities(tx)
	}); err != nil {
		return err
	}
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

// ReplaceKeys carries the status of retained credentials across append,
// removal and reordering. The caller holds the channel's credential lock.
func (channel *Channel) ReplaceKeys(next string) {
	previous := channel.GetKeys()
	channel.Key, channel.Keys = next, nil
	info := &channel.ChannelInfo
	if !info.IsMultiKey {
		return
	}
	disabled := make(map[string]int, len(info.MultiKeyStatusList))
	for i, key := range previous {
		if !channel.keyEnabled(i) {
			disabled[strings.TrimSpace(key)] = i
		}
	}
	keys := channel.GetKeys()
	status := make(map[int]int)
	reason := make(map[int]string)
	since := make(map[int]int64)
	for i, key := range keys {
		old, ok := disabled[strings.TrimSpace(key)]
		if !ok {
			continue
		}
		status[i] = info.MultiKeyStatusList[old]
		if v, ok := info.MultiKeyDisabledReason[old]; ok {
			reason[i] = v
		}
		if v, ok := info.MultiKeyDisabledTime[old]; ok {
			since[i] = v
		}
	}
	info.MultiKeyStatusList, info.MultiKeyDisabledReason, info.MultiKeyDisabledTime = status, reason, since
	info.MultiKeySize = len(keys)
	if info.MultiKeyPollingIndex >= len(keys) {
		info.MultiKeyPollingIndex = 0
	}
}

// Update edits routing fields without writing back a stale key, key state or status.
func (channel *Channel) Update() error {
	return channel.UpdateWithKeys(nil)
}

// UpdateWithKeys merges an explicit credential edit into the locked row. Its
// callback must only use local data, just like UpdateChannelLocked.
func (channel *Channel) UpdateWithKeys(edit func(*Channel) error) error {
	stored, err := updateChannelLocked(channel.Id, edit, channel)
	if err != nil {
		return err
	}
	*channel = *stored
	InitChannelCache()
	return nil
}

// Routing fields, credential changes and the derived abilities commit together.
func (channel *Channel) updateRouting(tx *gorm.DB, stored *Channel) error {
	if conflicts := channel.conflictingFields(stored); len(conflicts) > 0 {
		return &ChannelFieldConflict{Fields: conflicts}
	}
	if err := ValidateChannelRouting(channel.Priority, channel.Weight, stored); err != nil {
		return err
	}
	if strings.TrimSpace(channel.Group) == "" {
		channel.Group = stored.Group
	}
	if strings.TrimSpace(channel.Models) == "" {
		channel.Models = stored.Models
	}
	channel.normalizeRoutingLists()
	// Leave unchanged values out of the write without mutating the request.
	omit := []string{"key", "channel_info", "status", "other_info"}
	if equalPriority(channel.Priority, stored.Priority) {
		omit = append(omit, "priority")
	}
	if channel.Weight != nil && stored.Weight != nil && *channel.Weight == *stored.Weight {
		omit = append(omit, "weight")
	}
	if err := tx.Model(channel).Omit(omit...).Updates(channel).Error; err != nil {
		return err
	}
	if channel.ClearOther {
		// Updates skips the zero string, so an explicit clear is a map write.
		if err := tx.Model(&Channel{}).Where("id = ?", channel.Id).Updates(map[string]any{"other": ""}).Error; err != nil {
			return err
		}
	}
	*stored = Channel{}
	if err := tx.First(stored, "id = ?", channel.Id).Error; err != nil {
		return err
	}
	return stored.UpdateAbilities(tx)
}

func (channel *Channel) conflictingFields(stored *Channel) []string {
	base := channel.FieldBaseline
	if base == nil || stored == nil {
		return nil
	}
	var fields []string
	if base.Models != nil && stored.Models != *base.Models {
		fields = append(fields, "models")
	}
	if base.Group != nil && stored.Group != *base.Group {
		fields = append(fields, "group")
	}
	if base.ModelMapping != nil && !optionalStringMatches(stored.ModelMapping, *base.ModelMapping) {
		fields = append(fields, "model_mapping")
	}
	if base.BaseURL != nil && !optionalStringMatches(stored.BaseURL, *base.BaseURL) {
		fields = append(fields, "base_url")
	}
	if base.ParamOverride != nil && !optionalStringMatches(stored.ParamOverride, *base.ParamOverride) {
		fields = append(fields, "param_override")
	}
	if base.Settings != nil && stored.OtherSettings != *base.Settings {
		fields = append(fields, "settings")
	}
	if base.Setting != nil && !optionalStringMatches(stored.Setting, *base.Setting) {
		fields = append(fields, "setting")
	}
	if base.Name != nil && stored.Name != *base.Name {
		fields = append(fields, "name")
	}
	if base.Type != nil && fmt.Sprint(stored.Type) != *base.Type {
		fields = append(fields, "type")
	}
	if base.AutoBan != nil && autoBanBaselineText(stored.AutoBan) != *base.AutoBan {
		fields = append(fields, "auto_ban")
	}
	if base.HeaderOverride != nil && !optionalStringMatches(stored.HeaderOverride, *base.HeaderOverride) {
		fields = append(fields, "header_override")
	}
	if base.StatusCodeMapping != nil && !optionalStringMatches(stored.StatusCodeMapping, *base.StatusCodeMapping) {
		fields = append(fields, "status_code_mapping")
	}
	if base.Tag != nil && !optionalStringMatches(stored.Tag, *base.Tag) {
		fields = append(fields, "tag")
	}
	if base.Remark != nil && !optionalStringMatches(stored.Remark, *base.Remark) {
		fields = append(fields, "remark")
	}
	if base.TestModel != nil && !optionalStringMatches(stored.TestModel, *base.TestModel) {
		fields = append(fields, "test_model")
	}
	if base.OpenAIOrganization != nil && !optionalStringMatches(stored.OpenAIOrganization, *base.OpenAIOrganization) {
		fields = append(fields, "openai_organization")
	}
	if base.Other != nil && stored.Other != *base.Other {
		fields = append(fields, "other")
	}
	return fields
}

func autoBanBaselineText(value *int) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(*value)
}

func optionalStringMatches(stored *string, expected string) bool {
	if stored == nil {
		return expected == ""
	}
	return *stored == expected
}

func (channel *Channel) UpdateResponseTime(responseTime int64) {
	err := DB.Model(channel).Select("response_time", "test_time").Updates(Channel{
		TestTime:     common.GetTimestamp(),
		ResponseTime: int(responseTime),
	}).Error
	if err != nil {
		common.SysLog(common.LogText("failed to update response time: channel_id=%d, error=%v", channel.Id, err))
	}
}

func (channel *Channel) UpdateBalance(balance float64) {
	err := DB.Model(channel).Select("balance_updated_time", "balance").Updates(Channel{
		BalanceUpdatedTime: common.GetTimestamp(),
		Balance:            balance,
	}).Error
	if err != nil {
		common.SysLog(common.LogText("failed to update balance: channel_id=%d, error=%v", channel.Id, err))
	}
}

func (channel *Channel) Delete() error {
	hasCredTable := DB.Migrator().HasTable(&VolcAssetCredential{})
	hasBindingTable := DB.Migrator().HasTable(&VolcAssetBinding{})

	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(channel).Error; err != nil {
			return err
		}
		if err := tx.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error; err != nil {
			return err
		}
		if hasCredTable {
			if err := tx.Where("channel_id = ?", channel.Id).Delete(&VolcAssetCredential{}).Error; err != nil {
				return err
			}
		}
		if hasBindingTable {
			if err := tx.Where("channel_id = ?", channel.Id).Delete(&VolcAssetBinding{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	evictDeletedChannels([]int{channel.Id})
	InvalidateVolcAssetCredentialCache()
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

var channelStatusLock sync.Mutex

// channelPollingLocks stores locks for each channel.id to ensure thread-safe polling
var channelPollingLocks sync.Map

// GetChannelPollingLock returns or creates a mutex for the given channel ID
func GetChannelPollingLock(channelId int) *sync.Mutex {
	if lock, exists := channelPollingLocks.Load(channelId); exists {
		return lock.(*sync.Mutex)
	}
	// Create new lock for this channel
	newLock := &sync.Mutex{}
	actual, _ := channelPollingLocks.LoadOrStore(channelId, newLock)
	return actual.(*sync.Mutex)
}

// CleanupChannelPollingLocks removes locks for channels that no longer exist
// This is optional and can be called periodically to prevent memory leaks
func CleanupChannelPollingLocks() {
	var activeChannelIds []int
	DB.Model(&Channel{}).Pluck("id", &activeChannelIds)

	activeChannelSet := make(map[int]bool)
	for _, id := range activeChannelIds {
		activeChannelSet[id] = true
	}

	channelPollingLocks.Range(func(key, value any) bool {
		channelId := key.(int)
		if !activeChannelSet[channelId] {
			channelPollingLocks.Delete(channelId)
		}
		return true
	})
}

// sqlitePluginRefreshLocks serialize the credential refreshes of a channel on
// SQLite, which serves one node: channel id -> chan struct{} of capacity one.
var sqlitePluginRefreshLocks sync.Map

// pluginRefreshLockSpace is the first key of the PostgreSQL advisory locks of
// credential refreshes; the channel id is the second.
const pluginRefreshLockSpace = 0x6e617069

// WithPluginCredentialRefreshLock runs refresh while no other node or
// goroutine refreshes a credential of the channel, so a refresh token goes out
// once even when several nodes need a fresh credential at the same time. MySQL
// holds a named lock and PostgreSQL a transaction advisory lock, each on a
// connection of its own, and SQLite, which serves one node, a process lock.
// None of them locks the channel row: no writer of the channel waits for the
// network call refresh makes. ctx bounds the wait for the lock only.
func WithPluginCredentialRefreshLock(ctx context.Context, channelID int, refresh func() error) error {
	switch {
	case common.UsingMainDatabase(common.DatabaseTypeMySQL):
		name := fmt.Sprintf("new-api:plugin-refresh:%d", channelID)
		wait := 0
		if deadline, ok := ctx.Deadline(); ok {
			wait = max(int(time.Until(deadline)/time.Second), 0)
		}
		db := DB.WithContext(ctx)
		var refreshErr error
		err := db.Connection(func(conn *gorm.DB) error {
			var acquired sql.NullInt64
			if err := conn.Raw("SELECT GET_LOCK(?, ?)", name, wait).Row().Scan(&acquired); err != nil {
				return err
			}
			if acquired.Int64 != 1 {
				refreshErr = ErrPluginRefreshLockTimeout
				return nil
			}
			// The lock belongs to this connection until released, whatever
			// happened to ctx meanwhile.
			defer conn.WithContext(context.Background()).Exec("DO RELEASE_LOCK(?)", name)
			refreshErr = refresh()
			return nil
		})
		if err != nil {
			return reportDirectDatabaseError(db, err)
		}
		return refreshErr
	case common.UsingMainDatabase(common.DatabaseTypePostgreSQL):
		// The commit releases the lock; it must not fail because ctx ended
		// while refresh ran.
		return DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.WithContext(ctx).Exec("SELECT pg_advisory_xact_lock(?, ?)", pluginRefreshLockSpace, channelID).Error; err != nil {
				return err
			}
			return refresh()
		})
	default:
		value, _ := sqlitePluginRefreshLocks.LoadOrStore(channelID, make(chan struct{}, 1))
		lock := value.(chan struct{})
		select {
		case lock <- struct{}{}:
		case <-ctx.Done():
			return ErrPluginRefreshLockTimeout
		}
		defer func() { <-lock }()
		return refresh()
	}
}

// ErrPluginRefreshLockTimeout reports a credential refresh that waited for
// another refresh of the channel longer than it may.
var ErrPluginRefreshLockTimeout = errors.New("timed out waiting for another credential refresh of the channel")

var errMultiKeyRowLockRequired = errors.New("multi-key channel status update requires row lock")

func handlerMultiKeyUpdate(channel *Channel, usingKey string, status int, reason string) bool {
	keys := channel.GetKeys()
	if len(keys) == 0 {
		if channel.Status == status {
			return false
		}
		channel.Status = status
		return true
	}
	keyIndex := -1
	if usingKey != "" {
		for i, key := range keys {
			if subtle.ConstantTimeCompare([]byte(key), []byte(usingKey)) == 1 {
				keyIndex = i
				break
			}
		}
		if keyIndex < 0 {
			if trimmedUsingKey := strings.TrimSpace(usingKey); trimmedUsingKey != "" {
				for i, key := range keys {
					if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(key)), []byte(trimmedUsingKey)) == 1 {
						keyIndex = i
						break
					}
				}
			}
		}
	}
	if keyIndex < 0 {
		if usingKey != "" {
			common.SysLog(common.LogText("failed to update multi-key status: channel_id=%d, using key not found", channel.Id))
			return false
		}
		prevReason, _ := channel.GetOtherInfo()["status_reason"].(string)
		overridesKeyExhaustion := status == common.ChannelStatusManuallyDisabled &&
			reason != ChannelStatusReasonAllKeysDisabled &&
			prevReason == ChannelStatusReasonAllKeysDisabled
		if channel.Status == status && !overridesKeyExhaustion {
			return false
		}
		channel.Status = status
		info := channel.GetOtherInfo()
		info["status_reason"] = reason
		info["status_time"] = common.GetTimestamp()
		channel.SetOtherInfo(info)
		return true
	}

	currentKeyStatus := common.ChannelStatusEnabled
	if channel.ChannelInfo.MultiKeyStatusList != nil {
		if st, ok := channel.ChannelInfo.MultiKeyStatusList[keyIndex]; ok && st != 0 {
			currentKeyStatus = st
		}
	}

	if status == common.ChannelStatusEnabled {
		if currentKeyStatus == common.ChannelStatusEnabled && channel.Status == common.ChannelStatusEnabled {
			return false
		}
		delete(channel.ChannelInfo.MultiKeyStatusList, keyIndex)
		delete(channel.ChannelInfo.MultiKeyDisabledReason, keyIndex)
		delete(channel.ChannelInfo.MultiKeyDisabledTime, keyIndex)
	} else {
		if currentKeyStatus == status && (hasEnabledMultiKey(keys, channel.ChannelInfo.MultiKeyStatusList) || channel.Status == common.ChannelStatusAutoDisabled) {
			return false
		}
		if channel.ChannelInfo.MultiKeyStatusList == nil {
			channel.ChannelInfo.MultiKeyStatusList = make(map[int]int)
		}
		channel.ChannelInfo.MultiKeyStatusList[keyIndex] = status
		if channel.ChannelInfo.MultiKeyDisabledReason == nil {
			channel.ChannelInfo.MultiKeyDisabledReason = make(map[int]string)
		}
		if channel.ChannelInfo.MultiKeyDisabledTime == nil {
			channel.ChannelInfo.MultiKeyDisabledTime = make(map[int]int64)
		}
		channel.ChannelInfo.MultiKeyDisabledReason[keyIndex] = reason
		channel.ChannelInfo.MultiKeyDisabledTime[keyIndex] = common.GetTimestamp()
	}

	if !hasEnabledMultiKey(keys, channel.ChannelInfo.MultiKeyStatusList) {
		channel.Status = common.ChannelStatusAutoDisabled
		info := channel.GetOtherInfo()
		info["status_reason"] = ChannelStatusReasonAllKeysDisabled
		info["status_time"] = common.GetTimestamp()
		channel.SetOtherInfo(info)
	} else if status == common.ChannelStatusEnabled {
		channel.Status = common.ChannelStatusEnabled
	}
	return true
}

func hasEnabledMultiKey(keys []string, statusList map[int]int) bool {
	for i := range keys {
		if statusList == nil {
			return true
		}
		status, ok := statusList[i]
		if !ok || status == common.ChannelStatusEnabled {
			return true
		}
	}
	return false
}

func UpdateChannelStatus(channelId int, usingKey string, status int, reason string) bool {
	changed, _ := UpdateChannelStatusWithError(channelId, usingKey, status, reason)
	return changed
}

// UpdateChannelStatusWithError distinguishes an idempotent request from a failed write.
func UpdateChannelStatusWithError(channelId int, usingKey string, status int, reason string) (changed bool, err error) {
	// Notify other nodes only after a whole-channel change commits.
	// A partial key disable only needs immediate sync for scheduled hooks.
	bump := usingKey == "" && status != common.ChannelStatusAutoDisabled
	shouldRefreshCache := false
	finalStatus := status
	// Runs LAST, outside channelStatusLock and pollingLock.
	defer func() {
		if shouldRefreshCache && common.MemoryCacheEnabled {
			InitChannelCache()
		}
		if changed && bump {
			BumpSyncTopic(SyncTopicChannels)
		}
	}()
	if common.MemoryCacheEnabled {
		channelStatusLock.Lock()
		defer channelStatusLock.Unlock()
	}

	// ChannelInfo stores both multi-key status and the polling cursor. Hold the
	// same per-channel lock from the first read through persistence so neither
	// writer can save a stale JSON snapshot over the other.
	pollingLock := GetChannelPollingLock(channelId)
	pollingLock.Lock()
	defer pollingLock.Unlock()

	isKnownMultiKey := false
	// Only automatic changes may short-circuit on a cached status. An
	// administrator needs confirmation from the database even for a no-op.
	if common.MemoryCacheEnabled && (usingKey != "" || status == common.ChannelStatusAutoDisabled) {
		channelCache, cacheErr := CacheGetChannel(channelId)
		if cacheErr != nil {
			return false, cacheErr
		}
		isKnownMultiKey = channelCache.ChannelInfo.IsMultiKey
		if !isKnownMultiKey {
			// A request failure must not replace an admin's manual disable;
			// otherwise automatic recovery could re-enable the channel later.
			if status == common.ChannelStatusAutoDisabled && channelCache.Status == common.ChannelStatusManuallyDisabled {
				return false, nil
			}
			if channelCache.Status == status {
				return false, nil
			}
		}
	}

	var written bool
	if !isKnownMultiKey {
		// Single-key channels update status and other_info via optimistic CAS so
		// concurrent balance_detail writes in other_info retry cleanly without
		// touching channel_info. If the fresh row turns out to be multi-key,
		// switch immediately to the row-locked transaction below.
		written, err = UpdateChannelOtherInfo(channelId, func(channel *Channel) (map[string]any, error) {
			bump = usingKey == "" && status != common.ChannelStatusAutoDisabled
			if channel.ChannelInfo.IsMultiKey {
				return nil, errMultiKeyRowLockRequired
			}
			if status == common.ChannelStatusAutoDisabled && channel.Status == common.ChannelStatusManuallyDisabled {
				return nil, nil
			}
			if status == common.ChannelStatusAutoDisabled && !common.IsMasterNode && channelPluginHasHook(channel, "scheduled") {
				bump = true
			}
			if channel.Status == status {
				return nil, nil
			}
			beforeStatus := channel.Status
			info := channel.GetOtherInfo()
			info["status_reason"] = reason
			info["status_time"] = common.GetTimestamp()
			channel.SetOtherInfo(info)
			channel.Status = status
			finalStatus = channel.Status
			bump = bump || (beforeStatus == common.ChannelStatusEnabled && status == common.ChannelStatusAutoDisabled)
			if beforeStatus != common.ChannelStatusEnabled && channel.Status == common.ChannelStatusEnabled {
				bump = true
				shouldRefreshCache = true
			}
			return map[string]any{"status": channel.Status}, nil
		})
		if errors.Is(err, errMultiKeyRowLockRequired) {
			isKnownMultiKey = true
			err = nil
		} else if err != nil {
			shouldRefreshCache = true
		} else if written && common.MemoryCacheEnabled {
			if cacheUpdateChannelStatusInMemory(channelId, finalStatus, nil) {
				shouldRefreshCache = true
			}
		}
	}

	if isKnownMultiKey {
		if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			keyLock := sqliteChannelKeyLock(channelId)
			keyLock.Lock()
			defer keyLock.Unlock()
		}
		var finalChannel Channel
		err = DB.Transaction(func(tx *gorm.DB) error {
			var stored Channel
			if qErr := lockForUpdate(tx).Where("id = ?", channelId).First(&stored).Error; qErr != nil {
				return qErr
			}
			if status == common.ChannelStatusAutoDisabled && stored.Status == common.ChannelStatusManuallyDisabled {
				return nil
			}
			if status == common.ChannelStatusAutoDisabled && !common.IsMasterNode && channelPluginHasHook(&stored, "scheduled") {
				bump = true
			}
			beforeStatus := stored.Status
			beforeOtherInfo := stored.OtherInfo
			if !stored.ChannelInfo.IsMultiKey {
				if stored.Status == status {
					return nil
				}
				info := stored.GetOtherInfo()
				info["status_reason"] = reason
				info["status_time"] = common.GetTimestamp()
				stored.SetOtherInfo(info)
				stored.Status = status
			} else {
				if !handlerMultiKeyUpdate(&stored, usingKey, status, reason) {
					return nil
				}
			}
			updates := map[string]any{
				"status": stored.Status,
			}
			if stored.ChannelInfo.IsMultiKey {
				updates["channel_info"] = stored.ChannelInfo
			}
			if stored.OtherInfo != beforeOtherInfo {
				updates["other_info"] = stored.OtherInfo
			}
			if uErr := tx.Model(&Channel{}).Where("id = ?", channelId).Updates(updates).Error; uErr != nil {
				return uErr
			}
			if beforeStatus != stored.Status {
				if err := updateAbilityStatus(tx, channelId, stored.Status == common.ChannelStatusEnabled); err != nil {
					return err
				}
			}
			written = true
			bump = bump || (beforeStatus == common.ChannelStatusEnabled && stored.Status == common.ChannelStatusAutoDisabled)
			finalStatus = stored.Status
			if beforeStatus != common.ChannelStatusEnabled && stored.Status == common.ChannelStatusEnabled {
				bump = true
				shouldRefreshCache = true
			}
			finalChannel = stored
			return nil
		})
		if err != nil && written {
			// The callback completed but COMMIT failed. Re-read primary
			// state outside the locks without publishing the tentative row
			// or notifying other nodes of an unconfirmed change.
			written = false
			shouldRefreshCache = true
		}
		if written && cacheUpdateChannelStatusInMemory(channelId, finalStatus, &finalChannel) {
			shouldRefreshCache = true
		}
	}

	// A repeated manual request confirms the primary state. Repair a missed
	// cache notification even when this transaction needed no write.
	if !written && err == nil && common.MemoryCacheEnabled && usingKey == "" && status != common.ChannelStatusAutoDisabled {
		cached, cacheErr := CacheGetChannel(channelId)
		shouldRefreshCache = cacheErr != nil || cached.Status != status
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		common.SysLog(common.LogText("failed to update channel status: channel_id=%d, status=%d, error=%v", channelId, status, err))
	}
	return written, err
}

// channelPluginHasHook reports a task plugin channel whose plugin exports
// hook. It reads the setting without GetSetting, which clears an invalid
// stored setting.
func channelPluginHasHook(ch *Channel, hook string) bool {
	var setting dto.ChannelSettings
	if ch.Type != constant.ChannelTypeTaskPlugin || ch.Setting == nil || common.UnmarshalJsonStr(*ch.Setting, &setting) != nil {
		return false
	}
	plugin, ok := jsplugin.DefaultRegistry.Get(setting.TaskPluginKey)
	return ok && plugin.HasProviderHook(hook)
}

func EnableChannelByTag(tag string) error {
	return setChannelStatusByTag(tag, common.ChannelStatusEnabled)
}

func DisableChannelByTag(tag string) error {
	return setChannelStatusByTag(tag, common.ChannelStatusManuallyDisabled)
}

func setChannelStatusByTag(tag string, status int) error {
	var ids []int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var channels []Channel
		if err := lockForUpdate(tx).Select("id", "channel_info", "other_info").Where("tag = ?", tag).Order("id").Find(&channels).Error; err != nil {
			return err
		}
		for _, channel := range channels {
			ids = append(ids, channel.Id)
			// A manual disable cancels automatic restoration on key recovery.
			if status != common.ChannelStatusManuallyDisabled || !channel.ChannelInfo.IsMultiKey {
				continue
			}
			info := channel.GetOtherInfo()
			if info["status_reason"] != ChannelStatusReasonAllKeysDisabled {
				continue
			}
			info["status_reason"], info["status_time"] = "manual tag operation", common.GetTimestamp()
			channel.SetOtherInfo(info)
			if err := tx.Model(&Channel{}).Where("id = ?", channel.Id).Update("other_info", channel.OtherInfo).Error; err != nil {
				return err
			}
		}
		if len(ids) == 0 {
			return nil
		}
		if err := tx.Model(&Channel{}).Where("id IN ?", ids).Update("status", status).Error; err != nil {
			return err
		}
		return tx.Model(&Ability{}).Where("channel_id IN ?", ids).Update("enabled", status == common.ChannelStatusEnabled).Error
	})
	if err != nil || len(ids) == 0 {
		return err
	}
	if common.MemoryCacheEnabled && status != common.ChannelStatusEnabled {
		disabled := make(map[int]struct{}, len(ids))
		channelSyncLock.Lock()
		for _, id := range ids {
			disabled[id] = struct{}{}
			if cached := channelsIDM[id]; cached != nil {
				updated := *cached
				updated.Status = status
				channelsIDM[id] = &updated
			}
		}
		removeCachedRoutesLocked(disabled)
		channelSyncLock.Unlock()
	}
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

func EditChannelByTag(tag string, newTag *string, modelMapping *string, models *string, group *string, priority *int64, weight *uint, paramOverride *string, headerOverride *string) error {
	update := Channel{
		ModelMapping: modelMapping, Priority: priority, Weight: weight,
		ParamOverride: paramOverride, HeaderOverride: headerOverride,
	}
	// A map preserves an explicit zero weight on Ability (a non-pointer field).
	routeChanges := make(map[string]any)
	if newTag != nil && *newTag != tag {
		update.Tag = newTag
		routeChanges["tag"] = *newTag
	}
	if weight != nil {
		routeChanges["weight"] = *weight
	}
	if priority != nil {
		routeChanges["priority"] = *priority
	}
	if models != nil && strings.TrimSpace(*models) != "" {
		normalized := Channel{Models: *models}
		normalized.normalizeRoutingLists()
		update.Models = normalized.Models
	}
	if group != nil {
		normalized := Channel{Group: *group}
		normalized.normalizeRoutingLists()
		if normalized.Group != "" {
			update.Group = normalized.Group
		}
	}
	rebuild := update.Models != "" || update.Group != ""
	if !rebuild && len(routeChanges) == 0 && modelMapping == nil && paramOverride == nil && headerOverride == nil {
		return nil
	}

	// Freeze membership before renaming. A destination tag can already own
	// other channels, and ability tags are not authoritative.
	var ids []int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var members []Channel
		if err := lockForUpdate(tx).Select("id", "priority", "weight").Where("tag = ?", tag).Order("id").Find(&members).Error; err != nil {
			return err
		}
		if len(members) == 0 {
			return ValidateChannelRouting(priority, weight, nil)
		}
		ids = make([]int, len(members))
		for i := range members {
			if err := ValidateChannelRouting(priority, weight, &members[i]); err != nil {
				return err
			}
			ids[i] = members[i].Id
		}
		// An out-of-range input can only be the unchanged value of every member.
		// Do not propagate it to ability rows on an unrelated tag edit.
		if ValidateChannelRouting(priority, nil, nil) != nil {
			update.Priority = nil
			delete(routeChanges, "priority")
		}
		if ValidateChannelRouting(nil, weight, nil) != nil {
			update.Weight = nil
			delete(routeChanges, "weight")
		}
		for batch := range slices.Chunk(ids, 200) {
			if err := tx.Model(&Channel{}).Where("id IN ?", batch).Updates(update).Error; err != nil {
				return err
			}
			if !rebuild {
				if len(routeChanges) == 0 {
					continue
				}
				if err := tx.Model(&Ability{}).Where("channel_id IN ?", batch).Updates(routeChanges).Error; err != nil {
					return err
				}
				continue
			}

			var channels []Channel
			if err := tx.Select("id", "status", "models", "group", "tag", "priority", "weight").
				Where("id IN ?", batch).Order("id").Find(&channels).Error; err != nil {
				return err
			}
			for i := range channels {
				if err := channels[i].UpdateAbilities(tx); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil && len(ids) > 0 {
		BumpSyncTopic(SyncTopicChannels)
	}
	return err
}

func UpdateChannelUsedQuota(id int, quota int) error {
	return DefaultQuotaWrites.UpdateChannelUsedQuota(id, quota)
}

func (mode QuotaWriteMode) UpdateChannelUsedQuota(id int, quota int) error {
	if mode.batched() {
		addNewRecord(BatchUpdateTypeChannelUsedQuota, id, quota)
		return nil
	}
	result := DB.Model(&Channel{}).Where("id = ?", id).Update("used_quota", gorm.Expr("used_quota + ?", quota))
	err := result.Error
	if err == nil && quota != 0 && result.RowsAffected != 1 {
		err = gorm.ErrRecordNotFound
	}
	if err != nil {
		common.SysLog(common.LogText("failed to update channel used quota: channel_id=%d, delta_quota=%d, error=%v", id, quota, err))
	}
	return err
}

func updateChannelUsedQuota(db *gorm.DB, id, quota int) error {
	return db.Model(&Channel{}).Where("id = ?", id).Update("used_quota", gorm.Expr("used_quota + ?", quota)).Error
}

func DeleteChannelByStatus(status int64) (int64, error) {
	hasAbilityTable := DB.Migrator().HasTable(&Ability{})
	hasCredTable := DB.Migrator().HasTable(&VolcAssetCredential{})
	hasBindingTable := DB.Migrator().HasTable(&VolcAssetBinding{})

	var deletedCount int64
	var deletedIDs []int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var candidateIDs []int
		if qErr := lockForUpdate(tx).Model(&Channel{}).Where("status = ?", status).Pluck("id", &candidateIDs).Error; qErr != nil {
			return qErr
		}
		if len(candidateIDs) == 0 {
			return nil
		}
		for _, chunk := range lo.Chunk(candidateIDs, 200) {
			res := tx.Where("id IN ? AND status = ?", chunk, status).Delete(&Channel{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				continue
			}
			actuallyDeleted := chunk
			if res.RowsAffected != int64(len(chunk)) {
				var surviving []int
				if sErr := tx.Model(&Channel{}).Where("id IN ?", chunk).Pluck("id", &surviving).Error; sErr != nil {
					return sErr
				}
				survivingSet := make(map[int]struct{}, len(surviving))
				for _, id := range surviving {
					survivingSet[id] = struct{}{}
				}
				actuallyDeleted = make([]int, 0, len(chunk)-len(surviving))
				for _, id := range chunk {
					if _, alive := survivingSet[id]; !alive {
						actuallyDeleted = append(actuallyDeleted, id)
					}
				}
				if len(actuallyDeleted) == 0 {
					continue
				}
			}
			deletedCount += res.RowsAffected
			deletedIDs = append(deletedIDs, actuallyDeleted...)
			if hasAbilityTable {
				if delErr := tx.Where("channel_id IN ?", actuallyDeleted).Delete(&Ability{}).Error; delErr != nil {
					return delErr
				}
			}
			if hasCredTable {
				if delErr := tx.Where("channel_id IN ?", actuallyDeleted).Delete(&VolcAssetCredential{}).Error; delErr != nil {
					return delErr
				}
			}
			if hasBindingTable {
				if delErr := tx.Where("channel_id IN ?", actuallyDeleted).Delete(&VolcAssetBinding{}).Error; delErr != nil {
					return delErr
				}
			}
		}
		return nil
	})
	if err == nil && deletedCount > 0 {
		evictDeletedChannels(deletedIDs)
		InvalidateVolcAssetCredentialCache()
		BumpSyncTopic(SyncTopicChannels)
	}
	return deletedCount, err
}

func DeleteDisabledChannel() (int64, error) {
	deletedCount, _, _, err := DeleteDisabledChannelsAtomic()
	return deletedCount, err
}

// DeleteDisabledChannelsAtomic locks and deletes all currently disabled channels
// inside a single transaction along with their abilities and VolcAsset
// credentials/bindings, preventing TOCTOU races with concurrent re-enable operations.
func DeleteDisabledChannelsAtomic() (deletedCount int64, deletedIDs []int, revokedTaskPluginChannels []*Channel, err error) {
	hasCredTable := DB.Migrator().HasTable(&VolcAssetCredential{})
	hasBindingTable := DB.Migrator().HasTable(&VolcAssetBinding{})

	err = DB.Transaction(func(tx *gorm.DB) error {
		var disabled []*Channel
		if qErr := lockForUpdate(tx).
			Where("status = ? OR status = ?", common.ChannelStatusAutoDisabled, common.ChannelStatusManuallyDisabled).
			Find(&disabled).Error; qErr != nil {
			return qErr
		}
		if len(disabled) == 0 {
			return nil
		}
		candidateIDs := make([]int, 0, len(disabled))
		byID := make(map[int]*Channel, len(disabled))
		for _, ch := range disabled {
			candidateIDs = append(candidateIDs, ch.Id)
			byID[ch.Id] = ch
		}

		for _, chunk := range lo.Chunk(candidateIDs, 200) {
			res := tx.Where("id IN ? AND (status = ? OR status = ?)", chunk, common.ChannelStatusAutoDisabled, common.ChannelStatusManuallyDisabled).Delete(&Channel{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				continue
			}
			actuallyDeleted := chunk
			if res.RowsAffected != int64(len(chunk)) {
				var surviving []int
				if sErr := tx.Model(&Channel{}).Where("id IN ?", chunk).Pluck("id", &surviving).Error; sErr != nil {
					return sErr
				}
				survivingSet := make(map[int]struct{}, len(surviving))
				for _, id := range surviving {
					survivingSet[id] = struct{}{}
				}
				actuallyDeleted = make([]int, 0, len(chunk)-len(surviving))
				for _, id := range chunk {
					if _, alive := survivingSet[id]; !alive {
						actuallyDeleted = append(actuallyDeleted, id)
					}
				}
				if len(actuallyDeleted) == 0 {
					continue
				}
			}
			deletedCount += res.RowsAffected
			for _, id := range actuallyDeleted {
				deletedIDs = append(deletedIDs, id)
				if ch := byID[id]; ch != nil && ch.Type == constant.ChannelTypeTaskPlugin {
					revokedTaskPluginChannels = append(revokedTaskPluginChannels, ch)
				}
			}
			if delErr := tx.Where("channel_id IN ?", actuallyDeleted).Delete(&Ability{}).Error; delErr != nil {
				return delErr
			}
			if hasCredTable {
				if delErr := tx.Where("channel_id IN ?", actuallyDeleted).Delete(&VolcAssetCredential{}).Error; delErr != nil {
					return delErr
				}
			}
			if hasBindingTable {
				if delErr := tx.Where("channel_id IN ?", actuallyDeleted).Delete(&VolcAssetBinding{}).Error; delErr != nil {
					return delErr
				}
			}
		}
		return nil
	})
	if err == nil && deletedCount > 0 {
		evictDeletedChannels(deletedIDs)
		InvalidateVolcAssetCredentialCache()
		BumpSyncTopic(SyncTopicChannels)
	}
	return deletedCount, deletedIDs, revokedTaskPluginChannels, err
}

func GetPaginatedTags(offset int, limit int) ([]*string, error) {
	return GetPaginatedChannelTags(DB.Model(&Channel{}), offset, limit)
}

func GetPaginatedChannelTags(query *gorm.DB, offset int, limit int) ([]*string, error) {
	var tags []*string
	err := query.
		Select("DISTINCT tag").
		Where("tag is not null AND tag != ''").
		Order(clause.OrderByColumn{Column: clause.Column{Name: "tag"}}).
		Offset(offset).
		Limit(limit).
		Find(&tags).Error
	return tags, err
}

func (channel *Channel) ValidateSettings() error {
	channelParams := &dto.ChannelSettings{}
	if channel.Setting != nil && *channel.Setting != "" {
		err := common.Unmarshal([]byte(*channel.Setting), channelParams)
		if err != nil {
			return err
		}
	}
	if _, err := common.ParseProxyURLStrict(channelParams.Proxy); err != nil {
		return fmt.Errorf("invalid channel proxy: %w", err)
	}
	if err := channelParams.ValidateHTTPTransport(); err != nil {
		return err
	}
	if cm := channelParams.CostMultiplier; cm != 0 {
		if math.IsNaN(cm) || math.IsInf(cm, 0) || cm < ChannelCostMultiplierMin || cm > ChannelCostMultiplierMax {
			return fmt.Errorf("cost_multiplier must be between %g and %g", ChannelCostMultiplierMin, ChannelCostMultiplierMax)
		}
	}
	channelOtherSettings := &dto.ChannelOtherSettings{}
	if channel.OtherSettings != "" {
		err := common.UnmarshalJsonStr(channel.OtherSettings, channelOtherSettings)
		if err != nil {
			return err
		}
	}
	if err := channelOtherSettings.ValidateToolLossPolicy(); err != nil {
		return err
	}
	if preset := common.GetAdvancedCustomPreset(channel.Type); preset != nil {
		channelOtherSettings.AdvancedCustom = preset
	}
	if constant.IsAdvancedCustomChannel(channel.Type) {
		if channelOtherSettings.AdvancedCustom == nil {
			return fmt.Errorf("advanced_custom is required")
		}
	}
	if channelOtherSettings.AdvancedCustom != nil {
		if err := channelOtherSettings.AdvancedCustom.Validate(); err != nil {
			return err
		}
	}
	if constant.IsAdvancedCustomChannel(channel.Type) && channelOtherSettings.UpstreamModelUpdateCheckEnabled {
		if _, ok := channelOtherSettings.AdvancedCustom.ModelListRoute(); !ok {
			return fmt.Errorf("advanced custom channels require a %s route when upstream model update checks are enabled", dto.AdvancedCustomModelListPath)
		}
	}
	return nil
}

func (channel *Channel) GetSetting() dto.ChannelSettings {
	setting := dto.ChannelSettings{}
	if channel.Setting != nil && *channel.Setting != "" {
		if err := common.Unmarshal([]byte(*channel.Setting), &setting); err != nil {
			common.SysLog(common.LogText("failed to unmarshal setting: channel_id=%d, error=%v", channel.Id, err))
			return dto.ChannelSettings{}
		}
	}
	return setting
}

func (channel *Channel) SetSetting(setting dto.ChannelSettings) {
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		common.SysLog(common.LogText("failed to marshal setting: channel_id=%d, error=%v", channel.Id, err))
		return
	}
	channel.Setting = common.GetPointer[string](string(settingBytes))
}

func (channel *Channel) GetOtherSettings() dto.ChannelOtherSettings {
	setting := dto.ChannelOtherSettings{}
	if channel.OtherSettings != "" {
		if err := common.UnmarshalJsonStr(channel.OtherSettings, &setting); err != nil {
			common.SysLog(common.LogText("failed to unmarshal setting: channel_id=%d, error=%v", channel.Id, err))
			setting = dto.ChannelOtherSettings{}
		}
	}
	if preset := common.GetAdvancedCustomPreset(channel.Type); preset != nil {
		setting.AdvancedCustom = preset
	}
	return setting
}

func (channel *Channel) SetOtherSettings(setting dto.ChannelOtherSettings) {
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		common.SysLog(common.LogText("failed to marshal setting: channel_id=%d, error=%v", channel.Id, err))
		return
	}
	channel.OtherSettings = string(settingBytes)
}

func (channel *Channel) GetParamOverride() map[string]any {
	paramOverride := make(map[string]any)
	if channel.ParamOverride != nil && *channel.ParamOverride != "" {
		err := common.Unmarshal([]byte(*channel.ParamOverride), &paramOverride)
		if err != nil {
			common.SysLog(common.LogText("failed to unmarshal param override: channel_id=%d, error=%v", channel.Id, err))
		}
	}
	return paramOverride
}

func (channel *Channel) GetHeaderOverride() map[string]any {
	headerOverride := make(map[string]any)
	if channel.HeaderOverride != nil && *channel.HeaderOverride != "" {
		err := common.Unmarshal([]byte(*channel.HeaderOverride), &headerOverride)
		if err != nil {
			common.SysLog(common.LogText("failed to unmarshal header override: channel_id=%d, error=%v", channel.Id, err))
		}
	}
	return headerOverride
}

func GetChannelsByIds(ids []int) ([]*Channel, error) {
	var channels []*Channel
	err := DB.Where("id in (?)", ids).Find(&channels).Error
	return channels, err
}

func BatchSetChannelTag(ids []int, tag *string) error {
	// 开启事务
	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}

	// 更新标签
	err := tx.Model(&Channel{}).Where("id in (?)", ids).Update("tag", tag).Error
	if err != nil {
		tx.Rollback()
		return err
	}

	// Read our uncommitted tag changes before rebuilding abilities.
	var channels []*Channel
	err = tx.Where("id in (?)", ids).Find(&channels).Error
	if err != nil {
		tx.Rollback()
		return err
	}

	for _, channel := range channels {
		err = channel.UpdateAbilities(tx)
		if err != nil {
			tx.Rollback()
			return err
		}
	}

	// 提交事务
	if err = tx.Commit().Error; err != nil {
		return err
	}
	BumpSyncTopic(SyncTopicChannels)
	return nil
}

// CountAllChannels returns total channels in DB
func CountAllChannels() (int64, error) {
	var total int64
	err := DB.Model(&Channel{}).Count(&total).Error
	return total, err
}

// CountAllTags returns number of non-empty distinct tags
func CountAllTags() (int64, error) {
	return CountChannelTags(DB.Model(&Channel{}))
}

func CountChannelTags(query *gorm.DB) (int64, error) {
	var total int64
	err := query.Where("tag is not null AND tag != ''").Distinct("tag").Count(&total).Error
	return total, err
}

func HasUntaggedChannels(query *gorm.DB) (bool, error) {
	var count int64
	err := query.Where("tag IS NULL OR tag = ''").Limit(1).Count(&count).Error
	return count > 0, err
}

// Get channels of specified type with pagination
func GetChannelsByType(startIdx int, num int, idSort bool, channelType int) ([]*Channel, error) {
	var channels []*Channel
	order := "priority desc"
	if idSort {
		order = "id desc"
	}
	err := DB.Where("type = ?", channelType).Order(order).Limit(num).Offset(startIdx).Omit("key").Find(&channels).Error
	return channels, err
}

// Count channels of specific type
func CountChannelsByType(channelType int) (int64, error) {
	var count int64
	err := DB.Model(&Channel{}).Where("type = ?", channelType).Count(&count).Error
	return count, err
}

// Return map[type]count for all channels
func CountChannelsGroupByType() (map[int64]int64, error) {
	type result struct {
		Type  int64 `gorm:"column:type"`
		Count int64 `gorm:"column:count"`
	}
	var results []result
	err := DB.Model(&Channel{}).Select("type, count(*) as count").Group("type").Find(&results).Error
	if err != nil {
		return nil, err
	}
	counts := make(map[int64]int64)
	for _, r := range results {
		counts[r.Type] = r.Count
	}
	return counts, nil
}
