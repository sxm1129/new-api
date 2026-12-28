package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSubscriptionSettleTables(t *testing.T) {
	t.Helper()
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	t.Cleanup(func() {
		model.DB.Exec("DELETE FROM subscription_pre_consume_records")
		model.DB.Exec("DELETE FROM subscription_plans")
		_ = model.PurgeSubscriptionPlanCache()
	})
}

func seedSubscriptionPlanAndInstance(t *testing.T, userID int, total int64, used int64, allowWalletOverflow bool, endOffset time.Duration) *model.UserSubscription {
	t.Helper()
	plan := &model.SubscriptionPlan{
		Title:               fmt.Sprintf("Plan-%d", total),
		DurationUnit:        model.SubscriptionDurationDay,
		DurationValue:       1,
		TotalAmount:         total,
		QuotaResetPeriod:    model.SubscriptionResetNever,
		AllowWalletOverflow: common.GetPointer(allowWalletOverflow),
		Enabled:             true,
	}
	require.NoError(t, model.DB.Create(plan).Error)

	now := model.GetDBTimestamp()
	sub := &model.UserSubscription{
		UserId:              userID,
		PlanId:              plan.Id,
		AmountTotal:         total,
		AmountUsed:          used,
		StartTime:           now,
		EndTime:             now + int64(endOffset.Seconds()),
		Status:              "active",
		AllowWalletOverflow: allowWalletOverflow,
	}
	require.NoError(t, model.DB.Create(sub).Error)
	return sub
}

func newBillingTestContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c
}

func TestSettleUserSubscriptionDelta(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const userID = 901
	seedUser(t, userID, 0)

	t.Run("finite plan caps overrun and floors refund", func(t *testing.T) {
		sub := seedSubscriptionPlanAndInstance(t, userID, 100, 0, false, time.Hour)

		steps := []struct {
			name        string
			delta       int64
			wantApplied int64
			wantUsed    int64
		}{
			{name: "normal charge", delta: 40, wantApplied: 40, wantUsed: 40},
			{name: "overrun capped at total", delta: 75, wantApplied: 60, wantUsed: 100},
			{name: "full plan avoids int64 overflow", delta: math.MaxInt64, wantApplied: 0, wantUsed: 100},
			{name: "refund clamped at zero", delta: -500, wantApplied: -100, wantUsed: 0},
			{name: "zero delta is no-op", delta: 0, wantApplied: 0, wantUsed: 0},
		}

		for _, tc := range steps {
			applied, err := model.SettleUserSubscriptionDelta(sub.Id, tc.delta)
			require.NoError(t, err, tc.name)
			assert.Equal(t, tc.wantApplied, applied, tc.name)
			assert.Equal(t, tc.wantUsed, getSubscriptionUsed(t, sub.Id), tc.name)
		}
	})

	t.Run("unlimited plan saturates at MaxInt64 without overflow", func(t *testing.T) {
		sub := seedSubscriptionPlanAndInstance(t, userID, 0, math.MaxInt64-10, false, time.Hour)

		applied, err := model.SettleUserSubscriptionDelta(sub.Id, 100)
		require.NoError(t, err)
		assert.Equal(t, int64(10), applied)
		assert.Equal(t, int64(math.MaxInt64), getSubscriptionUsed(t, sub.Id))

		applied, err = model.SettleUserSubscriptionDelta(sub.Id, 1)
		require.NoError(t, err)
		assert.Zero(t, applied)
		assert.Equal(t, int64(math.MaxInt64), getSubscriptionUsed(t, sub.Id))
	})

	t.Run("invalid subscription id returns error", func(t *testing.T) {
		for _, id := range []int{0, -1} {
			applied, err := model.SettleUserSubscriptionDelta(id, 10)
			require.Error(t, err)
			assert.Zero(t, applied)
		}
	})
}

func TestBillingSessionSubscriptionSettleOverrunSwitchesPlanAndRejects(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const (
		userID            = 902
		tokenID           = 902
		tokenInitialQuota = 40_000_000
		planTotal         = int64(15_000_000)
		preConsume        = 5_000
		actualQuota       = 2_250_375
		fullDelta         = int64(actualQuota - preConsume)
		requestsPerPlan   = 7
		lastAppliedDelta  = planTotal - int64(requestsPerPlan-1)*int64(actualQuota) - int64(preConsume)
	)

	seedUser(t, userID, 0)
	seedToken(t, tokenID, userID, "sk-sub-overrun-switch", tokenInitialQuota)
	subA := seedSubscriptionPlanAndInstance(t, userID, planTotal, 0, false, time.Hour)
	subB := seedSubscriptionPlanAndInstance(t, userID, planTotal, 0, false, 2*time.Hour)

	runRequest := func(seq int) (*relaycommon.RelayInfo, *types.NewAPIError) {
		c := newBillingTestContext(t)
		info := &relaycommon.RelayInfo{
			RequestId:       fmt.Sprintf("req-sub-overrun-%d", seq),
			UserId:          userID,
			TokenId:         tokenID,
			TokenKey:        "sk-sub-overrun-switch",
			OriginModelName: "test-model",
			UserSetting: dto.UserSetting{
				BillingPreference:   "subscription_first",
				QuotaWarningEnabled: common.GetPointer(false),
			},
		}
		if apiErr := PreConsumeBilling(c, preConsume, info); apiErr != nil {
			return info, apiErr
		}
		require.NoError(t, SettleBilling(c, info, actualQuota))
		return info, nil
	}

	// Requests 1..7 exhaust subscription A; request 7 caps at planTotal.
	for i := range requestsPerPlan {
		info, apiErr := runRequest(i + 1)
		require.Nil(t, apiErr, "request %d should succeed on sub A", i+1)
		assert.Equal(t, subA.Id, info.SubscriptionId)
		if i < requestsPerPlan-1 {
			assert.Equal(t, fullDelta, info.SubscriptionPostDelta)
		} else {
			assert.Equal(t, lastAppliedDelta, info.SubscriptionPostDelta)
			require.NoError(t, info.Billing.Settle(actualQuota), "repeated settle must be idempotent")
			assert.Equal(t, lastAppliedDelta, info.SubscriptionPostDelta)

			other := model.NewLogOther()
			appendBillingInfo(info, other)
			snap := other.Snapshot()
			assert.Equal(t, int64(preConsume)+lastAppliedDelta, snap["subscription_consumed"])
			assert.Equal(t, int64(0), snap["subscription_remain"])
			assert.Equal(t, planTotal, snap["subscription_used"])
		}
	}
	assert.Equal(t, planTotal, getSubscriptionUsed(t, subA.Id))
	assert.Zero(t, getSubscriptionUsed(t, subB.Id))

	// Requests 8..14 automatically switch to subscription B and exhaust it.
	for i := range requestsPerPlan {
		info, apiErr := runRequest(requestsPerPlan + i + 1)
		require.Nil(t, apiErr, "request %d should succeed on sub B", requestsPerPlan+i+1)
		assert.Equal(t, subB.Id, info.SubscriptionId)
		if i == requestsPerPlan-1 {
			assert.Equal(t, lastAppliedDelta, info.SubscriptionPostDelta)
		}
	}
	assert.Equal(t, planTotal, getSubscriptionUsed(t, subB.Id))

	// Request 15 is rejected at pre-consume because both plans are full and wallet overflow is disabled.
	_, apiErr := runRequest(2*requestsPerPlan + 1)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())

	// Token quota still accounts for the full actual cost of all 14 completed requests.
	assert.Equal(t, tokenInitialQuota-2*requestsPerPlan*actualQuota, getTokenRemainQuota(t, tokenID))
}

func TestPostConsumeQuotaRejectsSubscriptionOverrun(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const (
		userID      = 903
		tokenID     = 903
		tokenRemain = 10_000
	)
	seedUser(t, userID, 0)
	seedToken(t, tokenID, userID, "sk-sub-strict-post", tokenRemain)
	sub := seedSubscriptionPlanAndInstance(t, userID, 100, 90, false, time.Hour)

	info := &relaycommon.RelayInfo{
		UserId:         userID,
		TokenId:        tokenID,
		TokenKey:       "sk-sub-strict-post",
		BillingSource:  BillingSourceSubscription,
		SubscriptionId: sub.Id,
	}

	// PostConsumeQuota backs Realtime PreWssConsumeQuota and must stay strict.
	err := PostConsumeQuota(info, 25, 0, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "subscription used exceeds total")
	assert.Equal(t, int64(90), getSubscriptionUsed(t, sub.Id))
	assert.Zero(t, info.SubscriptionPostDelta)
	assert.Equal(t, tokenRemain, getTokenRemainQuota(t, tokenID))
}

func TestRecalculateTaskQuota_SubscriptionOverrunCapsPlan(t *testing.T) {
	setupSubscriptionSettleTables(t)
	ctx := context.Background()

	const (
		userID      = 904
		tokenID     = 904
		channelID   = 904
		preConsumed = 50
		actualQuota = 200
		tokenRemain = 500
	)

	seedUser(t, userID, 0)
	seedToken(t, tokenID, userID, "sk-sub-task-overrun", tokenRemain)
	seedChannel(t, channelID)
	sub := seedSubscriptionPlanAndInstance(t, userID, 1000, 950, false, time.Hour)
	seedChargedAccounting(t, userID, channelID, tokenID, preConsumed, 1)

	task := makeTask(userID, channelID, preConsumed, tokenID, BillingSourceSubscription, sub.Id)
	require.NoError(t, model.DB.Create(task).Error)

	RecalculateTaskQuota(ctx, task, actualQuota, common.NewMessage("subscription overrun settle"))

	assert.Equal(t, int64(1000), getSubscriptionUsed(t, sub.Id))
	assert.Equal(t, actualQuota, task.Quota)
	assert.Equal(t, actualQuota, getTaskQuota(t, task.ID))
	assert.Equal(t, tokenRemain-(actualQuota-preConsumed), getTokenRemainQuota(t, tokenID))
	usedQuota, requestCount := getUserUsageAccounting(t, userID)
	assert.Equal(t, actualQuota, usedQuota)
	assert.Equal(t, 1, requestCount)
	assert.Equal(t, int64(actualQuota), getChannelUsedQuota(t, channelID))

	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, model.LogTypeConsume, log.Type)
	assert.Equal(t, actualQuota-preConsumed, log.Quota)
}

func TestBillingSessionReverseSettlementCapsSubscriptionOverrunRefund(t *testing.T) {
	for _, tc := range []struct {
		name           string
		userID         int
		tokenID        int
		initialUsed    int64
		preConsume     int
		actualQuota    int
		wantPostDelta  int64
		wantUsedAfter  int64
		wantUsedRevert int64
	}{
		{
			name:           "partial overrun capped at plan total restores exact prior usage",
			userID:         905,
			tokenID:        905,
			initialUsed:    500,
			preConsume:     400,
			actualQuota:    900,
			wantPostDelta:  100,
			wantUsedAfter:  1000,
			wantUsedRevert: 500,
		},
		{
			name:           "zero applied settle delta on already-full plan refunds only pre-consume",
			userID:         906,
			tokenID:        906,
			initialUsed:    600,
			preConsume:     400,
			actualQuota:    900,
			wantPostDelta:  0,
			wantUsedAfter:  1000,
			wantUsedRevert: 600,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSubscriptionSettleTables(t)
			seedUser(t, tc.userID, 0)
			tokenKey := fmt.Sprintf("sk-sub-reverse-%d", tc.tokenID)
			seedToken(t, tc.tokenID, tc.userID, tokenKey, 5_000)
			sub := seedSubscriptionPlanAndInstance(t, tc.userID, 1000, tc.initialUsed, false, time.Hour)

			c := newBillingTestContext(t)
			reqID := fmt.Sprintf("req-sub-reverse-%d", tc.userID)
			info := &relaycommon.RelayInfo{
				RequestId:       reqID,
				UserId:          tc.userID,
				TokenId:         tc.tokenID,
				TokenKey:        tokenKey,
				OriginModelName: "test-model",
				UserSetting: dto.UserSetting{
					BillingPreference:   "subscription_first",
					QuotaWarningEnabled: common.GetPointer(false),
				},
			}
			require.Nil(t, PreConsumeBilling(c, tc.preConsume, info))
			require.NoError(t, SettleBilling(c, info, tc.actualQuota))
			assert.Equal(t, tc.wantUsedAfter, getSubscriptionUsed(t, sub.Id))
			assert.Equal(t, tc.wantPostDelta, info.SubscriptionPostDelta)

			session, ok := info.Billing.(*BillingSession)
			require.True(t, ok)
			require.NoError(t, session.ReverseSettlement())

			assert.Equal(t, tc.wantUsedRevert, getSubscriptionUsed(t, sub.Id), "reversal must not refund uncovered overrun")
			assert.Zero(t, info.SubscriptionPostDelta)
			assert.Equal(t, 5_000, getTokenRemainQuota(t, tc.tokenID))
			var record model.SubscriptionPreConsumeRecord
			require.NoError(t, model.DB.Where("request_id = ?", reqID).First(&record).Error)
			assert.Equal(t, "refunded", record.Status)
		})
	}

	t.Run("negative settle clamped at zero after periodic reset does not over-refund new period usage", func(t *testing.T) {
		setupSubscriptionSettleTables(t)
		const (
			userID  = 907
			tokenID = 907
		)
		seedUser(t, userID, 0)
		seedToken(t, tokenID, userID, "sk-sub-reverse-reset", 5_000)
		sub := seedSubscriptionPlanAndInstance(t, userID, 1000, 0, false, time.Hour)

		c := newBillingTestContext(t)
		info := &relaycommon.RelayInfo{
			RequestId:       "req-sub-reverse-reset",
			UserId:          userID,
			TokenId:         tokenID,
			TokenKey:        "sk-sub-reverse-reset",
			OriginModelName: "test-model",
			UserSetting: dto.UserSetting{
				BillingPreference:   "subscription_first",
				QuotaWarningEnabled: common.GetPointer(false),
			},
		}
		require.Nil(t, PreConsumeBilling(c, 400, info))
		assert.Equal(t, int64(400), getSubscriptionUsed(t, sub.Id))

		// Periodic reset zeroes AmountUsed before Settle(0) runs; Settle clamps refund to applied=0.
		require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 0).Error)
		require.NoError(t, SettleBilling(c, info, 0))
		assert.Equal(t, int64(0), getSubscriptionUsed(t, sub.Id))

		// A new-period request consumes 500 on the same subscription.
		require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 500).Error)

		session, ok := info.Billing.(*BillingSession)
		require.True(t, ok)
		require.NoError(t, session.ReverseSettlement())

		assert.Equal(t, int64(500), getSubscriptionUsed(t, sub.Id), "reversal must not subtract 400 from new-period usage after clamped zero settle")
		var record model.SubscriptionPreConsumeRecord
		require.NoError(t, model.DB.Where("request_id = ?", "req-sub-reverse-reset").First(&record).Error)
		assert.Equal(t, "refunded", record.Status)
	})
}

func TestNewBillingSessionWithCappedPolicy(t *testing.T) {
	newInfo := func(userID, tokenID int, tokenKey, reqID string) *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			RequestId:       reqID,
			UserId:          userID,
			TokenId:         tokenID,
			TokenKey:        tokenKey,
			OriginModelName: "test-model",
			RelayFormat:     types.RelayFormatOpenAI,
			UserSetting: dto.UserSetting{
				BillingPreference:   "subscription_first",
				QuotaWarningEnabled: common.GetPointer(false),
			},
		}
	}

	t.Run("skips_low_remain_sub_and_reserves_full_hold_on_sub_b", func(t *testing.T) {
		setupSubscriptionSettleTables(t)
		seedUser(t, 921, 1000)
		seedToken(t, 921, 921, "sk-cap-switch", 5000)
		subA := seedSubscriptionPlanAndInstance(t, 921, 100, 60, true, time.Hour)
		subB := seedSubscriptionPlanAndInstance(t, 921, 1000, 0, true, 2*time.Hour)

		c := newBillingTestContext(t)
		info := newInfo(921, 921, "sk-cap-switch", "req-cap-switch")
		apiErr := PreConsumeBillingWithCappedPolicy(c, 10, info, CappedSubscriptionPolicy{RequiredQuota: 500})
		require.Nil(t, apiErr)
		assert.Equal(t, BillingSourceSubscription, info.BillingSource)
		assert.Equal(t, subB.Id, info.SubscriptionId)
		assert.Equal(t, int64(60), getSubscriptionUsed(t, subA.Id))
		assert.Equal(t, int64(500), getSubscriptionUsed(t, subB.Id))
		assert.Equal(t, 500, info.Billing.GetPreConsumedQuota())
		assert.Equal(t, 4500, getTokenRemainQuota(t, 921))
		assert.Equal(t, 10, PanicSettlementQuota(info))

		info.Billing.Refund(c)
		require.NoError(t, WaitBillingRefunds(context.Background()))
		assert.Equal(t, int64(0), getSubscriptionUsed(t, subB.Id))
		assert.Equal(t, 5000, getTokenRemainQuota(t, 921))
	})

	t.Run("falls_back_to_wallet_when_allow_wallet_overflow_true", func(t *testing.T) {
		setupSubscriptionSettleTables(t)
		seedUser(t, 922, 1000)
		seedToken(t, 922, 922, "sk-cap-overflow", 5000)
		subA := seedSubscriptionPlanAndInstance(t, 922, 100, 60, true, time.Hour)

		c := newBillingTestContext(t)
		info := newInfo(922, 922, "sk-cap-overflow", "req-cap-overflow")
		apiErr := PreConsumeBillingWithCappedPolicy(c, 10, info, CappedSubscriptionPolicy{RequiredQuota: 500})
		require.Nil(t, apiErr)
		assert.Equal(t, BillingSourceWallet, info.BillingSource)
		assert.Equal(t, int64(60), getSubscriptionUsed(t, subA.Id))
		assert.Equal(t, 990, getUserQuota(t, 922))
	})

	t.Run("blocks_overflow_when_allow_wallet_overflow_false", func(t *testing.T) {
		setupSubscriptionSettleTables(t)
		seedUser(t, 923, 1000)
		seedToken(t, 923, 923, "sk-cap-no-overflow", 5000)
		seedSubscriptionPlanAndInstance(t, 923, 100, 60, false, time.Hour)

		c := newBillingTestContext(t)
		info := newInfo(923, 923, "sk-cap-no-overflow", "req-cap-no-overflow")
		apiErr := PreConsumeBillingWithCappedPolicy(c, 10, info, CappedSubscriptionPolicy{RequiredQuota: 500})
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())
		assert.Equal(t, 1000, getUserQuota(t, 923))
	})

	t.Run("unbounded_format_falls_back_to_wallet", func(t *testing.T) {
		setupSubscriptionSettleTables(t)
		seedUser(t, 924, 1000)
		seedToken(t, 924, 924, "sk-cap-unbounded-w", 5000)
		seedSubscriptionPlanAndInstance(t, 924, 1000, 0, true, time.Hour)

		c := newBillingTestContext(t)
		info := newInfo(924, 924, "sk-cap-unbounded-w", "req-cap-unbounded-w")
		info.RelayFormat = types.RelayFormatOpenAIAudio
		apiErr := PreConsumeBillingWithCappedPolicy(c, 10, info, CappedSubscriptionPolicy{Unbounded: true})
		require.Nil(t, apiErr)
		assert.Equal(t, BillingSourceWallet, info.BillingSource)
	})

	t.Run("unbounded_format_prefers_uncapped_sub", func(t *testing.T) {
		setupSubscriptionSettleTables(t)
		seedUser(t, 925, 1000)
		seedToken(t, 925, 925, "sk-cap-unbounded-u", 5000)
		seedSubscriptionPlanAndInstance(t, 925, 1000, 0, false, time.Hour)
		uncapped := seedSubscriptionPlanAndInstance(t, 925, 0, 0, false, 2*time.Hour)

		c := newBillingTestContext(t)
		info2 := newInfo(925, 925, "sk-cap-unbounded-u", "req-cap-unbounded-u")
		info2.RelayFormat = types.RelayFormatOpenAIRealtime
		apiErr := PreConsumeBillingWithCappedPolicy(c, 10, info2, CappedSubscriptionPolicy{Unbounded: true})
		require.Nil(t, apiErr)
		assert.Equal(t, BillingSourceSubscription, info2.BillingSource)
		assert.Equal(t, uncapped.Id, info2.SubscriptionId)
	})
}
