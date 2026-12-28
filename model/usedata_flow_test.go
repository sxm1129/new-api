package model

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedFlowQuotaData(t *testing.T, quotaData QuotaData) {
	t.Helper()
	require.NoError(t, DB.Create(&quotaData).Error)
}

func seedFlowLookupData(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.Create(&Channel{Id: 1, Name: "east"}).Error)
	require.NoError(t, DB.Create(&Channel{Id: 2, Name: "west"}).Error)
	require.NoError(t, DB.Create(&Token{Id: 11, UserId: 1, Key: "sk-primary", Name: "primary"}).Error)
	require.NoError(t, DB.Create(&Token{Id: 22, UserId: 2, Key: "sk-backup", Name: "backup"}).Error)
	require.NoError(t, DB.Delete(&Token{Id: 11}).Error)
}

func TestGetFlowQuotaDataUsesQuotaDataRoleSpecificDimensions(t *testing.T) {
	truncateTables(t)
	seedFlowLookupData(t)

	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		NodeName:  "node-a",
		TokenID:   11,
		UseGroup:  "vip",
		ModelName: "gpt-a",
		ChannelID: 1,
		CreatedAt: 1000,
		Count:     2,
		Quota:     100,
		TokenUsed: 40,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		NodeName:  "node-a",
		TokenID:   11,
		UseGroup:  "vip",
		ModelName: "gpt-a",
		ChannelID: 1,
		CreatedAt: 1100,
		Count:     1,
		Quota:     50,
		TokenUsed: 20,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		NodeName:  "node-a",
		TokenID:   11,
		UseGroup:  "vip",
		ModelName: "gpt-a",
		ChannelID: 2,
		CreatedAt: 1200,
		Count:     1,
		Quota:     25,
		TokenUsed: 10,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    2,
		Username:  "bob",
		NodeName:  "node-b",
		TokenID:   22,
		UseGroup:  "default",
		ModelName: "gpt-b",
		ChannelID: 1,
		CreatedAt: 1300,
		Count:     3,
		Quota:     70,
		TokenUsed: 30,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		ModelName: "legacy",
		CreatedAt: 1400,
		Count:     99,
		Quota:     999,
		TokenUsed: 999,
	})

	rootRows, err := GetFlowQuotaData(900, 2000, "", 0, common.RoleRootUser)
	require.NoError(t, err)
	require.Len(t, rootRows, 3)
	// Token 11 was soft-deleted, so its name is intentionally left empty for the
	// frontend to render a localized "deleted (id)" label instead.
	require.Equal(t, FlowQuotaData{
		UserID:      1,
		Username:    "alice",
		NodeName:    "node-a",
		TokenID:     11,
		TokenName:   "",
		UseGroup:    "vip",
		ChannelID:   1,
		ChannelName: "east",
		ModelName:   "gpt-a",
		TokenUsed:   60,
		Count:       3,
		Quota:       150,
	}, *rootRows[0])
	// A token that still exists resolves to its current name.
	require.Equal(t, 22, rootRows[1].TokenID)
	require.Equal(t, "backup", rootRows[1].TokenName)

	adminRows, err := GetFlowQuotaData(900, 2000, "alice", 0, common.RoleAdminUser)
	require.NoError(t, err)
	require.Len(t, adminRows, 2)
	require.Equal(t, 0, adminRows[0].TokenID)
	require.Empty(t, adminRows[0].TokenName)
	require.Empty(t, adminRows[0].NodeName)
	require.Equal(t, "alice", adminRows[0].Username)
	require.Equal(t, "vip", adminRows[0].UseGroup)
	require.Equal(t, "east", adminRows[0].ChannelName)
	require.Equal(t, 150, adminRows[0].Quota)

	selfRows, err := GetFlowQuotaData(900, 2000, "", 1, common.RoleCommonUser)
	require.NoError(t, err)
	require.Len(t, selfRows, 1)
	require.Empty(t, selfRows[0].Username)
	require.Equal(t, 0, selfRows[0].ChannelID)
	require.Empty(t, selfRows[0].ChannelName)
	require.Empty(t, selfRows[0].TokenName)
	require.Equal(t, "vip", selfRows[0].UseGroup)
	require.Equal(t, 175, selfRows[0].Quota)
}

func TestLogQuotaDataSplitsRowsByUseGroupTokenChannelAndNode(t *testing.T) {
	truncateTables(t)
	enabled := common.DataExportEnabled
	common.DataExportEnabled = true
	t.Cleanup(func() { common.DataExportEnabled = enabled })
	CacheQuotaDataLock.Lock()
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3661,
		UseGroup:  "vip",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     100,
		TokenUsed: 40,
	})
	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3700,
		UseGroup:  "vip",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     50,
		TokenUsed: 20,
	})
	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3700,
		UseGroup:  "default",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     25,
		TokenUsed: 10,
	})

	saveQuotaDataCache(t.Context())

	var rows []QuotaData
	require.NoError(t, DB.Order("quota DESC").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, int64(3600), rows[0].CreatedAt)
	require.Equal(t, "vip", rows[0].UseGroup)
	require.Equal(t, 11, rows[0].TokenID)
	require.Equal(t, 1, rows[0].ChannelID)
	require.Equal(t, "node-a", rows[0].NodeName)
	require.Equal(t, 2, rows[0].Count)
	require.Equal(t, 150, rows[0].Quota)
	require.Equal(t, 60, rows[0].TokenUsed)
	require.Equal(t, "default", rows[1].UseGroup)
	require.Equal(t, 25, rows[1].Quota)
}

func TestSaveQuotaDataCacheSerializesConcurrentFlushes(t *testing.T) {
	truncateTables(t)
	enabled := common.DataExportEnabled
	common.DataExportEnabled = true
	t.Cleanup(func() { common.DataExportEnabled = enabled })
	CacheQuotaDataLock.Lock()
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	firstUpdateEntered := make(chan struct{})
	releaseFirstUpdate := make(chan struct{})
	var pauseOnce sync.Once
	const callbackName = "test:pause_first_quota_data_update"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "quota_data" {
			pauseOnce.Do(func() {
				close(firstUpdateEntered)
				<-releaseFirstUpdate
			})
		}
	}))
	t.Cleanup(func() {
		_ = DB.Callback().Update().Remove(callbackName)
	})

	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3661,
		UseGroup:  "vip",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     100,
		TokenUsed: 40,
	})

	var wg sync.WaitGroup
	wg.Go(func() {
		SaveQuotaDataCache()
	})
	<-firstUpdateEntered
	assert.False(t, saveQuotaDataMu.TryLock(), "flush mutex must stay held across DB write")

	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3700,
		UseGroup:  "vip",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     50,
		TokenUsed: 20,
	})
	bFinished := make(chan struct{})
	wg.Go(func() {
		SaveQuotaDataCache()
		close(bFinished)
	})

	select {
	case <-bFinished:
		t.Fatal("concurrent SaveQuotaDataCache returned while first flush was still active")
	default:
	}

	close(releaseFirstUpdate)
	wg.Wait()

	var rows []QuotaData
	require.NoError(t, DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, 2, rows[0].Count)
	assert.Equal(t, 150, rows[0].Quota)
	assert.Equal(t, 60, rows[0].TokenUsed)
}

func TestSaveQuotaDataCacheSkipsCreateOnUpdateError(t *testing.T) {
	truncateTables(t)
	enabled := common.DataExportEnabled
	common.DataExportEnabled = true
	t.Cleanup(func() { common.DataExportEnabled = enabled })
	CacheQuotaDataLock.Lock()
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	const callbackName = "test:fail_quota_data_update"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "quota_data" {
			_ = tx.AddError(errors.New("forced update failure"))
		}
	}))
	t.Cleanup(func() {
		_ = DB.Callback().Update().Remove(callbackName)
	})

	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3600,
		Quota:     100,
		TokenUsed: 40,
	})

	SaveQuotaDataCache()

	require.NoError(t, DB.Callback().Update().Remove(callbackName))
	var count int64
	require.NoError(t, DB.Model(&QuotaData{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestQuotaDataUpdaterStartsStopsAndRestarts(t *testing.T) {
	truncateTables(t)
	oldEnabled, oldInterval := common.DataExportEnabled, common.DataExportInterval
	common.DataExportEnabled = true
	common.DataExportInterval = 10
	t.Cleanup(func() {
		StopQuotaDataUpdater()
		common.DataExportEnabled = oldEnabled
		common.DataExportInterval = oldInterval
	})

	var flushes atomic.Int32
	flushed := make(chan struct{}, 2)
	const callbackName = "test:count_quota_data_create"
	require.NoError(t, DB.Callback().Create().After("gorm:create").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "quota_data" {
			flushes.Add(1)
			select {
			case flushed <- struct{}{}:
			default:
			}
		}
	}))
	t.Cleanup(func() {
		_ = DB.Callback().Create().Remove(callbackName)
	})

	CacheQuotaDataLock.Lock()
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()
	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3600,
		Quota:     10,
	})

	stop1 := StartQuotaDataUpdater()
	<-flushed
	require.NoError(t, stop1(t.Context()))
	require.NoError(t, stop1(t.Context()))
	StopQuotaDataUpdater()
	assert.Equal(t, int32(1), flushes.Load())

	stop2 := StartQuotaDataUpdater()
	require.NoError(t, stop2(t.Context()))
	quotaDataMu.Lock()
	running := quotaDataRunning
	quotaDataMu.Unlock()
	assert.False(t, running)
}

func TestDashboardShutdownDuringPeriodicSave(t *testing.T) {
	truncateTables(t)
	enabled, interval := common.DataExportEnabled, common.DataExportInterval
	common.DataExportEnabled, common.DataExportInterval = true, 1
	t.Cleanup(func() {
		common.DataExportEnabled, common.DataExportInterval = enabled, interval
	})
	db, err := DB.DB()
	require.NoError(t, err)

	for _, recoverDB := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			// Occupy the fixture's only connection before the first save.
			conn, err := db.Conn(t.Context())
			require.NoError(t, err)
			params := QuotaDataLogParams{UserID: 1, ModelName: "test", CreatedAt: 3661, Quota: 100}
			LogQuotaData(params)
			stop := StartQuotaDataUpdater()
			synctest.Wait()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if !recoverDB {
				require.ErrorIs(t, stop(ctx), context.DeadlineExceeded)
				synctest.Wait()
				require.NoError(t, conn.Close())
				return
			}
			// A request finishing during the write belongs to the final save.
			params.Quota = 50
			LogQuotaData(params)
			require.NoError(t, conn.Close())
			require.NoError(t, stop(ctx))
		})
		var rows []QuotaData
		require.NoError(t, DB.Find(&rows).Error)
		if recoverDB {
			require.Len(t, rows, 1)
			assert.Equal(t, 2, rows[0].Count)
			assert.Equal(t, 150, rows[0].Quota)
		} else {
			assert.Empty(t, rows)
		}
	}
}
