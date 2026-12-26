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

	// Shutdown must return an error when the final drain fails to flush rows.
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
	shutdownErr := u2.Shutdown(context.Background())
	require.Error(t, shutdownErr)
	assert.Contains(t, shutdownErr.Error(), "shutdown flush incomplete")
}
