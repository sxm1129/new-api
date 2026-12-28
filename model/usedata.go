package model

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// QuotaData 柱状图数据
type QuotaData struct {
	Id                  int    `json:"id"`
	UserID              int    `json:"user_id" gorm:"index"`
	Username            string `json:"username" gorm:"index:idx_qdt_model_user_name,priority:2;size:64;default:''"`
	ModelName           string `json:"model_name" gorm:"index:idx_qdt_model_user_name,priority:1;size:64;default:''"`
	CreatedAt           int64  `json:"created_at" gorm:"bigint;index:idx_qdt_created_at,priority:2"`
	UseGroup            string `json:"use_group" gorm:"index;size:64;default:''"`
	TokenID             int    `json:"token_id" gorm:"index;default:0"`
	ChannelID           int    `json:"channel_id" gorm:"index;default:0"`
	NodeName            string `json:"node_name" gorm:"index;size:64;default:''"`
	TokenUsed           int    `json:"token_used" gorm:"default:0"`
	Count               int    `json:"count" gorm:"default:0"`
	Quota               int    `json:"quota" gorm:"default:0"`
	CacheReadTokens     int64  `json:"cache_read_tokens" gorm:"default:0"`
	CacheCreationTokens int64  `json:"cache_creation_tokens" gorm:"default:0"`
}

type QuotaDataLogParams struct {
	UserID              int
	Username            string
	ModelName           string
	Quota               int
	CreatedAt           int64
	TokenUsed           int
	CacheReadTokens     int64
	CacheCreationTokens int64
	UseGroup            string
	TokenID             int
	ChannelID           int
	NodeName            string
}

var (
	saveQuotaDataMu  sync.Mutex
	quotaDataMu      sync.Mutex
	quotaDataStopCh  chan struct{}
	quotaDataDoneCh  chan struct{}
	quotaDataCancel  context.CancelFunc
	quotaDataRunning bool
)

func claimQuotaDataUpdater() (context.Context, context.CancelFunc, chan struct{}, chan struct{}, bool) {
	quotaDataMu.Lock()
	defer quotaDataMu.Unlock()
	if quotaDataRunning {
		return nil, nil, nil, nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	quotaDataStopCh = stopCh
	quotaDataDoneCh = doneCh
	quotaDataCancel = cancel
	quotaDataRunning = true
	return ctx, cancel, stopCh, doneCh, true
}

func runClaimedQuotaDataUpdater(ctx context.Context, stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer func() {
		quotaDataMu.Lock()
		if quotaDataStopCh == stopCh {
			quotaDataStopCh = nil
		}
		if quotaDataDoneCh == doneCh {
			quotaDataDoneCh = nil
		}
		quotaDataCancel = nil
		quotaDataRunning = false
		quotaDataMu.Unlock()
	}()
	// Use one writer for periodic and final saves so a shutdown budget covers
	// a write already running at SIGTERM, plus any entries added during it.
	for {
		saveQuotaDataCache(ctx)
		select {
		case <-stopCh:
			saveQuotaDataCache(ctx)
			return
		case <-time.After(time.Duration(max(1, common.DataExportInterval)) * time.Minute):
		}
	}
}

// StartQuotaDataUpdater uses one writer for periodic and final saves. Its
// shutdown budget includes a write that was already running at SIGTERM.
func StartQuotaDataUpdater() func(context.Context) error {
	ctx, cancel, stopCh, doneCh, ok := claimQuotaDataUpdater()
	if !ok {
		return func(context.Context) error { return nil }
	}
	go runClaimedQuotaDataUpdater(ctx, stopCh, doneCh)
	return func(deadline context.Context) error {
		defer cancel()
		quotaDataMu.Lock()
		if quotaDataStopCh == stopCh {
			close(stopCh)
			quotaDataStopCh = nil
		}
		quotaDataMu.Unlock()
		return common.WaitForShutdown(deadline, doneCh)
	}
}

// UpdateQuotaData runs the dashboard export loop until StopQuotaDataUpdater is called.
func UpdateQuotaData() {
	ctx, cancel, stopCh, doneCh, ok := claimQuotaDataUpdater()
	if !ok {
		return
	}
	defer cancel()
	runClaimedQuotaDataUpdater(ctx, stopCh, doneCh)
}

// StopQuotaDataUpdater signals the dashboard export loop to stop and waits
// until it has exited and any in-flight flush has returned.
func StopQuotaDataUpdater() {
	quotaDataMu.Lock()
	stopCh := quotaDataStopCh
	doneCh := quotaDataDoneCh
	if stopCh != nil {
		close(stopCh)
		quotaDataStopCh = nil
	}
	quotaDataMu.Unlock()
	if doneCh != nil {
		<-doneCh
	}
}

var CacheQuotaData = make(map[string]*QuotaData)
var CacheQuotaDataLock = sync.Mutex{}

// QuotaStatsSink is an optional extension seam (ext/scale) to intercept or
// bypass primary-DB quota_data writes when Doris MTMVs serve analytics.
var QuotaStatsSink func(QuotaDataLogParams)

// Optional read extension seams (ext/scale) to serve quota dashboard queries
// from Apache Doris mv_quota_hourly when DORIS_READ_ENABLED=true.
var (
	QuotaDataByUserHook func(userId int, username string, startTime int64, endTime int64) ([]*QuotaData, error)
	QuotaDataAllHook    func(startTime int64, endTime int64) ([]*QuotaData, error)
)

func logQuotaDataCache(quotaData *QuotaData) {
	key := fmt.Sprintf("%d\x00%s\x00%s\x00%d\x00%s\x00%d\x00%d\x00%s",
		quotaData.UserID,
		quotaData.Username,
		quotaData.ModelName,
		quotaData.CreatedAt,
		quotaData.UseGroup,
		quotaData.TokenID,
		quotaData.ChannelID,
		quotaData.NodeName,
	)
	count := quotaData.Count
	quota := quotaData.Quota
	tokenUsed := quotaData.TokenUsed
	cachedQuotaData, ok := CacheQuotaData[key]
	if ok {
		cachedQuotaData.Count += count
		cachedQuotaData.Quota += quota
		cachedQuotaData.TokenUsed += tokenUsed
		cachedQuotaData.CacheReadTokens += quotaData.CacheReadTokens
		cachedQuotaData.CacheCreationTokens += quotaData.CacheCreationTokens
		quotaData = cachedQuotaData
	}
	CacheQuotaData[key] = quotaData
}

func LogQuotaData(params QuotaDataLogParams) {
	if QuotaStatsSink != nil {
		QuotaStatsSink(params)
		return
	}
	// 只精确到小时
	createdAt := params.CreatedAt - (params.CreatedAt % 3600)
	quotaData := &QuotaData{
		UserID:              params.UserID,
		Username:            params.Username,
		ModelName:           params.ModelName,
		CreatedAt:           createdAt,
		UseGroup:            params.UseGroup,
		TokenID:             params.TokenID,
		ChannelID:           params.ChannelID,
		NodeName:            params.NodeName,
		Count:               1,
		Quota:               params.Quota,
		TokenUsed:           params.TokenUsed,
		CacheReadTokens:     max(0, params.CacheReadTokens),
		CacheCreationTokens: max(0, params.CacheCreationTokens),
	}

	CacheQuotaDataLock.Lock()
	defer CacheQuotaDataLock.Unlock()
	logQuotaDataCache(quotaData)
}

// SaveQuotaDataCache flushes cached dashboard statistics to the database.
func SaveQuotaDataCache() {
	saveQuotaDataCache(context.Background())
}

func saveQuotaDataCache(ctx context.Context) {
	if ctx.Err() != nil || !common.DataExportEnabled {
		return
	}
	saveQuotaDataMu.Lock()
	defer saveQuotaDataMu.Unlock()

	// A blocked save must not hold up request completion during HTTP drain.
	CacheQuotaDataLock.Lock()
	pending := CacheQuotaData
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	saved := 0
	for _, quotaData := range pending {
		if ctx.Err() != nil {
			return
		}
		db := DB.WithContext(ctx)
		// Each entry increments count, so an unchanged row cannot be a match.
		result := db.Table("quota_data").
			Where("user_id = ? and username = ? and model_name = ? and created_at = ? and use_group = ? and token_id = ? and channel_id = ? and node_name = ?",
				quotaData.UserID, quotaData.Username, quotaData.ModelName, quotaData.CreatedAt, quotaData.UseGroup, quotaData.TokenID, quotaData.ChannelID, quotaData.NodeName).
			Updates(map[string]any{
				"count":                 gorm.Expr("count + ?", quotaData.Count),
				"quota":                 gorm.Expr("quota + ?", quotaData.Quota),
				"token_used":            gorm.Expr("token_used + ?", quotaData.TokenUsed),
				"cache_read_tokens":     gorm.Expr("cache_read_tokens + ?", quotaData.CacheReadTokens),
				"cache_creation_tokens": gorm.Expr("cache_creation_tokens + ?", quotaData.CacheCreationTokens),
			})
		if result.Error == nil && result.RowsAffected == 0 {
			result = db.Table("quota_data").Create(quotaData)
		}
		if result.Error != nil {
			common.SysError(common.LogText("failed to save dashboard data: %v", result.Error))
			continue
		}
		saved++
	}
	if saved > 0 {
		common.SysLog(common.LogText("saved dashboard data, %d records", saved))
	}
}

func GetQuotaDataByUsername(username string, startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	if QuotaDataByUserHook != nil {
		return QuotaDataByUserHook(0, username, startTime, endTime)
	}
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	err = DB.Table("quota_data").
		Select("user_id, username, model_name, created_at, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used, sum(cache_read_tokens) as cache_read_tokens, sum(cache_creation_tokens) as cache_creation_tokens").
		Where("username = ? and created_at >= ? and created_at <= ?", username, startTime, endTime).
		Group("user_id, username, model_name, created_at").
		Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetQuotaDataByUserId(userId int, startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	if QuotaDataByUserHook != nil {
		return QuotaDataByUserHook(userId, "", startTime, endTime)
	}
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	err = DB.Table("quota_data").
		Select("user_id, username, model_name, created_at, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used, sum(cache_read_tokens) as cache_read_tokens, sum(cache_creation_tokens) as cache_creation_tokens").
		Where("user_id = ? and created_at >= ? and created_at <= ?", userId, startTime, endTime).
		Group("user_id, username, model_name, created_at").
		Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetQuotaDataGroupByUser(startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	err = DB.Table("quota_data").
		Select("username, created_at, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used, sum(cache_read_tokens) as cache_read_tokens, sum(cache_creation_tokens) as cache_creation_tokens").
		Where("created_at >= ? and created_at <= ?", startTime, endTime).
		Group("username, created_at").
		Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetAllQuotaDates(startTime int64, endTime int64, username string) (quotaData []*QuotaData, err error) {
	if username != "" {
		return GetQuotaDataByUsername(username, startTime, endTime)
	}
	if QuotaDataAllHook != nil {
		return QuotaDataAllHook(startTime, endTime)
	}
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	// only select model_name, sum(count) as count, sum(quota) as quota, model_name, created_at from quota_data group by model_name, created_at;
	//err = DB.Table("quota_data").Where("created_at >= ? and created_at <= ?", startTime, endTime).Find(&quotaDatas).Error
	err = DB.Table("quota_data").Select("model_name, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used, sum(cache_read_tokens) as cache_read_tokens, sum(cache_creation_tokens) as cache_creation_tokens, created_at").Where("created_at >= ? and created_at <= ?", startTime, endTime).Group("model_name, created_at").Find(&quotaDatas).Error
	return quotaDatas, err
}
