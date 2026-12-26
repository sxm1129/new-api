package controller

import (
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/checkout/session"
)

type SubscriptionStripePayRequest struct {
	PlanId int `json:"plan_id"`
}

func SubscriptionRequestStripePay(c *gin.Context) {
	if !requirePaymentCompliance(c) {
		return
	}

	var req SubscriptionStripePayRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.PlanId <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}

	plan, err := model.GetSubscriptionPlanById(req.PlanId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !plan.Enabled {
		common.ApiErrorT(c, "Subscription plan is not enabled")
		return
	}
	if plan.StripePriceId == "" {
		common.ApiErrorT(c, "StripePriceId is not configured for this plan")
		return
	}
	stripeCfg := setting.GetStripeSettings()
	if !strings.HasPrefix(stripeCfg.ApiSecret, "sk_") && !strings.HasPrefix(stripeCfg.ApiSecret, "rk_") {
		common.ApiErrorT(c, "Stripe is not configured or key is invalid")
		return
	}
	if stripeCfg.WebhookSecret == "" {
		common.ApiErrorT(c, "Stripe webhook is not configured")
		return
	}

	userId := c.GetInt("id")
	user, err := model.GetUserById(userId, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if user == nil {
		common.ApiErrorT(c, "User does not exist")
		return
	}

	if plan.MaxPurchasePerUser > 0 {
		count, err := model.CountUserSubscriptionsByPlan(userId, plan.Id)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if count >= int64(plan.MaxPurchasePerUser) {
			common.ApiErrorT(c, "Purchase limit for this plan has been reached")
			return
		}
	}

	params := &stripe.CheckoutSessionParams{
		SuccessURL: stripe.String(paymentReturnPath("/wallet")),
		CancelURL:  stripe.String(paymentReturnPath("/wallet")),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(plan.StripePriceId),
				Quantity: stripe.Int64(1),
			},
		},
		Mode: stripe.String(string(stripe.CheckoutSessionModeSubscription)),
	}
	checkout, err := createStripeCheckoutSession(params, user.StripeCustomer, user.Email, stripeCfg.ApiSecret)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Stripe failed to create subscription payment link user_id=%d plan_id=%d error=%q", userId, plan.Id, err.Error()))
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}

	planCurrency := strings.ToUpper(strings.TrimSpace(plan.Currency))
	checkoutCurrency := strings.ToUpper(strings.TrimSpace(string(checkout.Currency)))
	if planCurrency != "" && checkoutCurrency != "" && planCurrency != checkoutCurrency {
		if checkout.Status == stripe.CheckoutSessionStatusOpen {
			client := session.Client{B: stripe.GetBackend(stripe.APIBackend), Key: stripeCfg.ApiSecret}
			expire := &stripe.CheckoutSessionExpireParams{}
			expire.Context = c.Request.Context()
			if _, expireErr := client.Expire(checkout.ID, expire); expireErr != nil {
				logger.LogError(c.Request.Context(), common.LogText("Stripe failed to expire mismatched-currency subscription checkout user_id=%d plan_id=%d session_id=%s error=%q", userId, plan.Id, checkout.ID, expireErr.Error()))
			}
		}
		logger.LogWarn(c.Request.Context(), common.LogText("Stripe subscription checkout currency mismatch user_id=%d plan_id=%d plan_currency=%s checkout_currency=%s", userId, plan.Id, planCurrency, checkoutCurrency))
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}
	orderCurrency := planCurrency
	if orderCurrency == "" {
		orderCurrency = checkoutCurrency
	}

	order := &model.SubscriptionOrder{
		UserId:          userId,
		PlanId:          plan.Id,
		Money:           plan.PriceAmount,
		Currency:        orderCurrency,
		TradeNo:         stripeTradeNo(checkout.ID),
		PaymentMethod:   model.PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if err := order.Insert(); err != nil {
		paymentError(c, common.NewMessage("Failed to create order"))
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"pay_link": checkout.URL,
		},
	})
}
