package batchsql

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSafeNegateInt64AvoidsMinInt64Overflow(t *testing.T) {
	assert.Equal(t, int64(math.MaxInt64), safeNegateInt64(math.MinInt64))
	assert.Equal(t, int64(-42), safeNegateInt64(42))
	assert.Equal(t, int64(42), safeNegateInt64(-42))
	assert.Equal(t, int64(0), safeNegateInt64(0))
}

func TestUpdaterFlushRequeuesFailedChunksForRetry(t *testing.T) {
	oldMainType := common.MainDatabaseType()
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() { common.SetMainDatabaseType(oldMainType) })

	db, err := gorm.Open(sqlite.Open("file:batchsql-requeue?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Channel{}))
	require.NoError(t, db.Create(&model.Channel{Id: 7, Name: "c7", UsedQuota: 10}).Error)

	u := NewUpdater(0)
	require.True(t, u.Record(model.BatchUpdateTypeChannelUsedQuota, 7, 25))

	const cbName = "batchsql:fail-once"
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		tx.AddError(errors.New("transient write failure"))
	}))
	u.Flush(db)
	require.NoError(t, db.Callback().Update().Remove(cbName))

	var afterFail model.Channel
	require.NoError(t, db.First(&afterFail, 7).Error)
	assert.Equal(t, int64(10), afterFail.UsedQuota)

	u.Flush(db)
	var afterRetry model.Channel
	require.NoError(t, db.First(&afterRetry, 7).Error)
	assert.Equal(t, int64(35), afterRetry.UsedQuota, "failed chunk must be requeued and applied on next flush")

	// FlushStores must return true (requeueing failed rows internally) so BatchFlushHook never double-applies committed rows.
	stores := make([]map[int]int, model.BatchUpdateTypeCount)
	for i := range stores {
		stores[i] = make(map[int]int)
	}
	stores[model.BatchUpdateTypeChannelUsedQuota][7] = 5
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		tx.AddError(errors.New("transient write failure"))
	}))
	assert.True(t, u.FlushStores(db, stores))
	require.NoError(t, db.Callback().Update().Remove(cbName))
	u.Flush(db)
	require.NoError(t, db.First(&afterRetry, 7).Error)
	assert.Equal(t, int64(40), afterRetry.UsedQuota)

	next, overflow := saturatingAddInt(math.MinInt, -10)
	assert.True(t, overflow)
	assert.Equal(t, math.MinInt, next)

	// Shutdown must return an error when the final drain fails to flush rows within ctx.
	prevDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = prevDB })
	u2 := NewUpdater(time.Hour)
	u2.Record(model.BatchUpdateTypeChannelUsedQuota, 7, 11)
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cbName+"_shutdown", func(tx *gorm.DB) {
		tx.AddError(errors.New("shutdown write failure"))
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName + "_shutdown") })
	u2.Start()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()
	shutdownErr := u2.Shutdown(shutdownCtx)
	require.Error(t, shutdownErr)
	assert.Contains(t, shutdownErr.Error(), "shutdown flush incomplete")
	// Wait for the draining goroutine to exit before cleanup restores model.DB / closes sqlDB.
	select {
	case <-u2.doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("u2 background goroutine did not exit after shutdown timeout")
	}
}

func TestUpdaterShutdownRetriesTransientFailureAndDrains(t *testing.T) {
	oldMainType := common.MainDatabaseType()
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() { common.SetMainDatabaseType(oldMainType) })

	db, err := gorm.Open(sqlite.Open("file:batchsql-shutdown-retry?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Channel{}))
	require.NoError(t, db.Create(&model.Channel{Id: 9, Name: "c9", UsedQuota: 100}).Error)

	prevDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = prevDB })

	const cbName = "batchsql:transient-shutdown"
	remainingFailures := 2
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if remainingFailures > 0 {
			remainingFailures--
			tx.AddError(errors.New("transient db blip"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

	u := NewUpdater(time.Hour)
	u.Record(model.BatchUpdateTypeChannelUsedQuota, 9, 45)
	u.Start()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, u.Shutdown(ctx))
	assert.Zero(t, remainingFailures)

	var got model.Channel
	require.NoError(t, db.First(&got, 9).Error)
	assert.Equal(t, int64(145), got.UsedQuota)
}

func TestUpdaterSQLiteUpdatesSoftDeletedToken(t *testing.T) {
	oldMainType := common.MainDatabaseType()
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() { common.SetMainDatabaseType(oldMainType) })

	db, err := gorm.Open(sqlite.Open("file:batchsql-soft-deleted-token?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Token{}))

	token := model.Token{Id: 21, UserId: 1, Key: "soft-deleted-batch-tok", RemainQuota: 500, UsedQuota: 100}
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, db.Delete(&token).Error)

	u := NewUpdater(time.Hour)
	u.Record(model.BatchUpdateTypeTokenQuota, token.Id, -120)
	u.Flush(db)

	var got model.Token
	require.NoError(t, db.Unscoped().First(&got, token.Id).Error)
	assert.True(t, got.DeletedAt.Valid)
	assert.Equal(t, 380, got.RemainQuota)
	assert.Equal(t, 220, got.UsedQuota)
}

func TestUpdaterSQLiteUpdatesSoftDeletedUserAndShutdownEdgeCases(t *testing.T) {
	oldMainType := common.MainDatabaseType()
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() { common.SetMainDatabaseType(oldMainType) })

	db, err := gorm.Open(sqlite.Open("file:batchsql-soft-deleted-user?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.User{}))

	user := model.User{Id: 31, Username: "soft-del-user", AffCode: "aff-soft-del-31", Quota: 1000, UsedQuota: 100, RequestCount: 2}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Delete(&user).Error)

	u := NewUpdater(time.Hour)
	u.Record(model.BatchUpdateTypeUserQuota, user.Id, -150)
	u.Record(model.BatchUpdateTypeUsedQuota, user.Id, 150)
	u.Record(model.BatchUpdateTypeRequestCount, user.Id, 1)
	u.Flush(db)

	var got model.User
	require.NoError(t, db.Unscoped().First(&got, user.Id).Error)
	assert.True(t, got.DeletedAt.Valid)
	assert.Equal(t, 850, got.Quota)
	assert.Equal(t, 250, got.UsedQuota)
	assert.Equal(t, 3, got.RequestCount)

	// Already-completed Shutdown called with an already-canceled context must return nil.
	prevDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = prevDB })
	uDone := NewUpdater(time.Hour)
	uDone.Start()
	require.NoError(t, uDone.Shutdown(context.Background()))
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, uDone.Shutdown(canceledCtx))

	// Shutdown with nil model.DB must return immediately: error when pending, nil when empty.
	model.DB = nil
	uNilPending := NewUpdater(time.Hour)
	uNilPending.Record(model.BatchUpdateTypeUserQuota, 99, -10)
	uNilPending.Start()
	err = uNilPending.Shutdown(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database is not initialized")

	uNilEmpty := NewUpdater(time.Hour)
	uNilEmpty.Start()
	require.NoError(t, uNilEmpty.Shutdown(context.Background()))
}
