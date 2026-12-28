package model

import (
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupVideoOrderTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousLogDB := DB, LOG_DB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	dsn := filepath.Join(t.TempDir(), "video-order.db") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate"
	database, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, database.AutoMigrate(&VideoOrder{}, &VideoOrderEvent{}))
	DB, LOG_DB = database, database
	t.Cleanup(func() {
		DB, LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMainType, previousLogType)
		_ = sqlDB.Close()
	})
	return database
}

func TestVideoOrderScopeEncodingAndRandomKeys(t *testing.T) {
	scopeA, err := VideoOrderScope(7, 1, "a:b", "c")
	require.NoError(t, err)
	scopeB, err := VideoOrderScope(7, 1, "a", "b:c")
	require.NoError(t, err)
	assert.Len(t, scopeA, 64)
	assert.NotEqual(t, scopeA, scopeB)

	scopeARepeat, err := VideoOrderScope(7, 1, "a:b", "c")
	require.NoError(t, err)
	assert.Equal(t, scopeA, scopeARepeat)

	scopeOtherToken, err := VideoOrderScope(7, 2, "a:b", "c")
	require.NoError(t, err)
	assert.NotEqual(t, scopeA, scopeOtherToken)

	randomA, err := VideoOrderScope(7, 1, "op", "")
	require.NoError(t, err)
	randomB, err := VideoOrderScope(7, 1, "op", "")
	require.NoError(t, err)
	assert.NotEqual(t, randomA, randomB)
}

func TestVideoOrderClaimValidationIdempotencyAndConcurrency(t *testing.T) {
	setupVideoOrderTestDB(t)

	invalidOrders := []struct {
		name  string
		order *VideoOrder
	}{
		{name: "nil order", order: nil},
		{name: "missing public id", order: &VideoOrder{IdempotencyScope: "s1", RequestDigest: "d1"}},
		{name: "missing scope", order: &VideoOrder{PublicID: "p1", RequestDigest: "d1"}},
		{name: "missing digest", order: &VideoOrder{PublicID: "p1", IdempotencyScope: "s1"}},
		{name: "negative hold quota", order: &VideoOrder{PublicID: "p1", IdempotencyScope: "s1", RequestDigest: "d1", HoldQuota: -1}},
		{name: "negative cap quota", order: &VideoOrder{PublicID: "p1", IdempotencyScope: "s1", RequestDigest: "d1", CapQuota: -1}},
		{name: "hold exceeds cap", order: &VideoOrder{PublicID: "p1", IdempotencyScope: "s1", RequestDigest: "d1", HoldQuota: 90, CapQuota: 80}},
	}
	for _, tc := range invalidOrders {
		t.Run(tc.name, func(t *testing.T) {
			_, inserted, err := ClaimVideoOrder(tc.order)
			assert.Error(t, err)
			assert.False(t, inserted)
		})
	}

	scope, err := VideoOrderScope(7, 0, "openai_video.create", "same-key")
	require.NoError(t, err)
	preseeded := 999
	first := &VideoOrder{
		ID:               12345,
		PublicID:         "order_first",
		UserID:           7,
		GroupName:        "default",
		ModelName:        "MiniMax-H3",
		Operation:        "openai_video.create",
		IdempotencyScope: scope,
		RequestDigest:    "digest-a",
		HoldQuota:        50000,
		CapQuota:         80000,
		FinalQuota:       &preseeded,
		Phase:            VideoOrderReady,
		Revision:         9,
	}
	created, inserted, err := ClaimVideoOrder(first)
	require.NoError(t, err)
	assert.True(t, inserted)
	assert.NotZero(t, created.ID)
	assert.NotEqual(t, int64(12345), created.ID)
	assert.Equal(t, VideoOrderQuoted, created.Phase)
	assert.Equal(t, 1, created.Revision)
	assert.Nil(t, created.FinalQuota)

	replay := &VideoOrder{PublicID: "order_second", UserID: 7, IdempotencyScope: scope, RequestDigest: "digest-a"}
	got, inserted, err := ClaimVideoOrder(replay)
	require.NoError(t, err)
	assert.False(t, inserted)
	assert.Equal(t, created.ID, got.ID)
	assert.Nil(t, got.FinalQuota)

	conflict := &VideoOrder{PublicID: "order_third", UserID: 7, IdempotencyScope: scope, RequestDigest: "digest-b"}
	_, inserted, err = ClaimVideoOrder(conflict)
	assert.False(t, inserted)
	assert.True(t, IsVideoOrderIdempotencyConflict(err))

	otherScope, err := VideoOrderScope(7, 0, "openai_video.create", "other-key")
	require.NoError(t, err)
	dupPublicID := &VideoOrder{PublicID: "order_first", UserID: 7, IdempotencyScope: otherScope, RequestDigest: "digest-c"}
	_, inserted, err = ClaimVideoOrder(dupPublicID)
	assert.Error(t, err)
	assert.False(t, inserted)

	concurrentScope, err := VideoOrderScope(8, 0, "openai_video.create", "concurrent-key")
	require.NoError(t, err)
	type claimResult struct {
		id       int64
		inserted bool
		err      error
	}
	const workers = 4
	results := make([]claimResult, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			order, ok, claimErr := ClaimVideoOrder(&VideoOrder{
				PublicID:         "order_concurrent_" + strconv.Itoa(i),
				UserID:           8,
				IdempotencyScope: concurrentScope,
				RequestDigest:    "same",
			})
			res := claimResult{inserted: ok, err: claimErr}
			if order != nil {
				res.id = order.ID
			}
			results[i] = res
		})
	}
	wg.Wait()

	createdCount := 0
	var winnerID int64
	for _, res := range results {
		require.NoError(t, res.err)
		if res.inserted {
			createdCount++
			winnerID = res.id
		}
	}
	assert.Equal(t, 1, createdCount)
	require.NotZero(t, winnerID)
	for _, res := range results {
		assert.Equal(t, winnerID, res.id)
	}
	var count int64
	require.NoError(t, DB.Model(&VideoOrder{}).Where("idempotency_scope = ?", concurrentScope).Count(&count).Error)
	assert.EqualValues(t, 1, count)

	raceConflictScope, err := VideoOrderScope(9, 0, "openai_video.create", "concurrent-conflict")
	require.NoError(t, err)
	conflictResults := make([]claimResult, 2)
	for i := range 2 {
		wg.Go(func() {
			digest := "digest-" + strconv.Itoa(i)
			_, ok, claimErr := ClaimVideoOrder(&VideoOrder{
				PublicID:         "order_race_conflict_" + strconv.Itoa(i),
				UserID:           9,
				IdempotencyScope: raceConflictScope,
				RequestDigest:    digest,
			})
			conflictResults[i] = claimResult{inserted: ok, err: claimErr}
		})
	}
	wg.Wait()
	conflictInserted := 0
	conflictErrors := 0
	for _, res := range conflictResults {
		if res.err == nil && res.inserted {
			conflictInserted++
		} else if IsVideoOrderIdempotencyConflict(res.err) {
			conflictErrors++
		} else {
			t.Fatalf("unexpected concurrent conflict result: %+v", res)
		}
	}
	assert.Equal(t, 1, conflictInserted)
	assert.Equal(t, 1, conflictErrors)
}

func TestVideoOrderAdvanceStateMachineFinalQuotaAndEvents(t *testing.T) {
	setupVideoOrderTestDB(t)

	scope, err := VideoOrderScope(7, 0, "openai_video.create", "lifecycle-key")
	require.NoError(t, err)
	created, inserted, err := ClaimVideoOrder(&VideoOrder{
		PublicID:         "order_lifecycle",
		UserID:           7,
		IdempotencyScope: scope,
		RequestDigest:    "digest-life",
		HoldQuota:        50000,
		CapQuota:         80000,
	})
	require.NoError(t, err)
	require.True(t, inserted)

	_, err = AdvanceVideoOrder(0, VideoOrderQuoted, VideoOrderReserved, "bad-id", 10)
	assert.Error(t, err)
	_, err = AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderReserved, "neg-quota", -1)
	assert.Error(t, err)

	advanced, err := AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderReserved, "reserve", 80000)
	require.NoError(t, err)
	assert.True(t, advanced)

	repeated, err := AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderReserved, "reserve", 80000)
	require.NoError(t, err)
	assert.False(t, repeated)

	_, err = AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderReserved, "reserve", 70000)
	assert.True(t, IsVideoOrderEventConflict(err))

	_, err = AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderFailed, "reserve", 80000)
	assert.True(t, IsVideoOrderEventConflict(err))

	var stored VideoOrder
	require.NoError(t, DB.First(&stored, created.ID).Error)
	assert.Equal(t, VideoOrderReserved, stored.Phase)
	assert.Equal(t, 2, stored.Revision)
	assert.Nil(t, stored.FinalQuota)

	// Passing 0 on an intermediate transition must not set or overwrite final_quota.
	advanced, err = AdvanceVideoOrder(created.ID, VideoOrderReserved, VideoOrderDispatching, "dispatch", 0)
	require.NoError(t, err)
	assert.True(t, advanced)
	require.NoError(t, DB.First(&stored, created.ID).Error)
	assert.Nil(t, stored.FinalQuota)

	// Wrong fromPhase must fail without recording an orphan event row.
	advanced, err = AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderReserved, "orphan-wrong-from", 80000)
	assert.Error(t, err)
	assert.False(t, advanced)
	var eventCount int64
	require.NoError(t, DB.Model(&VideoOrderEvent{}).Where("order_pk = ? AND event_key = ?", created.ID, "orphan-wrong-from").Count(&eventCount).Error)
	assert.Zero(t, eventCount)

	// Advance through intermediate states to terminal ready, verifying replay of an earlier event still works.
	steps := []struct {
		from, to, key string
		quota         int
	}{
		{VideoOrderDispatching, VideoOrderAcceptanceUnknown, "unknown", 0},
		{VideoOrderAcceptanceUnknown, VideoOrderAccepted, "accepted", 0},
		{VideoOrderAccepted, VideoOrderVerifying, "verifying", 0},
	}
	for _, step := range steps {
		ok, stepErr := AdvanceVideoOrder(created.ID, step.from, step.to, step.key, step.quota)
		require.NoError(t, stepErr)
		assert.True(t, ok)
		require.NoError(t, DB.First(&stored, created.ID).Error)
		assert.Nil(t, stored.FinalQuota)
	}

	// Delayed replay of earlier event remains idempotent even after order moved on.
	repeated, err = AdvanceVideoOrder(created.ID, VideoOrderQuoted, VideoOrderReserved, "reserve", 80000)
	require.NoError(t, err)
	assert.False(t, repeated)

	// Concurrent identical transitions advance exactly once.
	type advResult struct {
		advanced bool
		err      error
	}
	advResults := make([]advResult, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			ok, advErr := AdvanceVideoOrder(created.ID, VideoOrderVerifying, VideoOrderReady, "ready", 65000)
			advResults[i] = advResult{advanced: ok, err: advErr}
		})
	}
	wg.Wait()
	advCount := 0
	for _, res := range advResults {
		require.NoError(t, res.err)
		if res.advanced {
			advCount++
		}
	}
	assert.Equal(t, 1, advCount)
	require.NoError(t, DB.First(&stored, created.ID).Error)
	assert.Equal(t, VideoOrderReady, stored.Phase)
	require.NotNil(t, stored.FinalQuota)
	assert.Equal(t, 65000, *stored.FinalQuota)

	// Invalid transitions from ready must fail without creating orphan events.
	for _, badTo := range []string{VideoOrderQuoted, VideoOrderReserved, VideoOrderFailed, VideoOrderExpired, VideoOrderReady} {
		eventKey := "bad-from-ready-" + badTo
		ok, badErr := AdvanceVideoOrder(created.ID, VideoOrderReady, badTo, eventKey, 0)
		assert.Error(t, badErr)
		assert.False(t, ok)
		require.NoError(t, DB.Model(&VideoOrderEvent{}).Where("order_pk = ? AND event_key = ?", created.ID, eventKey).Count(&eventCount).Error)
		assert.Zero(t, eventCount)
	}

	// Post-delivery refund updates final_quota and locks order irreversibly.
	advanced, err = AdvanceVideoOrder(created.ID, VideoOrderReady, VideoOrderRefunded, "refund", 0)
	require.NoError(t, err)
	assert.True(t, advanced)
	require.NoError(t, DB.First(&stored, created.ID).Error)
	assert.Equal(t, VideoOrderRefunded, stored.Phase)
	require.NotNil(t, stored.FinalQuota)
	assert.Equal(t, 0, *stored.FinalQuota)

	for _, badTo := range []string{VideoOrderQuoted, VideoOrderReady, VideoOrderFailed, VideoOrderExpired, VideoOrderRefunded} {
		eventKey := "bad-from-refunded-" + badTo
		ok, badErr := AdvanceVideoOrder(created.ID, VideoOrderRefunded, badTo, eventKey, 100)
		assert.Error(t, badErr)
		assert.False(t, ok)
		require.NoError(t, DB.Model(&VideoOrderEvent{}).Where("order_pk = ? AND event_key = ?", created.ID, eventKey).Count(&eventCount).Error)
		assert.Zero(t, eventCount)
	}

	// Failed and expired orders cannot revive to ready, and may transition to refunded.
	for _, terminal := range []string{VideoOrderFailed, VideoOrderExpired} {
		s, sErr := VideoOrderScope(7, 0, "openai_video.create", "term-"+terminal)
		require.NoError(t, sErr)
		o, _, cErr := ClaimVideoOrder(&VideoOrder{PublicID: "order_" + terminal, UserID: 7, IdempotencyScope: s, RequestDigest: "d"})
		require.NoError(t, cErr)
		ok, aErr := AdvanceVideoOrder(o.ID, VideoOrderQuoted, terminal, "term", 1000)
		require.NoError(t, aErr)
		assert.True(t, ok)
		var termStored VideoOrder
		require.NoError(t, DB.First(&termStored, o.ID).Error)
		assert.Equal(t, terminal, termStored.Phase)
		require.NotNil(t, termStored.FinalQuota)
		assert.Equal(t, 1000, *termStored.FinalQuota)
		ok, aErr = AdvanceVideoOrder(o.ID, terminal, VideoOrderReady, "revive", 5000)
		assert.Error(t, aErr)
		assert.False(t, ok)
		ok, aErr = AdvanceVideoOrder(o.ID, terminal, VideoOrderRefunded, "refund-after-term", 0)
		require.NoError(t, aErr)
		assert.True(t, ok)
		termStored = VideoOrder{}
		require.NoError(t, DB.First(&termStored, o.ID).Error)
		assert.Equal(t, VideoOrderRefunded, termStored.Phase)
		require.NotNil(t, termStored.FinalQuota)
		assert.Equal(t, 0, *termStored.FinalQuota)
	}
}
