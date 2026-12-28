package model

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func seedSubscriptionResetPlan(t *testing.T, plan *SubscriptionPlan) {
	t.Helper()
	require.NoError(t, DB.Create(plan).Error)
}

func seedSubscriptionResetSub(t *testing.T, sub *UserSubscription) {
	t.Helper()
	require.NoError(t, DB.Create(sub).Error)
}

func getSubscriptionResetSub(t *testing.T, id int) UserSubscription {
	t.Helper()
	var sub UserSubscription
	require.NoError(t, DB.Where("id = ?", id).First(&sub).Error)
	return sub
}

func TestRefundSubscriptionPreConsumeDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				// Use separate connections to a WAL file, with the production transaction mode.
				driver = sqlite.Open(filepath.Join(t.TempDir(), "refund.db") + "?_pragma=busy_timeout(1000)&_pragma=journal_mode(WAL)&_txlock=immediate")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "refund_test_"}})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			previousDB, previousType := DB, common.MainDatabaseType()
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			t.Cleanup(func() {
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				assert.NoError(t, db.Migrator().DropTable(&SubscriptionPreConsumeRecord{}, &UserSubscription{}))
				assert.NoError(t, pool.Close())
			})
			require.NoError(t, db.AutoMigrate(&UserSubscription{}, &SubscriptionPreConsumeRecord{}))
			sub := UserSubscription{UserId: 1, AmountTotal: 100, AmountUsed: 70, Status: "active"}
			seedSubscriptionResetSub(t, &sub)
			record := SubscriptionPreConsumeRecord{
				RequestId: "refund-once", UserId: sub.UserId, UserSubscriptionId: sub.Id,
				PreConsumed: 20, Status: "consumed",
			}
			require.NoError(t, db.Create(&record).Error)

			// A failed status write must also roll back the quota adjustment.
			writeErr := errors.New("refund status write failed")
			failStatus := true
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail_refund_status", func(tx *gorm.DB) {
				if _, ok := tx.Statement.Model.(*SubscriptionPreConsumeRecord); ok && failStatus {
					tx.AddError(writeErr)
				}
			}))
			require.ErrorIs(t, RefundSubscriptionPreConsume(record.RequestId), writeErr)
			assert.EqualValues(t, 70, getSubscriptionResetSub(t, sub.Id).AmountUsed)
			require.NoError(t, db.First(&record, record.Id).Error)
			assert.Equal(t, "consumed", record.Status)

			failStatus = false
			// SQLite's immediate transactions already serialize writers at BEGIN.
			var firstRead <-chan struct{}
			if dialect != "sqlite" {
				firstRead = holdFirstRefundAfterRead(t, db)
			}
			firstDone := make(chan error, 1)
			go func() { firstDone <- RefundSubscriptionPreConsume(record.RequestId) }()
			if firstRead != nil {
				select {
				case <-firstRead:
				case err := <-firstDone:
					require.NoError(t, err)
					t.Fatal("first refund finished without reading the pre-consumption record")
				}
			}
			secondErr := RefundSubscriptionPreConsume(record.RequestId)
			require.NoError(t, <-firstDone)
			if dialect == "sqlite" {
				require.NoError(t, secondErr)
			} else {
				// Retry the blocked refund after the lock holder commits.
				assert.Error(t, secondErr)
				require.NoError(t, RefundSubscriptionPreConsume(record.RequestId))
			}
			assert.EqualValues(t, 50, getSubscriptionResetSub(t, sub.Id).AmountUsed)
			require.NoError(t, db.First(&record, record.Id).Error)
			assert.Equal(t, "refunded", record.Status)
		})
	}
}

func holdFirstRefundAfterRead(t *testing.T, db *gorm.DB) <-chan struct{} {
	t.Helper()
	firstRead := make(chan struct{})
	secondRead := make(chan struct{})
	var reads atomic.Int32

	// Bound the competing SELECT on its own connection. Only a database lock
	// timeout proves contention; slow scheduling must never count as success.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("limit_refund_lock_wait", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*SubscriptionPreConsumeRecord); !ok || reads.Load() != 1 {
			return
		}
		timeoutSQL := "SET LOCAL lock_timeout = '250ms'"
		if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			timeoutSQL = "SET SESSION innodb_lock_wait_timeout = 1"
		}
		_, err := tx.Statement.ConnPool.ExecContext(tx.Statement.Context, timeoutSQL)
		tx.AddError(err)
	}))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("hold_first_refund", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*SubscriptionPreConsumeRecord); !ok {
			return
		}
		switch reads.Add(1) {
		case 1:
			if tx.Error != nil {
				return
			}
			close(firstRead)
			select {
			case <-secondRead:
			case <-time.After(5 * time.Second):
				tx.AddError(errors.New("second refund did not finish its record query"))
			}
		case 2:
			if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
				var lockErr *mysqldriver.MySQLError
				if assert.ErrorAs(t, tx.Error, &lockErr) {
					assert.EqualValues(t, 1205, lockErr.Number)
				}
			} else {
				var lockErr *pgconn.PgError
				if assert.ErrorAs(t, tx.Error, &lockErr) {
					assert.Equal(t, "55P03", lockErr.Code)
				}
			}
			close(secondRead)
		}
	}))
	return firstRead
}

func TestAdminResetUserSubscriptionsByPlanResetsAllActiveMatchesAndAdvancesTime(t *testing.T) {
	truncateTables(t)

	now := GetDBTimestamp()
	plan := &SubscriptionPlan{
		Id:               9101,
		Title:            "Pro",
		PriceAmount:      10,
		DurationUnit:     SubscriptionDurationMonth,
		DurationValue:    1,
		TotalAmount:      1000,
		QuotaResetPeriod: SubscriptionResetDaily,
	}
	otherPlan := &SubscriptionPlan{
		Id:               9102,
		Title:            "Basic",
		PriceAmount:      1,
		DurationUnit:     SubscriptionDurationMonth,
		DurationValue:    1,
		TotalAmount:      100,
		QuotaResetPeriod: SubscriptionResetDaily,
	}
	seedSubscriptionResetPlan(t, plan)
	seedSubscriptionResetPlan(t, otherPlan)

	activeEnd := now + 30*24*3600
	expiredEnd := now - 1
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9201, UserId: 101, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 300, StartTime: now - 3600, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 120})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9202, UserId: 101, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 500, StartTime: now - 3600, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 120})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9203, UserId: 101, PlanId: otherPlan.Id, AmountTotal: 100, AmountUsed: 60, StartTime: now - 3600, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 120})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9204, UserId: 101, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 700, StartTime: now - 7200, EndTime: expiredEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now - 10})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9205, UserId: 102, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 800, StartTime: now - 3600, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 120})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9206, UserId: 101, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 900, StartTime: now - 3600, EndTime: activeEnd, Status: "cancelled", LastResetTime: now - 3600, NextResetTime: now + 120})

	beforeReset := GetDBTimestamp()
	result, err := AdminResetUserSubscriptionsByPlan(101, plan.Id, true)
	afterReset := GetDBTimestamp()

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, plan.Id, result.PlanId)
	assert.Equal(t, 2, result.MatchedCount)
	assert.Equal(t, 2, result.ResetCount)
	assert.Equal(t, 1, result.UserCount)
	assert.Equal(t, []int{101}, result.AffectedUserIds)
	assert.True(t, result.AdvanceResetTime)

	for _, id := range []int{9201, 9202} {
		sub := getSubscriptionResetSub(t, id)
		assert.Zero(t, sub.AmountUsed)
		assert.GreaterOrEqual(t, sub.LastResetTime, beforeReset)
		assert.LessOrEqual(t, sub.LastResetTime, afterReset)
		assert.Equal(t, calcNextResetTime(time.Unix(sub.LastResetTime, 0), plan, sub.EndTime), sub.NextResetTime)
	}
	assert.EqualValues(t, 60, getSubscriptionResetSub(t, 9203).AmountUsed)
	assert.EqualValues(t, 700, getSubscriptionResetSub(t, 9204).AmountUsed)
	assert.EqualValues(t, 800, getSubscriptionResetSub(t, 9205).AmountUsed)
	assert.EqualValues(t, 900, getSubscriptionResetSub(t, 9206).AmountUsed)
}

func TestAdminResetUserSubscriptionsByPlanKeepsResetTimes(t *testing.T) {
	truncateTables(t)

	now := GetDBTimestamp()
	plan := &SubscriptionPlan{
		Id:               9301,
		Title:            "Team",
		PriceAmount:      20,
		DurationUnit:     SubscriptionDurationMonth,
		DurationValue:    1,
		TotalAmount:      2000,
		QuotaResetPeriod: SubscriptionResetMonthly,
	}
	seedSubscriptionResetPlan(t, plan)

	lastReset := now - 86400
	nextReset := now + 86400
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9302, UserId: 201, PlanId: plan.Id, AmountTotal: 2000, AmountUsed: 1200, StartTime: now - 172800, EndTime: now + 30*24*3600, Status: "active", LastResetTime: lastReset, NextResetTime: nextReset})

	result, err := AdminResetUserSubscriptionsByPlan(201, plan.Id, false)

	require.NoError(t, err)
	assert.False(t, result.AdvanceResetTime)
	sub := getSubscriptionResetSub(t, 9302)
	assert.Zero(t, sub.AmountUsed)
	assert.Equal(t, lastReset, sub.LastResetTime)
	assert.Equal(t, nextReset, sub.NextResetTime)
}

func TestAdminResetUserSubscriptionsByPlanNoActiveMatchReturnsError(t *testing.T) {
	truncateTables(t)

	now := GetDBTimestamp()
	plan := &SubscriptionPlan{
		Id:            9401,
		Title:         "Expired",
		PriceAmount:   10,
		DurationUnit:  SubscriptionDurationMonth,
		DurationValue: 1,
		TotalAmount:   1000,
	}
	seedSubscriptionResetPlan(t, plan)
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9402, UserId: 301, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 500, StartTime: now - 7200, EndTime: now - 1, Status: "active"})

	result, err := AdminResetUserSubscriptionsByPlan(301, plan.Id, true)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.True(t, strings.Contains(err.Error(), "This user has no active subscription to this plan"))
}

func TestAdminResetPlanSubscriptionsResetsAllActiveUsers(t *testing.T) {
	truncateTables(t)

	now := GetDBTimestamp()
	plan := &SubscriptionPlan{
		Id:               9501,
		Title:            "Business",
		PriceAmount:      30,
		DurationUnit:     SubscriptionDurationMonth,
		DurationValue:    1,
		TotalAmount:      3000,
		QuotaResetPeriod: SubscriptionResetNever,
	}
	seedSubscriptionResetPlan(t, plan)

	activeEnd := now + 30*24*3600
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9502, UserId: 401, PlanId: plan.Id, AmountTotal: 3000, AmountUsed: 1000, StartTime: now - 3600, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 10})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9503, UserId: 401, PlanId: plan.Id, AmountTotal: 3000, AmountUsed: 1100, StartTime: now - 3500, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 10})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9504, UserId: 402, PlanId: plan.Id, AmountTotal: 3000, AmountUsed: 1200, StartTime: now - 3400, EndTime: activeEnd, Status: "active", LastResetTime: now - 3600, NextResetTime: now + 10})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9505, UserId: 403, PlanId: plan.Id, AmountTotal: 3000, AmountUsed: 1300, StartTime: now - 7200, EndTime: now - 1, Status: "active", LastResetTime: now - 3600, NextResetTime: now - 10})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9506, UserId: 404, PlanId: plan.Id, AmountTotal: 3000, AmountUsed: 1400, StartTime: now - 3600, EndTime: activeEnd, Status: "cancelled", LastResetTime: now - 3600, NextResetTime: now + 10})

	result, err := AdminResetPlanSubscriptions(plan.Id, true)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 3, result.MatchedCount)
	assert.Equal(t, 3, result.ResetCount)
	assert.Equal(t, 2, result.UserCount)
	assert.Equal(t, []int{401, 402}, result.AffectedUserIds)
	for _, id := range []int{9502, 9503, 9504} {
		sub := getSubscriptionResetSub(t, id)
		assert.Zero(t, sub.AmountUsed)
		assert.Zero(t, sub.LastResetTime)
		assert.Zero(t, sub.NextResetTime)
	}
	assert.EqualValues(t, 1300, getSubscriptionResetSub(t, 9505).AmountUsed)
	assert.EqualValues(t, 1400, getSubscriptionResetSub(t, 9506).AmountUsed)
}

func TestAdminResetPlanSubscriptionsNoMatchSucceeds(t *testing.T) {
	truncateTables(t)

	plan := &SubscriptionPlan{
		Id:            9601,
		Title:         "Empty",
		PriceAmount:   10,
		DurationUnit:  SubscriptionDurationMonth,
		DurationValue: 1,
		TotalAmount:   1000,
	}
	seedSubscriptionResetPlan(t, plan)

	result, err := AdminResetPlanSubscriptions(plan.Id, true)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Zero(t, result.MatchedCount)
	assert.Zero(t, result.ResetCount)
	assert.Zero(t, result.UserCount)
	assert.Empty(t, result.AffectedUserIds)
}

func TestRefundSubscriptionPreConsumeAndDuplicateRequestId(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&SubscriptionPreConsumeRecord{}))
	t.Cleanup(func() {
		DB.Exec("DELETE FROM subscription_pre_consume_records")
	})

	now := GetDBTimestamp()
	plan := &SubscriptionPlan{Id: 9701, Title: "Dual", PriceAmount: 10, DurationUnit: SubscriptionDurationMonth, DurationValue: 1, TotalAmount: 1000}
	seedSubscriptionResetPlan(t, plan)
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9711, UserId: 701, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 0, StartTime: now - 10, EndTime: now + 3600, Status: "active"})
	seedSubscriptionResetSub(t, &UserSubscription{Id: 9712, UserId: 701, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 200, StartTime: now - 10, EndTime: now + 7200, Status: "active"})
	require.NoError(t, DB.Create(&SubscriptionPreConsumeRecord{
		RequestId: "req-dup-sub-701", UserId: 701, UserSubscriptionId: 9712, PreConsumed: 150, Status: "consumed",
	}).Error)

	res, err := PreConsumeUserSubscription("req-dup-sub-701", 701, "gpt-4o", 0, 100)
	require.NoError(t, err)
	assert.Equal(t, 9712, res.UserSubscriptionId, "duplicate request_id must return original subscription id")
	assert.EqualValues(t, 150, res.PreConsumed)
	assert.EqualValues(t, 200, res.AmountUsedBefore)

	require.NoError(t, RefundSubscriptionPreConsume("req-dup-sub-701"))
	assert.EqualValues(t, 50, getSubscriptionResetSub(t, 9712).AmountUsed)
	assert.EqualValues(t, 0, getSubscriptionResetSub(t, 9711).AmountUsed)

	require.NoError(t, RefundSubscriptionPreConsume("req-dup-sub-701"))
	assert.EqualValues(t, 50, getSubscriptionResetSub(t, 9712).AmountUsed, "refund must be idempotent")

	require.NoError(t, PostConsumeUserSubscriptionDelta(9712, math.MinInt64))
	assert.Zero(t, getSubscriptionResetSub(t, 9712).AmountUsed)
}

func TestCreateUserSubscriptionFromPlanTx_StackedSameGroupInheritsPrevGroup(t *testing.T) {
	truncateTables(t)
	user := &User{Id: 9801, Username: "stack_user", Password: "hashed-password", Group: "default", Status: common.UserStatusEnabled}
	require.NoError(t, DB.Create(user).Error)
	t.Cleanup(func() {
		DB.Unscoped().Where("id = ?", user.Id).Delete(&User{})
	})
	plan := &SubscriptionPlan{
		Id:            9802,
		Title:         "VIP",
		PriceAmount:   10,
		DurationUnit:  SubscriptionDurationMonth,
		DurationValue: 1,
		TotalAmount:   1000,
		UpgradeGroup:  "vip",
	}
	seedSubscriptionResetPlan(t, plan)

	var first, second *UserSubscription
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var err error
		first, err = CreateUserSubscriptionFromPlanTx(tx, user.Id, plan, "order")
		if err != nil {
			return err
		}
		second, err = CreateUserSubscriptionFromPlanTx(tx, user.Id, plan, "order")
		return err
	}))
	assert.Equal(t, "default", first.PrevUserGroup)
	assert.Equal(t, "default", second.PrevUserGroup)
}

func TestPurchaseSubscriptionWithBalanceLiveRedisAndFence(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	require.NoError(t, DB.AutoMigrate(&SubscriptionOrder{}, &Log{}))
	t.Cleanup(func() {
		DB.Exec("DELETE FROM subscription_orders")
		DB.Exec("DELETE FROM logs")
	})

	mr := useUserCacheMiniRedis(t)
	prevQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 10
	t.Cleanup(func() { common.QuotaPerUnit = prevQuotaPerUnit })

	// Plan costs $3 -> 30 quota; plan60 costs $6 -> 60 quota.
	plan30 := &SubscriptionPlan{
		Id: 9901, Title: "Plan30", PriceAmount: 3, DurationUnit: SubscriptionDurationDay,
		DurationValue: 1, TotalAmount: 100, Enabled: true, AllowBalancePay: common.GetPointer(true),
	}
	plan60 := &SubscriptionPlan{
		Id: 9902, Title: "Plan60", PriceAmount: 6, DurationUnit: SubscriptionDurationDay,
		DurationValue: 1, TotalAmount: 200, Enabled: true, AllowBalancePay: common.GetPointer(true),
	}
	planLimit := &SubscriptionPlan{
		Id: 9903, Title: "PlanLimit", PriceAmount: 3, DurationUnit: SubscriptionDurationDay,
		DurationValue: 1, TotalAmount: 100, Enabled: true, MaxPurchasePerUser: 1, AllowBalancePay: common.GetPointer(true),
	}
	seedSubscriptionResetPlan(t, plan30)
	seedSubscriptionResetPlan(t, plan60)
	seedSubscriptionResetPlan(t, planLimit)

	t.Run("batch_quota_veto_and_single_debit", func(t *testing.T) {
		common.BatchUpdateEnabled = true
		user := createReserveTestUser(t, 100)
		require.NoError(t, populateUserCache(user))
		require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(user.Id), "QuotaSnapshot").Err())
		// Queue a 60-quota batch debit so SQL=100 while live Redis=40 (BatchQuota=1).
		ok, err := TryReserveUserQuota(user.Id, 10)
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, SettleWalletQuota(user.Id, 50, nil))
		assert.Equal(t, "40", mr.HGet(getUserCacheKey(user.Id), "Quota"))
		assert.Equal(t, "1", mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
		assert.Equal(t, 90, getUserQuotaFromDB(t, user.Id))

		err = PurchaseSubscriptionWithBalance(user.Id, plan60.Id)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Insufficient balance")
		assert.Equal(t, 90, getUserQuotaFromDB(t, user.Id))
		assert.Equal(t, "40", mr.HGet(getUserCacheKey(user.Id), "Quota"))

		require.NoError(t, PurchaseSubscriptionWithBalance(user.Id, plan30.Id))
		assert.Equal(t, 60, getUserQuotaFromDB(t, user.Id))
		assert.Equal(t, "10", mr.HGet(getUserCacheKey(user.Id), "Quota"))
		assert.Equal(t, "1", mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))

		require.NoError(t, batchUpdate())
		assert.Equal(t, 10, getUserQuotaFromDB(t, user.Id))
	})

	t.Run("tx_error_compensates_redis_reservation", func(t *testing.T) {
		common.BatchUpdateEnabled = true
		user := createReserveTestUser(t, 100)
		seedSubscriptionResetSub(t, &UserSubscription{
			UserId: user.Id, PlanId: planLimit.Id, AmountTotal: 100,
			StartTime: GetDBTimestamp() - 10, EndTime: GetDBTimestamp() + 3600, Status: "active",
		})
		require.NoError(t, populateUserCache(user))
		require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(user.Id), "QuotaSnapshot").Err())
		require.NoError(t, common.RDB.HSet(t.Context(), getUserCacheKey(user.Id), "BatchQuota", "1", "Quota", "40").Err())

		err := PurchaseSubscriptionWithBalance(user.Id, planLimit.Id)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Purchase limit")
		assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
		assert.Equal(t, "40", mr.HGet(getUserCacheKey(user.Id), "Quota"))
		assert.Equal(t, "1", mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
	})

	t.Run("direct_untouched_cache_invalidated_via_fenced_sync", func(t *testing.T) {
		common.BatchUpdateEnabled = false
		user := createReserveTestUser(t, 100)
		_, err := GetUserCache(user.Id)
		require.NoError(t, err)
		assert.True(t, mr.Exists(getUserCacheKey(user.Id)))

		require.NoError(t, PurchaseSubscriptionWithBalance(user.Id, plan30.Id))
		assert.Equal(t, 70, getUserQuotaFromDB(t, user.Id))
		// RecordLog calls GetUsernameById -> GetUserCache, so if syncCommittedUserQuotaDelta
		// deleted the stale untouched 100 hash, the cache was freshly rehydrated with QuotaSnapshot=70
		// and no QuotaGeneration (whereas an unfenced or in-place decrement keeps QuotaSnapshot=100).
		key := getUserCacheKey(user.Id)
		assert.Equal(t, "70", mr.HGet(key, "Quota"))
		assert.Equal(t, "70", mr.HGet(key, "QuotaSnapshot"))
		assert.Empty(t, mr.HGet(key, "QuotaGeneration"))
		assert.Empty(t, mr.HGet(key, "BatchQuota"))
	})

	t.Run("free_to_paid_price_change_rejected", func(t *testing.T) {
		common.BatchUpdateEnabled = false
		user := createReserveTestUser(t, 100)
		planFree := &SubscriptionPlan{
			Id: 9904, Title: "PlanFreeToPaid", PriceAmount: 0, DurationUnit: SubscriptionDurationDay,
			DurationValue: 1, TotalAmount: 100, Enabled: true, AllowBalancePay: common.GetPointer(true),
		}
		seedSubscriptionResetPlan(t, planFree)
		// Prime cache with price=0, then raise the authoritative DB price to $3 (30 quota).
		_, err := getSubscriptionPlanByIdTx(nil, planFree.Id)
		require.NoError(t, err)
		require.NoError(t, DB.Model(&SubscriptionPlan{}).Where("id = ?", planFree.Id).Update("price_amount", 3).Error)

		err = PurchaseSubscriptionWithBalance(user.Id, planFree.Id)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "price changed")
		assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
	})

	t.Run("plan_deleted_before_tx_preserves_batch_quota_and_compensates", func(t *testing.T) {
		common.BatchUpdateEnabled = true
		user := createReserveTestUser(t, 100)
		planDel := &SubscriptionPlan{
			Id: 9905, Title: "PlanDeleted", PriceAmount: 3, DurationUnit: SubscriptionDurationDay,
			DurationValue: 1, TotalAmount: 100, Enabled: true, AllowBalancePay: common.GetPointer(true),
		}
		seedSubscriptionResetPlan(t, planDel)
		_, err := getSubscriptionPlanByIdTx(nil, planDel.Id)
		require.NoError(t, err)
		require.NoError(t, DB.Delete(&SubscriptionPlan{}, planDel.Id).Error)

		require.NoError(t, populateUserCache(user))
		require.NoError(t, common.RDB.HDel(t.Context(), getUserCacheKey(user.Id), "QuotaSnapshot").Err())
		require.NoError(t, common.RDB.HSet(t.Context(), getUserCacheKey(user.Id), "BatchQuota", "1", "Quota", "40").Err())

		err = PurchaseSubscriptionWithBalance(user.Id, planDel.Id)
		require.Error(t, err)
		assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
		assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
		assert.Equal(t, "40", mr.HGet(getUserCacheKey(user.Id), "Quota"))
		assert.Equal(t, "1", mr.HGet(getUserCacheKey(user.Id), "BatchQuota"))
	})
}

func TestStackedUpgradeGroupTransitions(t *testing.T) {
	truncateTables(t)

	now := GetDBTimestamp()
	getUserGroup := func(userId int) string {
		var u User
		require.NoError(t, DB.Select(commonGroupCol).First(&u, userId).Error)
		return u.Group
	}
	vipPlan := &SubscriptionPlan{Id: 9921, Title: "VIP", PriceAmount: 10, DurationUnit: SubscriptionDurationDay, DurationValue: 30, TotalAmount: 1000, UpgradeGroup: "vip"}
	svipPlan := &SubscriptionPlan{Id: 9922, Title: "SVIP", PriceAmount: 20, DurationUnit: SubscriptionDurationDay, DurationValue: 1, TotalAmount: 2000, UpgradeGroup: "svip"}
	seedSubscriptionResetPlan(t, vipPlan)
	seedSubscriptionResetPlan(t, svipPlan)

	t.Run("default_vip30d_svip1d_expiry_chain", func(t *testing.T) {
		user := &User{Id: 9931, Username: "stack_exp", Password: "pw", Group: "default", AffCode: "aff_exp", Status: common.UserStatusEnabled}
		require.NoError(t, DB.Create(user).Error)
		t.Cleanup(func() { DB.Unscoped().Where("id = ?", user.Id).Delete(&User{}) })

		vip := &UserSubscription{UserId: user.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: now - 100, EndTime: now + 30*86400, Status: "active", UpgradeGroup: "vip", PrevUserGroup: "default"}
		svip := &UserSubscription{UserId: user.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: now - 50, EndTime: now - 1, Status: "active", UpgradeGroup: "svip", PrevUserGroup: "vip"}
		seedSubscriptionResetSub(t, vip)
		seedSubscriptionResetSub(t, svip)
		require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Update("group", "svip").Error)

		expired, err := ExpireDueSubscriptions(100)
		require.NoError(t, err)
		assert.Equal(t, 1, expired)
		assert.Equal(t, "vip", getUserGroup(user.Id), "day 2 must revert from expired svip to active vip")

		require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", vip.Id).Update("end_time", now-1).Error)
		expired, err = ExpireDueSubscriptions(100)
		require.NoError(t, err)
		assert.Equal(t, 1, expired)
		assert.Equal(t, "default", getUserGroup(user.Id), "day 30 must revert from expired vip to default")
	})

	t.Run("admin_cancel_and_delete_svip_falls_back_to_active_vip", func(t *testing.T) {
		for _, op := range []string{"cancel", "delete"} {
			user := &User{Username: "stack_" + op, Password: "pw", Group: "svip", AffCode: "aff_" + op, Status: common.UserStatusEnabled}
			require.NoError(t, DB.Create(user).Error)
			t.Cleanup(func() { DB.Unscoped().Where("id = ?", user.Id).Delete(&User{}) })

			seedSubscriptionResetSub(t, &UserSubscription{UserId: user.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: now - 100, EndTime: now + 30*86400, Status: "active", UpgradeGroup: "vip", PrevUserGroup: "default"})
			svip := &UserSubscription{UserId: user.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: now - 50, EndTime: now + 86400, Status: "active", UpgradeGroup: "svip", PrevUserGroup: "vip"}
			seedSubscriptionResetSub(t, svip)

			if op == "cancel" {
				_, err := AdminInvalidateUserSubscription(svip.Id)
				require.NoError(t, err)
			} else {
				_, err := AdminDeleteUserSubscription(svip.Id)
				require.NoError(t, err)
			}
			assert.Equal(t, "vip", getUserGroup(user.Id), op+" of svip must fall back to active vip")
		}
	})

	t.Run("both_expire_together_and_reverse_order_revert_to_default", func(t *testing.T) {
		uBoth := &User{Username: "stack_both", Password: "pw", Group: "svip", AffCode: "aff_both", Status: common.UserStatusEnabled}
		require.NoError(t, DB.Create(uBoth).Error)
		t.Cleanup(func() { DB.Unscoped().Where("id = ?", uBoth.Id).Delete(&User{}) })
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uBoth.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: now - 100, EndTime: now - 10, Status: "active", UpgradeGroup: "vip", PrevUserGroup: "default"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uBoth.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: now - 50, EndTime: now - 20, Status: "active", UpgradeGroup: "svip", PrevUserGroup: "vip"})

		uRev := &User{Username: "stack_rev", Password: "pw", Group: "svip", AffCode: "aff_rev", Status: common.UserStatusEnabled}
		require.NoError(t, DB.Create(uRev).Error)
		t.Cleanup(func() { DB.Unscoped().Where("id = ?", uRev.Id).Delete(&User{}) })
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uRev.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: now - 100, EndTime: now - 20, Status: "expired", UpgradeGroup: "vip", PrevUserGroup: "default"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uRev.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: now - 50, EndTime: now - 10, Status: "active", UpgradeGroup: "svip", PrevUserGroup: "vip"})

		_, err := ExpireDueSubscriptions(100)
		require.NoError(t, err)
		assert.Equal(t, "default", getUserGroup(uBoth.Id))
		assert.Equal(t, "default", getUserGroup(uRev.Id))
	})

	t.Run("manual_group_not_overwritten_on_sub_expiry", func(t *testing.T) {
		user := &User{Username: "stack_manual", Password: "pw", Group: "enterprise", AffCode: "aff_manual", Status: common.UserStatusEnabled}
		require.NoError(t, DB.Create(user).Error)
		t.Cleanup(func() { DB.Unscoped().Where("id = ?", user.Id).Delete(&User{}) })
		seedSubscriptionResetSub(t, &UserSubscription{UserId: user.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: now - 100, EndTime: now + 30*86400, Status: "active", UpgradeGroup: "vip", PrevUserGroup: "default"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: user.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: now - 50, EndTime: now - 1, Status: "active", UpgradeGroup: "svip", PrevUserGroup: "vip"})

		_, err := ExpireDueSubscriptions(100)
		require.NoError(t, err)
		assert.Equal(t, "enterprise", getUserGroup(user.Id))
	})

	t.Run("renewal_and_oscillation_chains_revert_to_default", func(t *testing.T) {
		base := now - 500
		// Chain 1: default -> vip(0..100) -> svip1(50..150) -> svip2(120..220)
		uRenew := &User{Username: "stack_renew", Password: "pw", Group: "svip", AffCode: "aff_renew", Status: common.UserStatusEnabled}
		require.NoError(t, DB.Create(uRenew).Error)
		t.Cleanup(func() { DB.Unscoped().Where("id = ?", uRenew.Id).Delete(&User{}) })
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uRenew.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: base, EndTime: base + 100, Status: "expired", UpgradeGroup: "vip", PrevUserGroup: "default"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uRenew.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: base + 50, EndTime: base + 150, Status: "expired", UpgradeGroup: "svip", PrevUserGroup: "vip"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uRenew.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: base + 120, EndTime: base + 220, Status: "active", UpgradeGroup: "svip", PrevUserGroup: "vip"})

		// Chain 2: default -> vip1(0..100) -> svip(10..200) -> vip2(20..300)
		uOsc := &User{Username: "stack_osc", Password: "pw", Group: "vip", AffCode: "aff_osc", Status: common.UserStatusEnabled}
		require.NoError(t, DB.Create(uOsc).Error)
		t.Cleanup(func() { DB.Unscoped().Where("id = ?", uOsc.Id).Delete(&User{}) })
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uOsc.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: base, EndTime: base + 100, Status: "expired", UpgradeGroup: "vip", PrevUserGroup: "default"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uOsc.Id, PlanId: svipPlan.Id, AmountTotal: 2000, StartTime: base + 10, EndTime: base + 200, Status: "expired", UpgradeGroup: "svip", PrevUserGroup: "vip"})
		seedSubscriptionResetSub(t, &UserSubscription{UserId: uOsc.Id, PlanId: vipPlan.Id, AmountTotal: 1000, StartTime: base + 20, EndTime: base + 300, Status: "active", UpgradeGroup: "vip", PrevUserGroup: "svip"})

		_, err := ExpireDueSubscriptions(100)
		require.NoError(t, err)
		assert.Equal(t, "default", getUserGroup(uRenew.Id), "same-group renewal chain must walk back to default")
		assert.Equal(t, "default", getUserGroup(uOsc.Id), "oscillating vip->svip->vip chain must walk back to default")
	})
}
