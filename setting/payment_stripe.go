package setting

import "github.com/QuantumNous/new-api/common"

var StripeApiSecret = ""
var StripeWebhookSecret = ""
var StripePriceId = ""
var StripeUnitPrice = 8.0
var StripeMinTopUp = 1
var StripePromotionCodesEnabled = false

// StripeSettings is an immutable snapshot of Stripe options read together so
// hot updates under common.OptionMapRWMutex cannot race or tear across fields.
type StripeSettings struct {
	ApiSecret             string
	WebhookSecret         string
	PriceId               string
	UnitPrice             float64
	MinTopUp              int
	PromotionCodesEnabled bool
}

func GetStripeSettings() StripeSettings {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return StripeSettings{
		ApiSecret:             StripeApiSecret,
		WebhookSecret:         StripeWebhookSecret,
		PriceId:               StripePriceId,
		UnitPrice:             StripeUnitPrice,
		MinTopUp:              StripeMinTopUp,
		PromotionCodesEnabled: StripePromotionCodesEnabled,
	}
}
