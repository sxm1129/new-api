package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/charge"
	"github.com/stripe/stripe-go/v81/checkout/session"
	"github.com/stripe/stripe-go/v81/invoice"
	"github.com/stripe/stripe-go/v81/paymentintent"
	"github.com/stripe/stripe-go/v81/subscription"
	"github.com/stripe/stripe-go/v81/webhook"
	"github.com/thanhpk/randstr"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

var stripeAdaptor = &StripeAdaptor{}

// StripePayRequest represents a payment request for Stripe checkout.
type StripePayRequest struct {
	// Amount is the quantity of units to purchase.
	Amount int64 `json:"amount"`
	// PaymentMethod specifies the payment method (e.g., "stripe").
	PaymentMethod string `json:"payment_method"`
	// SuccessURL is the optional custom URL to redirect after successful payment.
	// If empty, defaults to the server's console log page.
	SuccessURL string `json:"success_url,omitempty"`
	// CancelURL is the optional custom URL to redirect when payment is canceled.
	// If empty, defaults to the server's console topup page.
	CancelURL string `json:"cancel_url,omitempty"`
}

type StripeAdaptor struct {
}

func (*StripeAdaptor) RequestAmount(c *gin.Context, req *StripePayRequest) {
	if req.Amount < getStripeMinTopup() {
		paymentError(c, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": getStripeMinTopup()}))
		return
	}
	if req.Amount > 10000 {
		paymentError(c, common.NewMessage("Top-up amount cannot exceed {{max}}", map[string]any{"max": 10000}))
		return
	}
	id := c.GetInt("id")
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		paymentError(c, common.NewMessage("Failed to get the user group"))
		return
	}
	if rejectInvalidCreditedQuota(c, id, getStripeCreditedQuota(req.Amount, group)) {
		return
	}
	payMoney := getStripePayMoney(float64(req.Amount), group)
	if payMoney <= 0.01 {
		paymentError(c, common.NewMessage("Payment amount is too low"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": strconv.FormatFloat(payMoney, 'f', 2, 64)})
}

func (*StripeAdaptor) RequestPay(c *gin.Context, req *StripePayRequest) {
	if req.PaymentMethod != model.PaymentMethodStripe {
		paymentError(c, common.NewMessage("Unsupported payment channel"))
		return
	}
	if !isStripeTopUpEnabled() {
		paymentError(c, common.NewMessage("Stripe payment is not enabled"))
		return
	}
	if req.Amount < getStripeMinTopup() {
		common.ApiErrorStatus(c, http.StatusOK, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": getStripeMinTopup()}), gin.H{"data": 10})
		return
	}
	if req.Amount > 10000 {
		common.ApiErrorStatus(c, http.StatusOK, common.NewMessage("Top-up amount cannot exceed {{max}}", map[string]any{"max": 10000}), gin.H{"data": 10})
		return
	}

	if req.SuccessURL != "" && common.ValidateRedirectURL(req.SuccessURL) != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Payment success redirect URL is not in the trusted domain list"), gin.H{"data": ""})
		return
	}

	if req.CancelURL != "" && common.ValidateRedirectURL(req.CancelURL) != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Payment cancel redirect URL is not in the trusted domain list"), gin.H{"data": ""})
		return
	}

	id := c.GetInt("id")
	user, err := model.GetUserById(id, false)
	if err != nil || user == nil {
		paymentError(c, common.NewMessage("User does not exist"))
		return
	}
	chargedMoney := GetChargedAmount(float64(req.Amount), *user)
	if rejectInvalidCreditedQuota(c, id,
		decimal.NewFromFloat(chargedMoney).Mul(decimal.NewFromFloat(common.QuotaPerUnit)),
	) {
		return
	}

	reference := fmt.Sprintf("new-api-ref-%d-%d-%s", user.Id, time.Now().UnixMilli(), randstr.String(4))
	referenceId := "ref_" + common.Sha1([]byte(reference))

	payLink, err := genStripeLink(referenceId, user.StripeCustomer, user.Email, req.Amount, req.SuccessURL, req.CancelURL)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Stripe failed to create Checkout Session user_id=%d trade_no=%s amount=%d error=%q", id, referenceId, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}

	topUp := &model.TopUp{
		UserId:          id,
		Amount:          req.Amount,
		Money:           chargedMoney,
		TradeNo:         referenceId,
		PaymentMethod:   model.PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	err = topUp.Insert()
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Stripe failed to create top-up order user_id=%d trade_no=%s amount=%d error=%q", id, referenceId, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to create order"))
		return
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Stripe top-up order created user_id=%d trade_no=%s amount=%d money=%.2f", id, referenceId, req.Amount, chargedMoney))
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"pay_link": payLink,
		},
	})
}

func RequestStripeAmount(c *gin.Context) {
	var req StripePayRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}
	stripeAdaptor.RequestAmount(c, &req)
}

func RequestStripePay(c *gin.Context) {
	var req StripePayRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}
	stripeAdaptor.RequestPay(c, &req)
}

func StripeWebhook(c *gin.Context) {
	ctx := c.Request.Context()
	if !isStripeWebhookEnabled() {
		logger.LogWarn(ctx, common.LogText("Stripe webhook rejected reason=webhook_disabled path=%q client_ip=%s", c.Request.RequestURI, c.ClientIP()))
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	payload, err := io.ReadAll(c.Request.Body)
	if err != nil {
		logger.LogError(ctx, common.LogText("Stripe webhook failed to read request body path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}

	signature := c.GetHeader("Stripe-Signature")
	logger.LogInfo(ctx, common.LogText("Stripe webhook received request path=%q client_ip=%s signature=%q body=%q", c.Request.RequestURI, c.ClientIP(), signature, string(payload)))
	event, err := webhook.ConstructEventWithOptions(payload, signature, setting.StripeWebhookSecret, webhook.ConstructEventOptions{
		IgnoreAPIVersionMismatch: true,
	})

	if err != nil {
		logger.LogWarn(ctx, common.LogText("Stripe webhook signature verification failed path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	callerIp := c.ClientIP()
	logger.LogInfo(ctx, common.LogText("Stripe webhook signature verified event_type=%s client_ip=%s path=%q", string(event.Type), callerIp, c.Request.RequestURI))
	var handleErr error
	switch event.Type {
	case stripe.EventTypeCheckoutSessionCompleted:
		handleErr = sessionCompleted(ctx, event, callerIp)
	case stripe.EventTypeCheckoutSessionExpired:
		handleErr = sessionExpired(ctx, event)
	case stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded:
		handleErr = sessionAsyncPaymentSucceeded(ctx, event, callerIp)
	case stripe.EventTypeCheckoutSessionAsyncPaymentFailed:
		handleErr = sessionAsyncPaymentFailed(ctx, event, callerIp)
	case stripe.EventTypeChargeRefunded, stripe.EventTypeChargeDisputeCreated:
		handleErr = handleMaaSStripeReversal(ctx, event, callerIp)
	default:
		logger.LogInfo(ctx, common.LogText("Stripe webhook ignored event event_type=%s client_ip=%s", string(event.Type), callerIp))
	}
	if handleErr != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}

	c.Status(http.StatusOK)
}

func sessionCompleted(ctx context.Context, event stripe.Event, callerIp string) error {
	customerId := event.GetObjectValue("customer")
	referenceId := event.GetObjectValue("client_reference_id")
	status := event.GetObjectValue("status")
	if "complete" != status {
		logger.LogWarn(ctx, common.LogText("Stripe checkout.completed has unexpected status, ignored trade_no=%s status=%s client_ip=%s", referenceId, status, callerIp))
		return nil
	}

	paymentStatus := event.GetObjectValue("payment_status")
	if paymentStatus != "paid" {
		logger.LogInfo(ctx, common.LogText("Stripe Checkout payment not completed, waiting for async result trade_no=%s payment_status=%s client_ip=%s", referenceId, paymentStatus, callerIp))
		return nil
	}

	return fulfillOrder(ctx, event, referenceId, customerId, callerIp)
}

// sessionAsyncPaymentSucceeded handles delayed payment methods (bank transfer, SEPA, etc.)
// that confirm payment after the checkout session completes.
func sessionAsyncPaymentSucceeded(ctx context.Context, event stripe.Event, callerIp string) error {
	customerId := event.GetObjectValue("customer")
	referenceId := event.GetObjectValue("client_reference_id")
	logger.LogInfo(ctx, common.LogText("Stripe async payment succeeded trade_no=%s client_ip=%s", referenceId, callerIp))

	return fulfillOrder(ctx, event, referenceId, customerId, callerIp)
}

// sessionAsyncPaymentFailed marks orders as failed when delayed payment methods
// ultimately fail (e.g. bank transfer not received, SEPA rejected).
func sessionAsyncPaymentFailed(ctx context.Context, event stripe.Event, callerIp string) error {
	referenceId := event.GetObjectValue("client_reference_id")
	logger.LogWarn(ctx, common.LogText("Stripe async payment failed trade_no=%s client_ip=%s", referenceId, callerIp))

	if len(referenceId) == 0 {
		logger.LogWarn(ctx, common.LogText("Stripe async payment failed event missing order number client_ip=%s", callerIp))
		return nil
	}

	LockOrder(referenceId)
	defer UnlockOrder(referenceId)

	if model.DB == nil {
		return errors.New("database not initialized")
	}

	err := model.UpdatePendingTopUpStatus(referenceId, model.PaymentProviderStripe, common.TopUpStatusFailed)
	if errors.Is(err, model.ErrTopUpNotFound) {
		logger.LogWarn(ctx, common.LogText("Stripe async payment failed but local order not found trade_no=%s client_ip=%s", referenceId, callerIp))
		return nil
	}
	if errors.Is(err, model.ErrPaymentMethodMismatch) {
		logger.LogWarn(ctx, common.LogText("Stripe async payment failed but order payment gateway mismatch trade_no=%s client_ip=%s", referenceId, callerIp))
		return nil
	}
	if errors.Is(err, model.ErrTopUpStatusInvalid) {
		logger.LogInfo(ctx, common.LogText("Stripe async payment failed but order not pending, ignored trade_no=%s client_ip=%s", referenceId, callerIp))
		return nil
	}
	if err != nil {
		logger.LogError(ctx, common.LogText("Stripe failed to mark top-up order as failed trade_no=%s client_ip=%s error=%q", referenceId, callerIp, err.Error()))
		return err
	}
	logger.LogInfo(ctx, common.LogText("Stripe top-up order marked as failed trade_no=%s client_ip=%s", referenceId, callerIp))
	return nil
}

func stripeEventPaidAmountCovers(event stripe.Event, expectedMoney float64, expectedCurrency string) (bool, string) {
	if math.IsNaN(expectedMoney) || math.IsInf(expectedMoney, 0) || expectedMoney < 0 {
		return false, "invalid expected order amount"
	}
	if expectedMoney == 0 {
		return true, ""
	}
	currency := strings.ToUpper(strings.TrimSpace(event.GetObjectValue("currency")))
	if currency == "" {
		return false, "missing currency"
	}
	if expectedCurrency != "" && !strings.EqualFold(currency, strings.TrimSpace(expectedCurrency)) {
		return false, fmt.Sprintf("currency mismatch got=%s want=%s", currency, strings.ToUpper(strings.TrimSpace(expectedCurrency)))
	}
	// Read amount_total directly from raw JSON so large integers (>= 1e6) are not
	// converted to scientific notation (e.g. "1e+06") via float64 formatting.
	amountTotalRaw := ""
	if event.Data != nil && len(event.Data.Raw) > 0 {
		rawAmount := gjson.GetBytes(event.Data.Raw, "amount_total")
		if rawAmount.Exists() && rawAmount.Type == gjson.Number {
			amountTotalRaw = strings.TrimSpace(rawAmount.Raw)
		}
	} else {
		amountTotalRaw = strings.TrimSpace(event.GetObjectValue("amount_total"))
	}
	if amountTotalRaw == "" || len(amountTotalRaw) > 64 || strings.ContainsAny(amountTotalRaw, "eE") {
		return false, fmt.Sprintf("invalid amount_total %q", amountTotalRaw)
	}
	amountMinor, err := decimal.NewFromString(amountTotalRaw)
	if err != nil || !amountMinor.IsInteger() || !amountMinor.IsPositive() {
		return false, fmt.Sprintf("non-positive or invalid amount_total %q", amountTotalRaw)
	}
	scale := int32(2)
	divisor := decimal.NewFromInt(100)
	if model.IsZeroDecimalCurrency(currency) {
		scale = 0
		divisor = decimal.NewFromInt(1)
	}
	majorStr := amountMinor.Div(divisor).StringFixed(scale)
	covered, err := model.PaidAmountCovers(majorStr, expectedMoney, currency)
	if err != nil || !covered {
		return false, fmt.Sprintf("amount_total %s (%s %s) does not cover expected %.2f", amountTotalRaw, majorStr, currency, expectedMoney)
	}
	return true, ""
}

// fulfillOrder is the shared logic for crediting quota after payment is confirmed.
func fulfillOrder(ctx context.Context, event stripe.Event, referenceId string, customerId string, callerIp string) error {
	if event.Data != nil && event.Data.Object != nil {
		if meta, ok := event.Data.Object["metadata"].(map[string]any); ok {
			if rawOrgID, ok := meta["maas_org_id"].(string); ok {
				if maasOrgPublicID := strings.TrimSpace(rawOrgID); maasOrgPublicID != "" {
					return fulfillMaaSStripeDeposit(ctx, event, maasOrgPublicID, referenceId, callerIp)
				}
			}
		}
	}

	if len(referenceId) == 0 {
		logger.LogWarn(ctx, common.LogText("Stripe order completion missing order number client_ip=%s", callerIp))
		return nil
	}

	LockOrder(referenceId)
	defer UnlockOrder(referenceId)
	if model.DB != nil {
		var subOrder model.SubscriptionOrder
		subLookupErr := model.DB.Where("trade_no = ?", referenceId).First(&subOrder).Error
		if subLookupErr != nil && !errors.Is(subLookupErr, gorm.ErrRecordNotFound) {
			logger.LogError(ctx, common.LogText("Stripe subscription order lookup failed trade_no=%s event_type=%s client_ip=%s error=%q", referenceId, string(event.Type), callerIp, subLookupErr.Error()))
			return subLookupErr
		}
		if subLookupErr == nil && subOrder.PaymentProvider == model.PaymentProviderStripe && subOrder.Status == common.TopUpStatusPending {
			expectedCurrency := ""
			if plan, planErr := model.GetSubscriptionPlanById(subOrder.PlanId); planErr == nil && plan != nil {
				expectedCurrency = plan.Currency
			}
			if ok, reason := stripeEventPaidAmountCovers(event, subOrder.Money, expectedCurrency); !ok {
				logger.LogWarn(ctx, common.LogText("Stripe subscription order rejected due to payment mismatch trade_no=%s event_type=%s client_ip=%s reason=%q", referenceId, string(event.Type), callerIp, reason))
				return nil
			}
		}
	}
	payload := map[string]any{
		"customer":       customerId,
		"payment_intent": strings.TrimSpace(event.GetObjectValue("payment_intent")),
		"subscription":   strings.TrimSpace(event.GetObjectValue("subscription")),
		"invoice":        strings.TrimSpace(event.GetObjectValue("invoice")),
		"amount_total":   event.GetObjectValue("amount_total"),
		"currency":       strings.ToUpper(event.GetObjectValue("currency")),
		"event_type":     string(event.Type),
	}
	if err := model.CompleteSubscriptionOrder(referenceId, common.GetJsonString(payload), model.PaymentProviderStripe, ""); err == nil {
		logger.LogInfo(ctx, common.LogText("Stripe subscription order processed trade_no=%s event_type=%s client_ip=%s", referenceId, string(event.Type), callerIp))
		return nil
	} else if !errors.Is(err, model.ErrSubscriptionOrderNotFound) {
		logger.LogError(ctx, common.LogText("Stripe subscription order processing failed trade_no=%s event_type=%s client_ip=%s error=%q", referenceId, string(event.Type), callerIp, err.Error()))
		if errors.Is(err, model.ErrSubscriptionOrderStatusInvalid) || errors.Is(err, model.ErrPaymentMethodMismatch) {
			return nil
		}
		return err
	}

	if model.DB != nil {
		var topUpOrder model.TopUp
		topUpLookupErr := model.DB.Where("trade_no = ?", referenceId).First(&topUpOrder).Error
		if topUpLookupErr != nil && !errors.Is(topUpLookupErr, gorm.ErrRecordNotFound) {
			logger.LogError(ctx, common.LogText("Stripe top-up order lookup failed trade_no=%s event_type=%s client_ip=%s error=%q", referenceId, string(event.Type), callerIp, topUpLookupErr.Error()))
			return topUpLookupErr
		}
		if topUpLookupErr == nil && topUpOrder.PaymentProvider == model.PaymentProviderStripe && topUpOrder.Status == common.TopUpStatusPending {
			eventCurrency := strings.ToUpper(strings.TrimSpace(event.GetObjectValue("currency")))
			if model.IsZeroDecimalCurrency(eventCurrency) {
				logger.LogWarn(ctx, common.LogText("Stripe top-up order rejected due to unsupported zero-decimal currency trade_no=%s currency=%s event_type=%s client_ip=%s", referenceId, eventCurrency, string(event.Type), callerIp))
				return nil
			}
			// Always enforce topUpOrder.Money (never live StripeUnitPrice), because
			// model.Recharge credits topUpOrder.Money * QuotaPerUnit.
			if ok, reason := stripeEventPaidAmountCovers(event, topUpOrder.Money, ""); !ok {
				logger.LogWarn(ctx, common.LogText("Stripe top-up order rejected due to payment mismatch trade_no=%s event_type=%s client_ip=%s reason=%q", referenceId, string(event.Type), callerIp, reason))
				return nil
			}
		}
	}

	err := model.Recharge(referenceId, customerId, callerIp)
	if err != nil {
		if model.DB == nil {
			logger.LogError(ctx, common.LogText("Stripe top-up processing failed trade_no=%s event_type=%s client_ip=%s error=%q", referenceId, string(event.Type), callerIp, err.Error()))
			return err
		}
		var existing model.TopUp
		lookupErr := model.DB.Where("trade_no = ?", referenceId).First(&existing).Error
		if lookupErr != nil {
			if errors.Is(lookupErr, gorm.ErrRecordNotFound) {
				logger.LogWarn(ctx, common.LogText("Stripe top-up order not found trade_no=%s event_type=%s client_ip=%s", referenceId, string(event.Type), callerIp))
				return nil
			}
			logger.LogError(ctx, common.LogText("Stripe top-up processing failed trade_no=%s event_type=%s client_ip=%s error=%q", referenceId, string(event.Type), callerIp, err.Error()))
			return err
		}
		if existing.PaymentProvider != model.PaymentProviderStripe {
			logger.LogWarn(ctx, common.LogText("Stripe top-up order payment gateway mismatch trade_no=%s payment_provider=%s client_ip=%s", referenceId, existing.PaymentProvider, callerIp))
			return nil
		}
		if existing.Status == common.TopUpStatusSuccess {
			logger.LogInfo(ctx, common.LogText("Stripe top-up order already processed, ignored duplicate webhook trade_no=%s event_type=%s client_ip=%s", referenceId, string(event.Type), callerIp))
			return nil
		}
		if existing.Status != common.TopUpStatusPending {
			logger.LogWarn(ctx, common.LogText("Stripe top-up order not pending, ignored trade_no=%s status=%s event_type=%s client_ip=%s", referenceId, existing.Status, string(event.Type), callerIp))
			return nil
		}
		logger.LogError(ctx, common.LogText("Stripe top-up processing failed trade_no=%s event_type=%s client_ip=%s error=%q", referenceId, string(event.Type), callerIp, err.Error()))
		return err
	}

	total, _ := strconv.ParseFloat(event.GetObjectValue("amount_total"), 64)
	currency := strings.ToUpper(event.GetObjectValue("currency"))
	logger.LogInfo(ctx, common.LogText("Stripe top-up succeeded trade_no=%s amount_total=%.2f currency=%s event_type=%s client_ip=%s", referenceId, total/100, currency, string(event.Type), callerIp))
	return nil
}

func fulfillMaaSStripeDeposit(ctx context.Context, event stripe.Event, maasOrgPublicID string, referenceId string, callerIp string) error {
	if model.DB == nil {
		return errors.New("database not initialized")
	}

	eventID := strings.TrimSpace(event.ID)
	if eventID == "" {
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit missing event id org_public_id=%s client_ip=%s", maasOrgPublicID, callerIp))
		return nil
	}

	sessionID := strings.TrimSpace(event.GetObjectValue("id"))
	paymentIntentID := strings.TrimSpace(event.GetObjectValue("payment_intent"))
	providerOrderID := strings.TrimSpace(referenceId)
	if providerOrderID == "" {
		providerOrderID = sessionID
	}
	chargeRef := paymentIntentID
	if chargeRef == "" {
		chargeRef = providerOrderID
	}
	businessKey := "stripe:" + eventID
	if sessionID != "" && len("stripe:session:"+sessionID) <= 128 {
		businessKey = "stripe:session:" + sessionID
	}

	currency := strings.ToUpper(strings.TrimSpace(event.GetObjectValue("currency")))
	amountTotalRaw := strings.TrimSpace(event.GetObjectValue("amount_total"))
	auditPayload := common.GetJsonString(map[string]any{
		"maas_org_id":    maasOrgPublicID,
		"session_id":     sessionID,
		"payment_intent": paymentIntentID,
		"reference_id":   referenceId,
		"amount_total":   amountTotalRaw,
		"currency":       currency,
		"event_type":     string(event.Type),
	})

	ledgerSvc := maas.NewLedgerService(model.DB, nil)
	recordRejected := func(orgID, amountQuota int64, sourceAmount, reason string) error {
		if _, recErr := ledgerSvc.RecordRejectedPaymentEvent(ctx, maas.RecordRejectedPaymentEventInput{
			Provider:        "stripe",
			ProviderEventID: eventID,
			ProviderOrderID: providerOrderID,
			OrganizationID:  orgID,
			EventType:       string(event.Type),
			AmountQuota:     amountQuota,
			Currency:        currency,
			SourceAmount:    sourceAmount,
			Payload:         auditPayload,
			State:           maas.PaymentEventStateFailed,
			ErrorMessage:    reason,
		}); recErr != nil {
			logger.LogError(ctx, common.LogText("Stripe MaaS org deposit failed to persist rejected payment event org_public_id=%s event_id=%s client_ip=%s error=%q", maasOrgPublicID, eventID, callerIp, recErr.Error()))
			return recErr
		}
		return nil
	}

	var (
		parsedQuota     int64
		sourceAmountStr = amountTotalRaw
		quotaConvErr    error
		hasValidQuota   bool
	)
	amountTotalCents, amountParseErr := decimal.NewFromString(amountTotalRaw)
	if amountParseErr == nil && amountTotalCents.IsPositive() {
		sourceAmountDec := amountTotalCents.Div(decimal.NewFromInt(100))
		sourceAmountStr = sourceAmountDec.StringFixed(2)
		quotaDec := sourceAmountDec.Mul(decimal.NewFromFloat(common.QuotaPerUnit))
		var q int
		q, quotaConvErr = common.WalletQuotaFromDecimalStrict(quotaDec)
		if quotaConvErr == nil && q > 0 {
			parsedQuota = int64(q)
			hasValidQuota = true
		}
	}

	var org maas.Organization
	if err := model.DB.WithContext(ctx).
		Where("public_id = ?", maasOrgPublicID).
		First(&org).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			reason := fmt.Sprintf("organization %s not found", maasOrgPublicID)
			logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: active organization not found org_public_id=%s event_id=%s client_ip=%s", maasOrgPublicID, eventID, callerIp))
			return recordRejected(0, parsedQuota, sourceAmountStr, reason)
		}
		logger.LogError(ctx, common.LogText("Stripe MaaS org lookup failed org_public_id=%s event_id=%s client_ip=%s error=%q", maasOrgPublicID, eventID, callerIp, err.Error()))
		return err
	}
	if org.Status != maas.StatusActive {
		reason := fmt.Sprintf("organization %s is not active (status=%s)", maasOrgPublicID, org.Status)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: organization inactive org_public_id=%s org_id=%d status=%s event_id=%s client_ip=%s", maasOrgPublicID, org.ID, org.Status, eventID, callerIp))
		return recordRejected(org.ID, parsedQuota, sourceAmountStr, reason)
	}

	if currency != "USD" {
		reason := fmt.Sprintf("unsupported currency %q: only USD is supported", currency)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: unsupported currency=%q org_public_id=%s org_id=%d event_id=%s client_ip=%s", currency, maasOrgPublicID, org.ID, eventID, callerIp))
		return recordRejected(org.ID, parsedQuota, sourceAmountStr, reason)
	}

	if amountParseErr != nil || !amountTotalCents.IsPositive() {
		reason := fmt.Sprintf("invalid amount_total %q", amountTotalRaw)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: invalid amount_total=%q org_public_id=%s org_id=%d event_id=%s client_ip=%s", amountTotalRaw, maasOrgPublicID, org.ID, eventID, callerIp))
		return recordRejected(org.ID, 0, amountTotalRaw, reason)
	}
	if !hasValidQuota {
		reason := fmt.Sprintf("quota conversion failed for amount_total=%s: %v", amountTotalRaw, quotaConvErr)
		logger.LogError(ctx, common.LogText("Stripe MaaS org deposit quota conversion failed org_public_id=%s org_id=%d event_id=%s amount_total=%s error=%v", maasOrgPublicID, org.ID, eventID, amountTotalRaw, quotaConvErr))
		return recordRejected(org.ID, 0, sourceAmountStr, reason)
	}
	quota := int(parsedQuota)

	var acct maas.BillingAccount
	if acctErr := model.DB.WithContext(ctx).
		Where("organization_id = ?", org.ID).
		First(&acct).Error; acctErr != nil {
		if !errors.Is(acctErr, gorm.ErrRecordNotFound) {
			logger.LogError(ctx, common.LogText("Stripe MaaS org billing account lookup failed org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, acctErr.Error()))
			return acctErr
		}
	} else if acctCurrency := strings.ToUpper(strings.TrimSpace(acct.Currency)); acctCurrency != "" && acctCurrency != currency {
		reason := fmt.Sprintf("currency mismatch: stripe event currency %q does not match organization billing account currency %q", currency, acctCurrency)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: billing account currency mismatch org_public_id=%s org_id=%d event_currency=%s account_currency=%s event_id=%s client_ip=%s", maasOrgPublicID, org.ID, currency, acctCurrency, eventID, callerIp))
		return recordRejected(org.ID, int64(quota), sourceAmountStr, reason)
	}

	_, err := ledgerSvc.Deposit(ctx, maas.DepositInput{
		OrganizationID:  org.ID,
		BusinessKey:     businessKey,
		AmountQuota:     int64(quota),
		Currency:        currency,
		SourceAmount:    sourceAmountStr,
		ChargeRef:       chargeRef,
		Metadata:        auditPayload,
		Provider:        "stripe",
		ProviderEventID: eventID,
		ProviderOrderID: providerOrderID,
		EventType:       string(event.Type),
		Payload:         auditPayload,
	})
	if err != nil {
		if errors.Is(err, maas.ErrBillingIntentMismatch) || errors.Is(err, maas.ErrInvalidInput) {
			logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, err.Error()))
			return recordRejected(org.ID, int64(quota), sourceAmountStr, err.Error())
		}
		logger.LogError(ctx, common.LogText("Stripe MaaS org deposit failed org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, err.Error()))
		return err
	}

	logger.LogInfo(ctx, common.LogText("Stripe MaaS org deposit succeeded org_public_id=%s org_id=%d event_id=%s order_id=%s quota=%d source_amount=%s currency=%s client_ip=%s", maasOrgPublicID, org.ID, eventID, providerOrderID, quota, sourceAmountStr, currency, callerIp))
	return nil
}

var lookupStripeReversalTradeNo = fetchStripeReversalTradeNo

func fetchStripeReversalTradeNo(ctx context.Context, paymentIntentID, chargeID string) (string, error) {
	secret := strings.TrimSpace(setting.StripeApiSecret)
	if !strings.HasPrefix(secret, "sk_") && !strings.HasPrefix(secret, "rk_") {
		return "", nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	backend := stripe.GetBackend(stripe.APIBackend)
	params := stripe.Params{Context: lookupCtx}
	var (
		invoiceID string
		firstErr  error
	)
	recordErr := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	if paymentIntentID != "" {
		piClient := &paymentintent.Client{B: backend, Key: secret}
		pi, err := piClient.Get(paymentIntentID, &stripe.PaymentIntentParams{Params: params})
		if err != nil {
			recordErr(err)
		} else if pi != nil {
			if tn := strings.TrimSpace(pi.Metadata["trade_no"]); tn != "" {
				return tn, nil
			}
			if pi.Invoice != nil && strings.TrimSpace(pi.Invoice.ID) != "" {
				invoiceID = strings.TrimSpace(pi.Invoice.ID)
			}
		}
	}
	if chargeID != "" {
		chClient := &charge.Client{B: backend, Key: secret}
		ch, err := chClient.Get(chargeID, &stripe.ChargeParams{Params: params})
		if err != nil {
			recordErr(err)
		} else if ch != nil {
			if tn := strings.TrimSpace(ch.Metadata["trade_no"]); tn != "" {
				return tn, nil
			}
			if invoiceID == "" && ch.Invoice != nil && strings.TrimSpace(ch.Invoice.ID) != "" {
				invoiceID = strings.TrimSpace(ch.Invoice.ID)
			}
		}
	}
	if invoiceID != "" {
		invClient := &invoice.Client{B: backend, Key: secret}
		inv, err := invClient.Get(invoiceID, &stripe.InvoiceParams{Params: params})
		if err != nil {
			recordErr(err)
		} else if inv != nil {
			if inv.SubscriptionDetails != nil {
				if tn := strings.TrimSpace(inv.SubscriptionDetails.Metadata["trade_no"]); tn != "" {
					return tn, nil
				}
			}
			if inv.Subscription != nil && strings.TrimSpace(inv.Subscription.ID) != "" {
				subClient := &subscription.Client{B: backend, Key: secret}
				sub, subErr := subClient.Get(strings.TrimSpace(inv.Subscription.ID), &stripe.SubscriptionParams{Params: params})
				if subErr != nil {
					recordErr(subErr)
				} else if sub != nil {
					if tn := strings.TrimSpace(sub.Metadata["trade_no"]); tn != "" {
						return tn, nil
					}
				}
			}
		}
	}
	return "", firstErr
}

func extractMaaSOrgIDFromStripeEvent(event stripe.Event) string {
	if event.Data == nil || event.Data.Object == nil {
		return ""
	}
	meta, ok := event.Data.Object["metadata"].(map[string]any)
	if !ok {
		return ""
	}
	rawOrgID, ok := meta["maas_org_id"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(rawOrgID)
}

func handleMaaSStripeReversal(ctx context.Context, event stripe.Event, callerIp string) error {
	objectID := strings.TrimSpace(event.GetObjectValue("id"))
	chargeID := strings.TrimSpace(event.GetObjectValue("charge"))
	paymentIntentID := strings.TrimSpace(event.GetObjectValue("payment_intent"))

	maasOrgPublicID := extractMaaSOrgIDFromStripeEvent(event)
	var (
		org       maas.Organization
		orgLoaded bool
	)
	if maasOrgPublicID == "" && model.DB != nil {
		candidates := make([]string, 0, 3)
		for _, ref := range []string{paymentIntentID, chargeID, objectID} {
			if ref != "" && !strings.Contains(ref, " ") && !slices.Contains(candidates, ref) {
				candidates = append(candidates, ref)
			}
		}
		if len(candidates) > 0 {
			var depOp maas.BillingOperation
			depErr := model.DB.WithContext(ctx).
				Where("type = ? AND charge_ref IN ?", maas.BillingOpTypeDeposit, candidates).
				Order("id DESC").
				First(&depOp).Error
			if depErr != nil && !errors.Is(depErr, gorm.ErrRecordNotFound) {
				logger.LogError(ctx, common.LogText("Stripe reversal fallback deposit lookup failed event_type=%s event_id=%s client_ip=%s error=%q", string(event.Type), event.ID, callerIp, depErr.Error()))
				return depErr
			}
			if depErr == nil && depOp.OrganizationID > 0 {
				orgErr := model.DB.WithContext(ctx).Where("id = ?", depOp.OrganizationID).First(&org).Error
				if orgErr != nil && !errors.Is(orgErr, gorm.ErrRecordNotFound) {
					logger.LogError(ctx, common.LogText("Stripe reversal fallback organization lookup failed org_id=%d event_type=%s event_id=%s client_ip=%s error=%q", depOp.OrganizationID, string(event.Type), event.ID, callerIp, orgErr.Error()))
					return orgErr
				}
				if orgErr == nil {
					maasOrgPublicID = org.PublicID
					orgLoaded = true
				}
			}
		}
	}
	if maasOrgPublicID == "" {
		tradeNo := ""
		if event.Data != nil && event.Data.Object != nil {
			if meta, ok := event.Data.Object["metadata"].(map[string]any); ok {
				if rawTradeNo, ok := meta["trade_no"].(string); ok {
					tradeNo = strings.TrimSpace(rawTradeNo)
				}
			}
		}
		lookupChargeID := chargeID
		if lookupChargeID == "" && event.Type == stripe.EventTypeChargeRefunded {
			lookupChargeID = objectID
		}
		if tradeNo == "" && (paymentIntentID != "" || lookupChargeID != "") {
			resolved, lookupErr := lookupStripeReversalTradeNo(ctx, paymentIntentID, lookupChargeID)
			if lookupErr != nil {
				logger.LogError(ctx, common.LogText("Stripe reversal trade_no lookup failed event_type=%s event_id=%s payment_intent=%s charge_id=%s client_ip=%s error=%q", string(event.Type), event.ID, paymentIntentID, lookupChargeID, callerIp, lookupErr.Error()))
			} else {
				tradeNo = strings.TrimSpace(resolved)
			}
		}
		if model.DB != nil && tradeNo != "" {
			var topUp model.TopUp
			if err := model.DB.WithContext(ctx).Where("trade_no = ? AND payment_provider = ?", tradeNo, model.PaymentProviderStripe).First(&topUp).Error; err == nil {
				logger.LogError(ctx, common.LogText("Stripe top-up reversal requires manual review event_type=%s event_id=%s trade_no=%s user_id=%d object_id=%s client_ip=%s", string(event.Type), event.ID, tradeNo, topUp.UserId, objectID, callerIp))
				return nil
			}
			var subOrder model.SubscriptionOrder
			if err := model.DB.WithContext(ctx).Where("trade_no = ? AND payment_provider = ?", tradeNo, model.PaymentProviderStripe).First(&subOrder).Error; err == nil {
				logger.LogError(ctx, common.LogText("Stripe subscription reversal requires manual review event_type=%s event_id=%s trade_no=%s user_id=%d object_id=%s client_ip=%s", string(event.Type), event.ID, tradeNo, subOrder.UserId, objectID, callerIp))
				return nil
			}
		}
		logger.LogError(ctx, common.LogText("Stripe reversal event unmatched (manual review required) event_type=%s event_id=%s trade_no=%s payment_intent=%s charge_id=%s object_id=%s client_ip=%s", string(event.Type), event.ID, tradeNo, paymentIntentID, chargeID, objectID, callerIp))
		return nil
	}
	if model.DB == nil {
		return errors.New("database not initialized")
	}

	eventID := strings.TrimSpace(event.ID)
	if eventID == "" {
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal missing event id org_public_id=%s event_type=%s client_ip=%s", maasOrgPublicID, string(event.Type), callerIp))
		return nil
	}

	var (
		reversalType        string
		amountCentsRaw      string
		chargeTotalCentsRaw string
		chargeRef           string
		freezeAccount       bool
		freezeReason        string
	)
	switch event.Type {
	case stripe.EventTypeChargeRefunded:
		reversalType = maas.BillingOpTypeAdjustment
		amountCentsRaw = strings.TrimSpace(event.GetObjectValue("amount_refunded"))
		if amountCentsRaw == "" || amountCentsRaw == "0" {
			logger.LogInfo(ctx, common.LogText("Stripe MaaS org refund ignored (zero amount_refunded) org_public_id=%s event_id=%s charge_id=%s client_ip=%s", maasOrgPublicID, eventID, objectID, callerIp))
			return nil
		}
		chargeTotalCentsRaw = strings.TrimSpace(event.GetObjectValue("amount"))
		chargeRef = objectID
		if chargeRef == "" {
			chargeRef = paymentIntentID
		}
		freezeAccount = false
	case stripe.EventTypeChargeDisputeCreated:
		reversalType = maas.BillingOpTypeChargeback
		amountCentsRaw = strings.TrimSpace(event.GetObjectValue("amount"))
		chargeRef = chargeID
		if chargeRef == "" {
			chargeRef = paymentIntentID
		}
		if chargeRef == "" {
			chargeRef = objectID
		}
		freezeAccount = true
		freezeReason = "stripe_dispute"
	default:
		return nil
	}

	providerOrderID := paymentIntentID
	if providerOrderID == "" {
		providerOrderID = chargeRef
	}
	if providerOrderID == "" {
		providerOrderID = eventID
	}
	businessKey := "stripe:reversal:" + eventID
	currency := strings.ToUpper(strings.TrimSpace(event.GetObjectValue("currency")))

	var chargeTotalQuota int64
	if chargeTotalCentsRaw != "" {
		if totalCents, totalErr := decimal.NewFromString(chargeTotalCentsRaw); totalErr == nil && totalCents.IsPositive() {
			totalQuotaDec := totalCents.Div(decimal.NewFromInt(100)).Mul(decimal.NewFromFloat(common.QuotaPerUnit))
			if tq, tqErr := common.WalletQuotaFromDecimalStrict(totalQuotaDec); tqErr == nil && tq > 0 {
				chargeTotalQuota = int64(tq)
			}
		}
	}

	auditFields := map[string]any{
		"maas_org_id":    maasOrgPublicID,
		"object_id":      objectID,
		"charge_ref":     chargeRef,
		"payment_intent": paymentIntentID,
		"amount_cents":   amountCentsRaw,
		"currency":       currency,
		"event_type":     string(event.Type),
	}
	if chargeTotalQuota > 0 {
		auditFields["charge_total_quota"] = chargeTotalQuota
	}
	auditPayload := common.GetJsonString(auditFields)

	var (
		parsedQuota     int64
		sourceAmountStr = amountCentsRaw
		quotaConvErr    error
		hasValidQuota   bool
	)
	amountCents, amountParseErr := decimal.NewFromString(amountCentsRaw)
	if event.Type == stripe.EventTypeChargeRefunded && amountParseErr == nil && !amountCents.IsPositive() {
		logger.LogInfo(ctx, common.LogText("Stripe MaaS org refund ignored (non-positive amount_refunded=%q) org_public_id=%s event_id=%s client_ip=%s", amountCentsRaw, maasOrgPublicID, eventID, callerIp))
		return nil
	}
	if amountParseErr == nil && amountCents.IsPositive() {
		sourceAmountDec := amountCents.Div(decimal.NewFromInt(100))
		sourceAmountStr = sourceAmountDec.StringFixed(2)
		quotaDec := sourceAmountDec.Mul(decimal.NewFromFloat(common.QuotaPerUnit))
		var q int
		q, quotaConvErr = common.WalletQuotaFromDecimalStrict(quotaDec)
		if quotaConvErr == nil && q > 0 {
			parsedQuota = int64(q)
			hasValidQuota = true
		}
	}

	ledgerSvc := maas.NewLedgerService(model.DB, nil)
	recordRejected := func(orgID, amountQuota int64, sourceAmount, reason string) error {
		if _, recErr := ledgerSvc.RecordRejectedPaymentEvent(ctx, maas.RecordRejectedPaymentEventInput{
			Provider:        "stripe",
			ProviderEventID: eventID,
			ProviderOrderID: providerOrderID,
			OrganizationID:  orgID,
			EventType:       string(event.Type),
			AmountQuota:     amountQuota,
			Currency:        currency,
			SourceAmount:    sourceAmount,
			Payload:         auditPayload,
			State:           maas.PaymentEventStateFailed,
			ErrorMessage:    reason,
		}); recErr != nil {
			logger.LogError(ctx, common.LogText("Stripe MaaS org reversal failed to persist rejected payment event org_public_id=%s event_id=%s client_ip=%s error=%q", maasOrgPublicID, eventID, callerIp, recErr.Error()))
			return recErr
		}
		return nil
	}

	if !orgLoaded {
		if err := model.DB.WithContext(ctx).
			Where("public_id = ?", maasOrgPublicID).
			First(&org).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				reason := fmt.Sprintf("organization %s not found", maasOrgPublicID)
				logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal rejected: organization not found org_public_id=%s event_id=%s client_ip=%s", maasOrgPublicID, eventID, callerIp))
				return recordRejected(0, parsedQuota, sourceAmountStr, reason)
			}
			logger.LogError(ctx, common.LogText("Stripe MaaS org lookup failed for reversal org_public_id=%s event_id=%s client_ip=%s error=%q", maasOrgPublicID, eventID, callerIp, err.Error()))
			return err
		}
	}

	if currency != "USD" {
		reason := fmt.Sprintf("unsupported currency %q: only USD is supported", currency)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal rejected: unsupported currency=%q org_public_id=%s org_id=%d event_id=%s client_ip=%s", currency, maasOrgPublicID, org.ID, eventID, callerIp))
		return recordRejected(org.ID, parsedQuota, sourceAmountStr, reason)
	}

	if amountParseErr != nil || !amountCents.IsPositive() {
		reason := fmt.Sprintf("invalid reversal amount %q", amountCentsRaw)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal rejected: invalid amount=%q org_public_id=%s org_id=%d event_id=%s client_ip=%s", amountCentsRaw, maasOrgPublicID, org.ID, eventID, callerIp))
		return recordRejected(org.ID, 0, amountCentsRaw, reason)
	}
	if !hasValidQuota {
		reason := fmt.Sprintf("quota conversion failed for reversal amount=%s: %v", amountCentsRaw, quotaConvErr)
		logger.LogError(ctx, common.LogText("Stripe MaaS org reversal quota conversion failed org_public_id=%s org_id=%d event_id=%s amount=%s error=%v", maasOrgPublicID, org.ID, eventID, amountCentsRaw, quotaConvErr))
		return recordRejected(org.ID, 0, sourceAmountStr, reason)
	}

	requestedQuota := parsedQuota
	var cumulativeCeilingQuota int64
	if event.Type == stripe.EventTypeChargeRefunded {
		cumulativeCeilingQuota = parsedQuota
		if chargeTotalQuota > 0 && chargeTotalQuota < cumulativeCeilingQuota {
			cumulativeCeilingQuota = chargeTotalQuota
		}
	}

	bop, err := ledgerSvc.ApplyPaymentReversal(ctx, maas.PaymentReversalInput{
		BusinessKey:            businessKey,
		OrganizationID:         org.ID,
		Type:                   reversalType,
		RequestedQuota:         requestedQuota,
		CumulativeCeilingQuota: cumulativeCeilingQuota,
		ChargeRef:              chargeRef,
		FreezeAccount:          freezeAccount,
		FreezeReason:           freezeReason,
		Currency:               currency,
		SourceAmount:           sourceAmountStr,
		Metadata:               auditPayload,
		Provider:               "stripe",
		ProviderEventID:        eventID,
		ProviderOrderID:        providerOrderID,
		EventType:              string(event.Type),
		Payload:                auditPayload,
	})
	if err != nil {
		if errors.Is(err, maas.ErrBillingIntentMismatch) || errors.Is(err, maas.ErrInvalidInput) {
			logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal rejected org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, err.Error()))
			return recordRejected(org.ID, requestedQuota, sourceAmountStr, err.Error())
		}
		logger.LogError(ctx, common.LogText("Stripe MaaS org reversal failed org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, err.Error()))
		return err
	}

	logger.LogInfo(ctx, common.LogText("Stripe MaaS org reversal applied org_public_id=%s org_id=%d event_id=%s type=%s requested=%d applied=%d uncovered=%d currency=%s client_ip=%s", maasOrgPublicID, org.ID, eventID, reversalType, bop.RequestedQuota, bop.AppliedQuota, bop.UncoveredQuota, currency, callerIp))
	return nil
}

func sessionExpired(ctx context.Context, event stripe.Event) error {
	referenceId := event.GetObjectValue("client_reference_id")
	status := event.GetObjectValue("status")
	if "expired" != status {
		logger.LogWarn(ctx, common.LogText("Stripe checkout.expired has unexpected status, ignored trade_no=%s status=%s", referenceId, status))
		return nil
	}

	if len(referenceId) == 0 {
		logger.LogWarn(ctx, common.LogText("Stripe checkout.expired missing order number"))
		return nil
	}

	// Subscription order expiration
	LockOrder(referenceId)
	defer UnlockOrder(referenceId)
	if err := model.ExpireSubscriptionOrder(referenceId, model.PaymentProviderStripe); err == nil {
		logger.LogInfo(ctx, common.LogText("Stripe subscription order expired trade_no=%s", referenceId))
		return nil
	} else if !errors.Is(err, model.ErrSubscriptionOrderNotFound) {
		logger.LogError(ctx, common.LogText("Stripe subscription order expiry processing failed trade_no=%s error=%q", referenceId, err.Error()))
		if errors.Is(err, model.ErrPaymentMethodMismatch) {
			return nil
		}
		return err
	}

	err := model.UpdatePendingTopUpStatus(referenceId, model.PaymentProviderStripe, common.TopUpStatusExpired)
	if errors.Is(err, model.ErrTopUpNotFound) {
		logger.LogWarn(ctx, common.LogText("Stripe top-up order not found, cannot mark as expired trade_no=%s", referenceId))
		return nil
	}
	if errors.Is(err, model.ErrTopUpStatusInvalid) || errors.Is(err, model.ErrPaymentMethodMismatch) {
		logger.LogInfo(ctx, common.LogText("Stripe top-up order not pending for expiry, ignored trade_no=%s error=%q", referenceId, err.Error()))
		return nil
	}
	if err != nil {
		logger.LogError(ctx, common.LogText("Stripe top-up order expiry processing failed trade_no=%s error=%q", referenceId, err.Error()))
		return err
	}

	logger.LogInfo(ctx, common.LogText("Stripe top-up order expired trade_no=%s", referenceId))
	return nil
}

// genStripeLink generates a Stripe Checkout session URL for payment.
// It creates a new checkout session with the specified parameters and returns the payment URL.
//
// Parameters:
//   - referenceId: unique reference identifier for the transaction
//   - customerId: existing Stripe customer ID (empty string if new customer)
//   - email: customer email address for new customer creation
//   - amount: quantity of units to purchase
//   - successURL: custom URL to redirect after successful payment (empty for default)
//   - cancelURL: custom URL to redirect when payment is canceled (empty for default)
//
// Returns the checkout session URL or an error if the session creation fails.
func genStripeLink(referenceId string, customerId string, email string, amount int64, successURL string, cancelURL string) (string, error) {
	stripeSecret := setting.StripeApiSecret
	if !strings.HasPrefix(stripeSecret, "sk_") && !strings.HasPrefix(stripeSecret, "rk_") {
		return "", errors.New("invalid Stripe API key")
	}

	// Use custom URLs if provided, otherwise use defaults
	if successURL == "" {
		successURL = paymentReturnPath("/usage-logs")
	}
	if cancelURL == "" {
		cancelURL = paymentReturnPath("/wallet")
	}

	params := &stripe.CheckoutSessionParams{
		ClientReferenceID: stripe.String(referenceId),
		SuccessURL:        stripe.String(successURL),
		CancelURL:         stripe.String(cancelURL),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(setting.StripePriceId),
				Quantity: stripe.Int64(amount),
			},
		},
		Mode: stripe.String(string(stripe.CheckoutSessionModePayment)),
		PaymentIntentData: &stripe.CheckoutSessionPaymentIntentDataParams{
			Metadata: map[string]string{
				"trade_no": referenceId,
			},
		},
		AllowPromotionCodes: stripe.Bool(setting.StripePromotionCodesEnabled),
	}

	if "" == customerId {
		if "" != email {
			params.CustomerEmail = stripe.String(email)
		}

		params.CustomerCreation = stripe.String(string(stripe.CheckoutSessionCustomerCreationAlways))
	} else {
		params.Customer = stripe.String(customerId)
	}

	client := &session.Client{
		B:   stripe.GetBackend(stripe.APIBackend),
		Key: stripeSecret,
	}
	result, err := client.New(params)
	if err != nil {
		return "", err
	}

	return result.URL, nil
}

// CreateMaaSOrgStripeCheckoutSession creates a Stripe Checkout Session for a MaaS organization
// deposit, tagging session metadata with {"maas_org_id": orgPublicID} so the Stripe webhook
// credits the organization's MaaS ledger account on payment completion.
func CreateMaaSOrgStripeCheckoutSession(ctx context.Context, orgPublicID, orgName string, actorUserID int, amountUSD float64, successURL, cancelURL string) (string, string, error) {
	orgPublicID = strings.TrimSpace(orgPublicID)
	minAmountUSD := 0.50
	if setting.StripeMinTopUp > 0 && float64(setting.StripeMinTopUp) > minAmountUSD {
		minAmountUSD = float64(setting.StripeMinTopUp)
	}
	if orgPublicID == "" || math.IsNaN(amountUSD) || math.IsInf(amountUSD, 0) || amountUSD < minAmountUSD {
		return "", "", maas.ErrInvalidInput
	}

	centsDec := decimal.NewFromFloat(amountUSD).Mul(decimal.NewFromInt(100)).Round(0)
	if centsDec.LessThan(decimal.NewFromInt(50)) || centsDec.GreaterThan(decimal.NewFromInt(100_000_000)) {
		return "", "", maas.ErrInvalidInput
	}
	amountCents := centsDec.IntPart()

	// Ensure the deposited USD amount converts safely to MaaS wallet quota.
	sourceAmountDec := decimal.NewFromInt(amountCents).Div(decimal.NewFromInt(100))
	quotaDec := sourceAmountDec.Mul(decimal.NewFromFloat(common.QuotaPerUnit))
	if quota, err := common.WalletQuotaFromDecimalStrict(quotaDec); err != nil || quota <= 0 {
		return "", "", maas.ErrInvalidInput
	}

	successURL = strings.TrimSpace(successURL)
	cancelURL = strings.TrimSpace(cancelURL)
	if successURL != "" && !isValidMaaSStripeRedirectURL(successURL) {
		return "", "", maas.ErrInvalidInput
	}
	if cancelURL != "" && !isValidMaaSStripeRedirectURL(cancelURL) {
		return "", "", maas.ErrInvalidInput
	}
	if successURL == "" {
		successURL = paymentReturnPath("/maas")
	}
	if cancelURL == "" {
		cancelURL = paymentReturnPath("/maas")
	}
	if !isAbsoluteHTTPURL(successURL) || !isAbsoluteHTTPURL(cancelURL) {
		return "", "", fmt.Errorf("%w: server address must be a valid http(s) URL for stripe checkout redirects", maas.ErrMaaSUnavailable)
	}

	if model.DB != nil {
		var org maas.Organization
		if err := model.DB.WithContext(ctx).Where("public_id = ?", orgPublicID).First(&org).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return "", "", fmt.Errorf("%w: load organization: %v", maas.ErrMaaSUnavailable, err)
			}
		} else {
			var acct maas.BillingAccount
			if acctErr := model.DB.WithContext(ctx).Where("organization_id = ?", org.ID).First(&acct).Error; acctErr != nil {
				if !errors.Is(acctErr, gorm.ErrRecordNotFound) {
					return "", "", fmt.Errorf("%w: load billing account: %v", maas.ErrMaaSUnavailable, acctErr)
				}
			} else if acctCurrency := strings.ToUpper(strings.TrimSpace(acct.Currency)); acctCurrency != "" && acctCurrency != "USD" {
				return "", "", fmt.Errorf("%w: Stripe checkout currently supports USD billing accounts only", maas.ErrInvalidInput)
			}
		}
	}

	stripeSecret := setting.StripeApiSecret
	if !strings.HasPrefix(stripeSecret, "sk_") && !strings.HasPrefix(stripeSecret, "rk_") {
		return "", "", fmt.Errorf("%w: stripe api key not configured", maas.ErrMaaSUnavailable)
	}

	reference := fmt.Sprintf("maas-org-%s-%d-%s", orgPublicID, time.Now().UnixMilli(), randstr.String(4))
	referenceID := "maas_" + common.Sha1([]byte(reference))

	productName := "MaaS Organization Credit"
	if trimmedName := strings.TrimSpace(orgName); trimmedName != "" {
		productName = fmt.Sprintf("MaaS Organization Credit (%s)", trimmedName)
	}

	params := &stripe.CheckoutSessionParams{
		ClientReferenceID: stripe.String(referenceID),
		SuccessURL:        stripe.String(successURL),
		CancelURL:         stripe.String(cancelURL),
		Mode:              stripe.String(string(stripe.CheckoutSessionModePayment)),
		Metadata: map[string]string{
			"maas_org_id":           orgPublicID,
			"maas_org_reference_id": referenceID,
		},
		PaymentIntentData: &stripe.CheckoutSessionPaymentIntentDataParams{
			Metadata: map[string]string{
				"maas_org_id":           orgPublicID,
				"maas_org_reference_id": referenceID,
			},
		},
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
					Currency:   stripe.String("usd"),
					UnitAmount: stripe.Int64(amountCents),
					ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{
						Name: stripe.String(productName),
					},
				},
				Quantity: stripe.Int64(1),
			},
		},
		AllowPromotionCodes: stripe.Bool(setting.StripePromotionCodesEnabled),
	}

	if actorUserID > 0 && model.DB != nil {
		if user, err := model.GetUserById(actorUserID, false); err == nil && user != nil {
			if user.StripeCustomer != "" {
				params.Customer = stripe.String(user.StripeCustomer)
			} else if user.Email != "" {
				params.CustomerEmail = stripe.String(user.Email)
				params.CustomerCreation = stripe.String(string(stripe.CheckoutSessionCustomerCreationAlways))
			}
		}
	}

	client := &session.Client{
		B:   stripe.GetBackend(stripe.APIBackend),
		Key: stripeSecret,
	}
	result, err := client.New(params)
	if err != nil {
		logger.LogError(ctx, common.LogText("Stripe failed to create MaaS org Checkout Session org_public_id=%s actor_user_id=%d amount_cents=%d error=%q", orgPublicID, actorUserID, amountCents, err.Error()))
		return "", "", fmt.Errorf("%w: failed to create stripe checkout session", maas.ErrMaaSUnavailable)
	}

	logger.LogInfo(ctx, common.LogText("Stripe MaaS org Checkout Session created org_public_id=%s actor_user_id=%d session_id=%s amount_cents=%d", orgPublicID, actorUserID, result.ID, amountCents))
	return result.URL, result.ID, nil
}

func GetChargedAmount(count float64, user model.User) float64 {
	topUpGroupRatio := common.GetTopupGroupRatio(user.Group)
	if topUpGroupRatio == 0 {
		topUpGroupRatio = 1
	}

	return count * topUpGroupRatio
}

func getStripeCreditedQuota(amount int64, group string) decimal.Decimal {
	topUpGroupRatio := common.GetTopupGroupRatio(group)
	if topUpGroupRatio == 0 {
		topUpGroupRatio = 1
	}
	return decimal.NewFromInt(amount).
		Mul(decimal.NewFromFloat(topUpGroupRatio)).
		Mul(decimal.NewFromFloat(common.QuotaPerUnit))
}

func getStripePayMoney(amount float64, group string) float64 {
	originalAmount := amount
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		amount = amount / common.QuotaPerUnit
	}
	// Using float64 for monetary calculations is acceptable here due to the small amounts involved
	topupGroupRatio := common.GetTopupGroupRatio(group)
	if topupGroupRatio == 0 {
		topupGroupRatio = 1
	}
	// apply optional preset discount by the original request amount (if configured), default 1.0
	discount := 1.0
	if ds, ok := operation_setting.GetPaymentSetting().AmountDiscount[int(originalAmount)]; ok {
		if ds > 0 {
			discount = ds
		}
	}
	payMoney := amount * setting.StripeUnitPrice * topupGroupRatio * discount
	return payMoney
}

func getStripeMinTopup() int64 {
	minTopup := setting.StripeMinTopUp
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		minTopup = minTopup * int(common.QuotaPerUnit)
	}
	return int64(minTopup)
}

func isAbsoluteHTTPURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.User != nil || parsed.Host == "" {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

func isValidMaaSStripeRedirectURL(rawURL string) bool {
	if common.ValidateRedirectURL(rawURL) == nil {
		return true
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || parsed.Host == "" {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	serverBase := strings.TrimSpace(system_setting.ServerAddress)
	if serverBase == "" {
		return false
	}
	baseParsed, err := url.Parse(serverBase)
	if err != nil || baseParsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Scheme, baseParsed.Scheme) && strings.EqualFold(parsed.Host, baseParsed.Host)
}
