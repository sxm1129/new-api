package controller

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
	"gorm.io/gorm"
)

func signStripeWebhookPayload(payload, secret string, ts int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d.%s", ts, payload)))
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

func TestStripeWebhookRetryableErrorsAndIdempotency(t *testing.T) {
	confirmPaymentComplianceForTest(t)

	oldAPISecret := setting.StripeApiSecret
	oldWebhookSecret := setting.StripeWebhookSecret
	oldPriceID := setting.StripePriceId
	oldDB := model.DB
	oldLogDB := model.LOG_DB
	oldQuotaPerUnit := common.QuotaPerUnit

	const webhookSecret = "whsec_test_retry_policy"
	setting.StripeApiSecret = "sk_test_retry_policy"
	setting.StripeWebhookSecret = webhookSecret
	setting.StripePriceId = "price_test_retry_policy"
	common.QuotaPerUnit = 500000

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.SubscriptionOrder{}, &model.Log{}))
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		setting.StripeApiSecret = oldAPISecret
		setting.StripeWebhookSecret = oldWebhookSecret
		setting.StripePriceId = oldPriceID
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.QuotaPerUnit = oldQuotaPerUnit
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	require.NoError(t, db.Create(&model.User{
		Id:       101,
		Username: "stripe_webhook_user",
		Quota:    0,
		Status:   common.UserStatusEnabled,
	}).Error)

	require.NoError(t, db.Create(&model.TopUp{
		UserId:          101,
		Amount:          10,
		Money:           10,
		TradeNo:         stripeTradeNo("cs_already_done"),
		PaymentMethod:   model.PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusSuccess,
	}).Error)

	require.NoError(t, db.Create(&model.TopUp{
		UserId:          101,
		Amount:          10,
		Money:           10,
		TradeNo:         stripeTradeNo("cs_pending_transient"),
		PaymentMethod:   model.PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}).Error)

	gin.SetMode(gin.TestMode)
	sendWebhook := func(payload string, sig string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/stripe/webhook", strings.NewReader(payload))
		ctx.Request.Header.Set("Content-Type", "application/json")
		if sig != "" {
			ctx.Request.Header.Set("Stripe-Signature", sig)
		}
		StripeWebhook(ctx)
		return recorder
	}

	now := time.Now().Unix()

	t.Run("invalid signature returns 400", func(t *testing.T) {
		payload := `{"id":"evt_bad_sig","type":"checkout.session.completed","data":{"object":{"id":"cs_already_done","status":"complete","payment_status":"paid"}}}`
		rec := sendWebhook(payload, "t=12345,v1=deadbeef")
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("already processed order returns 200 idempotently", func(t *testing.T) {
		payload := `{"id":"evt_dup","type":"checkout.session.completed","data":{"object":{"id":"cs_already_done","customer":"cus_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd"}}}`
		rec := sendWebhook(payload, signStripeWebhookPayload(payload, webhookSecret, now))
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("transient DB error during fulfillment returns 503", func(t *testing.T) {
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("stripe-test:fail-update", func(tx *gorm.DB) {
			tx.AddError(errors.New("transient database write error"))
		}))
		defer func() {
			require.NoError(t, db.Callback().Update().Remove("stripe-test:fail-update"))
		}()

		payload := `{"id":"evt_transient","type":"checkout.session.completed","data":{"object":{"id":"cs_pending_transient","customer":"cus_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd"}}}`
		rec := sendWebhook(payload, signStripeWebhookPayload(payload, webhookSecret, now))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("transient DB error on subscription order lookup returns 503", func(t *testing.T) {
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("stripe-test:fail-sub-query", func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			if _, ok := tx.Statement.Dest.(*model.SubscriptionOrder); ok {
				tx.AddError(errors.New("lock wait timeout exceeded"))
			}
		}))
		defer func() {
			require.NoError(t, db.Callback().Query().Remove("stripe-test:fail-sub-query"))
		}()

		completePayload := `{"id":"evt_sub_transient","type":"checkout.session.completed","data":{"object":{"id":"cs_sub_transient_only","customer":"cus_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd"}}}`
		rec := sendWebhook(completePayload, signStripeWebhookPayload(completePayload, webhookSecret, now))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

		expirePayload := `{"id":"evt_sub_expire_transient","type":"checkout.session.expired","data":{"object":{"id":"cs_sub_transient_only","status":"expired"}}}`
		rec = sendWebhook(expirePayload, signStripeWebhookPayload(expirePayload, webhookSecret, now))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("async payment failed does not overwrite succeeded order", func(t *testing.T) {
		payload := `{"id":"evt_async_fail_done","type":"checkout.session.async_payment_failed","data":{"object":{"id":"cs_already_done"}}}`
		rec := sendWebhook(payload, signStripeWebhookPayload(payload, webhookSecret, now))
		assert.Equal(t, http.StatusOK, rec.Code)

		var topUp model.TopUp
		require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_already_done")).First(&topUp).Error)
		assert.Equal(t, common.TopUpStatusSuccess, topUp.Status)
	})

	t.Run("transient DB error on async payment failed lookup returns 500", func(t *testing.T) {
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("stripe-test:fail-async-query", func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			if _, ok := tx.Statement.Dest.(*model.TopUp); ok {
				tx.AddError(errors.New("lock wait timeout exceeded"))
			}
		}))
		defer func() {
			require.NoError(t, db.Callback().Query().Remove("stripe-test:fail-async-query"))
		}()

		payload := `{"id":"evt_async_fail_query","type":"checkout.session.async_payment_failed","data":{"object":{"id":"cs_pending_transient"}}}`
		rec := sendWebhook(payload, signStripeWebhookPayload(payload, webhookSecret, now))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("transient DB error during async payment failed returns 503", func(t *testing.T) {
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("stripe-test:fail-async-update", func(tx *gorm.DB) {
			tx.AddError(errors.New("transient database write error"))
		}))
		defer func() {
			require.NoError(t, db.Callback().Update().Remove("stripe-test:fail-async-update"))
		}()

		payload := `{"id":"evt_async_fail","type":"checkout.session.async_payment_failed","data":{"object":{"id":"cs_pending_transient"}}}`
		rec := sendWebhook(payload, signStripeWebhookPayload(payload, webhookSecret, now))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})
}

func TestStripeWebhookMaaSDepositCurrencyAndAudit(t *testing.T) {
	confirmPaymentComplianceForTest(t)

	oldAPISecret := setting.StripeApiSecret
	oldWebhookSecret := setting.StripeWebhookSecret
	oldPriceID := setting.StripePriceId
	oldDB := model.DB
	oldLogDB := model.LOG_DB
	oldQuotaPerUnit := common.QuotaPerUnit

	const webhookSecret = "whsec_test_maas_deposit"
	setting.StripeApiSecret = "sk_test_maas_deposit"
	setting.StripeWebhookSecret = webhookSecret
	setting.StripePriceId = "price_test_maas_deposit"
	common.QuotaPerUnit = 500000

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, maas.MigrateMaaS(db))
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		setting.StripeApiSecret = oldAPISecret
		setting.StripeWebhookSecret = oldWebhookSecret
		setting.StripePriceId = oldPriceID
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.QuotaPerUnit = oldQuotaPerUnit
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	now := time.Now().Unix()
	activeOrg := maas.Organization{
		PublicID:    "org_stripe_active_1",
		Name:        "Active MaaS Org",
		OwnerUserID: 201,
		Status:      maas.StatusActive,
		Version:     1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, db.Create(&activeOrg).Error)

	suspendedOrg := maas.Organization{
		PublicID:    "org_stripe_suspended_1",
		Name:        "Suspended MaaS Org",
		OwnerUserID: 202,
		Status:      maas.StatusSuspended,
		Version:     1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, db.Create(&suspendedOrg).Error)

	gin.SetMode(gin.TestMode)
	sendWebhook := func(payload string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/stripe/webhook", strings.NewReader(payload))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Request.Header.Set("Stripe-Signature", signStripeWebhookPayload(payload, webhookSecret, now))
		StripeWebhook(ctx)
		return recorder
	}

	t.Run("non-USD currency rejected and audited in PaymentEvent", func(t *testing.T) {
		payload := `{"id":"evt_maas_eur_1","type":"checkout.session.completed","data":{"object":{"id":"cs_maas_eur_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"eur","metadata":{"maas_org_id":"org_stripe_active_1"}}}}`
		rec := sendWebhook(payload)
		assert.Equal(t, http.StatusOK, rec.Code)

		var pe maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_eur_1").First(&pe).Error)
		assert.Equal(t, maas.PaymentEventStateFailed, pe.State)
		assert.Equal(t, activeOrg.ID, pe.OrganizationID)
		assert.Equal(t, int64(5_000_000), pe.AmountQuota, "rejected EUR webhook must persist parsed AmountQuota")
		assert.Equal(t, "10.00", pe.SourceAmount)
		assert.Equal(t, "EUR", pe.Currency)
		assert.Equal(t, "cs_maas_eur_1", pe.ProviderOrderID)
		assert.Contains(t, pe.ErrorMessage, "only USD is supported")

		var acctCount int64
		require.NoError(t, db.Model(&maas.BillingAccount{}).Where("organization_id = ?", activeOrg.ID).Count(&acctCount).Error)
		assert.Equal(t, int64(0), acctCount)
	})

	t.Run("inactive and missing orgs rejected and audited in PaymentEvent", func(t *testing.T) {
		inactivePayload := `{"id":"evt_maas_inactive_1","type":"checkout.session.completed","data":{"object":{"id":"cs_maas_inactive_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_suspended_1"}}}}`
		rec := sendWebhook(inactivePayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		var peInactive maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_inactive_1").First(&peInactive).Error)
		assert.Equal(t, maas.PaymentEventStateFailed, peInactive.State)
		assert.Equal(t, suspendedOrg.ID, peInactive.OrganizationID)
		assert.Equal(t, int64(5_000_000), peInactive.AmountQuota, "rejected inactive-org webhook must persist real AmountQuota for recovery")
		assert.Equal(t, "10.00", peInactive.SourceAmount)
		assert.Equal(t, "cs_maas_inactive_1", peInactive.ProviderOrderID)

		missingPayload := `{"id":"evt_maas_missing_1","type":"checkout.session.completed","data":{"object":{"id":"cs_maas_missing_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd","metadata":{"maas_org_id":"org_does_not_exist"}}}}`
		rec = sendWebhook(missingPayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		var peMissing maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_missing_1").First(&peMissing).Error)
		assert.Equal(t, maas.PaymentEventStateFailed, peMissing.State)
		assert.Equal(t, int64(0), peMissing.OrganizationID)
		assert.Equal(t, int64(5_000_000), peMissing.AmountQuota)
		assert.Equal(t, "cs_maas_missing_1", peMissing.ProviderOrderID)
	})

	t.Run("valid USD deposit credits account with session id fallback and deduplicates across events", func(t *testing.T) {
		payload1 := `{"id":"evt_maas_usd_1","type":"checkout.session.completed","data":{"object":{"id":"cs_maas_usd_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_active_1"}}}}`
		rec := sendWebhook(payload1)
		assert.Equal(t, http.StatusOK, rec.Code)

		var acct maas.BillingAccount
		require.NoError(t, db.Where("organization_id = ?", activeOrg.ID).First(&acct).Error)
		assert.Equal(t, int64(5_000_000), acct.AvailableQuota)

		var pe maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_usd_1").First(&pe).Error)
		assert.Equal(t, maas.PaymentEventStateApplied, pe.State)
		assert.Equal(t, "cs_maas_usd_1", pe.ProviderOrderID)

		// Second webhook for the same Checkout Session ID with a different event ID must replay idempotently (no double-credit, no failed PaymentEvent).
		payload2 := `{"id":"evt_maas_usd_2","type":"checkout.session.async_payment_succeeded","data":{"object":{"id":"cs_maas_usd_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_active_1"}}}}`
		rec = sendWebhook(payload2)
		assert.Equal(t, http.StatusOK, rec.Code)

		var acctAfter maas.BillingAccount
		require.NoError(t, db.Where("organization_id = ?", activeOrg.ID).First(&acctAfter).Error)
		assert.Equal(t, int64(5_000_000), acctAfter.AvailableQuota)

		var failedDupCount int64
		require.NoError(t, db.Model(&maas.PaymentEvent{}).Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_usd_2").Count(&failedDupCount).Error)
		assert.Equal(t, int64(0), failedDupCount, "session replay with new event id must not fail with intent mismatch")
	})

	t.Run("charge.refunded debits MaaS org balance idempotently", func(t *testing.T) {
		refundPayload := `{"id":"evt_maas_refund_1","type":"charge.refunded","data":{"object":{"id":"ch_maas_1","amount":1000,"amount_refunded":400,"currency":"usd","metadata":{"maas_org_id":"org_stripe_active_1"}}}}`
		rec := sendWebhook(refundPayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		var acct maas.BillingAccount
		require.NoError(t, db.Where("organization_id = ?", activeOrg.ID).First(&acct).Error)
		assert.Equal(t, int64(3_000_000), acct.AvailableQuota)
		assert.Equal(t, maas.BillingAccountStatusActive, acct.Status)

		var bop maas.BillingOperation
		require.NoError(t, db.Where("business_key = ?", "stripe:reversal:evt_maas_refund_1").First(&bop).Error)
		assert.Equal(t, maas.BillingOpTypeAdjustment, bop.Type)
		assert.Equal(t, int64(2_000_000), bop.AppliedQuota)
		assert.Equal(t, int64(0), bop.UncoveredQuota)

		// Replaying the same refund event is strictly idempotent.
		rec = sendWebhook(refundPayload)
		assert.Equal(t, http.StatusOK, rec.Code)
		require.NoError(t, db.Where("organization_id = ?", activeOrg.ID).First(&acct).Error)
		assert.Equal(t, int64(3_000_000), acct.AvailableQuota)
	})

	t.Run("charge.dispute.created caps cumulative reversals at original charge total and freezes account", func(t *testing.T) {
		disputePayload := `{"id":"evt_maas_dispute_1","type":"charge.dispute.created","data":{"object":{"id":"dp_maas_1","charge":"ch_maas_1","amount":800,"currency":"usd","metadata":{"maas_org_id":"org_stripe_active_1"}}}}`
		rec := sendWebhook(disputePayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		var acct maas.BillingAccount
		require.NoError(t, db.Where("organization_id = ?", activeOrg.ID).First(&acct).Error)
		assert.Equal(t, int64(0), acct.AvailableQuota)
		assert.Equal(t, maas.BillingAccountStatusFrozen, acct.Status)

		var bop maas.BillingOperation
		require.NoError(t, db.Where("business_key = ?", "stripe:reversal:evt_maas_dispute_1").First(&bop).Error)
		assert.Equal(t, maas.BillingOpTypeChargeback, bop.Type)
		// $10 charge with prior $4 refund leaves $6 (3,000,000) remaining ceiling — $8 dispute caps cleanly at $6 ($10 total).
		assert.Equal(t, int64(3_000_000), bop.RequestedQuota)
		assert.Equal(t, int64(3_000_000), bop.AppliedQuota)
		assert.Equal(t, int64(0), bop.UncoveredQuota)
		assert.Equal(t, maas.BillingOpStateApplied, bop.State)

		// Non-USD reversal is rejected and audited with parsed AmountQuota.
		eurDispute := `{"id":"evt_maas_dispute_eur","type":"charge.dispute.created","data":{"object":{"id":"dp_maas_eur","charge":"ch_maas_eur","amount":500,"currency":"eur","metadata":{"maas_org_id":"org_stripe_active_1"}}}}`
		rec = sendWebhook(eurDispute)
		assert.Equal(t, http.StatusOK, rec.Code)
		var pe maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_dispute_eur").First(&pe).Error)
		assert.Equal(t, maas.PaymentEventStateFailed, pe.State)
		assert.Equal(t, int64(2_500_000), pe.AmountQuota)

		// Reversal without maas_org_id metadata is cleanly ignored.
		nonMaaSRefund := `{"id":"evt_legacy_refund_1","type":"charge.refunded","data":{"object":{"id":"ch_legacy_1","amount_refunded":500,"currency":"usd","metadata":{}}}}`
		rec = sendWebhook(nonMaaSRefund)
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestStripeWebhookMaaSIncrementalRefundsDisputeFallbackAndMetadata(t *testing.T) {
	confirmPaymentComplianceForTest(t)

	oldAPISecret := setting.StripeApiSecret
	oldWebhookSecret := setting.StripeWebhookSecret
	oldPriceID := setting.StripePriceId
	oldDB := model.DB
	oldLogDB := model.LOG_DB
	oldQuotaPerUnit := common.QuotaPerUnit

	const webhookSecret = "whsec_test_maas_delta_refund"
	setting.StripeApiSecret = "sk_test_maas_delta_refund"
	setting.StripeWebhookSecret = webhookSecret
	setting.StripePriceId = "price_test_maas_delta_refund"
	common.QuotaPerUnit = 500000

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, maas.MigrateMaaS(db))
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		setting.StripeApiSecret = oldAPISecret
		setting.StripeWebhookSecret = oldWebhookSecret
		setting.StripePriceId = oldPriceID
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.QuotaPerUnit = oldQuotaPerUnit
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	now := time.Now().Unix()
	org := maas.Organization{
		PublicID:    "org_stripe_delta_1",
		Name:        "Delta Refund Org",
		OwnerUserID: 301,
		Status:      maas.StatusActive,
		Version:     1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, db.Create(&org).Error)

	gin.SetMode(gin.TestMode)
	sendWebhook := func(payload string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/stripe/webhook", strings.NewReader(payload))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Request.Header.Set("Stripe-Signature", signStripeWebhookPayload(payload, webhookSecret, now))
		StripeWebhook(ctx)
		return recorder
	}

	// Deposit $100 (50,000,000 quota) with payment_intent pi_maas_delta_1.
	depositPayload := `{"id":"evt_delta_dep_1","type":"checkout.session.completed","data":{"object":{"id":"cs_delta_1","payment_intent":"pi_maas_delta_1","status":"complete","payment_status":"paid","amount_total":10000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_delta_1"}}}}`
	rec := sendWebhook(depositPayload)
	require.Equal(t, http.StatusOK, rec.Code)

	var acct maas.BillingAccount
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
	assert.Equal(t, int64(50_000_000), acct.AvailableQuota)

	t.Run("zero amount_refunded is a 200 no-op and never falls back to full amount", func(t *testing.T) {
		zeroPayload := `{"id":"evt_delta_zero_1","type":"charge.refunded","data":{"object":{"id":"ch_delta_1","amount":10000,"amount_refunded":0,"currency":"usd","metadata":{"maas_org_id":"org_stripe_delta_1"}}}}`
		rec := sendWebhook(zeroPayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		missingPayload := `{"id":"evt_delta_empty_1","type":"charge.refunded","data":{"object":{"id":"ch_delta_1","amount":10000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_delta_1"}}}}`
		rec = sendWebhook(missingPayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
		assert.Equal(t, int64(50_000_000), acct.AvailableQuota)
	})

	t.Run("two partial refunds ($30 then $20 -> cumulative $50) debit $50 total not $80", func(t *testing.T) {
		refund1 := `{"id":"evt_delta_ref_1","type":"charge.refunded","data":{"object":{"id":"ch_delta_1","amount":10000,"amount_refunded":3000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_delta_1"}}}}`
		rec := sendWebhook(refund1)
		assert.Equal(t, http.StatusOK, rec.Code)

		require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
		assert.Equal(t, int64(35_000_000), acct.AvailableQuota, "first partial refund of $30 debits 15,000,000")

		refund2 := `{"id":"evt_delta_ref_2","type":"charge.refunded","data":{"object":{"id":"ch_delta_1","amount":10000,"amount_refunded":5000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_delta_1"}}}}`
		rec = sendWebhook(refund2)
		assert.Equal(t, http.StatusOK, rec.Code)

		require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
		assert.Equal(t, int64(25_000_000), acct.AvailableQuota, "second partial refund ($50 cumulative) must only debit incremental $20 (10,000,000)")

		// Replaying refund2 or sending a new event with the same cumulative $50 is a no-op.
		rec = sendWebhook(refund2)
		assert.Equal(t, http.StatusOK, rec.Code)
		refund3DupCumulative := `{"id":"evt_delta_ref_3","type":"charge.refunded","data":{"object":{"id":"ch_delta_1","amount":10000,"amount_refunded":5000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_delta_1"}}}}`
		rec = sendWebhook(refund3DupCumulative)
		assert.Equal(t, http.StatusOK, rec.Code)

		require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
		assert.Equal(t, int64(25_000_000), acct.AvailableQuota)
	})

	t.Run("dispute without metadata correlates organization via payment_intent deposit charge_ref", func(t *testing.T) {
		disputeNoMeta := `{"id":"evt_delta_dispute_nometa","type":"charge.dispute.created","data":{"object":{"id":"dp_delta_1","charge":"ch_delta_1","payment_intent":"pi_maas_delta_1","amount":1000,"currency":"usd","metadata":{}}}}`
		rec := sendWebhook(disputeNoMeta)
		assert.Equal(t, http.StatusOK, rec.Code)

		require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
		assert.Equal(t, int64(20_000_000), acct.AvailableQuota, "$10 dispute debits 5,000,000 via payment_intent correlation")
		assert.Equal(t, maas.BillingAccountStatusFrozen, acct.Status)
	})

	t.Run("CreateMaaSOrgStripeCheckoutSession sets PaymentIntentData.Metadata", func(t *testing.T) {
		var capturedForm url.Values
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, r.ParseForm())
			capturedForm = r.PostForm
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"cs_test_meta_1","url":"https://checkout.stripe.test/c/pay/cs_test_meta_1"}`))
		}))
		defer srv.Close()

		oldBackend := stripe.GetBackend(stripe.APIBackend)
		stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
			URL: stripe.String(srv.URL),
		}))
		t.Cleanup(func() {
			stripe.SetBackend(stripe.APIBackend, oldBackend)
		})

		checkoutURL, sessionID, err := CreateMaaSOrgStripeCheckoutSession(
			context.Background(),
			"org_stripe_delta_1",
			"Delta Refund Org",
			0,
			25.0,
			"",
			"",
		)
		require.NoError(t, err)
		assert.Equal(t, "cs_test_meta_1", sessionID)
		assert.Equal(t, "https://checkout.stripe.test/c/pay/cs_test_meta_1", checkoutURL)
		assert.Equal(t, "org_stripe_delta_1", capturedForm.Get("metadata[maas_org_id]"))
		assert.Equal(t, "org_stripe_delta_1", capturedForm.Get("payment_intent_data[metadata][maas_org_id]"))
		assert.NotEmpty(t, capturedForm.Get("payment_intent_data[metadata][maas_org_reference_id]"))
		assert.Equal(t, capturedForm.Get("client_reference_id"), capturedForm.Get("payment_intent_data[metadata][maas_org_reference_id]"))
	})

	t.Run("non-USD billing account blocked on checkout creation and audited on USD webhook mismatch", func(t *testing.T) {
		eurOrg := maas.Organization{
			PublicID:    "org_stripe_eur_acct_1",
			Name:        "EUR MaaS Org",
			OwnerUserID: 303,
			Status:      maas.StatusActive,
			Version:     1,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		require.NoError(t, db.Create(&eurOrg).Error)
		eurAcct := maas.BillingAccount{
			PublicID:       "acct_stripe_eur_1",
			OrganizationID: eurOrg.ID,
			Currency:       "EUR",
			AvailableQuota: 1_000_000,
			NextEntrySeq:   1,
			Status:         maas.BillingAccountStatusActive,
			Version:        1,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		require.NoError(t, db.Create(&eurAcct).Error)

		calledStripe := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calledStripe = true
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		oldBackend := stripe.GetBackend(stripe.APIBackend)
		stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
			URL: stripe.String(srv.URL),
		}))
		t.Cleanup(func() {
			stripe.SetBackend(stripe.APIBackend, oldBackend)
		})

		_, _, err := CreateMaaSOrgStripeCheckoutSession(
			context.Background(),
			eurOrg.PublicID,
			eurOrg.Name,
			0,
			25.0,
			"",
			"",
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, maas.ErrInvalidInput)
		assert.Contains(t, err.Error(), "USD billing accounts only")
		assert.False(t, calledStripe, "must reject non-USD org before calling Stripe API")

		// USD webhook arriving for an EUR billing account is rejected cleanly and audited in PaymentEvent without crediting balance.
		mismatchPayload := `{"id":"evt_maas_usd_to_eur_1","type":"checkout.session.completed","data":{"object":{"id":"cs_maas_usd_to_eur_1","status":"complete","payment_status":"paid","amount_total":1000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_eur_acct_1"}}}}`
		rec := sendWebhook(mismatchPayload)
		assert.Equal(t, http.StatusOK, rec.Code)

		var pe maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_maas_usd_to_eur_1").First(&pe).Error)
		assert.Equal(t, maas.PaymentEventStateFailed, pe.State)
		assert.Equal(t, eurOrg.ID, pe.OrganizationID)
		assert.Equal(t, int64(5_000_000), pe.AmountQuota)
		assert.Equal(t, "10.00", pe.SourceAmount)
		assert.Contains(t, pe.ErrorMessage, "currency mismatch")
		assert.Contains(t, pe.ErrorMessage, "EUR")

		var eurAcctAfter maas.BillingAccount
		require.NoError(t, db.Where("organization_id = ?", eurOrg.ID).First(&eurAcctAfter).Error)
		assert.Equal(t, int64(1_000_000), eurAcctAfter.AvailableQuota)
	})

	t.Run("out-of-order reversal before billing account exists returns 500 for Stripe retry", func(t *testing.T) {
		noAcctOrg := maas.Organization{
			PublicID:    "org_stripe_no_acct_1",
			Name:        "No Account Yet Org",
			OwnerUserID: 302,
			Status:      maas.StatusActive,
			Version:     1,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		require.NoError(t, db.Create(&noAcctOrg).Error)

		earlyRefund := `{"id":"evt_delta_early_ref_1","type":"charge.refunded","data":{"object":{"id":"ch_early_1","amount":1000,"amount_refunded":500,"currency":"usd","metadata":{"maas_org_id":"org_stripe_no_acct_1"}}}}`
		rec := sendWebhook(earlyRefund)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

		// Must NOT permanently mark as failed PaymentEvent so Stripe retry succeeds after checkout.session.completed.
		var peCount int64
		require.NoError(t, db.Model(&maas.PaymentEvent{}).Where("provider = ? AND provider_event_id = ?", "stripe", "evt_delta_early_ref_1").Count(&peCount).Error)
		assert.Equal(t, int64(0), peCount)
	})

	t.Run("transient DB error during reversal fallback lookup returns 500 for Stripe retry", func(t *testing.T) {
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("stripe-test:fail-fallback-bop", func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			if _, ok := tx.Statement.Dest.(*maas.BillingOperation); ok {
				tx.AddError(errors.New("transient db timeout"))
			}
		}))
		defer func() {
			require.NoError(t, db.Callback().Query().Remove("stripe-test:fail-fallback-bop"))
		}()

		disputeNoMeta := `{"id":"evt_delta_fallback_err","type":"charge.dispute.created","data":{"object":{"id":"dp_err_1","charge":"ch_delta_1","payment_intent":"pi_maas_delta_1","amount":1000,"currency":"usd","metadata":{}}}}`
		rec := sendWebhook(disputeNoMeta)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("cross-type refund+dispute cap at original deposit and zero-delta persists applied PaymentEvent", func(t *testing.T) {
		capOrg := maas.Organization{
			PublicID:    "org_stripe_cap_1",
			Name:        "Cross-Type Cap Org",
			OwnerUserID: 304,
			Status:      maas.StatusActive,
			Version:     1,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		require.NoError(t, db.Create(&capOrg).Error)

		// $100 deposit (50,000,000 quota) with payment_intent pi_cap_1.
		dep := `{"id":"evt_cap_dep_1","type":"checkout.session.completed","data":{"object":{"id":"cs_cap_1","payment_intent":"pi_cap_1","status":"complete","payment_status":"paid","amount_total":10000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_cap_1"}}}}`
		require.Equal(t, http.StatusOK, sendWebhook(dep).Code)

		// $60 partial refund -> debits 30,000,000 (20,000,000 remaining).
		ref := `{"id":"evt_cap_ref_1","type":"charge.refunded","data":{"object":{"id":"ch_cap_1","payment_intent":"pi_cap_1","amount":10000,"amount_refunded":6000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_cap_1"}}}}`
		require.Equal(t, http.StatusOK, sendWebhook(ref).Code)

		// $100 full dispute on the same charge -> caps at remaining $40 (20,000,000), never $160 total.
		disp := `{"id":"evt_cap_disp_1","type":"charge.dispute.created","data":{"object":{"id":"dp_cap_1","charge":"ch_cap_1","payment_intent":"pi_cap_1","amount":10000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_cap_1"}}}}`
		require.Equal(t, http.StatusOK, sendWebhook(disp).Code)

		var acct maas.BillingAccount
		require.NoError(t, db.Where("organization_id = ?", capOrg.ID).First(&acct).Error)
		assert.Equal(t, int64(0), acct.AvailableQuota)
		assert.Equal(t, maas.BillingAccountStatusFrozen, acct.Status)

		var dispOp maas.BillingOperation
		require.NoError(t, db.Where("business_key = ?", "stripe:reversal:evt_cap_disp_1").First(&dispOp).Error)
		assert.Equal(t, int64(20_000_000), dispOp.RequestedQuota)
		assert.Equal(t, int64(20_000_000), dispOp.AppliedQuota)
		assert.Equal(t, int64(0), dispOp.UncoveredQuota)

		// Follow-up $100 charge.refunded after full $100 reversed -> delta<=0 no-op that persists applied PaymentEvent.
		refNoop := `{"id":"evt_cap_ref_noop","type":"charge.refunded","data":{"object":{"id":"ch_cap_1","payment_intent":"pi_cap_1","amount":10000,"amount_refunded":10000,"currency":"usd","metadata":{"maas_org_id":"org_stripe_cap_1"}}}}`
		require.Equal(t, http.StatusOK, sendWebhook(refNoop).Code)

		var noopPE maas.PaymentEvent
		require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_cap_ref_noop").First(&noopPE).Error)
		assert.Equal(t, maas.PaymentEventStateApplied, noopPE.State)
		assert.Equal(t, int64(0), noopPE.AmountQuota)

		// Replaying the zero-delta event stays 200 idempotently with no error.
		require.Equal(t, http.StatusOK, sendWebhook(refNoop).Code)
	})
}

func TestStripeWebhookRejectsUnderpaidAndLogsNonMaaSReversal(t *testing.T) {
	confirmPaymentComplianceForTest(t)

	oldAPISecret := setting.StripeApiSecret
	oldWebhookSecret := setting.StripeWebhookSecret
	oldPriceID := setting.StripePriceId
	oldUnitPrice := setting.StripeUnitPrice
	oldDB := model.DB
	oldLogDB := model.LOG_DB
	oldQuotaPerUnit := common.QuotaPerUnit
	oldRedisEnabled := common.RedisEnabled

	const webhookSecret = "whsec_test_amount_guard"
	setting.StripeApiSecret = "sk_test_amount_guard"
	setting.StripeWebhookSecret = webhookSecret
	setting.StripePriceId = "price_test_amount_guard"
	setting.StripeUnitPrice = 1.0
	common.QuotaPerUnit = 500000
	common.RedisEnabled = false

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.SubscriptionPlan{}, &model.SubscriptionOrder{}, &model.Log{}))
	require.NoError(t, maas.MigrateMaaS(db))
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		setting.StripeApiSecret = oldAPISecret
		setting.StripeWebhookSecret = oldWebhookSecret
		setting.StripePriceId = oldPriceID
		setting.StripeUnitPrice = oldUnitPrice
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.QuotaPerUnit = oldQuotaPerUnit
		common.RedisEnabled = oldRedisEnabled
		_ = model.PurgeSubscriptionPlanCache()
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})
	require.NoError(t, model.PurgeSubscriptionPlanCache())
	require.NoError(t, db.Create(&model.User{Id: 501, Username: "stripe_guard_user", Quota: 0, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 10, Money: 10, TradeNo: stripeTradeNo("cs_zero_promo"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	plan := &model.SubscriptionPlan{Title: "Pro", PriceAmount: 20, Currency: "USD", TotalAmount: 1000, Enabled: true}
	require.NoError(t, db.Create(plan).Error)
	require.NoError(t, db.Create(&model.SubscriptionOrder{
		UserId: 501, PlanId: plan.Id, Money: 20, TradeNo: stripeTradeNo("cs_sub_underpaid"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)

	gin.SetMode(gin.TestMode)
	send := func(payload string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/stripe/webhook", strings.NewReader(payload))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Request.Header.Set("Stripe-Signature", signStripeWebhookPayload(payload, webhookSecret, time.Now().Unix()))
		StripeWebhook(ctx)
		return rec
	}

	assert.Equal(t, http.StatusOK, send(`{"id":"evt_zero","type":"checkout.session.completed","data":{"object":{"id":"cs_zero_promo","status":"complete","payment_status":"paid","amount_total":0,"currency":"usd"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_short","type":"checkout.session.completed","data":{"object":{"id":"cs_zero_promo","status":"complete","payment_status":"paid","amount_total":500,"currency":"usd"}}}`).Code)
	setting.StripeUnitPrice = 0.5
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_unit_price_drop","type":"checkout.session.completed","data":{"object":{"id":"cs_zero_promo","status":"complete","payment_status":"paid","amount_total":500,"currency":"usd"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_jpy_short","type":"checkout.session.completed","data":{"object":{"id":"cs_zero_promo","status":"complete","payment_status":"paid","amount_total":9,"currency":"jpy"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_clp_short","type":"checkout.session.completed","data":{"object":{"id":"cs_zero_promo","status":"complete","payment_status":"paid","amount_total":9,"currency":"clp"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_kwd_10x_short","type":"checkout.session.completed","data":{"object":{"id":"cs_zero_promo","status":"complete","payment_status":"paid","amount_total":1000,"currency":"kwd"}}}`).Code)
	// Promotion code enabled: discounted amount_total (800) + amount_discount (200) == amount_subtotal (1000) covers order (10.00).
	setting.StripeUnitPrice = 1.0
	var topUp model.TopUp
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_zero_promo")).First(&topUp).Error)
	assert.Equal(t, common.TopUpStatusPending, topUp.Status)

	oldPromo := setting.StripePromotionCodesEnabled
	setting.StripePromotionCodesEnabled = true
	t.Cleanup(func() { setting.StripePromotionCodesEnabled = oldPromo })
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 10, Money: 10, TradeNo: stripeTradeNo("cs_valid_promo"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_valid_promo","type":"checkout.session.completed","data":{"object":{"id":"cs_valid_promo","status":"complete","payment_status":"paid","amount_total":800,"amount_subtotal":1000,"total_details":{"amount_discount":200},"currency":"usd"}}}`).Code)
	var promoTopUp model.TopUp
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_valid_promo")).First(&promoTopUp).Error)
	assert.Equal(t, common.TopUpStatusSuccess, promoTopUp.Status)

	// 100%-off promo code (payment_status=no_payment_required) fulfills when PromotionCodesEnabled=true
	// and amount_discount covers amount_subtotal >= expected order money, rejects partial discount,
	// rejects MaaS zero-net deposit, and stays pending when PromotionCodesEnabled=false.
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 10, Money: 10, TradeNo: stripeTradeNo("cs_free_promo_enabled"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 10, Money: 10, TradeNo: stripeTradeNo("cs_free_promo_short"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 10, Money: 10, TradeNo: stripeTradeNo("cs_free_promo_disabled"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	now := time.Now().Unix()
	promoOrg := maas.Organization{
		PublicID:    "org_free_promo_reject",
		Name:        "Free Promo Org",
		OwnerUserID: 501,
		Status:      maas.StatusActive,
		Version:     1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, db.Create(&promoOrg).Error)

	assert.Equal(t, http.StatusOK, send(`{"id":"evt_free_promo_enabled","type":"checkout.session.completed","data":{"object":{"id":"cs_free_promo_enabled","status":"complete","payment_status":"no_payment_required","amount_total":0,"amount_subtotal":1000,"total_details":{"amount_discount":1000},"currency":"usd"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_free_promo_short","type":"checkout.session.completed","data":{"object":{"id":"cs_free_promo_short","status":"complete","payment_status":"no_payment_required","amount_total":0,"amount_subtotal":1000,"total_details":{"amount_discount":500},"currency":"usd"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_free_promo_maas","type":"checkout.session.completed","data":{"object":{"id":"cs_free_promo_maas","status":"complete","payment_status":"no_payment_required","amount_total":0,"amount_subtotal":1000,"total_details":{"amount_discount":1000},"currency":"usd","metadata":{"maas_org_id":"org_free_promo_reject"}}}}`).Code)

	var freePromoEnabled, freePromoShort model.TopUp
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_free_promo_enabled")).First(&freePromoEnabled).Error)
	assert.Equal(t, common.TopUpStatusSuccess, freePromoEnabled.Status)
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_free_promo_short")).First(&freePromoShort).Error)
	assert.Equal(t, common.TopUpStatusPending, freePromoShort.Status)
	var maasPromoPE maas.PaymentEvent
	require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_free_promo_maas").First(&maasPromoPE).Error)
	assert.Equal(t, maas.PaymentEventStateFailed, maasPromoPE.State)

	setting.StripePromotionCodesEnabled = false
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_free_promo_disabled","type":"checkout.session.completed","data":{"object":{"id":"cs_free_promo_disabled","status":"complete","payment_status":"no_payment_required","amount_total":0,"amount_subtotal":1000,"total_details":{"amount_discount":1000},"currency":"usd"}}}`).Code)
	var freePromoDisabled model.TopUp
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_free_promo_disabled")).First(&freePromoDisabled).Error)
	assert.Equal(t, common.TopUpStatusPending, freePromoDisabled.Status)

	// Paid zero-decimal JPY order credits cleanly when amount_total == 1000 JPY for money=1000.
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 1000, Money: 1000, TradeNo: stripeTradeNo("cs_valid_jpy"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_valid_jpy","type":"checkout.session.completed","data":{"object":{"id":"cs_valid_jpy","status":"complete","payment_status":"paid","amount_total":1000,"currency":"jpy"}}}`).Code)
	var jpyTopUp model.TopUp
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_valid_jpy")).First(&jpyTopUp).Error)
	assert.Equal(t, common.TopUpStatusSuccess, jpyTopUp.Status)

	assert.Equal(t, http.StatusOK, send(`{"id":"evt_sub_cur","type":"checkout.session.completed","data":{"object":{"id":"cs_sub_underpaid","status":"complete","payment_status":"paid","amount_total":2000,"currency":"eur"}}}`).Code)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_sub_low","type":"checkout.session.completed","data":{"object":{"id":"cs_sub_underpaid","status":"complete","payment_status":"paid","amount_total":100,"currency":"usd"}}}`).Code)
	var subOrder model.SubscriptionOrder
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_sub_underpaid")).First(&subOrder).Error)
	assert.Equal(t, common.TopUpStatusPending, subOrder.Status)

	oldLookup := lookupStripeReversalTradeNo
	lookedUpPI, lookedUpCharge := "", ""
	lookupStripeReversalTradeNo = func(_ context.Context, piID, chID string) (string, error) {
		lookedUpPI, lookedUpCharge = piID, chID
		return "ref_zero_promo", nil
	}
	t.Cleanup(func() { lookupStripeReversalTradeNo = oldLookup })

	assert.Equal(t, http.StatusOK, send(`{"id":"evt_rev_topup","type":"charge.dispute.created","data":{"object":{"id":"dp_non_maas","payment_intent":"pi_topup_1","charge":"ch_topup_1","amount":1000,"currency":"usd","metadata":{}}}}`).Code)
	assert.Equal(t, "pi_topup_1", lookedUpPI)
	assert.Equal(t, "ch_topup_1", lookedUpCharge)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_ref_topup_obj","type":"charge.refunded","data":{"object":{"id":"ch_refund_obj_1","amount":1000,"amount_refunded":1000,"currency":"usd","metadata":{}}}}`).Code)
	assert.Empty(t, lookedUpPI)
	assert.Equal(t, "ch_refund_obj_1", lookedUpCharge)
	var logs []model.Log
	require.NoError(t, db.Where("user_id = ? AND type = ?", 501, model.LogTypeSystem).Find(&logs).Error)
	assert.Empty(t, logs, "internal Stripe reversal alerts must stay in server error logs, not end-user system logs")

	// Large integer amount_total (>= 1e6) must not be rejected due to float64 "1e+06" formatting.
	require.NoError(t, db.Create(&model.TopUp{
		UserId: 501, Amount: 10000, Money: 10000, TradeNo: stripeTradeNo("cs_large_10k"),
		PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
	}).Error)
	assert.Equal(t, http.StatusOK, send(`{"id":"evt_large_10k","type":"checkout.session.completed","data":{"object":{"id":"cs_large_10k","status":"complete","payment_status":"paid","amount_total":1000000,"currency":"usd"}}}`).Code)
	var largeTopUp model.TopUp
	require.NoError(t, db.Where("trade_no = ?", stripeTradeNo("cs_large_10k")).First(&largeTopUp).Error)
	assert.Equal(t, common.TopUpStatusSuccess, largeTopUp.Status)

	// Real fetchStripeReversalTradeNo falls back past a failing PaymentIntent lookup
	// and resolves invoice -> subscription metadata.trade_no for subscription refunds.
	stripeMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/payment_intents/pi_fail_1":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
		case "/v1/charges/ch_sub_1":
			_, _ = w.Write([]byte(`{"id":"ch_sub_1","invoice":"in_sub_1","metadata":{}}`))
		case "/v1/invoices/in_sub_1":
			_, _ = w.Write([]byte(`{"id":"in_sub_1","subscription":"sub_1"}`))
		case "/v1/subscriptions/sub_1":
			_, _ = w.Write([]byte(`{"id":"sub_1","metadata":{"trade_no":"sub_ref_underpaid"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
		}
	}))
	defer stripeMock.Close()
	prevBackend := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(stripeMock.URL), MaxNetworkRetries: stripe.Int64(0)}))
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, prevBackend) })

	gotTradeNo, fetchErr := fetchStripeReversalTradeNo(context.Background(), "pi_fail_1", "ch_sub_1")
	require.NoError(t, fetchErr)
	assert.Equal(t, "sub_ref_underpaid", gotTradeNo)
}

func TestStripeWave2TaxNettingCurrencySnapshotDisputeFreezeAndLargeInt(t *testing.T) {
	confirmPaymentComplianceForTest(t)

	oldDB := model.DB
	oldLogDB := model.LOG_DB
	oldQuotaPerUnit := common.QuotaPerUnit
	oldAPISecret, oldWebhookSecret, oldPriceID := setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId
	oldUnitPrice, oldMinTopUp, oldPromo := setting.StripeUnitPrice, setting.StripeMinTopUp, setting.StripePromotionCodesEnabled
	t.Cleanup(func() {
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.QuotaPerUnit = oldQuotaPerUnit
		common.OptionMapRWMutex.Lock()
		setting.StripeApiSecret = oldAPISecret
		setting.StripeWebhookSecret = oldWebhookSecret
		setting.StripePriceId = oldPriceID
		setting.StripeUnitPrice = oldUnitPrice
		setting.StripeMinTopUp = oldMinTopUp
		setting.StripePromotionCodesEnabled = oldPromo
		common.OptionMapRWMutex.Unlock()
	})

	common.OptionMapRWMutex.Lock()
	setting.StripeApiSecret = "sk_test_w2"
	setting.StripeWebhookSecret = "whsec_test_w2"
	setting.StripePriceId = "price_test_w2"
	setting.StripeUnitPrice = 2.5
	setting.StripeMinTopUp = 5
	setting.StripePromotionCodesEnabled = true
	common.OptionMapRWMutex.Unlock()
	snap := setting.GetStripeSettings()
	assert.Equal(t, "sk_test_w2", snap.ApiSecret)
	assert.Equal(t, "whsec_test_w2", snap.WebhookSecret)
	assert.Equal(t, 2.5, snap.UnitPrice)
	assert.Equal(t, 5, snap.MinTopUp)
	assert.True(t, snap.PromotionCodesEnabled)

	common.QuotaPerUnit = 500000
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.SubscriptionPlan{}, &model.SubscriptionOrder{}, &model.Log{}))
	require.NoError(t, maas.MigrateMaaS(db))
	model.DB = db
	model.LOG_DB = db
	t.Cleanup(func() {
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			_ = sqlDB.Close()
		}
	})

	// P1-1: large integer amount_total (>= 1e6) with total_details.amount_tax nets tax out cleanly.
	org := maas.Organization{
		PublicID:    "org_w2_tax",
		Name:        "W2 Tax Org",
		OwnerUserID: 901,
		Status:      maas.StatusActive,
		Version:     1,
		CreatedAt:   time.Now().Unix(),
		UpdatedAt:   time.Now().Unix(),
	}
	require.NoError(t, db.Create(&org).Error)
	ledgerSvc := maas.NewLedgerService(db, nil)
	_, err = ledgerSvc.EnsureAccount(context.Background(), org.ID)
	require.NoError(t, err)

	depositRaw := []byte(`{"object":{"id":"cs_tax_1","payment_intent":"pi_tax_1","currency":"usd","amount_total":1020000,"total_details":{"amount_tax":20000}}}`)
	var depositEvent stripe.Event
	require.NoError(t, common.Unmarshal(depositRaw, &depositEvent.Data))
	depositEvent.ID = "evt_w2_tax_1"
	depositEvent.Type = stripe.EventTypeCheckoutSessionCompleted
	depositEvent.Data.Raw = []byte(`{"id":"cs_tax_1","payment_intent":"pi_tax_1","currency":"usd","amount_total":1020000,"total_details":{"amount_tax":20000}}`)
	require.NoError(t, common.Unmarshal(depositEvent.Data.Raw, &depositEvent.Data.Object))

	require.NoError(t, fulfillMaaSStripeDeposit(context.Background(), depositEvent, org.PublicID, "cs_tax_1", "127.0.0.1"))
	var acct maas.BillingAccount
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
	// $10,200 gross - $200 tax = $10,000 net -> 10000 * 500000 quota.
	assert.Equal(t, int64(10000*500000), acct.AvailableQuota)
	var depPE maas.PaymentEvent
	require.NoError(t, db.Where("provider_event_id = ?", "evt_w2_tax_1").First(&depPE).Error)
	assert.Contains(t, depPE.Payload, `"amount_tax":"20000"`)
	assert.Contains(t, depPE.Payload, `"net_amount_cents":"1000000"`)

	// P1-2: persisted TopUp.Currency and SubscriptionOrder.Currency prevent USD webhooks from settling EUR orders,
	// even if the SubscriptionPlan currency is mutated after checkout creation.
	user := model.User{Username: "w2_curr_user", DisplayName: "W2", Password: "x", Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Title: "EUR Plan", PriceAmount: 10, Currency: "USD", Enabled: true}
	require.NoError(t, db.Create(&plan).Error)
	subOrder := model.SubscriptionOrder{
		UserId:          user.Id,
		PlanId:          plan.Id,
		Money:           10,
		Currency:        "EUR",
		TradeNo:         "cs_sub_eur_snap",
		PaymentProvider: model.PaymentProviderStripe,
		Status:          common.TopUpStatusPending,
		CreateTime:      time.Now().Unix(),
	}
	require.NoError(t, db.Create(&subOrder).Error)
	subEvent := stripe.Event{ID: "evt_sub_usd_mismatch", Type: stripe.EventTypeCheckoutSessionCompleted, Data: &stripe.EventData{Raw: []byte(`{"id":"cs_sub_eur_snap","currency":"usd","amount_total":1000}`)}}
	require.NoError(t, common.Unmarshal(subEvent.Data.Raw, &subEvent.Data.Object))
	require.NoError(t, fulfillOrder(context.Background(), subEvent, "cs_sub_eur_snap", "cs_sub_eur_snap", "cus_1", "127.0.0.1"))
	require.NoError(t, db.Where("trade_no = ?", "cs_sub_eur_snap").First(&subOrder).Error)
	assert.Equal(t, common.TopUpStatusPending, subOrder.Status)

	topUpEUR := model.TopUp{
		UserId:          user.Id,
		Amount:          10,
		Money:           10,
		Currency:        "EUR",
		TradeNo:         "cs_topup_eur_snap",
		PaymentMethod:   model.PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		Status:          common.TopUpStatusPending,
		CreateTime:      time.Now().Unix(),
	}
	require.NoError(t, db.Create(&topUpEUR).Error)
	topUpEvent := stripe.Event{ID: "evt_topup_usd_mismatch", Type: stripe.EventTypeCheckoutSessionCompleted, Data: &stripe.EventData{Raw: []byte(`{"id":"cs_topup_eur_snap","currency":"usd","amount_total":1000}`)}}
	require.NoError(t, common.Unmarshal(topUpEvent.Data.Raw, &topUpEvent.Data.Object))
	require.NoError(t, fulfillOrder(context.Background(), topUpEvent, "cs_topup_eur_snap", "cs_topup_eur_snap", "cus_1", "127.0.0.1"))
	require.NoError(t, db.Where("trade_no = ?", "cs_topup_eur_snap").First(&topUpEUR).Error)
	assert.Equal(t, common.TopUpStatusPending, topUpEUR.Status)

	// W2-P1-4: non-USD dispute must freeze the org BillingAccount before recording rejection.
	disputeEUR := stripe.Event{
		ID:   "evt_dispute_eur_w2",
		Type: stripe.EventTypeChargeDisputeCreated,
		Data: &stripe.EventData{Raw: []byte(`{"id":"dp_eur_1","charge":"ch_eur_1","payment_intent":"pi_tax_1","currency":"eur","amount":5000,"metadata":{"maas_org_id":"org_w2_tax"}}`)},
	}
	require.NoError(t, common.Unmarshal(disputeEUR.Data.Raw, &disputeEUR.Data.Object))
	require.NoError(t, handleMaaSStripeReversal(context.Background(), disputeEUR, "127.0.0.1"))
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
	assert.Equal(t, maas.BillingAccountStatusFrozen, acct.Status)
	assert.Equal(t, "stripe_dispute", acct.FreezeReason)

	// Existing drift freeze reason must be preserved on subsequent invalid dispute.
	require.NoError(t, db.Model(&maas.BillingAccount{}).Where("id = ?", acct.ID).Update("freeze_reason", "ledger_drift_detected").Error)
	disputeBadAmt := stripe.Event{
		ID:   "evt_dispute_bad_amt_w2",
		Type: stripe.EventTypeChargeDisputeCreated,
		Data: &stripe.EventData{Raw: []byte(`{"id":"dp_bad_1","charge":"ch_bad_1","payment_intent":"pi_tax_1","currency":"usd","amount":-100,"metadata":{"maas_org_id":"org_w2_tax"}}`)},
	}
	require.NoError(t, common.Unmarshal(disputeBadAmt.Data.Raw, &disputeBadAmt.Data.Object))
	require.NoError(t, handleMaaSStripeReversal(context.Background(), disputeBadAmt, "127.0.0.1"))
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
	assert.Equal(t, maas.BillingAccountStatusFrozen, acct.Status)
	assert.Equal(t, "ledger_drift_detected", acct.FreezeReason)

	// R1 S2: malformed or excessive total_details.amount_tax must reject (never credit gross amount_total).
	for _, tc := range []struct {
		id  string
		raw string
	}{
		{"evt_tax_neg", `{"id":"cs_tax_neg","payment_intent":"pi_tax_neg","currency":"usd","amount_total":10000,"total_details":{"amount_tax":-500}}`},
		{"evt_tax_str", `{"id":"cs_tax_str","payment_intent":"pi_tax_str","currency":"usd","amount_total":10000,"total_details":{"amount_tax":"500"}}`},
		{"evt_tax_over", `{"id":"cs_tax_over","payment_intent":"pi_tax_over","currency":"usd","amount_total":10000,"total_details":{"amount_tax":12000}}`},
	} {
		ev := stripe.Event{ID: tc.id, Type: stripe.EventTypeCheckoutSessionCompleted, Data: &stripe.EventData{Raw: []byte(tc.raw)}}
		require.NoError(t, common.Unmarshal(ev.Data.Raw, &ev.Data.Object))
		require.NoError(t, fulfillMaaSStripeDeposit(context.Background(), ev, org.PublicID, tc.id, "127.0.0.1"))
		var pe maas.PaymentEvent
		require.NoError(t, db.Where("provider_event_id = ?", tc.id).First(&pe).Error)
		assert.Equal(t, maas.PaymentEventStateFailed, pe.State)
	}
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acct).Error)
	assert.Equal(t, int64(10000*500000), acct.AvailableQuota)

	// R1 S2: non-numeric amount_refunded on charge.refunded must record a failed PaymentEvent (not drop silently).
	badRefund := stripe.Event{
		ID:   "evt_bad_refund_str",
		Type: stripe.EventTypeChargeRefunded,
		Data: &stripe.EventData{Raw: []byte(`{"id":"ch_bad_ref","payment_intent":"pi_tax_1","currency":"usd","amount":1000,"amount_refunded":"bad","metadata":{"maas_org_id":"org_w2_tax"}}`)},
	}
	require.NoError(t, common.Unmarshal(badRefund.Data.Raw, &badRefund.Data.Object))
	require.NoError(t, handleMaaSStripeReversal(context.Background(), badRefund, "127.0.0.1"))
	var refPE maas.PaymentEvent
	require.NoError(t, db.Where("provider_event_id = ?", "evt_bad_refund_str").First(&refPE).Error)
	assert.Equal(t, maas.PaymentEventStateFailed, refPE.State)

	// R1 S2: valid USD dispute against an active EUR billing account fails ApplyPaymentReversal
	// with ErrInvalidInput — account MUST still be frozen before returning 200 OK.
	eurOrg := maas.Organization{
		PublicID:    "org_w2_eur_dispute",
		Name:        "EUR Dispute Org",
		OwnerUserID: 902,
		Status:      maas.StatusActive,
		Version:     1,
		CreatedAt:   time.Now().Unix(),
		UpdatedAt:   time.Now().Unix(),
	}
	require.NoError(t, db.Create(&eurOrg).Error)
	eurAcct := maas.BillingAccount{
		PublicID:       "ba_w2_eur_dispute",
		OrganizationID: eurOrg.ID,
		Currency:       "EUR",
		Status:         maas.BillingAccountStatusActive,
		NextEntrySeq:   1,
		Version:        1,
		CreatedAt:      time.Now().Unix(),
		UpdatedAt:      time.Now().Unix(),
	}
	require.NoError(t, db.Create(&eurAcct).Error)
	usdDisputeOnEUR := stripe.Event{
		ID:   "evt_usd_dispute_on_eur",
		Type: stripe.EventTypeChargeDisputeCreated,
		Data: &stripe.EventData{Raw: []byte(`{"id":"dp_eur_acct_1","charge":"ch_eur_acct_1","payment_intent":"pi_eur_acct_1","currency":"usd","amount":5000,"metadata":{"maas_org_id":"org_w2_eur_dispute"}}`)},
	}
	require.NoError(t, common.Unmarshal(usdDisputeOnEUR.Data.Raw, &usdDisputeOnEUR.Data.Object))
	require.NoError(t, handleMaaSStripeReversal(context.Background(), usdDisputeOnEUR, "127.0.0.1"))
	require.NoError(t, db.Where("organization_id = ?", eurOrg.ID).First(&eurAcct).Error)
	assert.Equal(t, maas.BillingAccountStatusFrozen, eurAcct.Status)
	assert.Equal(t, "stripe_dispute", eurAcct.FreezeReason)

	// R1 S2: dotted stripeEventMinorField fallback when event.Data.Raw is empty.
	dottedEv := stripe.Event{Data: &stripe.EventData{Object: map[string]any{"total_details": map[string]any{"amount_tax": float64(250)}}}}
	gotTax, gotTaxRaw, gotPresent, gotOK := stripeEventMinorField(dottedEv, "total_details.amount_tax")
	assert.True(t, gotPresent)
	assert.True(t, gotOK)
	assert.Equal(t, "250", gotTaxRaw)
	assert.Equal(t, "250", gotTax.String())
}
