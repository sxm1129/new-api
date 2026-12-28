package model

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createReserveTestUser(t *testing.T, quota int) User {
	t.Helper()
	user := User{
		Username:    "reserve-user-" + common.GetRandomString(6),
		Password:    "unused-password-hash",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AuthVersion: 1,
		Quota:       quota,
		AffCode:     "reserve-aff-" + common.GetRandomString(8),
	}
	require.NoError(t, DB.Create(&user).Error)
	return user
}

func createReserveTestToken(t *testing.T, remainQuota int) Token {
	t.Helper()
	token := Token{
		UserId:      1,
		Key:         "reserve-token-" + common.GetRandomString(8),
		Name:        "reserve-test",
		Status:      common.TokenStatusEnabled,
		ExpiredTime: -1,
		RemainQuota: remainQuota,
	}
	require.NoError(t, token.Insert())
	return token
}

func getUserQuotaFromDB(t *testing.T, id int) int {
	t.Helper()
	var user User
	require.NoError(t, DB.Select("quota").First(&user, id).Error)
	return user.Quota
}

func getTokenFromDB(t *testing.T, id int) Token {
	t.Helper()
	var token Token
	require.NoError(t, DB.First(&token, id).Error)
	return token
}

func batchUpdate() error { return errors.Join(flushBatch(context.Background())) }

func resetBatchUpdateTestState(t *testing.T) {
	t.Helper()
	enabled := common.BatchUpdateEnabled
	reset := func(batch bool) {
		batchUpdateMu.Lock()
		defer batchUpdateMu.Unlock()
		common.BatchUpdateEnabled = batch
		batchUpdateStores = make(map[batchRow]batchDelta)
		writingBatch = nil
	}
	reset(false)
	t.Cleanup(func() { reset(enabled) })
}

func TestTryReserveQuotaWithoutRedis(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)

	user := createReserveTestUser(t, 100)
	reserved, err := TryReserveUserQuota(user.Id, 60)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 40, getUserQuotaFromDB(t, user.Id))

	reserved, err = TryReserveUserQuota(user.Id, 41)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 40, getUserQuotaFromDB(t, user.Id))

	token := createReserveTestToken(t, 80)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 25, false)
	require.NoError(t, err)
	assert.True(t, reserved)
	reloaded := getTokenFromDB(t, token.Id)
	assert.Equal(t, 55, reloaded.RemainQuota)
	assert.Equal(t, 25, reloaded.UsedQuota)

	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 56, false)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 55, getTokenFromDB(t, token.Id).RemainQuota)
}

func TestRedisBatchReserveNeverFallsBackToStaleDatabaseBalance(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true

	user := createReserveTestUser(t, 10)
	reserved, err := TryReserveUserQuota(user.Id, 8)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 2, getUserQuotaFromDB(t, user.Id), "spendable balances are durable before flushing statistics")

	reserved, err = TryReserveUserQuota(user.Id, 3)
	require.NoError(t, err)
	assert.False(t, reserved, "stale DB balance must not authorize a second spend")
	cachedUser, err := GetUserCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 2, cachedUser.Quota)

	token := createReserveTestToken(t, 9)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 7, false)
	require.NoError(t, err)
	assert.True(t, reserved)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 3, false)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 2, getTokenFromDB(t, token.Id).RemainQuota)

	require.NoError(t, batchUpdate())
	assert.Equal(t, 2, getUserQuotaFromDB(t, user.Id))
	reloadedToken := getTokenFromDB(t, token.Id)
	assert.Equal(t, 2, reloadedToken.RemainQuota)
	assert.Equal(t, 7, reloadedToken.UsedQuota)
}

func TestWalletSettlementPreservesRedisReservations(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "direct"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			useUserCacheMiniRedis(t)
			common.BatchUpdateEnabled = batch
			user := createReserveTestUser(t, 100)
			token := createReserveTestToken(t, 100)
			require.NoError(t, populateUserCache(user))
			_, err := cacheInitToken(token)
			require.NoError(t, err)
			// Untouched SQL snapshots defer to SQL on reserve (so a stale cache
			// cannot survive a Redis outage). Clear QuotaSnapshot to simulate
			// live counters that already carry an unpersisted peer reservation.
			require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(user.Id), "QuotaSnapshot").Err())
			require.NoError(t, common.RDB.HDel(t.Context(), getTokenCacheKey(token.Key), "QuotaSnapshot").Err())
			// A reservation that has not reached this instance's queue or SQL.
			result, _, err := cacheTryReserveUserQuota(user.Id, 20)
			require.NoError(t, err)
			require.Equal(t, cacheQuotaOK, result)
			result, _, err = cacheTryReserveTokenQuota(token.Id, token.Key, 20)
			require.NoError(t, err)
			require.Equal(t, cacheQuotaOK, result)
			require.NoError(t, SettleWalletQuota(user.Id, 30, &SettlementToken{ID: token.Id, Key: token.Key}))
			if batch {
				assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
				require.NoError(t, batchUpdate())
			}
			assert.Equal(t, 70, getUserQuotaFromDB(t, user.Id))
			assert.Equal(t, 70, getTokenFromDB(t, token.Id).RemainQuota)
			cachedUser, err := cacheGetUserBase(user.Id)
			require.NoError(t, err)
			cachedToken, err := cacheGetTokenByKey(token.Key)
			require.NoError(t, err)
			assert.Equal(t, 50, cachedUser.Quota)
			assert.Equal(t, 50, cachedToken.RemainQuota)
			assert.Equal(t, 50, cachedToken.UsedQuota)
		})
	}
}

func TestSettlementAfterTokenDeletion(t *testing.T) {
	truncateTables(t)
	user := createReserveTestUser(t, 100)
	token := Token{UserId: user.Id, Key: "deleted-in-flight", RemainQuota: 100}
	require.NoError(t, DB.Create(&token).Error)
	require.NoError(t, DB.Delete(&token).Error)
	require.NoError(t, SettleWalletQuota(user.Id, 40, &SettlementToken{ID: token.Id, Key: token.Key}))
	assert.Equal(t, 60, getUserQuotaFromDB(t, user.Id))
	var stored Token
	require.NoError(t, DB.Unscoped().First(&stored, token.Id).Error)
	assert.True(t, stored.DeletedAt.Valid)
	assert.Equal(t, 40, stored.UsedQuota)
}

func TestBatchUpdateAccumulatesTwoMaximumRequestCharges(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true

	user := createReserveTestUser(t, common.MaxQuota*2+100)
	require.NoError(t, DecreaseUserQuota(user.Id, common.MaxQuota, false))
	require.NoError(t, DecreaseUserQuota(user.Id, common.MaxQuota, false))

	require.NoError(t, batchUpdate())
	assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
}

func TestBatchUpdateAccumulatorSaturatesOverflow(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	for _, tc := range []struct{ limit, delta int }{{math.MaxInt, 1}, {math.MinInt, -1}} {
		user := createReserveTestUser(t, 0)
		addNewRecord(BatchUpdateTypeUserQuota, user.Id, tc.limit)
		addNewRecord(BatchUpdateTypeUserQuota, user.Id, tc.delta)
		quota, err := GetSettledUserQuota(user.Id)
		require.NoError(t, err)
		assert.Equal(t, tc.limit, quota)
	}
}

func TestReserveFallsBackToDatabaseWhenRedisIsUnavailable(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)

	user := createReserveTestUser(t, 20)
	require.NoError(t, populateUserCache(user))
	server.Close()

	// Redis 故障时降级为数据库条件更新：服务保持可用且不会超扣。
	reserved, err := TryReserveUserQuota(user.Id, 5)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 15, getUserQuotaFromDB(t, user.Id))

	reserved, err = TryReserveUserQuota(user.Id, 16)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 15, getUserQuotaFromDB(t, user.Id))
}

func TestFailedReserveDoesNotRestoreDeletedAccountsFromCache(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)

	user := createReserveTestUser(t, 10)
	require.NoError(t, populateUserCache(user))
	require.NoError(t, DB.Delete(&user).Error)

	reserved, err := TryReserveUserQuota(user.Id, 6)
	assert.False(t, reserved)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, cacheErr := GetUserCache(user.Id)
	assert.ErrorIs(t, cacheErr, gorm.ErrRecordNotFound)

	token := createReserveTestToken(t, 12)
	_, err = GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	require.NoError(t, DB.Delete(&token).Error)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 7, false)
	assert.False(t, reserved)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, cacheErr = GetTokenByKey(token.Key, false)
	assert.ErrorIs(t, cacheErr, gorm.ErrRecordNotFound)
}

func TestTokenQuotaChangesVisibleToNextRequest(t *testing.T) {
	for name, batch := range map[string]bool{"direct": false, "batch": true} {
		t.Run(name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			useUserCacheMiniRedis(t)
			common.BatchUpdateEnabled = batch
			token := createReserveTestToken(t, 20)
			_, err := ValidateUserToken(token.Key)
			require.NoError(t, err)
			require.NoError(t, DecreaseTokenQuota(token.Id, token.Key, 20))
			_, err = ValidateUserToken(token.Key)
			require.ErrorIs(t, err, ErrTokenInvalid)
			require.NoError(t, IncreaseTokenQuota(token.Id, token.Key, 5))
			current, err := ValidateUserToken(token.Key)
			require.NoError(t, err)
			assert.Equal(t, 5, current.RemainQuota)
			assert.Equal(t, 15, current.UsedQuota)
			assert.Equal(t, 5, getTokenFromDB(t, token.Id).RemainQuota)
		})
	}
}

func TestRejectedWalletReservationPreservesConcurrentBatchDebit(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	user := createReserveTestUser(t, 100)
	require.NoError(t, populateUserCache(user))
	// Another deployment has committed a charge outside this Redis.
	require.NoError(t, decreaseUserQuota(user.Id, 10))
	// Clear QuotaSnapshot to simulate a live counter that carries peer deltas.
	require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(user.Id), "QuotaSnapshot").Err())

	// The batch writer shares the same live counter. Its debit lands
	// between our Redis reservation and the failed conditional UPDATE.
	const callback = "test:batch_settlement_during_reservation"
	updates := DB.Callback().Update()
	require.NoError(t, updates.Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		common.BatchUpdateEnabled = true
		defer func() { common.BatchUpdateEnabled = false }()
		require.NoError(t, SettleWalletQuota(user.Id, 60, nil))
	}))
	ok, err := TryReserveUserQuota(user.Id, 100)
	require.NoError(t, updates.Remove(callback))
	require.NoError(t, err)
	require.False(t, ok)
	common.BatchUpdateEnabled = true
	ok, err = TryReserveUserQuota(user.Id, 60)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, batchUpdate())
	assert.Equal(t, 30, getUserQuotaFromDB(t, user.Id))
}

func TestFailedWalletReservationDoesNotCreditReloadedBalance(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)
	user := createReserveTestUser(t, 100)
	require.NoError(t, populateUserCache(user))

	// The replacement hash never saw the debit. Adding the reservation
	// back to it would create spendable credit after an SQL failure.
	const callback = "test:reload_wallet_before_failed_update"
	updates := DB.Callback().Update()
	require.NoError(t, updates.Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		server.FlushAll()
		require.NoError(t, populateUserCache(user))
		tx.AddError(gorm.ErrInvalidTransaction)
	}))
	t.Cleanup(func() { require.NoError(t, updates.Remove(callback)) })
	ok, err := TryReserveUserQuota(user.Id, 60)
	require.ErrorIs(t, err, gorm.ErrInvalidTransaction)
	assert.False(t, ok)
	balance, err := GetUserQuota(user.Id, false)
	require.NoError(t, err)
	assert.Equal(t, 100, balance)
	assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
}

func TestTokenCacheInitPreservesLiveQuotaAndFenceBlocksStaleSnapshot(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)

	token := createReserveTestToken(t, 100)
	loaded, err := GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	stale := *loaded

	// This gateway must also preserve a pre-upgrade peer's pending debit.
	require.NoError(t, common.RDB.HDel(t.Context(), getTokenCacheKey(token.Key), "QuotaSnapshot").Err())
	result, _, err := cacheTryReserveTokenQuota(token.Id, token.Key, 70)
	require.NoError(t, err)
	require.Equal(t, cacheQuotaOK, result)

	// 已存在的哈希只刷新 TTL：数据库快照不得覆盖已被原子预扣的余额。
	code, err := cacheInitToken(stale)
	require.NoError(t, err)
	assert.Equal(t, 2, code)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 30, cached.RemainQuota)

	// 变更期间：fence 删除缓存并拦截并发读者手中的过期快照。
	require.NoError(t, invalidateTokenCacheForMutation(token.Key))
	code, err = cacheInitToken(stale)
	require.NoError(t, err)
	assert.Zero(t, code, "the pre-mutation snapshot must not be published while fenced")
	_, err = cacheGetTokenByKey(token.Key)
	assert.Error(t, err)

	// fence 过期后可重新从数据库水合。
	server.FastForward(time.Duration(tokenCacheFenceSeconds+1) * time.Second)
	fresh, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.Equal(t, 100, fresh.RemainQuota)
	cached, err = cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 100, cached.RemainQuota)
}

func TestBatchUserWriteFailureDoesNotBlockOthers(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	a := createReserveTestUser(t, 1000)
	b := createReserveTestUser(t, 1000)
	require.NoError(t, DB.Exec("CREATE TRIGGER reject_one BEFORE UPDATE ON users WHEN OLD.id = "+strconv.Itoa(a.Id)+" BEGIN SELECT RAISE(ABORT, 'write rejected'); END").Error)
	t.Cleanup(func() { DB.Exec("DROP TRIGGER IF EXISTS reject_one") })

	addNewRecord(BatchUpdateTypeUserQuota, a.Id, -100)
	require.Error(t, batchUpdate())
	addNewRecord(BatchUpdateTypeUserQuota, b.Id, -80)
	require.Error(t, batchUpdate())
	assert.Equal(t, 920, getUserQuotaFromDB(t, b.Id))
	quota, err := GetSettledUserQuota(a.Id)
	require.NoError(t, err)
	assert.Equal(t, 900, quota)

	require.NoError(t, DB.Exec("DROP TRIGGER reject_one").Error)
	addNewRecord(BatchUpdateTypeUserQuota, a.Id, 20)
	require.NoError(t, batchUpdate())
	assert.Equal(t, 920, getUserQuotaFromDB(t, a.Id))
	assert.Equal(t, 920, getUserQuotaFromDB(t, b.Id))
}

func TestBatchReminderAcrossFlush(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user := createReserveTestUser(t, 1000)
	// Start with an empty queue. Both the first read and its retry cross a flush.
	const name = "test:flush_after_wallet_read"
	flushed := 0
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && flushed < 2 {
			flushed++
			if flushed == 1 {
				addNewRecord(BatchUpdateTypeUserQuota, user.Id, -75)
			}
			tx.AddError(batchUpdate())
			if flushed == 1 {
				addNewRecord(BatchUpdateTypeUserQuota, user.Id, -25)
			}
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Query().Remove(name) })
	balance, err := GetSettledUserQuota(user.Id)
	require.NoError(t, err)
	require.Equal(t, 2, flushed)
	assert.Equal(t, 900, balance)
}

func TestBatchShutdownInterruptsPeriodicWrite(t *testing.T) {
	resetBatchUpdateTestState(t)
	// Cancelling a transaction can discard its connection and an in-memory DB.
	original, interval := DB, common.BatchUpdateInterval
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "batch.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		DB, common.BatchUpdateInterval = original, interval
		_ = sqlDB.Close()
	})
	DB, common.BatchUpdateInterval = db, 1
	common.BatchUpdateEnabled = true
	require.NoError(t, db.AutoMigrate(&User{}))
	a, b := createReserveTestUser(t, 1000), createReserveTestUser(t, 1000)

	entered := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:hold_periodic_write", func(tx *gorm.DB) {
		select {
		case <-entered:
			return
		default:
			close(entered)
		}
		select {
		case <-tx.Statement.Context.Done():
			tx.AddError(tx.Statement.Context.Err())
		case <-ctx.Done():
			tx.AddError(ctx.Err())
		}
	}))
	addNewRecord(BatchUpdateTypeUserQuota, a.Id, -90)
	stop := InitBatchUpdater()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("periodic write did not start")
	}
	addNewRecord(BatchUpdateTypeUserQuota, b.Id, -80)
	require.NoError(t, stop(ctx))
	assert.Equal(t, 910, getUserQuotaFromDB(t, a.Id))
	assert.Equal(t, 920, getUserQuotaFromDB(t, b.Id))
}

func TestBatchShutdownPersistsFinalCharge(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user := createReserveTestUser(t, 1000)
	token := createReserveTestToken(t, 1000)
	oldInterval := common.BatchUpdateInterval
	common.BatchUpdateInterval = 3600
	t.Cleanup(func() { common.BatchUpdateInterval = oldInterval })
	stop := InitBatchUpdater()
	require.NoError(t, SettleWalletQuota(user.Id, 100, &SettlementToken{ID: token.Id, Key: token.Key}))
	require.NoError(t, DB.Delete(&token).Error)

	// A temporary wallet failure must not lose the charge or replay the token debit.
	const hook = "test:shutdown_wallet_retry"
	failures := 2
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && failures > 0 {
			failures--
			tx.AddError(errors.New("wallet temporarily unavailable"))
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Update().Remove(hook) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, stop(ctx))
	assert.Zero(t, failures)
	assert.Equal(t, 900, getUserQuotaFromDB(t, user.Id))
	var deleted Token
	require.NoError(t, DB.Unscoped().First(&deleted, token.Id).Error)
	assert.Equal(t, 900, deleted.RemainQuota)
	assert.True(t, deleted.DeletedAt.Valid)
}

func TestBatchRetriesOnlyConfirmedFailures(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user := createReserveTestUser(t, 1000)
	sqlDB, err := DB.DB()
	require.NoError(t, err)
	originalPool, originalStatementPool := DB.ConnPool, DB.Statement.ConnPool
	pool := &batchCommitPool{ConnPool: sqlDB}
	pool.nextCommit = func(tx *sql.Tx) error {
		if err := tx.Commit(); err != nil {
			return err
		}
		return errors.New("COMMIT succeeded but its response was lost")
	}
	DB.ConnPool, DB.Statement.ConnPool = pool, pool
	defer func() { DB.ConnPool, DB.Statement.ConnPool = originalPool, originalStatementPool }()
	addNewRecord(BatchUpdateTypeUserQuota, user.Id, -100)
	require.ErrorIs(t, batchUpdate(), ErrSettlementCommitUnknown)
	addNewRecord(BatchUpdateTypeUserQuota, user.Id, -50)
	require.NoError(t, batchUpdate())
	assert.Equal(t, 850, getUserQuotaFromDB(t, user.Id))

	// Stop the periodic writer after the update returned but before sql.Tx.Commit.
	// The debit must either commit or remain available to the shutdown flush.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pool.nextCommit = func(tx *sql.Tx) error {
		cancel()
		return tx.Commit()
	}
	addNewRecord(BatchUpdateTypeUserQuota, user.Id, -20)
	_, uncertain := flushBatch(ctx)
	require.NoError(t, uncertain)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NoError(t, batchUpdate())
	assert.Equal(t, 830, getUserQuotaFromDB(t, user.Id))

	// A driver that could not send COMMIT reports ErrBadConn. Only this
	// confirmed failure should rejoin the queue during shutdown.
	pool.nextCommit = func(tx *sql.Tx) error {
		if err := tx.Rollback(); err != nil {
			return err
		}
		return driver.ErrBadConn
	}
	addNewRecord(BatchUpdateTypeUserQuota, user.Id, -90)
	shutdown, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	require.NoError(t, drainBatch(shutdown))
	assert.Equal(t, 740, getUserQuotaFromDB(t, user.Id))
}

func TestBatchModeApplyQuotaPreservesBatchMarker(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	mr := useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true

	user := createReserveTestUser(t, 1000)
	require.NoError(t, populateUserCache(user))
	require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(user.Id), "QuotaSnapshot").Err())
	// Request A reserves 100 (SQL=900, Redis=900, BatchQuota=1) and settles 900 (delta=+800 -> queue -800, Redis=100, BatchQuota=1).
	ok, err := TryReserveUserQuota(user.Id, 100)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, SettleWalletQuota(user.Id, 800, nil))

	// Request B reserves 100 (SQL=800, Redis=0) then refunds synchronously via ApplyUserQuotaDelta.
	ok, err = TryReserveUserQuota(user.Id, 100)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, DefaultQuotaWrites.ApplyUserQuotaDelta(user.Id, 100))
	assert.Equal(t, 900, getUserQuotaFromDB(t, user.Id))
	assert.Equal(t, "1", mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
	assert.Equal(t, "100", mr.HGet(getUserCacheKey(user.Id), "Quota"))

	// Request C must still be vetoed by Redis (100 < 900) rather than rehydrating SQL=900 and overdrawing after flush.
	ok, err = TryReserveUserQuota(user.Id, 900)
	require.NoError(t, err)
	assert.False(t, ok, "refund must preserve BatchQuota veto until batch queue drains")
	ok, err = TryReserveUserQuota(user.Id, 100)
	require.NoError(t, err)
	assert.True(t, ok)

	// Token hash: keep QuotaSnapshot equal to post-refund RemainQuota to prove
	// tokenQuotaReserveScript still honors BatchQuota and vetoes overspend.
	tokenUser := createReserveTestUser(t, 1000)
	token := createReserveTestToken(t, 900)
	_, err = cacheInitToken(token)
	require.NoError(t, err)
	require.NoError(t, SettleWalletQuota(tokenUser.Id, 100, &SettlementToken{ID: token.Id, Key: token.Key}))
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"))
	assert.Equal(t, "800", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"))
	assert.Equal(t, "900", mr.HGet(getTokenCacheKey(token.Key), "QuotaSnapshot"))
	require.NoError(t, DefaultQuotaWrites.ApplyTokenQuotaDelta(token.Id, token.Key, 100))
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"))
	assert.Equal(t, "900", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"))
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 1000, false)
	require.NoError(t, err)
	assert.False(t, ok, "token BatchQuota must veto spend even when RemainQuota equals QuotaSnapshot")
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 100, false)
	require.NoError(t, err)
	assert.True(t, ok)

	// Generation fence: cold commit (empty captured generation) must never double-apply
	// onto a newer BatchQuota hash hydrated after SQL commit.
	fenceUser := createReserveTestUser(t, 1500)
	require.NoError(t, populateUserCache(fenceUser))
	require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(fenceUser.Id), "QuotaSnapshot").Err())
	ok, err = TryReserveUserQuota(fenceUser.Id, 100)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, SettleWalletQuota(fenceUser.Id, 600, nil))
	syncCommittedUserQuotaDelta(fenceUser.Id, 500, "")
	assert.Equal(t, "800", mr.HGet(getUserCacheKey(fenceUser.Id), "Quota"))
	assert.Equal(t, "1", mr.HGet(getUserCacheKey(fenceUser.Id), "BatchQuota"))
	syncCommittedTokenQuotaDelta(token.Id, token.Key, 500, "")
	assert.Equal(t, "800", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"))

	// Direct-only user hash (no BatchQuota) is still invalidated on ApplyUserQuotaDelta.
	directUser := createReserveTestUser(t, 500)
	_, err = GetUserCache(directUser.Id)
	require.NoError(t, err)
	assert.Empty(t, mr.HGet(getUserCacheKey(directUser.Id), "BatchQuota"))
	require.NoError(t, DefaultQuotaWrites.ApplyUserQuotaDelta(directUser.Id, 50))
	assert.False(t, mr.Exists(getUserCacheKey(directUser.Id)))

	// Drain queued batch charges and confirm final SQL balances match Redis vetoes without overdraft.
	require.NoError(t, batchUpdate())
	assert.Equal(t, 0, getUserQuotaFromDB(t, user.Id))
	assert.Equal(t, 900, getUserQuotaFromDB(t, tokenUser.Id))
	assert.Equal(t, 800, getTokenFromDB(t, token.Id).RemainQuota)
	assert.Equal(t, 800, getUserQuotaFromDB(t, fenceUser.Id))
}

func TestBatchModeNaturalHydrationVetoesOverdraftAndRehydratesOnMiss(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	mr := useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true

	// Naturally hydrate user and token without stripping QuotaSnapshot.
	user := createReserveTestUser(t, 1000)
	token := createReserveTestToken(t, 1000)
	_, err := GetUserCache(user.Id)
	require.NoError(t, err)
	_, err = GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.Equal(t, "1000", mr.HGet(getUserCacheKey(user.Id), "QuotaSnapshot"))
	assert.Equal(t, "1000", mr.HGet(getTokenCacheKey(token.Key), "QuotaSnapshot"))
	assert.Empty(t, mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
	assert.Empty(t, mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"))

	// Request 1 reserves 100 on both wallet and token (synchronous SQL reserve does NOT stamp BatchQuota),
	// then settles 900 (delta=+800) which queues the batch charge and marks BatchQuota=1.
	ok, err := TryReserveUserQuota(user.Id, 100)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 100, false)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
	assert.Empty(t, mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"))
	assert.Equal(t, "900", mr.HGet(getUserCacheKey(user.Id), "Quota"))
	assert.Equal(t, "900", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"))

	require.NoError(t, SettleWalletQuota(user.Id, 800, &SettlementToken{ID: token.Id, Key: token.Key}))
	assert.Equal(t, "1", mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"))
	assert.Equal(t, 900, getUserQuotaFromDB(t, user.Id), "batch settlement is still queued")
	assert.Equal(t, 900, getTokenFromDB(t, token.Id).RemainQuota)
	assert.Equal(t, "100", mr.HGet(getUserCacheKey(user.Id), "Quota"))
	assert.Equal(t, "100", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"))

	// Request 2 must be vetoed by live Redis BatchQuota instead of overdrafting SQL=900.
	ok, err = TryReserveUserQuota(user.Id, 500)
	require.NoError(t, err)
	assert.False(t, ok, "wallet BatchQuota must veto overdraft before batch flush")
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 500, false)
	require.NoError(t, err)
	assert.False(t, ok, "token BatchQuota must veto overdraft before batch flush")

	// Remaining 100 is still spendable.
	ok, err = TryReserveUserQuota(user.Id, 100)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 100, false)
	require.NoError(t, err)
	assert.True(t, ok)

	// Untouched stale snapshot after an external top-up still defers to SQL and does not falsely reject.
	topUpUser := createReserveTestUser(t, 50)
	topUpToken := createReserveTestToken(t, 50)
	_, err = GetUserCache(topUpUser.Id)
	require.NoError(t, err)
	_, err = GetTokenByKey(topUpToken.Key, false)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", topUpUser.Id).Update("quota", 500).Error)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", topUpToken.Id).Update("remain_quota", 500).Error)
	ok, err = TryReserveUserQuota(topUpUser.Id, 200)
	require.NoError(t, err)
	assert.True(t, ok, "untouched snapshot with quota < amount must defer to SQL after top-up")
	ok, err = TryReserveTokenQuota(topUpToken.Id, topUpToken.Key, 200, false)
	require.NoError(t, err)
	assert.True(t, ok, "untouched token snapshot with remain < amount must defer to SQL after top-up")

	// TTL expiry between reserve and settle rehydrates from SQL and marks BatchQuota=1 without double-debiting.
	ttlUser := createReserveTestUser(t, 1000)
	ttlToken := createReserveTestToken(t, 1000)
	ok, err = TryReserveUserQuota(ttlUser.Id, 100)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = TryReserveTokenQuota(ttlToken.Id, ttlToken.Key, 100, false)
	require.NoError(t, err)
	require.True(t, ok)
	mr.Del(getUserCacheKey(ttlUser.Id))
	mr.Del(getTokenCacheKey(ttlToken.Key))

	require.NoError(t, SettleWalletQuota(ttlUser.Id, 800, &SettlementToken{ID: ttlToken.Id, Key: ttlToken.Key}))
	assert.Equal(t, "1", mr.HGet(getUserCacheKey(ttlUser.Id), "BatchQuota"))
	assert.Equal(t, "100", mr.HGet(getUserCacheKey(ttlUser.Id), "Quota"))
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(ttlToken.Key), "BatchQuota"))
	assert.Equal(t, "100", mr.HGet(getTokenCacheKey(ttlToken.Key), "RemainQuota"))

	ok, err = TryReserveUserQuota(ttlUser.Id, 200)
	require.NoError(t, err)
	assert.False(t, ok, "rehydrated settlement delta must veto subsequent overspend")
	ok, err = TryReserveTokenQuota(ttlToken.Id, ttlToken.Key, 200, false)
	require.NoError(t, err)
	assert.False(t, ok, "rehydrated token settlement delta must veto subsequent overspend")

	// Drain queued charges and confirm exact final SQL balances.
	require.NoError(t, batchUpdate())
	assert.Equal(t, 0, getUserQuotaFromDB(t, user.Id))
	assert.Equal(t, 0, getTokenFromDB(t, token.Id).RemainQuota)
	assert.Equal(t, 300, getUserQuotaFromDB(t, topUpUser.Id))
	assert.Equal(t, 300, getTokenFromDB(t, topUpToken.Id).RemainQuota)
	assert.Equal(t, 100, getUserQuotaFromDB(t, ttlUser.Id))
	assert.Equal(t, 100, getTokenFromDB(t, ttlToken.Id).RemainQuota)
}

func TestTryReserveTokenQuotaPreservesBatchMarkerOnSQLFailureAndEvictsStaleSnapshot(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	mr := useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true

	// 1. Live token hash with BatchQuota=1 must survive a transient SQL error during
	// TryReserveTokenQuota and still veto subsequent overdrafts.
	user := createReserveTestUser(t, 1000)
	token := createReserveTestToken(t, 1000)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	ok, err := TryReserveTokenQuota(token.Id, token.Key, 100, false)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, SettleWalletQuota(user.Id, 800, &SettlementToken{ID: token.Id, Key: token.Key}))
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"))
	assert.Equal(t, "100", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"))

	const transientHook = "test:token_reserve_transient_sql_err"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(transientHook, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}))
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 50, false)
	require.NoError(t, DB.Callback().Update().Remove(transientHook))
	require.ErrorIs(t, err, gorm.ErrInvalidTransaction)
	assert.False(t, ok)
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(token.Key), "BatchQuota"), "transient SQL error must not delete live BatchQuota token hash")
	assert.Equal(t, "100", mr.HGet(getTokenCacheKey(token.Key), "RemainQuota"), "tentative debit must be compensated back")

	// Overdraft request must still be vetoed by Redis instead of falling through to SQL=900.
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 500, false)
	require.NoError(t, err)
	assert.False(t, ok, "preserved token BatchQuota must veto overdraft")

	// 2. Concurrent batch debit landing between Redis reserve and RowsAffected==0 must also preserve BatchQuota.
	token2 := createReserveTestToken(t, 100)
	_, err = GetTokenByKey(token2.Key, false)
	require.NoError(t, err)
	// External cluster reduced SQL remain_quota to 10 so conditional UPDATE for 100 returns RowsAffected==0.
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token2.Id).Update("remain_quota", 10).Error)
	const concurrentHook = "test:token_reserve_concurrent_batch_debit"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(concurrentHook, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			require.NoError(t, SettleWalletQuota(user.Id, 60, &SettlementToken{ID: token2.Id, Key: token2.Key}))
		}
	}))
	ok, err = TryReserveTokenQuota(token2.Id, token2.Key, 100, false)
	require.NoError(t, DB.Callback().Update().Remove(concurrentHook))
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, "1", mr.HGet(getTokenCacheKey(token2.Key), "BatchQuota"))
	assert.Equal(t, "40", mr.HGet(getTokenCacheKey(token2.Key), "RemainQuota"))
	ok, err = TryReserveTokenQuota(token2.Id, token2.Key, 60, false)
	require.NoError(t, err)
	assert.False(t, ok)

	// 3. Stale untouched wallet & token snapshots (BatchQuota==0) are evicted on rejected SQL UPDATE in batch mode.
	staleUser := createReserveTestUser(t, 1000)
	staleToken := createReserveTestToken(t, 1000)
	_, err = GetUserCache(staleUser.Id)
	require.NoError(t, err)
	_, err = GetTokenByKey(staleToken.Key, false)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", staleUser.Id).Update("quota", 50).Error)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", staleToken.Id).Update("remain_quota", 50).Error)

	ok, err = TryReserveUserQuota(staleUser.Id, 100)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.False(t, mr.Exists(getUserCacheKey(staleUser.Id)), "stale untouched wallet hash must be evicted on rejected reserve")

	ok, err = TryReserveTokenQuota(staleToken.Id, staleToken.Key, 100, false)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.False(t, mr.Exists(getTokenCacheKey(staleToken.Key)), "stale untouched token hash must be evicted on rejected reserve")

	// 4. Transient SQL error rollback on untouched snapshot keeps it untouched so a later top-up still defers to SQL.
	topUser := createReserveTestUser(t, 100)
	topToken := createReserveTestToken(t, 100)
	_, err = GetUserCache(topUser.Id)
	require.NoError(t, err)
	_, err = GetTokenByKey(topToken.Key, false)
	require.NoError(t, err)

	const rollbackHook = "test:untouched_transient_err"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(rollbackHook, func(tx *gorm.DB) {
		tx.AddError(gorm.ErrInvalidTransaction)
	}))
	ok, err = TryReserveUserQuota(topUser.Id, 50)
	require.ErrorIs(t, err, gorm.ErrInvalidTransaction)
	assert.False(t, ok)
	ok, err = TryReserveTokenQuota(topToken.Id, topToken.Key, 50, false)
	require.ErrorIs(t, err, gorm.ErrInvalidTransaction)
	assert.False(t, ok)
	require.NoError(t, DB.Callback().Update().Remove(rollbackHook))
	assert.Empty(t, mr.HGet(getUserCacheKey(topUser.Id), "BatchQuota"))
	assert.Empty(t, mr.HGet(getTokenCacheKey(topToken.Key), "BatchQuota"))

	require.NoError(t, DB.Model(&User{}).Where("id = ?", topUser.Id).Update("quota", 500).Error)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", topToken.Id).Update("remain_quota", 500).Error)
	ok, err = TryReserveUserQuota(topUser.Id, 300)
	require.NoError(t, err)
	assert.True(t, ok, "wallet snapshot after transient error rollback must defer to SQL on external top-up")
	ok, err = TryReserveTokenQuota(topToken.Id, topToken.Key, 300, false)
	require.NoError(t, err)
	assert.True(t, ok, "token snapshot after transient error rollback must defer to SQL on external top-up")
}

type batchCommitPool struct {
	gorm.ConnPool
	nextCommit func(*sql.Tx) error
}

func (pool *batchCommitPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := pool.ConnPool.(gorm.TxBeginner).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if pool.nextCommit == nil {
		return tx, nil
	}
	commit := pool.nextCommit
	pool.nextCommit = nil
	return &batchCommitTx{Tx: tx, commit: commit}, nil
}

type batchCommitTx struct {
	*sql.Tx
	commit func(*sql.Tx) error
}

func (tx *batchCommitTx) Commit() error {
	return tx.commit(tx.Tx)
}
