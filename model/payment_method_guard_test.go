package model

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func insertUserForPaymentGuardTest(t *testing.T, id int, quota int) *User {
	t.Helper()
	user := &User{
		Id:       id,
		Username: "payment_guard_user",
		Status:   common.UserStatusEnabled,
		Quota:    quota,
	}
	require.NoError(t, DB.Create(user).Error)
	return user
}

func insertSubscriptionPlanForPaymentGuardTest(t *testing.T, id int) *SubscriptionPlan {
	t.Helper()
	plan := &SubscriptionPlan{
		Id:            id,
		Title:         "Guard Plan",
		PriceAmount:   9.99,
		Currency:      "USD",
		DurationUnit:  SubscriptionDurationMonth,
		DurationValue: 1,
		Enabled:       true,
		TotalAmount:   1000,
	}
	require.NoError(t, DB.Create(plan).Error)
	return plan
}

func insertSubscriptionOrderForPaymentGuardTest(t *testing.T, tradeNo string, userID int, planID int, paymentProvider string) {
	t.Helper()
	order := &SubscriptionOrder{
		UserId:          userID,
		PlanId:          planID,
		Money:           9.99,
		TradeNo:         tradeNo,
		PaymentMethod:   paymentProvider,
		PaymentProvider: paymentProvider,
		Status:          common.TopUpStatusPending,
		CreateTime:      time.Now().Unix(),
	}
	require.NoError(t, order.Insert())
}

func insertTopUpForPaymentGuardTest(t *testing.T, tradeNo string, userID int, paymentProvider string) {
	t.Helper()
	topUp := &TopUp{
		UserId:          userID,
		Amount:          2,
		Money:           9.99,
		TradeNo:         tradeNo,
		PaymentMethod:   paymentProvider,
		PaymentProvider: paymentProvider,
		Status:          common.TopUpStatusPending,
		CreateTime:      time.Now().Unix(),
	}
	require.NoError(t, topUp.Insert())
}

func getTopUpStatusForPaymentGuardTest(t *testing.T, tradeNo string) string {
	t.Helper()
	topUp, err := GetTopUpByTradeNo(tradeNo)
	require.NoError(t, err)
	require.NotNil(t, topUp)
	return topUp.Status
}

func countUserSubscriptionsForPaymentGuardTest(t *testing.T, userID int) int64 {
	t.Helper()
	var count int64
	require.NoError(t, DB.Model(&UserSubscription{}).Where("user_id = ?", userID).Count(&count).Error)
	return count
}

func getUserQuotaForPaymentGuardTest(t *testing.T, userID int) int {
	t.Helper()
	var user User
	require.NoError(t, DB.Select("quota").Where("id = ?", userID).First(&user).Error)
	return user.Quota
}

func TestRechargeWaffoPancake_RejectsMismatchedPaymentMethod(t *testing.T) {
	truncateTables(t)

	insertUserForPaymentGuardTest(t, 101, 0)
	insertTopUpForPaymentGuardTest(t, "waffo-pancake-guard", 101, PaymentProviderStripe)

	err := RechargeWaffoPancake("waffo-pancake-guard")
	require.Error(t, err)

	topUp, lookupErr := GetTopUpByTradeNo("waffo-pancake-guard")
	require.NoError(t, lookupErr)
	require.NotNil(t, topUp)
	assert.Equal(t, common.TopUpStatusPending, topUp.Status)
	assert.Equal(t, 0, getUserQuotaForPaymentGuardTest(t, 101))
}

func TestUpdatePendingTopUpStatus_RejectsMismatchedPaymentProvider(t *testing.T) {
	testCases := []struct {
		name                    string
		tradeNo                 string
		storedPaymentProvider   string
		expectedPaymentProvider string
		targetStatus            string
	}{
		{
			name:                    "stripe expire",
			tradeNo:                 "stripe-expire-guard",
			storedPaymentProvider:   PaymentProviderCreem,
			expectedPaymentProvider: PaymentProviderStripe,
			targetStatus:            common.TopUpStatusExpired,
		},
		{
			name:                    "waffo failed",
			tradeNo:                 "waffo-failed-guard",
			storedPaymentProvider:   PaymentProviderStripe,
			expectedPaymentProvider: PaymentProviderWaffo,
			targetStatus:            common.TopUpStatusFailed,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			insertUserForPaymentGuardTest(t, 150, 0)
			insertTopUpForPaymentGuardTest(t, tc.tradeNo, 150, tc.storedPaymentProvider)

			err := UpdatePendingTopUpStatus(tc.tradeNo, tc.expectedPaymentProvider, tc.targetStatus)
			require.ErrorIs(t, err, ErrPaymentMethodMismatch)
			assert.Equal(t, common.TopUpStatusPending, getTopUpStatusForPaymentGuardTest(t, tc.tradeNo))
		})
	}
}

func TestCompleteSubscriptionOrder_RejectsMismatchedPaymentProvider(t *testing.T) {
	truncateTables(t)

	insertUserForPaymentGuardTest(t, 202, 0)
	plan := insertSubscriptionPlanForPaymentGuardTest(t, 301)
	insertSubscriptionOrderForPaymentGuardTest(t, "sub-guard-order", 202, plan.Id, PaymentProviderStripe)

	err := CompleteSubscriptionOrder("sub-guard-order", `{"provider":"epay"}`, PaymentProviderEpay, "alipay")
	require.ErrorIs(t, err, ErrPaymentMethodMismatch)

	order, lookupErr := GetSubscriptionOrderByTradeNo("sub-guard-order")
	require.NoError(t, lookupErr)
	require.NotNil(t, order)
	assert.Equal(t, common.TopUpStatusPending, order.Status)
	assert.Zero(t, countUserSubscriptionsForPaymentGuardTest(t, 202))

	topUp, lookupErr := GetTopUpByTradeNo("sub-guard-order")
	require.ErrorIs(t, lookupErr, gorm.ErrRecordNotFound)
	assert.Nil(t, topUp)
}

func TestExpireSubscriptionOrder_RejectsMismatchedPaymentProvider(t *testing.T) {
	truncateTables(t)

	insertUserForPaymentGuardTest(t, 303, 0)
	plan := insertSubscriptionPlanForPaymentGuardTest(t, 401)
	insertSubscriptionOrderForPaymentGuardTest(t, "sub-expire-guard", 303, plan.Id, PaymentProviderStripe)

	err := ExpireSubscriptionOrder("sub-expire-guard", PaymentProviderCreem)
	require.ErrorIs(t, err, ErrPaymentMethodMismatch)

	order, lookupErr := GetSubscriptionOrderByTradeNo("sub-expire-guard")
	require.NoError(t, lookupErr)
	require.NotNil(t, order)
	assert.Equal(t, common.TopUpStatusPending, order.Status)
}

func createEpayTestOrder(t *testing.T, userId int, tradeNo string, provider string, status string) TopUp {
	t.Helper()
	topUp := TopUp{
		UserId:          userId,
		Amount:          2,
		Money:           10.0,
		TradeNo:         tradeNo,
		PaymentMethod:   "alipay",
		PaymentProvider: provider,
		CreateTime:      common.GetTimestamp(),
		Status:          status,
	}
	require.NoError(t, DB.Create(&topUp).Error)
	return topUp
}

func TestRechargeEpayCreditsQuotaExactlyOnce(t *testing.T) {
	truncateTables(t)

	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	user := insertUserForPaymentGuardTest(t, 501, 0)
	order := createEpayTestOrder(t, user.Id, "EPAYTESTONCE", PaymentProviderEpay, common.TopUpStatusPending)

	alreadyDone, err := RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
	require.NoError(t, err)
	assert.False(t, alreadyDone)
	assert.Equal(t, 2*500000, getUserQuotaForPaymentGuardTest(t, user.Id))

	reloaded, err := GetTopUpByTradeNo(order.TradeNo)
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, common.TopUpStatusSuccess, reloaded.Status)
	assert.NotZero(t, reloaded.CompleteTime)

	alreadyDone, err = RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
	require.NoError(t, err)
	assert.True(t, alreadyDone)
	assert.Equal(t, 2*500000, getUserQuotaForPaymentGuardTest(t, user.Id))
}

func TestRechargeEpayKeepsRedisAndDatabaseCreditInSync(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)

	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 5
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	user := insertUserForPaymentGuardTest(t, 502, 7)
	require.NoError(t, populateUserCache(*user))
	order := createEpayTestOrder(t, user.Id, "EPAYTESTREDISSYNC", PaymentProviderEpay, common.TopUpStatusPending)

	alreadyDone, err := RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
	require.NoError(t, err)
	assert.False(t, alreadyDone)
	assert.Equal(t, 17, getUserQuotaForPaymentGuardTest(t, user.Id))
	cached, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 17, cached.Quota)

	alreadyDone, err = RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
	require.NoError(t, err)
	assert.True(t, alreadyDone)
	cached, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 17, cached.Quota)
}

func TestRechargeEpayUpdatesPaymentMethodToActual(t *testing.T) {
	truncateTables(t)

	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	user := insertUserForPaymentGuardTest(t, 503, 0)
	order := createEpayTestOrder(t, user.Id, "EPAYTESTMETHOD", PaymentProviderEpay, common.TopUpStatusPending)

	alreadyDone, err := RechargeEpay(order.TradeNo, "wxpay", "10.00", "127.0.0.1")
	require.NoError(t, err)
	assert.False(t, alreadyDone)

	reloaded, err := GetTopUpByTradeNo(order.TradeNo)
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, "wxpay", reloaded.PaymentMethod)
	assert.Equal(t, 2*500000, getUserQuotaForPaymentGuardTest(t, user.Id))
}

func TestRechargeEpayRejectsForeignAndNonPendingOrders(t *testing.T) {
	truncateTables(t)

	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	user := insertUserForPaymentGuardTest(t, 504, 7)

	t.Run("order from another payment provider", func(t *testing.T) {
		order := createEpayTestOrder(t, user.Id, "EPAYTESTSTRIPE", PaymentProviderStripe, common.TopUpStatusPending)
		_, err := RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
		assert.ErrorIs(t, err, ErrPaymentMethodMismatch)
		assert.Equal(t, 7, getUserQuotaForPaymentGuardTest(t, user.Id))
	})

	t.Run("order that is not pending", func(t *testing.T) {
		order := createEpayTestOrder(t, user.Id, "EPAYTESTEXPIRED", PaymentProviderEpay, common.TopUpStatusExpired)
		_, err := RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
		assert.ErrorIs(t, err, ErrTopUpStatusInvalid)
		assert.Equal(t, 7, getUserQuotaForPaymentGuardTest(t, user.Id))
	})

	t.Run("missing order", func(t *testing.T) {
		_, err := RechargeEpay("EPAYTESTMISSING", "alipay", "10.00", "127.0.0.1")
		assert.ErrorIs(t, err, ErrTopUpNotFound)
	})
}

func TestRechargeEpayRejectsQuotaOverflowBeforeCompletingOrder(t *testing.T) {
	truncateTables(t)

	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = float64(common.MaxWalletQuota + 1)
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	user := insertUserForPaymentGuardTest(t, 505, 3)
	order := createEpayTestOrder(t, user.Id, "EPAYTESTOVERFLOW", PaymentProviderEpay, common.TopUpStatusPending)

	_, err := RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
	require.Error(t, err)
	assert.Equal(t, 3, getUserQuotaForPaymentGuardTest(t, user.Id))
	assert.Equal(t, common.TopUpStatusPending, getTopUpStatusForPaymentGuardTest(t, order.TradeNo))
}

func TestRechargeEpayEnforcesFinalWalletQuotaLimit(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	testCases := []struct {
		name         string
		currentQuota int
		wantErr      bool
		wantQuota    int
		wantStatus   string
	}{
		{
			name:         "allows exact highest representable wallet balance",
			currentQuota: common.MaxWalletQuota - 1_000_000,
			wantQuota:    common.MaxWalletQuota,
			wantStatus:   common.TopUpStatusSuccess,
		},
		{
			name:         "rejects balance above wallet quota domain",
			currentQuota: common.MaxWalletQuota - 999_999,
			wantErr:      true,
			wantQuota:    common.MaxWalletQuota - 999_999,
			wantStatus:   common.TopUpStatusPending,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			user := insertUserForPaymentGuardTest(t, 506, tc.currentQuota)
			order := createEpayTestOrder(t, user.Id, "EPAYTESTWALLETLIMIT", PaymentProviderEpay, common.TopUpStatusPending)

			_, err := RechargeEpay(order.TradeNo, "alipay", "10.00", "127.0.0.1")
			if tc.wantErr {
				require.ErrorIs(t, err, ErrTopUpQuotaLimitExceeded)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantQuota, getUserQuotaForPaymentGuardTest(t, user.Id))
			assert.Equal(t, tc.wantStatus, getTopUpStatusForPaymentGuardTest(t, order.TradeNo))
		})
	}
}

func TestRechargeEpayRejectsShortAndMalformedPaidAmount(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	for _, paid := range []string{"", "0", "0.01", "9.99", "not-a-number"} {
		t.Run("paid="+paid, func(t *testing.T) {
			truncateTables(t)
			user := insertUserForPaymentGuardTest(t, 507, 11)
			order := createEpayTestOrder(t, user.Id, "EPAYTESTSHORT", PaymentProviderEpay, common.TopUpStatusPending)

			alreadyDone, err := RechargeEpay(order.TradeNo, "alipay", paid, "127.0.0.1")
			require.ErrorIs(t, err, ErrTopUpAmountMismatch)
			assert.False(t, alreadyDone)
			assert.Equal(t, 11, getUserQuotaForPaymentGuardTest(t, user.Id))
			assert.Equal(t, common.TopUpStatusPending, getTopUpStatusForPaymentGuardTest(t, order.TradeNo))
		})
	}
}

func countTopupLogsForPaymentGuardTest(t *testing.T) int64 {
	t.Helper()
	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).Where("type = ?", LogTypeTopup).Count(&count).Error)
	return count
}

func TestPaidAmountCovers(t *testing.T) {
	testCases := []struct {
		name     string
		paid     string
		money    float64
		currency string
		wantOK   bool
		wantErr  bool
	}{
		{name: "exact USD", paid: "1.00", money: 1, currency: "USD", wantOK: true},
		{name: "short USD", paid: "0.50", money: 1, currency: "USD", wantOK: false},
		{name: "invalid string", paid: "nope", money: 1, currency: "USD", wantErr: true},
		{name: "ratio price rounded to USD cents", paid: "8.99", money: 9.99 * 0.9, currency: "USD", wantOK: true},
		{name: "float multiplication exact USD cents", paid: "1.21", money: 1.1 * 1.1, currency: "USD", wantOK: true},
		{name: "one cent short USD", paid: "8.98", money: 9.99 * 0.9, currency: "USD", wantOK: false},
		{name: "integer string cannot round USD down", paid: "1", money: 1.49, currency: "USD", wantOK: false},
		{name: "zero string cannot round USD down", paid: "0", money: 0.49, currency: "USD", wantOK: false},
		{name: "one decimal string cannot round USD down", paid: "1.4", money: 1.44, currency: "USD", wantOK: false},
		{name: "empty currency defaults to two decimals", paid: "1", money: 1.49, currency: "", wantOK: false},
		{name: "zero paid cannot cover tiny positive order", paid: "0.00", money: 0.001, currency: "USD", wantOK: false},
		{name: "negative paid rejected", paid: "-1.00", money: 1, currency: "USD", wantOK: false},
		{name: "scientific notation lowercase rejected", paid: "1e-2", money: 0.01, currency: "USD", wantErr: true},
		{name: "scientific notation uppercase rejected", paid: "1E2", money: 100, currency: "USD", wantErr: true},
		{name: "empty paid rejected", paid: "", money: 1, currency: "USD", wantErr: true},
		{name: "whitespace paid rejected", paid: "   ", money: 1, currency: "USD", wantErr: true},
		{name: "overlong paid rejected", paid: strings.Repeat("9", maxPaidAmountLength+1), money: 1, currency: "USD", wantErr: true},
		{name: "negative money rejected", paid: "1.00", money: -1, currency: "USD", wantErr: true},
		{name: "NaN money rejected", paid: "1.00", money: math.NaN(), currency: "USD", wantErr: true},
		{name: "Inf money rejected", paid: "1.00", money: math.Inf(1), currency: "USD", wantErr: true},
		{name: "zero money covered", paid: "0", money: 0, currency: "USD", wantOK: true},
		{name: "exact JPY", paid: "150", money: 150, currency: "JPY", wantOK: true},
		{name: "normalized lowercase JPY", paid: "150", money: 150.4, currency: " jpy ", wantOK: true},
		{name: "short JPY", paid: "149", money: 150.4, currency: "JPY", wantOK: false},
		{name: "rounded-up JPY short", paid: "150", money: 150.6, currency: "JPY", wantOK: false},
		{name: "exact KRW", paid: "1000", money: 1000, currency: "KRW", wantOK: true},
		{name: "exact VND", paid: "25000", money: 25000, currency: "VND", wantOK: true},
		{name: "exact IDR", paid: "15000", money: 15000, currency: "IDR", wantOK: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := PaidAmountCovers(tc.paid, tc.money, tc.currency)
			if tc.wantErr {
				require.Error(t, err)
				assert.False(t, ok)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantOK, ok)
		})
	}
}

func TestManualCompleteTopUpDoesNotRewriteSuccessfulOrders(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	t.Run("successful order is idempotent", func(t *testing.T) {
		truncateTables(t)
		useUserCacheMiniRedis(t)
		user := insertUserForPaymentGuardTest(t, 701, 10)
		require.NoError(t, populateUserCache(*user))
		order := createEpayTestOrder(t, user.Id, "MANUAL-ALREADY-DONE", PaymentProviderEpay, common.TopUpStatusSuccess)
		beforeLogs := countTopupLogsForPaymentGuardTest(t)

		require.NoError(t, ManualCompleteTopUp(order.TradeNo, "127.0.0.1"))

		assert.Equal(t, 10, getUserQuotaForPaymentGuardTest(t, user.Id))
		cached, err := cacheGetUserBase(user.Id)
		require.NoError(t, err)
		assert.Equal(t, 10, cached.Quota)
		assert.Equal(t, beforeLogs, countTopupLogsForPaymentGuardTest(t))
		var zeroUserLogs int64
		require.NoError(t, LOG_DB.Model(&Log{}).Where("type = ? AND user_id = ?", LogTypeTopup, 0).Count(&zeroUserLogs).Error)
		assert.Zero(t, zeroUserLogs)
	})

	t.Run("pending order is credited once", func(t *testing.T) {
		truncateTables(t)
		useUserCacheMiniRedis(t)
		user := insertUserForPaymentGuardTest(t, 702, 10)
		require.NoError(t, populateUserCache(*user))
		order := createEpayTestOrder(t, user.Id, "MANUAL-PENDING", PaymentProviderEpay, common.TopUpStatusPending)

		require.NoError(t, ManualCompleteTopUp(order.TradeNo, "127.0.0.1"))

		assert.Equal(t, 10+2*500000, getUserQuotaForPaymentGuardTest(t, user.Id))
		assert.Equal(t, common.TopUpStatusSuccess, getTopUpStatusForPaymentGuardTest(t, order.TradeNo))
		cached, err := cacheGetUserBase(user.Id)
		require.NoError(t, err)
		assert.Equal(t, 10+2*500000, cached.Quota)
		var logs []Log
		require.NoError(t, LOG_DB.Where("type = ?", LogTypeTopup).Find(&logs).Error)
		require.Len(t, logs, 1)
		assert.Equal(t, user.Id, logs[0].UserId)

		require.NoError(t, ManualCompleteTopUp(order.TradeNo, "127.0.0.1"))
		assert.Equal(t, 10+2*500000, getUserQuotaForPaymentGuardTest(t, user.Id))
		cached, err = cacheGetUserBase(user.Id)
		require.NoError(t, err)
		assert.Equal(t, 10+2*500000, cached.Quota)
		assert.EqualValues(t, 1, countTopupLogsForPaymentGuardTest(t))
	})

	t.Run("pending creem order credits the stored quota once", func(t *testing.T) {
		truncateTables(t)
		useUserCacheMiniRedis(t)
		user := insertUserForPaymentGuardTest(t, 703, 10)
		require.NoError(t, populateUserCache(*user))
		order := TopUp{
			UserId: user.Id, Amount: 500000, Money: 1, TradeNo: "MANUAL-CREEM",
			PaymentMethod: PaymentMethodCreem, PaymentProvider: PaymentProviderCreem,
			CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
		}
		require.NoError(t, DB.Create(&order).Error)

		require.NoError(t, ManualCompleteTopUp(order.TradeNo, "127.0.0.1"))

		assert.Equal(t, 10+500000, getUserQuotaForPaymentGuardTest(t, user.Id))
		assert.Equal(t, common.TopUpStatusSuccess, getTopUpStatusForPaymentGuardTest(t, order.TradeNo))
	})

	t.Run("missing order fails", func(t *testing.T) {
		truncateTables(t)
		err := ManualCompleteTopUp("MANUAL-MISSING", "127.0.0.1")
		require.EqualError(t, err, "Top-up order does not exist")
		_, lookupErr := GetTopUpByTradeNo("MANUAL-MISSING")
		require.ErrorIs(t, lookupErr, gorm.ErrRecordNotFound)
	})
}

func TestRechargeCreemEmailBackfillRespectsCaseInsensitiveAndSoftDelete(t *testing.T) {
	truncateTables(t)
	existing := insertUserForPaymentGuardTest(t, 601, 0)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", existing.Id).Update("email", "alice@example.com").Error)
	require.NoError(t, DB.Delete(&existing).Error)

	target := User{Id: 602, Username: "creem_target_user", AffCode: "creem602", Status: common.UserStatusEnabled, Group: "default"}
	require.NoError(t, DB.Create(&target).Error)
	require.NoError(t, DB.Create(&TopUp{
		UserId: target.Id, Amount: 1000, Money: 1, TradeNo: "CREEM-EMAIL-DUP",
		PaymentMethod: PaymentMethodCreem, PaymentProvider: PaymentProviderCreem,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}).Error)
	require.NoError(t, RechargeCreem("CREEM-EMAIL-DUP", "Alice@Example.com", "Alice", "127.0.0.1"))

	var got User
	require.NoError(t, DB.First(&got, target.Id).Error)
	assert.Empty(t, got.Email, "soft-deleted case-insensitive email must block backfill")
	assert.Equal(t, 1000, got.Quota)
}

// Manual completion must credit the same quota as the provider callback for
// each order shape, including orders created before PaymentProvider existed.
func TestManualCompleteTopUpCreditsProviderQuota(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	const quotaPerUnit = 500000.0
	testCases := []struct {
		name            string
		tradeNo         string
		paymentProvider string
		paymentMethod   string
		amount          int64
		money           float64
		quotaPerUnit    float64
		wantQuota       int
		wantErr         error
	}{
		{name: "creem amount is raw quota", tradeNo: "ref_creem", paymentProvider: PaymentProviderCreem, paymentMethod: PaymentMethodCreem, amount: 500000, money: 9.99, quotaPerUnit: quotaPerUnit, wantQuota: 500000},
		{name: "legacy creem amount is raw quota", tradeNo: "ref_legacy_creem", paymentMethod: PaymentMethodCreem, amount: 500000, money: 9.99, quotaPerUnit: quotaPerUnit, wantQuota: 500000},
		{name: "stripe uses money", tradeNo: "ref_stripe", paymentProvider: PaymentProviderStripe, paymentMethod: PaymentMethodStripe, amount: 2, money: 3.5, quotaPerUnit: quotaPerUnit, wantQuota: 1750000},
		{name: "legacy stripe uses money", tradeNo: "ref_legacy_stripe", paymentMethod: PaymentMethodStripe, amount: 2, money: 3.5, quotaPerUnit: quotaPerUnit, wantQuota: 1750000},
		{name: "epay uses amount units", tradeNo: "USR1NOepay", paymentProvider: PaymentProviderEpay, paymentMethod: "alipay", amount: 2, money: 14, quotaPerUnit: quotaPerUnit, wantQuota: 1000000},
		{name: "waffo uses amount units", tradeNo: "WAFFO1", paymentProvider: PaymentProviderWaffo, paymentMethod: PaymentMethodWaffo, amount: 3, money: 3, quotaPerUnit: quotaPerUnit, wantQuota: 1500000},
		{name: "legacy epay with stripe method uses amount units", tradeNo: "USR1NOstripe", paymentMethod: PaymentMethodStripe, amount: 2, money: 14, quotaPerUnit: quotaPerUnit, wantQuota: 1000000},
		{name: "legacy epay with creem method uses amount units", tradeNo: "USR1NOcreem", paymentMethod: PaymentMethodCreem, amount: 2, money: 14, quotaPerUnit: quotaPerUnit, wantQuota: 1000000},
		{name: "ambiguous legacy ref order fails closed", tradeNo: "ref_ambiguous", amount: 500000, money: 9.99, quotaPerUnit: quotaPerUnit, wantErr: ErrInvalidTopUpQuota},
		{name: "zero creem quota", tradeNo: "ref_zero", paymentProvider: PaymentProviderCreem, paymentMethod: PaymentMethodCreem, amount: 0, money: 9.99, quotaPerUnit: quotaPerUnit, wantErr: ErrInvalidTopUpQuota},
		{name: "negative epay amount", tradeNo: "USR1NOnegative", paymentProvider: PaymentProviderEpay, paymentMethod: "alipay", amount: -1, money: 7, quotaPerUnit: quotaPerUnit, wantErr: ErrInvalidTopUpQuota},
		{name: "oversized creem quota", tradeNo: "ref_oversized", paymentProvider: PaymentProviderCreem, paymentMethod: PaymentMethodCreem, amount: int64(common.MaxWalletQuota) + 1, money: 9.99, quotaPerUnit: quotaPerUnit, wantErr: ErrInvalidTopUpQuota},
		{name: "negative stripe money with negative quota per unit", tradeNo: "ref_negative", paymentProvider: PaymentProviderStripe, paymentMethod: PaymentMethodStripe, amount: 2, money: -3.5, quotaPerUnit: -quotaPerUnit, wantErr: ErrInvalidTopUpQuota},
		{name: "negative epay amount with negative quota per unit", tradeNo: "USR1NOdoubleneg", paymentProvider: PaymentProviderEpay, paymentMethod: "alipay", amount: -2, money: 14, quotaPerUnit: -quotaPerUnit, wantErr: ErrInvalidTopUpQuota},
		{name: "stripe with NaN quota per unit", tradeNo: "ref_nan_qpu", paymentProvider: PaymentProviderStripe, paymentMethod: PaymentMethodStripe, amount: 2, money: 3.5, quotaPerUnit: math.NaN(), wantErr: ErrInvalidTopUpQuota},
		{name: "epay with infinite quota per unit", tradeNo: "USR1NOinf", paymentProvider: PaymentProviderEpay, paymentMethod: "alipay", amount: 2, money: 14, quotaPerUnit: math.Inf(1), wantErr: ErrInvalidTopUpQuota},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			common.QuotaPerUnit = tc.quotaPerUnit
			user := insertUserForPaymentGuardTest(t, 601, 5)
			topUp := &TopUp{
				UserId:          user.Id,
				Amount:          tc.amount,
				Money:           tc.money,
				TradeNo:         tc.tradeNo,
				PaymentMethod:   tc.paymentMethod,
				PaymentProvider: tc.paymentProvider,
				CreateTime:      common.GetTimestamp(),
				Status:          common.TopUpStatusPending,
			}
			require.NoError(t, topUp.Insert())

			err := ManualCompleteTopUp(topUp.TradeNo, "127.0.0.1")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Equal(t, 5, getUserQuotaForPaymentGuardTest(t, user.Id))
				assert.Equal(t, common.TopUpStatusPending, getTopUpStatusForPaymentGuardTest(t, topUp.TradeNo))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 5+tc.wantQuota, getUserQuotaForPaymentGuardTest(t, user.Id))
			assert.Equal(t, common.TopUpStatusSuccess, getTopUpStatusForPaymentGuardTest(t, topUp.TradeNo))
		})
	}
}

// Non-finite Money cannot round-trip through every database, so it is checked
// on the order value directly. decimal.NewFromFloat panics on these inputs.
func TestTopUpCreditedQuotaRejectsNonFiniteStripeMoney(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	for _, money := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		topUp := &TopUp{TradeNo: "ref_nonfinite", PaymentProvider: PaymentProviderStripe, PaymentMethod: PaymentMethodStripe, Money: money}
		require.NotPanics(t, func() {
			quota, err := topUp.creditedQuota()
			assert.ErrorIs(t, err, ErrInvalidTopUpQuota)
			assert.Zero(t, quota)
		})
	}
}

func TestRechargeCreemAndManualCompletionCreditSameQuota(t *testing.T) {
	truncateTables(t)

	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	user := insertUserForPaymentGuardTest(t, 602, 0)
	for _, tradeNo := range []string{"CREEMCALLBACK", "CREEMMANUAL"} {
		topUp := &TopUp{
			UserId:          user.Id,
			Amount:          500000,
			Money:           9.99,
			TradeNo:         tradeNo,
			PaymentMethod:   PaymentMethodCreem,
			PaymentProvider: PaymentProviderCreem,
			CreateTime:      common.GetTimestamp(),
			Status:          common.TopUpStatusPending,
		}
		require.NoError(t, topUp.Insert())
	}

	require.NoError(t, RechargeCreem("CREEMCALLBACK", "", "", "127.0.0.1"))
	assert.Equal(t, 500000, getUserQuotaForPaymentGuardTest(t, user.Id))

	require.NoError(t, ManualCompleteTopUp("CREEMMANUAL", "127.0.0.1"))
	assert.Equal(t, 1000000, getUserQuotaForPaymentGuardTest(t, user.Id))

	// Duplicate RechargeCreem call is idempotent (no error, no double credit, no duplicate log),
	// and the recorded top-up log formats quota via logger.FormatQuota rather than raw integer.
	require.NoError(t, RechargeCreem("CREEMCALLBACK", "", "", "127.0.0.1"))
	assert.Equal(t, 1000000, getUserQuotaForPaymentGuardTest(t, user.Id))

	var topupLogs []Log
	require.NoError(t, LOG_DB.Where("user_id = ? AND type = ?", user.Id, LogTypeTopup).Find(&topupLogs).Error)
	creemLogCount := 0
	for _, entry := range topupLogs {
		if strings.Contains(entry.Content, "Creem") {
			creemLogCount++
			assert.Contains(t, entry.Content, logger.FormatQuota(500000))
			assert.NotContains(t, entry.Content, `"quota":500000`)
		}
	}
	assert.Equal(t, 1, creemLogCount)
}
