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
	"sync"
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
	"github.com/stripe/stripe-go/v81/price"
	"github.com/stripe/stripe-go/v81/subscription"
	"github.com/stripe/stripe-go/v81/webhook"
	"github.com/thanhpk/randstr"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

var stripeAdaptor = &StripeAdaptor{}

// StripePayRequest represents a payment request for Stripe checkout.
type StripePayRequest struct {
	// Amount uses the configured display unit, including raw tokens in TOKENS mode.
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
	currencyMu sync.Mutex
	priceID    string
	currency   stripe.Currency
	retryAfter time.Time
}

type stripeTopUpQuote struct {
	amount      int64
	creditQuota int
	creditUnits float64
	unitPrice   decimal.Decimal
	total       decimal.Decimal
}

func quoteStripeTopUp(amount int64, group string) (stripeTopUpQuote, error) {
	stripeSettings := setting.GetStripeSettings()
	if minimum := minimumTopUp(stripeSettings.MinTopUp); amount < minimum {
		return stripeTopUpQuote{}, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": minimum})
	}
	q, err := unroundedTopUpQuantity(amount)
	if err != nil {
		return stripeTopUpQuote{}, err
	}
	// The limit is expressed in price units even when the request uses tokens.
	const maxUnits = 10000
	if q.units.GreaterThan(decimal.NewFromInt(maxUnits)) {
		maximum := int64(maxUnits)
		if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
			maximum = decimal.NewFromInt(maxUnits).Mul(decimal.NewFromFloat(common.QuotaPerUnit)).Floor().IntPart()
		}
		return stripeTopUpQuote{}, common.NewMessage("Top-up amount cannot exceed {{max}}", map[string]any{"max": maximum})
	}
	unitPrice := stripeSettings.UnitPrice
	ratio, total := q.paymentTerms(unitPrice, group)
	total = total.Round(2)
	if total.LessThanOrEqual(decimal.New(1, -2)) {
		return stripeTopUpQuote{}, common.NewMessage("Payment amount is too low")
	}
	// Apply the group ratio before rounding. The preset discount affects only the charge.
	quota, err := validateCreditedQuota(q.unroundedQuota.Mul(ratio))
	if err != nil {
		return stripeTopUpQuote{}, err
	}
	return stripeTopUpQuote{
		amount:      q.wholeUnits(),
		creditUnits: q.units.Mul(ratio).InexactFloat64(),
		creditQuota: quota,
		unitPrice:   decimal.NewFromFloat(unitPrice),
		total:       total,
	}, nil
}

func checkedStripeQuote(c *gin.Context, id int, amount int64, group string) (stripeTopUpQuote, bool) {
	// Do not sell a new top-up if this deployment would reject its webhook.
	if !isStripeTopUpEnabled() {
		paymentError(c, common.NewMessage("Unsupported payment channel"))
		return stripeTopUpQuote{}, false
	}
	quote, err := quoteStripeTopUp(amount, group)
	if err == nil {
		err = model.ValidateTopUpQuotaCapacity(id, quote.creditQuota)
	}
	if err != nil {
		paymentError(c, err)
		return stripeTopUpQuote{}, false
	}
	return quote, true
}

// A Price's currency is immutable. Keep only the current ID on this node
// so editing a quantity does not trigger a Stripe call on every keystroke.
// Checkout still verifies the actual subtotal independently of this cache.
func (a *StripeAdaptor) previewCurrency(ctx context.Context) stripe.Currency {
	a.currencyMu.Lock()
	defer a.currencyMu.Unlock()
	stripeCfg := setting.GetStripeSettings()
	id := stripeCfg.PriceId
	if id == a.priceID && (a.currency != "" || time.Now().Before(a.retryAfter)) {
		return a.currency
	}
	// Share the lookup across previews even if the first one is superseded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	p, err := stripeTopUpPrice(ctx, id, stripeCfg.ApiSecret)
	a.priceID = id
	if err != nil || p == nil || p.Currency == "" {
		a.currency = ""
		a.retryAfter = time.Now().Add(10 * time.Second)
		return ""
	}
	a.currency = p.Currency
	return a.currency
}

func (a *StripeAdaptor) RequestAmount(c *gin.Context, req *StripePayRequest) {
	id := c.GetInt("id")
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		paymentError(c, common.NewMessage("Failed to get the user group"))
		return
	}
	quote, ok := checkedStripeQuote(c, id, req.Amount, group)
	if !ok {
		return
	}
	direct := quote.usesConfiguredPrice()
	if !direct || !quote.total.IsInteger() {
		currency := a.previewCurrency(c.Request.Context())
		// A direct Price ID works with a Checkout-only restricted key.
		// An adjusted line item already requires read access to the Price.
		if currency == "" && !direct {
			paymentError(c, common.NewMessage("Failed to start payment"))
			return
		}
		if currency != "" {
			if _, err := stripeMinorAmount(quote.total, currency); err != nil {
				paymentError(c, common.NewMessage("Invalid top-up amount"))
				return
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": quote.total.StringFixed(2)})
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
	quote, ok := checkedStripeQuote(c, id, req.Amount, user.Group)
	if !ok {
		return
	}

	checkout, err := createStripeTopUpSession(c.Request.Context(), user.StripeCustomer, user.Email, quote, req.SuccessURL, req.CancelURL)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Stripe failed to create Checkout Session user_id=%d amount=%d error=%q", id, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}

	referenceId := stripeTradeNo(checkout.ID)
	chargedMoney := quote.total.InexactFloat64()
	topUp := &model.TopUp{
		UserId:          id,
		Amount:          quote.amount,
		CreditQuota:     &quote.creditQuota,
		Money:           quote.creditUnits,
		CheckoutMoney:   &chargedMoney,
		Currency:        strings.ToUpper(strings.TrimSpace(string(checkout.Currency))),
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
			"pay_link": checkout.URL,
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
	webhookSecret := strings.TrimSpace(setting.GetStripeSettings().WebhookSecret)
	if !isStripeWebhookEnabled() || webhookSecret == "" {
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
	event, err := webhook.ConstructEventWithOptions(payload, signature, webhookSecret, webhook.ConstructEventOptions{
		IgnoreAPIVersionMismatch: true,
	})

	if err != nil {
		logger.LogWarn(ctx, common.LogText("Stripe webhook signature verification failed path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	callerIp := c.ClientIP()
	logger.LogInfo(ctx, common.LogText("Stripe webhook signature verified event_type=%s client_ip=%s path=%q", string(event.Type), callerIp, c.Request.RequestURI))
	// A Stripe signature does not make a payer-supplied client_reference_id authoritative.
	if event.Data == nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	sessionID, _ := event.Data.Object["id"].(string)
	tradeNo := stripeTradeNo(sessionID)
	rawSessionID := strings.TrimSpace(sessionID)
	var handleErr error
	switch event.Type {
	case stripe.EventTypeCheckoutSessionCompleted:
		handleErr = sessionCompleted(ctx, event, tradeNo, rawSessionID, callerIp)
	case stripe.EventTypeCheckoutSessionExpired:
		handleErr = sessionExpired(ctx, event, tradeNo)
	case stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded:
		handleErr = sessionAsyncPaymentSucceeded(ctx, event, tradeNo, rawSessionID, callerIp)
	case stripe.EventTypeCheckoutSessionAsyncPaymentFailed:
		handleErr = sessionAsyncPaymentFailed(ctx, tradeNo, callerIp)
	case stripe.EventTypeChargeRefunded, stripe.EventTypeChargeDisputeCreated:
		handleErr = handleMaaSStripeReversal(ctx, event, callerIp)
	default:
		logger.LogInfo(ctx, common.LogText("Stripe webhook ignored event event_type=%s client_ip=%s", string(event.Type), callerIp))
	}

	// A paid event is only acknowledged after the transaction commits. Stripe
	// also sends events for unrelated orders when an account is shared.
	if handleErr != nil && !errors.Is(handleErr, model.ErrTopUpNotFound) &&
		!errors.Is(handleErr, model.ErrPaymentMethodMismatch) && !errors.Is(handleErr, model.ErrTopUpStatusInvalid) &&
		!errors.Is(handleErr, model.ErrSubscriptionOrderStatusInvalid) {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.Status(http.StatusOK)
}

func sessionCompleted(ctx context.Context, event stripe.Event, referenceId, rawSessionID, callerIp string) error {
	customerId := event.GetObjectValue("customer")
	status := event.GetObjectValue("status")
	if "complete" != status {
		logger.LogWarn(ctx, common.LogText("Stripe checkout.completed has unexpected status, ignored trade_no=%s status=%s client_ip=%s", referenceId, status, callerIp))
		return nil
	}

	paymentStatus := event.GetObjectValue("payment_status")
	if paymentStatus != "paid" && !(paymentStatus == "no_payment_required" && setting.GetStripeSettings().PromotionCodesEnabled) {
		logger.LogInfo(ctx, common.LogText("Stripe Checkout payment not completed, waiting for async result trade_no=%s payment_status=%s client_ip=%s", referenceId, paymentStatus, callerIp))
		return nil
	}

	return fulfillOrder(ctx, event, referenceId, rawSessionID, customerId, callerIp)
}

// sessionAsyncPaymentSucceeded handles delayed payment methods (bank transfer, SEPA, etc.)
// that confirm payment after the checkout session completes.
func sessionAsyncPaymentSucceeded(ctx context.Context, event stripe.Event, referenceId, rawSessionID, callerIp string) error {
	customerId := event.GetObjectValue("customer")
	logger.LogInfo(ctx, common.LogText("Stripe async payment succeeded trade_no=%s client_ip=%s", referenceId, callerIp))

	return fulfillOrder(ctx, event, referenceId, rawSessionID, customerId, callerIp)
}

// sessionAsyncPaymentFailed marks orders as failed when delayed payment methods
// ultimately fail (e.g. bank transfer not received, SEPA rejected).
func sessionAsyncPaymentFailed(ctx context.Context, referenceId, callerIp string) error {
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

func stripeCurrencyMinorScale(currency string) int32 {
	switch strings.ToLower(strings.TrimSpace(currency)) {
	case "bhd", "jod", "kwd", "omr", "tnd":
		// Stripe UAE supports these currencies in thousandths.
		return 3
	case "bif", "clp", "djf", "gnf", "jpy", "kmf", "krw", "mga", "pyg", "rwf", "vnd", "vuv", "xaf", "xof", "xpf":
		return 0
	default:
		return 2
	}
}

func stripeEventMinorField(event stripe.Event, field string) (decimal.Decimal, string, bool, bool) {
	rawField := ""
	present := false
	isNumber := true
	if event.Data != nil && len(event.Data.Raw) > 0 {
		val := gjson.GetBytes(event.Data.Raw, field)
		if val.Exists() && val.Type != gjson.Null {
			present = true
			if val.Type == gjson.Number {
				rawField = strings.TrimSpace(val.Raw)
			} else {
				isNumber = false
				rawField = strings.TrimSpace(val.String())
			}
		}
	} else {
		rawField = strings.TrimSpace(event.GetObjectValue(strings.Split(field, ".")...))
		present = rawField != ""
	}
	if !present {
		return decimal.Zero, "", false, false
	}
	if !isNumber || rawField == "" || len(rawField) > 64 || strings.ContainsAny(rawField, "eE") {
		return decimal.Zero, rawField, true, false
	}
	d, err := decimal.NewFromString(rawField)
	if err != nil || !d.IsInteger() || d.IsNegative() {
		return decimal.Zero, rawField, true, false
	}
	return d, rawField, true, true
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
	scale := stripeCurrencyMinorScale(currency)
	divisor := decimal.NewFromInt(1).Shift(scale)

	// Read amount_total directly from raw JSON so large integers (>= 1e6) are not
	// converted to scientific notation (e.g. "1e+06") via float64 formatting.
	amountMinor, amountTotalRaw, _, ok := stripeEventMinorField(event, "amount_total")
	if !ok || amountMinor.IsNegative() {
		return false, fmt.Sprintf("non-positive or invalid amount_total %q", amountTotalRaw)
	}
	majorStr := amountMinor.Div(divisor).StringFixed(scale)
	expectedDec := decimal.NewFromFloat(expectedMoney).Round(scale)
	if amountMinor.IsPositive() && !decimal.RequireFromString(majorStr).LessThan(expectedDec) {
		return true, ""
	}
	// When Stripe promotion codes are enabled, accept discounted Checkout payments
	// only when amount_total + total_details.amount_discount covers amount_subtotal
	// and amount_subtotal covers the expected pre-discount order price.
	if setting.GetStripeSettings().PromotionCodesEnabled {
		if subtotalMinor, _, _, subOK := stripeEventMinorField(event, "amount_subtotal"); subOK && subtotalMinor.IsPositive() {
			discountMinor, _, _, discOK := stripeEventMinorField(event, "total_details.amount_discount")
			if discOK && discountMinor.IsPositive() && amountMinor.Add(discountMinor).GreaterThanOrEqual(subtotalMinor) {
				subMajor := subtotalMinor.Div(divisor).StringFixed(scale)
				if !decimal.RequireFromString(subMajor).LessThan(expectedDec) {
					return true, ""
				}
			}
		}
	}
	if !amountMinor.IsPositive() {
		return false, fmt.Sprintf("non-positive or invalid amount_total %q", amountTotalRaw)
	}
	return false, fmt.Sprintf("amount_total %s (%s %s) does not cover expected %s", amountTotalRaw, majorStr, currency, expectedDec.StringFixed(scale))
}

// fulfillOrder is the shared logic for crediting quota after payment is confirmed.
func fulfillOrder(ctx context.Context, event stripe.Event, referenceId, rawSessionID, customerId, callerIp string) error {
	if event.Data != nil && event.Data.Object != nil {
		if meta, ok := event.Data.Object["metadata"].(map[string]any); ok {
			if rawOrgID, ok := meta["maas_org_id"].(string); ok {
				if maasOrgPublicID := strings.TrimSpace(rawOrgID); maasOrgPublicID != "" {
					maasRef := rawSessionID
					if maasRef == "" {
						maasRef = referenceId
					}
					return fulfillMaaSStripeDeposit(ctx, event, maasOrgPublicID, maasRef, callerIp)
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
			expectedCurrency := strings.ToUpper(strings.TrimSpace(subOrder.Currency))
			if expectedCurrency == "" {
				plan, planErr := model.GetSubscriptionPlanById(subOrder.PlanId)
				if planErr != nil {
					logger.LogError(ctx, common.LogText("Stripe subscription plan lookup failed trade_no=%s plan_id=%d event_type=%s client_ip=%s error=%q", referenceId, subOrder.PlanId, string(event.Type), callerIp, planErr.Error()))
					return planErr
				}
				if plan != nil {
					expectedCurrency = plan.Currency
				}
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
			// Enforce CheckoutMoney (or Money for legacy orders), never live StripeUnitPrice.
			// Zero-decimal (e.g. JPY/KRW/CLP) and 3-decimal (e.g. KWD/BHD) currencies are scaled
			// consistently by stripeCurrencyMinorScale inside stripeEventPaidAmountCovers.
			if ok, reason := stripeEventPaidAmountCovers(event, topUpOrder.PaymentAmount(), topUpOrder.Currency); !ok {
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
	amountTotalCents, amountTotalRaw, _, amountParseOK := stripeEventMinorField(event, "amount_total")
	taxCents, taxRaw, taxPresent, taxParseOK := stripeEventMinorField(event, "total_details.amount_tax")
	taxInvalid := taxPresent && (!taxParseOK || (amountParseOK && taxCents.GreaterThan(amountTotalCents)))
	netAmountCents := amountTotalCents
	if amountParseOK && taxParseOK && !taxInvalid && taxCents.IsPositive() {
		netAmountCents = amountTotalCents.Sub(taxCents)
	}
	auditMap := map[string]any{
		"maas_org_id":    maasOrgPublicID,
		"session_id":     sessionID,
		"payment_intent": paymentIntentID,
		"reference_id":   referenceId,
		"amount_total":   amountTotalRaw,
		"currency":       currency,
		"event_type":     string(event.Type),
	}
	if taxRaw != "" {
		auditMap["amount_tax"] = taxRaw
	}
	if amountParseOK {
		auditMap["net_amount_cents"] = netAmountCents.String()
	}
	auditPayload := common.GetJsonString(auditMap)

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
	if amountParseOK && !taxInvalid && netAmountCents.IsPositive() {
		sourceAmountDec := netAmountCents.Div(decimal.NewFromInt(100))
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

	if taxInvalid {
		reason := fmt.Sprintf("invalid amount_tax %q for amount_total %q", taxRaw, amountTotalRaw)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: invalid amount_tax=%q amount_total=%q org_public_id=%s org_id=%d event_id=%s client_ip=%s", taxRaw, amountTotalRaw, maasOrgPublicID, org.ID, eventID, callerIp))
		return recordRejected(org.ID, 0, amountTotalRaw, reason)
	}
	if !amountParseOK || !netAmountCents.IsPositive() {
		reason := fmt.Sprintf("invalid amount_total %q (net_cents=%s)", amountTotalRaw, netAmountCents.String())
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org deposit rejected: invalid amount_total=%q net_cents=%s org_public_id=%s org_id=%d event_id=%s client_ip=%s", amountTotalRaw, netAmountCents.String(), maasOrgPublicID, org.ID, eventID, callerIp))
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
	secret := strings.TrimSpace(setting.GetStripeSettings().ApiSecret)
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
		amountCents         decimal.Decimal
		amountCentsRaw      string
		amountPresent       bool
		amountParseOK       bool
		chargeTotalCents    decimal.Decimal
		chargeTotalCentsRaw string
		chargeTotalOK       bool
		chargeRef           string
		freezeAccount       bool
		freezeReason        string
	)
	switch event.Type {
	case stripe.EventTypeChargeRefunded:
		reversalType = maas.BillingOpTypeAdjustment
		amountCents, amountCentsRaw, amountPresent, amountParseOK = stripeEventMinorField(event, "amount_refunded")
		if !amountPresent || (amountParseOK && amountCents.IsZero()) {
			logger.LogInfo(ctx, common.LogText("Stripe MaaS org refund ignored (zero amount_refunded) org_public_id=%s event_id=%s charge_id=%s client_ip=%s", maasOrgPublicID, eventID, objectID, callerIp))
			return nil
		}
		chargeTotalCents, chargeTotalCentsRaw, _, chargeTotalOK = stripeEventMinorField(event, "amount")
		chargeRef = objectID
		if chargeRef == "" {
			chargeRef = paymentIntentID
		}
		freezeAccount = false
	case stripe.EventTypeChargeDisputeCreated:
		reversalType = maas.BillingOpTypeChargeback
		amountCents, amountCentsRaw, amountPresent, amountParseOK = stripeEventMinorField(event, "amount")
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
	if chargeTotalCentsRaw != "" && chargeTotalOK && chargeTotalCents.IsPositive() {
		totalQuotaDec := chargeTotalCents.Div(decimal.NewFromInt(100)).Mul(decimal.NewFromFloat(common.QuotaPerUnit))
		if tq, tqErr := common.WalletQuotaFromDecimalStrict(totalQuotaDec); tqErr == nil && tq > 0 {
			chargeTotalQuota = int64(tq)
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
	if amountParseOK && amountCents.IsPositive() {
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

	if event.Type == stripe.EventTypeChargeDisputeCreated && org.ID > 0 && (currency != "USD" || !amountParseOK || !amountCents.IsPositive() || !hasValidQuota) {
		if freezeErr := ledgerSvc.FreezeAccountForDispute(ctx, org.ID, freezeReason); freezeErr != nil {
			logger.LogError(ctx, common.LogText("Stripe MaaS org dispute failed to freeze billing account before rejecting event org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, freezeErr.Error()))
			return freezeErr
		}
	}

	if currency != "USD" {
		reason := fmt.Sprintf("unsupported currency %q: only USD is supported", currency)
		logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal rejected: unsupported currency=%q org_public_id=%s org_id=%d event_id=%s client_ip=%s", currency, maasOrgPublicID, org.ID, eventID, callerIp))
		return recordRejected(org.ID, parsedQuota, sourceAmountStr, reason)
	}

	if !amountParseOK || !amountCents.IsPositive() {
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
			if event.Type == stripe.EventTypeChargeDisputeCreated && org.ID > 0 {
				if freezeErr := ledgerSvc.FreezeAccountForDispute(ctx, org.ID, freezeReason); freezeErr != nil {
					logger.LogError(ctx, common.LogText("Stripe MaaS org dispute failed to freeze billing account after ledger rejection org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, freezeErr.Error()))
					return freezeErr
				}
			}
			logger.LogWarn(ctx, common.LogText("Stripe MaaS org reversal rejected org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, err.Error()))
			return recordRejected(org.ID, requestedQuota, sourceAmountStr, err.Error())
		}
		logger.LogError(ctx, common.LogText("Stripe MaaS org reversal failed org_public_id=%s org_id=%d event_id=%s client_ip=%s error=%q", maasOrgPublicID, org.ID, eventID, callerIp, err.Error()))
		return err
	}

	logger.LogInfo(ctx, common.LogText("Stripe MaaS org reversal applied org_public_id=%s org_id=%d event_id=%s type=%s requested=%d applied=%d uncovered=%d currency=%s client_ip=%s", maasOrgPublicID, org.ID, eventID, reversalType, bop.RequestedQuota, bop.AppliedQuota, bop.UncoveredQuota, currency, callerIp))
	return nil
}

func sessionExpired(ctx context.Context, event stripe.Event, referenceId string) error {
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

// The order key binds one local order to one server-created Checkout Session
// without exposing the session ID in wallet history.
func stripeTradeNo(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return fmt.Sprintf("stripe_%x", common.Sha256Raw([]byte(sessionID))[:16])
}

// A Stripe Price may specify fractional minor units. Only a charge must
// be integral. See https://docs.stripe.com/currencies.
func stripeMinorUnits(amount decimal.Decimal, currency stripe.Currency) decimal.Decimal {
	return amount.Shift(stripeCurrencyMinorScale(string(currency)))
}

func stripeMinorAmount(amount decimal.Decimal, currency stripe.Currency) (int64, error) {
	if currency == "" {
		return 0, errors.New("missing Stripe currency")
	}
	// ISK and UGX require two trailing zeroes even for whole-unit charges.
	if (currency == "isk" || currency == "ugx") && !amount.IsInteger() {
		return 0, errors.New("Stripe currency requires whole units")
	}
	amount = stripeMinorUnits(amount, currency)
	if !amount.IsPositive() || !amount.IsInteger() || amount.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
		return 0, errors.New("amount cannot be represented in Stripe currency")
	}
	return amount.IntPart(), nil
}

func stripeTopUpPrice(ctx context.Context, id, key string) (*stripe.Price, error) {
	if id == "" || (!strings.HasPrefix(key, "sk_") && !strings.HasPrefix(key, "rk_")) {
		return nil, errors.New("invalid Stripe price configuration")
	}
	client := price.Client{B: stripe.GetBackend(stripe.APIBackend), Key: key}
	params := &stripe.PriceParams{}
	params.Context = ctx
	return client.Get(id, params)
}

func (q stripeTopUpQuote) usesConfiguredPrice() bool {
	return q.amount > 0 && q.unitPrice.Mul(decimal.NewFromInt(q.amount)).Equal(q.total)
}

func (q stripeTopUpQuote) lineItem(ctx context.Context, stripeSettings setting.StripeSettings) (*stripe.CheckoutSessionLineItemParams, error) {
	priceID := stripeSettings.PriceId
	// Ordinary whole-unit purchases keep using the configured Price directly.
	if q.usesConfiguredPrice() {
		return &stripe.CheckoutSessionLineItemParams{Price: stripe.String(priceID), Quantity: stripe.Int64(q.amount)}, nil
	}
	// Use the adjusted total without changing the number of units purchased.
	// Keep the configured product, currency and tax behavior for the inline price.
	p, err := stripeTopUpPrice(ctx, priceID, stripeSettings.ApiSecret)
	if err != nil {
		return nil, err
	}
	if !p.Active || p.Type != stripe.PriceTypeOneTime || p.BillingScheme != stripe.PriceBillingSchemePerUnit ||
		p.CustomUnitAmount != nil || p.TransformQuantity != nil || p.Product == nil || p.Product.ID == "" {
		return nil, errors.New("Stripe top-up requires an active one-time per-unit price")
	}
	unit := decimal.NewFromInt(p.UnitAmount)
	if p.UnitAmountDecimal > 0 && !math.IsInf(p.UnitAmountDecimal, 0) {
		unit = decimal.NewFromFloat(p.UnitAmountDecimal)
	}
	if !stripeMinorUnits(q.unitPrice, p.Currency).Equal(unit) {
		return nil, errors.New("Stripe price differs from the configured top-up unit price")
	}
	total, err := stripeMinorAmount(q.total, p.Currency)
	if err != nil {
		return nil, err
	}
	data := &stripe.CheckoutSessionLineItemPriceDataParams{
		Currency:   stripe.String(string(p.Currency)),
		Product:    stripe.String(p.Product.ID),
		UnitAmount: stripe.Int64(total),
	}
	if p.TaxBehavior == stripe.PriceTaxBehaviorExclusive || p.TaxBehavior == stripe.PriceTaxBehaviorInclusive {
		data.TaxBehavior = stripe.String(string(p.TaxBehavior))
	}
	return &stripe.CheckoutSessionLineItemParams{PriceData: data, Quantity: stripe.Int64(1)}, nil
}

func createStripeTopUpSession(ctx context.Context, customerId, email string, quote stripeTopUpQuote, successURL, cancelURL string) (*stripe.CheckoutSession, error) {
	stripeSettings := setting.GetStripeSettings()
	if !strings.HasPrefix(stripeSettings.ApiSecret, "sk_") && !strings.HasPrefix(stripeSettings.ApiSecret, "rk_") {
		return nil, errors.New("invalid Stripe API key")
	}
	item, err := quote.lineItem(ctx, stripeSettings)
	if err != nil {
		return nil, err
	}

	// Use custom URLs if provided, otherwise use defaults
	if successURL == "" {
		successURL = paymentReturnPath("/usage-logs")
	}
	if cancelURL == "" {
		cancelURL = paymentReturnPath("/wallet")
	}

	params := &stripe.CheckoutSessionParams{
		SuccessURL:          stripe.String(successURL),
		CancelURL:           stripe.String(cancelURL),
		LineItems:           []*stripe.CheckoutSessionLineItemParams{item},
		Mode:                stripe.String(string(stripe.CheckoutSessionModePayment)),
		AllowPromotionCodes: stripe.Bool(stripeSettings.PromotionCodesEnabled),
	}

	params.Context = ctx
	checkout, err := createStripeCheckoutSession(params, customerId, email, stripeSettings.ApiSecret)
	if err != nil {
		return nil, err
	}
	// Compare before customer-entered promotion codes and taxes.
	expected, err := stripeMinorAmount(quote.total, checkout.Currency)
	if err != nil || checkout.AmountSubtotal != expected {
		if checkout.Status == stripe.CheckoutSessionStatusOpen {
			client := session.Client{B: stripe.GetBackend(stripe.APIBackend), Key: stripeSettings.ApiSecret}
			expire := &stripe.CheckoutSessionExpireParams{}
			expire.Context = ctx
			if _, expireErr := client.Expire(checkout.ID, expire); expireErr != nil {
				return nil, fmt.Errorf("failed to expire Stripe Checkout with mismatched subtotal: %w", expireErr)
			}
		}
		return nil, errors.New("Stripe Checkout subtotal differs from the top-up quote")
	}
	return checkout, nil
}

func createStripeCheckoutSession(params *stripe.CheckoutSessionParams, customerId, email, apiSecret string) (*stripe.CheckoutSession, error) {
	if customerId == "" {
		if email != "" {
			params.CustomerEmail = stripe.String(email)
		}

		params.CustomerCreation = stripe.String(string(stripe.CheckoutSessionCustomerCreationAlways))
	} else {
		params.Customer = stripe.String(customerId)
	}

	client := session.Client{B: stripe.GetBackend(stripe.APIBackend), Key: apiSecret}
	checkout, err := client.New(params)
	if err != nil {
		return nil, err
	}
	if checkout.ID == "" || checkout.URL == "" {
		return nil, errors.New("Stripe returned an incomplete Checkout Session")
	}
	return checkout, nil
}

// CreateMaaSOrgStripeCheckoutSession creates a Stripe Checkout Session for a MaaS organization
// deposit, tagging session metadata with {"maas_org_id": orgPublicID} so the Stripe webhook
// credits the organization's MaaS ledger account on payment completion.
func CreateMaaSOrgStripeCheckoutSession(ctx context.Context, orgPublicID, orgName string, actorUserID int, amountUSD float64, successURL, cancelURL string) (string, string, error) {
	stripeSettings := setting.GetStripeSettings()
	orgPublicID = strings.TrimSpace(orgPublicID)
	minAmountUSD := 0.50
	if stripeSettings.MinTopUp > 0 && float64(stripeSettings.MinTopUp) > minAmountUSD {
		minAmountUSD = float64(stripeSettings.MinTopUp)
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

	stripeSecret := stripeSettings.ApiSecret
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
		AllowPromotionCodes: stripe.Bool(stripeSettings.PromotionCodesEnabled),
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
