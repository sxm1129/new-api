package controller

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/waffo-com/waffo-go/config"
	"github.com/waffo-com/waffo-go/core"
	"gorm.io/gorm"
)

func TestFormatWaffoPancakeAmount_UsesDisplayPriceString(t *testing.T) {
	testCases := []struct {
		name     string
		amount   float64
		expected string
	}{
		{name: "whole amount", amount: 29, expected: "29.00"},
		{name: "decimal amount", amount: 29.9, expected: "29.90"},
		{name: "round half up to cents", amount: 29.999, expected: "30.00"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			amount, _ := formatWaffoPancakeAmount(tc.amount)
			require.Equal(t, tc.expected, amount)
		})
	}
}

func TestGetWaffoPancakePayMoney(t *testing.T) {
	originalUnitPrice := setting.WaffoPancakeUnitPrice
	originalQuotaDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	originalDiscounts := make(map[int]float64, len(operation_setting.GetPaymentSetting().AmountDiscount))
	maps.Copy(originalDiscounts, operation_setting.GetPaymentSetting().AmountDiscount)
	originalTopupGroupRatio := common.TopupGroupRatio2JSONString()

	t.Cleanup(func() {
		setting.WaffoPancakeUnitPrice = originalUnitPrice
		operation_setting.GetGeneralSetting().QuotaDisplayType = originalQuotaDisplayType
		operation_setting.GetPaymentSetting().AmountDiscount = originalDiscounts
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(originalTopupGroupRatio))
	})

	setting.WaffoPancakeUnitPrice = 2.5
	operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{
		10:                           0.8,
		int(common.QuotaPerUnit * 3): 0.5,
		20:                           0,
	}
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1,"vip":1.2}`))

	testCases := []struct {
		name             string
		amount           int64
		group            string
		quotaDisplayType string
		expected         float64
	}{
		{
			name:             "currency display applies unit price group ratio and discount",
			amount:           10,
			group:            "vip",
			quotaDisplayType: operation_setting.QuotaDisplayTypeUSD,
			expected:         24,
		},
		{
			name:             "tokens display converts quota to display units before pricing",
			amount:           int64(common.QuotaPerUnit * 3),
			group:            "vip",
			quotaDisplayType: operation_setting.QuotaDisplayTypeTokens,
			expected:         4.5,
		},
		{
			name:             "non-positive discount falls back to no discount",
			amount:           20,
			group:            "default",
			quotaDisplayType: operation_setting.QuotaDisplayTypeUSD,
			expected:         50,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.GetGeneralSetting().QuotaDisplayType = tc.quotaDisplayType
			quantity, err := parseTopUpQuantity(tc.amount)
			require.NoError(t, err)
			actual := quantity.payMoney(setting.WaffoPancakeUnitPrice, tc.group)
			require.InDelta(t, tc.expected, actual, 0.000001)
		})
	}
}

func TestIsWaffoAmountTooLow(t *testing.T) {
	assert.True(t, isWaffoAmountTooLow(0.009, "USD"))
	assert.False(t, isWaffoAmountTooLow(0.01, "USD"))
	assert.True(t, isWaffoAmountTooLow(0.4, "JPY"))
	assert.False(t, isWaffoAmountTooLow(0.5, "JPY"))
}

func TestWaffoPaidCoversOrderUsesOrderAmountAndCurrency(t *testing.T) {
	previousCurrency := setting.WaffoCurrency
	previousDB, previousLogDB := model.DB, model.LOG_DB
	setting.WaffoCurrency = "USD"
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}))
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		setting.WaffoCurrency = previousCurrency
		model.DB, model.LOG_DB = previousDB, previousLogDB
		sqlDB, dbErr := db.DB()
		if dbErr == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 1, Money: 10, TradeNo: "waffo-cover", Amount: 100,
		PaymentProvider: model.PaymentProviderWaffo, Status: common.TopUpStatusPending,
	}).Error)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/waffo/webhook", nil)

	covered, err := waffoPaidCoversOrder(ctx, "waffo-cover", &core.PaymentNotificationResult{
		OrderAmount: "10.00", FinalDealAmount: "1.00",
	})
	require.NoError(t, err)
	assert.False(t, covered)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-cover", &core.PaymentNotificationResult{
		OrderCurrency: "JPY", OrderAmount: "10", FinalDealAmount: "10000",
	})
	require.NoError(t, err)
	assert.False(t, covered)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-cover", &core.PaymentNotificationResult{
		OrderCurrency: "USD", OrderAmount: "10.00", FinalDealAmount: "1.00",
	})
	require.NoError(t, err)
	assert.True(t, covered)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-cover", &core.PaymentNotificationResult{
		OrderCurrency: "USD", OrderAmount: "1.00", FinalDealAmount: "10000",
	})
	require.NoError(t, err)
	assert.False(t, covered)

	// Whole-number paid string must not round down a non-zero-decimal USD order.
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 1, Money: 1.49, TradeNo: "waffo-usd-round", Amount: 100,
		PaymentProvider: model.PaymentProviderWaffo, Status: common.TopUpStatusPending,
	}).Error)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-usd-round", &core.PaymentNotificationResult{
		OrderCurrency: "USD", OrderAmount: "1",
	})
	require.NoError(t, err)
	assert.False(t, covered)

	// Zero-decimal currency orders use scale 0.
	setting.WaffoCurrency = "JPY"
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 1, Money: 150, TradeNo: "waffo-jpy", Amount: 100,
		PaymentProvider: model.PaymentProviderWaffo, Status: common.TopUpStatusPending,
	}).Error)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-jpy", &core.PaymentNotificationResult{
		OrderCurrency: "JPY", OrderAmount: "150",
	})
	require.NoError(t, err)
	assert.True(t, covered)
	assert.Equal(t, "150", formatWaffoAmount(150, "jpy"))

	// Half-way rounding must match model.PaidAmountCovers (half-away-from-zero).
	setting.WaffoCurrency = "USD"
	assert.Equal(t, "2.63", formatWaffoAmount(2.625, "USD"))
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 1, Money: 2.625, TradeNo: "waffo-usd-half", Amount: 3,
		PaymentProvider: model.PaymentProviderWaffo, Status: common.TopUpStatusPending,
	}).Error)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-usd-half", &core.PaymentNotificationResult{
		OrderCurrency: "USD", OrderAmount: formatWaffoAmount(2.625, "USD"),
	})
	require.NoError(t, err)
	assert.True(t, covered)

	setting.WaffoCurrency = " jpy "
	assert.Equal(t, "JPY", getWaffoCurrency())
	assert.Equal(t, "151", formatWaffoAmount(150.5, getWaffoCurrency()))
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 1, Money: 150.5, TradeNo: "waffo-jpy-half", Amount: 1,
		PaymentProvider: model.PaymentProviderWaffo, Status: common.TopUpStatusPending,
	}).Error)
	covered, err = waffoPaidCoversOrder(ctx, "waffo-jpy-half", &core.PaymentNotificationResult{
		OrderCurrency: "JPY", OrderAmount: formatWaffoAmount(150.5, getWaffoCurrency()),
	})
	require.NoError(t, err)
	assert.True(t, covered)

	setting.WaffoCurrency = "   "
	assert.Equal(t, "USD", getWaffoCurrency())

	// RequestWaffoAmount formats with the configured currency scale and rounding.
	origUnitPrice, origMinTopUp := setting.WaffoUnitPrice, setting.WaffoMinTopUp
	origDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	origRedis := common.RedisEnabled
	t.Cleanup(func() {
		setting.WaffoUnitPrice = origUnitPrice
		setting.WaffoMinTopUp = origMinTopUp
		operation_setting.GetGeneralSetting().QuotaDisplayType = origDisplayType
		common.RedisEnabled = origRedis
	})
	setting.WaffoCurrency = " jpy "
	setting.WaffoUnitPrice = 150.5
	setting.WaffoMinTopUp = 1
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	common.RedisEnabled = false
	require.NoError(t, db.AutoMigrate(&model.User{}))
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "waffo_user", Group: "default", Status: common.UserStatusEnabled}).Error)
	amountRec := httptest.NewRecorder()
	amountCtx, _ := gin.CreateTestContext(amountRec)
	amountCtx.Request = httptest.NewRequest(http.MethodPost, "/api/user/waffo/amount", strings.NewReader(`{"amount":1}`))
	amountCtx.Request.Header.Set("Content-Type", "application/json")
	amountCtx.Set("id", 1)
	RequestWaffoAmount(amountCtx)
	require.Equal(t, http.StatusOK, amountRec.Code)
	assert.Contains(t, amountRec.Body.String(), `"data":"151"`)

	setting.WaffoCurrency = "USD"

	// Transient DB lookup errors return an error so handleWaffoPayment replies 500
	// instead of reporting an underpayment.
	const callbackName = "waffo-test:fail-query"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		tx.AddError(errors.New("db unavailable"))
	}))
	t.Cleanup(func() {
		_ = db.Callback().Query().Remove(callbackName)
	})
	covered, err = waffoPaidCoversOrder(ctx, "waffo-cover", &core.PaymentNotificationResult{
		OrderCurrency: "USD", OrderAmount: "10.00",
	})
	require.Error(t, err)
	assert.False(t, covered)

	errRecorder := httptest.NewRecorder()
	errCtx, _ := gin.CreateTestContext(errRecorder)
	errCtx.Request = httptest.NewRequest(http.MethodPost, "/api/waffo/webhook", nil)
	handleWaffoPayment(errCtx, nil, &core.PaymentNotificationResult{
		OrderStatus: "PAY_SUCCESS", MerchantOrderID: "waffo-cover",
		OrderCurrency: "USD", OrderAmount: "10.00",
	})
	assert.Equal(t, http.StatusInternalServerError, errRecorder.Code)
	assert.NotContains(t, errRecorder.Body.String(), "paid amount does not cover the order")
}

func TestWaffoIntermediateStatusKeepsOrderPending(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}))
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		sqlDB, dbErr := db.DB()
		if dbErr == nil {
			_ = sqlDB.Close()
		}
	})
	order := model.TopUp{
		UserId:          901,
		Amount:          10,
		Money:           10,
		TradeNo:         "waffo-intermediate",
		PaymentProvider: model.PaymentProviderWaffo,
		Status:          common.TopUpStatusPending,
	}
	require.NoError(t, db.Create(&order).Error)
	wh := core.NewWebhookHandler(&config.WaffoConfig{PrivateKey: ""})

	for _, status := range []string{
		core.OrderStatusPayInProgress,
		core.OrderStatusAuthorizationRequired,
		core.OrderStatusAuthedWaitingCapture,
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/waffo/webhook", nil)
		handleWaffoPayment(c, wh, &core.PaymentNotificationResult{
			OrderStatus:     status,
			MerchantOrderID: order.TradeNo,
		})
		assert.Equal(t, http.StatusOK, rec.Code)
		var reloaded model.TopUp
		require.NoError(t, db.First(&reloaded, order.Id).Error)
		assert.Equal(t, common.TopUpStatusPending, reloaded.Status, "status %s must not close order", status)
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/waffo/webhook", nil)
	handleWaffoPayment(c, wh, &core.PaymentNotificationResult{
		OrderStatus:     core.OrderStatusOrderClose,
		MerchantOrderID: order.TradeNo,
	})
	assert.Equal(t, http.StatusOK, rec.Code)
	var reloaded model.TopUp
	require.NoError(t, db.First(&reloaded, order.Id).Error)
	assert.Equal(t, common.TopUpStatusFailed, reloaded.Status)
}

func TestWaffoPancakeWebhookRejectsNonUSDCurrency(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	originalProductID := setting.WaffoPancakeProductID
	originalVerify := verifyConfiguredWaffoPancakeWebhook
	previousDB, previousLogDB := model.DB, model.LOG_DB
	setting.WaffoPancakeMerchantID = "merchant"
	setting.WaffoPancakePrivateKey = "private"
	setting.WaffoPancakeProductID = "product"
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}))
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
		setting.WaffoPancakeProductID = originalProductID
		verifyConfiguredWaffoPancakeWebhook = originalVerify
		model.DB, model.LOG_DB = previousDB, previousLogDB
		sqlDB, dbErr := db.DB()
		if dbErr == nil {
			_ = sqlDB.Close()
		}
	})
	const userID = 801
	require.NoError(t, db.Create(&model.User{
		Id: userID, Username: "pancake-currency", Status: common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.TopUp{
		UserId: userID, Money: 9.99, Amount: 100, TradeNo: "pancake-jpy",
		PaymentProvider: model.PaymentProviderWaffoPancake, Status: common.TopUpStatusPending,
	}).Error)
	event := &service.WaffoPancakeWebhookEvent{
		ID: "evt_jpy", EventType: "order.completed", Mode: "test",
		Data: service.WaffoPancakeWebhookData{
			OrderID: "ORD_jpy", OrderMerchantExternalID: "pancake-jpy",
			MerchantProvidedBuyerIdentity: service.WaffoPancakeBuyerIdentityFromUserID(userID),
			Currency:                      "JPY", Amount: "100",
		},
	}
	verifyConfiguredWaffoPancakeWebhook = func(string, string) (*service.WaffoPancakeWebhookEvent, error) {
		return event, nil
	}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "env", Value: "test"}}
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/waffo-pancake/webhook/test", strings.NewReader(`{}`))
	ctx.Request.Header.Set("X-Waffo-Signature", "t=1,v1=test")
	WaffoPancakeWebhook(ctx)
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Equal(t, "currency", recorder.Body.String())
	stored, err := model.GetTopUpByTradeNo("pancake-jpy")
	require.NoError(t, err)
	assert.Equal(t, common.TopUpStatusPending, stored.Status)
}

func TestWaffoPancakeWebhook_DatabaseErrorIsNotOrderNotFound(t *testing.T) {
	confirmPaymentComplianceForTest(t)

	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	originalProductID := setting.WaffoPancakeProductID
	originalVerify := verifyConfiguredWaffoPancakeWebhook
	originalDB := model.DB
	originalLogDB := model.LOG_DB
	setting.WaffoPancakeMerchantID = "merchant"
	setting.WaffoPancakePrivateKey = "private"
	setting.WaffoPancakeProductID = "product"

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.SubscriptionOrder{}, &model.UserSubscription{}))
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
		setting.WaffoPancakeProductID = originalProductID
		verifyConfiguredWaffoPancakeWebhook = originalVerify
		model.DB = originalDB
		model.LOG_DB = originalLogDB
		sqlDB, dbErr := db.DB()
		if dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	const userID = 701
	require.NoError(t, db.Create(&model.User{
		Id:       userID,
		Username: "waffo_pancake_webhook",
		Quota:    0,
		Status:   common.UserStatusEnabled,
	}).Error)

	gin.SetMode(gin.TestMode)
	var event *service.WaffoPancakeWebhookEvent
	verifyConfiguredWaffoPancakeWebhook = func(payload string, signatureHeader string) (*service.WaffoPancakeWebhookEvent, error) {
		return event, nil
	}

	post := func(tradeNo string) *httptest.ResponseRecorder {
		t.Helper()
		event = &service.WaffoPancakeWebhookEvent{
			ID:        "evt_" + tradeNo,
			EventType: "order.completed",
			Mode:      "test",
			Data: service.WaffoPancakeWebhookData{
				OrderID:                       "ORD_" + tradeNo,
				OrderMerchantExternalID:       tradeNo,
				MerchantProvidedBuyerIdentity: service.WaffoPancakeBuyerIdentityFromUserID(userID),
			},
		}
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Params = gin.Params{{Key: "env", Value: "test"}}
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/waffo-pancake/webhook/test", strings.NewReader(`{}`))
		ctx.Request.Header.Set("X-Waffo-Signature", "t=1,v1=test")
		WaffoPancakeWebhook(ctx)
		return recorder
	}

	failQueries := func(t *testing.T) func() {
		t.Helper()
		const callbackName = "waffo-pancake-test:fail-query"
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
			tx.AddError(errors.New("dial tcp: connect: connection refused"))
		}))
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			require.NoError(t, db.Callback().Query().Remove(callbackName))
		}
		t.Cleanup(stop)
		return stop
	}

	assertQuotaUnchanged := func(t *testing.T) {
		t.Helper()
		var user model.User
		require.NoError(t, db.Select("quota").First(&user, userID).Error)
		assert.Equal(t, 0, user.Quota)
	}

	t.Run("top-up database error returns 5xx and leaves the order pending", func(t *testing.T) {
		const tradeNo = "waffo-pancake-db-error"
		require.NoError(t, db.Create(&model.TopUp{
			UserId:          userID,
			Amount:          2,
			Money:           9.99,
			TradeNo:         tradeNo,
			PaymentMethod:   model.PaymentMethodWaffoPancake,
			PaymentProvider: model.PaymentProviderWaffoPancake,
			Status:          common.TopUpStatusPending,
			CreateTime:      time.Now().Unix(),
		}).Error)
		stopFailingQueries := failQueries(t)
		rec := post(tradeNo)
		stopFailingQueries()
		require.NotEqual(t, http.StatusOK, rec.Code)
		require.GreaterOrEqual(t, rec.Code, 500)
		require.Less(t, rec.Code, 600)

		var topUp model.TopUp
		require.NoError(t, db.Where("trade_no = ?", tradeNo).First(&topUp).Error)
		assert.Equal(t, common.TopUpStatusPending, topUp.Status)
		assertQuotaUnchanged(t)
	})

	t.Run("missing top-up returns 200 and does not credit quota", func(t *testing.T) {
		rec := post("waffo-pancake-missing")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "OK", rec.Body.String())
		assertQuotaUnchanged(t)

		var count int64
		require.NoError(t, db.Model(&model.TopUp{}).Where("trade_no = ?", "waffo-pancake-missing").Count(&count).Error)
		assert.Zero(t, count)
	})

	t.Run("subscription database error returns 5xx and leaves the order pending", func(t *testing.T) {
		const tradeNo = "WAFFO_PANCAKE_SUB-db-error"
		require.NoError(t, db.Create(&model.SubscriptionOrder{
			UserId:          userID,
			PlanId:          1,
			Money:           9.99,
			TradeNo:         tradeNo,
			PaymentMethod:   model.PaymentMethodWaffoPancake,
			PaymentProvider: model.PaymentProviderWaffoPancake,
			Status:          common.TopUpStatusPending,
			CreateTime:      time.Now().Unix(),
		}).Error)
		stopFailingQueries := failQueries(t)
		rec := post(tradeNo)
		stopFailingQueries()
		require.NotEqual(t, http.StatusOK, rec.Code)
		require.GreaterOrEqual(t, rec.Code, 500)
		require.Less(t, rec.Code, 600)

		var order model.SubscriptionOrder
		require.NoError(t, db.Where("trade_no = ?", tradeNo).First(&order).Error)
		assert.Equal(t, common.TopUpStatusPending, order.Status)
		assertQuotaUnchanged(t)

		var subscriptions int64
		require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ?", userID).Count(&subscriptions).Error)
		assert.Zero(t, subscriptions)
	})

	t.Run("missing subscription returns 200 and does not credit quota", func(t *testing.T) {
		const tradeNo = "WAFFO_PANCAKE_SUB-missing"
		rec := post(tradeNo)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "OK", rec.Body.String())
		assertQuotaUnchanged(t)

		var subscriptions int64
		require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ?", userID).Count(&subscriptions).Error)
		assert.Zero(t, subscriptions)
	})
}

func TestPancakeOrderLookupRetry(t *testing.T) {
	oldDB, oldLog, oldRedis := model.DB, model.LOG_DB, common.RedisEnabled
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RedisEnabled = oldDB, oldLog, oldRedis
		common.SetDatabaseTypes(oldMain, oldLogType)
		_ = model.PurgeSubscriptionPlanCache()
	})
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}, &model.Log{}, &model.SubscriptionPlan{}, &model.SubscriptionOrder{}, &model.UserSubscription{}))
	user := model.User{Username: "pancake-retry", Quota: 7}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Title: "Pancake", PriceAmount: 2, Enabled: true, DurationUnit: "day", DurationValue: 1, TotalAmount: 5000}
	require.NoError(t, db.Create(&plan).Error)
	_ = model.PurgeSubscriptionPlanCache()
	const topup = "WAFFO_PANCAKE-retry"
	const subscription = "WAFFO_PANCAKE_SUB-retry"
	walletOrder := model.TopUp{
		UserId: user.Id, TradeNo: topup, Money: 2, CreditQuota: common.GetPointer(10000),
		PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending,
	}
	planOrder := model.SubscriptionOrder{
		UserId: user.Id, PlanId: plan.Id, TradeNo: subscription, Money: 2,
		PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending,
	}
	require.NoError(t, walletOrder.Insert())
	require.NoError(t, planOrder.Insert())

	buyer := service.WaffoPancakeBuyerIdentityFromUserID(user.Id)
	deliver := func(tradeNo, identity string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		event := &service.WaffoPancakeWebhookEvent{
			EventType: "order.completed",
			Data: service.WaffoPancakeWebhookData{
				OrderMerchantExternalID:       tradeNo,
				MerchantProvidedBuyerIdentity: identity,
				Currency:                      "USD",
				Amount:                        "2.00",
			},
		}
		handleWaffoPancakeOrderCompleted(c, event, []byte("{}"))
		return w.Code
	}
	for _, order := range []struct {
		tradeNo string
		table   any
	}{{topup, &model.TopUp{}}, {subscription, &model.SubscriptionOrder{}}} {
		assert.Equal(t, http.StatusOK, deliver(order.tradeNo+"-missing", buyer))
		assert.Equal(t, http.StatusOK, deliver(order.tradeNo, "wrong-buyer"))
		const hook = "pancake:lookup_timeout"
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) { tx.AddError(context.DeadlineExceeded) }))
		status := deliver(order.tradeNo, buyer)
		require.NoError(t, db.Callback().Query().Remove(hook))
		assert.Equal(t, http.StatusServiceUnavailable, status, order.tradeNo)
		var state string
		require.NoError(t, db.Model(order.table).Where("trade_no = ?", order.tradeNo).Select("status").Scan(&state).Error)
		require.Equal(t, common.TopUpStatusPending, state)
		for range 2 {
			require.Equal(t, http.StatusOK, deliver(order.tradeNo, buyer))
		}
	}
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 10007, user.Quota)
	var count int64
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ? AND plan_id = ?", user.Id, plan.Id).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}
