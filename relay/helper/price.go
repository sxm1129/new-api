package helper

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

func modelPriceNotConfiguredError(c *gin.Context, modelName string, userId int) error {
	key := i18n.MsgRelayModelPriceNotConfigured
	if model.IsAdmin(userId) {
		key = i18n.MsgRelayModelPriceNotConfiguredAdmin
	}
	return errors.New(i18n.T(c, key, map[string]any{"Model": modelName}))
}

// HandleGroupRatio checks for "auto_group" in the context and updates the group ratio and relayInfo.UsingGroup if present
func HandleGroupRatio(ctx *gin.Context, relayInfo *relaycommon.RelayInfo) hosttypes.GroupRatioInfo {
	groupRatioInfo := hosttypes.GroupRatioInfo{
		GroupRatio:        1.0, // default ratio
		GroupSpecialRatio: -1,
	}

	// check auto group
	autoGroup, exists := ctx.Get("auto_group")
	if exists {
		logger.LogDebug(ctx, "final group: %s", autoGroup)
		relayInfo.UsingGroup = autoGroup.(string)
	}

	// check user group special ratio
	userGroupRatio, ok := ratio_setting.GetGroupGroupRatio(relayInfo.UserGroup, relayInfo.UsingGroup)
	if ok {
		// user group special ratio
		groupRatioInfo.GroupSpecialRatio = userGroupRatio
		groupRatioInfo.GroupRatio = userGroupRatio
		groupRatioInfo.HasSpecialRatio = true
	} else {
		// normal group ratio
		groupRatioInfo.GroupRatio = ratio_setting.GetGroupRatio(relayInfo.UsingGroup)
	}

	return groupRatioInfo
}

func ModelPriceHelper(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta) (hosttypes.PriceData, error) {
	if info != nil {
		if matched := resolveBillingModelName(info.GetOriginModelName()); matched != "" && matched != info.OriginModelName {
			info.BillingModelName = matched
		}
	}
	billingModelName := info.GetBillingModelName()
	modelPrice, usePrice := ratio_setting.GetModelPrice(billingModelName, false)

	groupRatioInfo := HandleGroupRatio(c, info)

	// Check if this model uses tiered_expr billing
	if billing_setting.GetBillingMode(billingModelName) == billing_setting.BillingModeTieredExpr {
		return modelPriceHelperTiered(c, info, billingModelName, promptTokens, groupRatioInfo)
	}

	var preConsumedQuota int
	var modelRatio float64
	var completionRatio float64
	var cacheRatio float64
	var imageRatio float64
	var cacheCreationRatio float64
	var cacheCreationRatio5m float64
	var cacheCreationRatio1h float64
	var cacheCreationRatio12h float64
	var audioRatio float64
	var audioCompletionRatio float64
	var freeModel bool
	if !usePrice {
		preConsumeMultiplier, err := operation_setting.InputPreConsumeMultiplier()
		if err != nil {
			return hosttypes.PriceData{}, err
		}
		preConsumedTokens := float64(promptTokens) * preConsumeMultiplier
		var success bool
		var matchName string
		modelRatio, success, matchName = ratio_setting.GetModelRatio(billingModelName)
		if !success {
			acceptUnsetRatio := false
			if info.UserSetting.AcceptUnsetRatioModel {
				acceptUnsetRatio = true
			}
			if !acceptUnsetRatio {
				return hosttypes.PriceData{}, modelPriceNotConfiguredError(c, matchName, info.UserId)
			}
		}
		completionRatio = ratio_setting.GetCompletionRatio(billingModelName)
		cacheRatio, _ = ratio_setting.GetCacheRatio(billingModelName)
		cacheCreationRatio, _ = ratio_setting.GetCreateCacheRatio(billingModelName)
		cacheCreationRatio5m = cacheCreationRatio
		// 固定1h和5min缓存写入价格的比例
		cacheCreationRatio1h = cacheCreationRatio * hosttypes.ClaudeCacheCreation1hMultiplier
		cacheCreationRatio12h = cacheCreationRatio * hosttypes.OpenAICacheCreation12hMultiplier
		imageRatio, _ = ratio_setting.GetImageRatio(billingModelName)
		audioRatio = ratio_setting.GetAudioRatio(billingModelName)
		audioCompletionRatio = ratio_setting.GetAudioCompletionRatio(billingModelName)
		ratio := modelRatio * groupRatioInfo.GroupRatio
		quota, err := common.QuotaFromFloatStrict(preConsumedTokens * ratio)
		if err != nil {
			return hosttypes.PriceData{}, err
		}
		preConsumedQuota = quota
		if _, image := info.Request.(*dto.ImageRequest); image {
			info.ImageQuotaBeforeGroup = preConsumedTokens * modelRatio
		}
	} else {
		if meta.ImagePriceRatio != 0 {
			modelPrice = modelPrice * meta.ImagePriceRatio
		}
		if _, image := info.Request.(*dto.ImageRequest); image {
			info.ImageQuotaBeforeGroup = modelPrice * common.QuotaPerUnit
		}
	}

	// check if free model pre-consume is disabled
	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		// if model price or ratio is 0, do not pre-consume quota
		if groupRatioInfo.GroupRatio == 0 {
			preConsumedQuota = 0
			freeModel = true
		} else if usePrice {
			if modelPrice == 0 {
				preConsumedQuota = 0
				freeModel = true
			}
		} else {
			if modelRatio == 0 {
				preConsumedQuota = 0
				freeModel = true
			}
		}
	}

	priceData := hosttypes.PriceData{
		FreeModel:             freeModel,
		ModelPrice:            modelPrice,
		ModelRatio:            modelRatio,
		CompletionRatio:       completionRatio,
		GroupRatioInfo:        groupRatioInfo,
		UsePrice:              usePrice,
		CacheRatio:            cacheRatio,
		ImageRatio:            imageRatio,
		AudioRatio:            audioRatio,
		AudioCompletionRatio:  audioCompletionRatio,
		CacheCreationRatio:    cacheCreationRatio,
		CacheCreation5mRatio:  cacheCreationRatio5m,
		CacheCreation1hRatio:  cacheCreationRatio1h,
		CacheCreation12hRatio: cacheCreationRatio12h,
		QuotaToPreConsume:     preConsumedQuota,
	}
	if usePrice {
		for name, ratio := range meta.BillingRatios {
			priceData.AddOtherRatio(name, ratio)
		}
	}
	if request, image := info.Request.(*dto.ImageRequest); image {
		count, err := request.ImageCount(false)
		if err != nil {
			return hosttypes.PriceData{}, err
		}
		if usePrice {
			priceData.AddOtherRatio("n", float64(count))
		}
		if !usePrice {
			quota, err := common.QuotaFromFloatStrict(priceData.ApplyOtherRatiosToFloat(info.ImageQuotaBeforeGroup * groupRatioInfo.GroupRatio))
			if err != nil {
				return hosttypes.PriceData{}, err
			}
			priceData.QuotaToPreConsume = quota
		}
	}
	if usePrice {
		quotaToPreConsume := priceData.ApplyOtherRatiosToFloat(modelPrice * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
		quota, err := common.QuotaFromFloatStrict(quotaToPreConsume)
		if err != nil {
			return hosttypes.PriceData{}, err
		}
		priceData.QuotaToPreConsume = quota
	}

	if common.DebugEnabled {
		logger.LogDebug(c, "model_price_helper result: %s", priceData.ToSetting())
	}
	info.PriceData = priceData
	return priceData, nil
}

// ModelPriceHelperPerCall 按次/按量计费的 PriceHelper (MJ、Task)
func ModelPriceHelperPerCall(c *gin.Context, info *relaycommon.RelayInfo) (hosttypes.PriceData, error) {
	groupRatioInfo := HandleGroupRatio(c, info)

	modelPrice, success := ratio_setting.GetModelPrice(info.OriginModelName, true)
	usePrice := success
	var modelRatio float64

	if !success {
		defaultPrice, ok := ratio_setting.GetDefaultModelPriceMap()[info.OriginModelName]
		if ok {
			modelPrice = defaultPrice
			usePrice = true
		} else {
			var ratioSuccess bool
			var matchName string
			modelRatio, ratioSuccess, matchName = ratio_setting.GetModelRatio(info.OriginModelName)
			acceptUnsetRatio := false
			if info.UserSetting.AcceptUnsetRatioModel {
				acceptUnsetRatio = true
			}
			if !ratioSuccess && !acceptUnsetRatio {
				return hosttypes.PriceData{}, modelPriceNotConfiguredError(c, matchName, info.UserId)
			}
		}
	}

	var quota int
	freeModel := false

	if usePrice {
		var err error
		quota, err = common.QuotaFromFloatStrict(modelPrice * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
		if err != nil {
			return hosttypes.PriceData{}, err
		}
		if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
			if groupRatioInfo.GroupRatio == 0 || modelPrice == 0 {
				quota = 0
				freeModel = true
			}
		}
	} else {
		// 按量计费：以模型倍率的一半作为预扣额度
		var err error
		quota, err = common.QuotaFromFloatStrict(modelRatio / 2 * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
		if err != nil {
			return hosttypes.PriceData{}, err
		}
		modelPrice = -1
		if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
			if groupRatioInfo.GroupRatio == 0 || modelRatio == 0 {
				quota = 0
				freeModel = true
			}
		}
	}

	priceData := hosttypes.PriceData{
		FreeModel:      freeModel,
		ModelPrice:     modelPrice,
		ModelRatio:     modelRatio,
		UsePrice:       usePrice,
		Quota:          quota,
		GroupRatioInfo: groupRatioInfo,
	}
	return priceData, nil
}

func modelHasDirectBillingConfig(modelName string) bool {
	if _, ok := ratio_setting.GetModelPrice(modelName, false); ok {
		return true
	}
	if ratio_setting.HasConfiguredModelRatio(modelName) {
		return true
	}
	if billing_setting.GetBillingMode(modelName) != billing_setting.BillingModeTieredExpr {
		return false
	}
	expr, ok := billing_setting.GetBillingExpr(modelName)
	return ok && strings.TrimSpace(expr) != ""
}

func HasModelBillingConfig(modelName string) bool {
	if modelHasDirectBillingConfig(modelName) || modelHasPluginBillingConfig(modelName) {
		return true
	}
	billingName := resolveBillingModelName(modelName)
	return billingName != "" && billingName != modelName &&
		(modelHasDirectBillingConfig(billingName) || modelHasPluginBillingConfig(billingName))
}

func modelHasPluginBillingConfig(modelName string) bool {
	if modelName == "" {
		return false
	}
	for key, expr := range billing_setting.GetPluginBillingExprCopy() {
		_, model, ok := billing_setting.SplitPluginBillingExprKey(key)
		if ok && jsplugin.ASCIIFold(model) == jsplugin.ASCIIFold(modelName) && strings.TrimSpace(expr) != "" {
			return true
		}
	}
	return false
}

// HasPriceOrRatioEntry reports whether name has a configured price, ratio, or
// tiered billing-mode entry after a single wildcard normalization. Self-use
// fallback does not count as a configured ratio.
func HasPriceOrRatioEntry(name string) bool {
	formatted := ratio_setting.FormatMatchingModelName(name)
	if _, ok := ratio_setting.GetModelPrice(formatted, false); ok {
		return true
	}
	if ratio_setting.HasConfiguredModelRatio(formatted) {
		return true
	}
	return billing_setting.GetBillingMode(formatted) == billing_setting.BillingModeTieredExpr
}

func resolveBillingModelName(origin string) string {
	var candidates []string
	if !reasoning.ParseModelModifiers(origin).HasModifiers() {
		candidates = append(candidates, origin)
	}
	candidates = append(candidates, hostreasoning.CanonicalBillingModelNames(origin)...)
	base := hostreasoning.BaseModelName(origin)
	// DeepSeek thinking tails (-none/-low/-max) bill at the base model's price,
	// with or without @ modifiers after them.
	if deepSeekBase, _, _, ok := reasoning.ParseDeepSeekV4ThinkingSuffix(base); ok && !model_setting.ShouldPreserveThinkingSuffix(base) {
		candidates = append(candidates, deepSeekBase)
	}
	// Bare SparkDesk is the Xunfei adaptor default and maps to Lite v1.1.
	if origin == "SparkDesk" || base == "SparkDesk" {
		candidates = append(candidates, "SparkDesk-v1.1")
	}
	candidates = append(candidates, base)

	seen := make(map[string]struct{}, len(candidates))
	matched := ""
	for _, name := range candidates {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if HasPriceOrRatioEntry(name) {
			matched = name
			break
		}
	}
	if matched == "" {
		matched = base
	}
	return matched
}

func modelPriceHelperTiered(c *gin.Context, info *relaycommon.RelayInfo, billingModelName string, promptTokens int, groupRatioInfo hosttypes.GroupRatioInfo) (hosttypes.PriceData, error) {
	exprStr, ok := billing_setting.GetBillingExpr(billingModelName)
	if !ok {
		return hosttypes.PriceData{}, fmt.Errorf("model %s is configured as tiered_expr but has no billing expression", billingModelName)
	}
	exprHash := billingexpr.ExprHashString(exprStr)
	usedVars := billingexpr.UsedVarsByHash(exprStr, exprHash)
	if usedVars["u"] {
		return hosttypes.PriceData{}, errors.New(i18n.T(c, i18n.MsgRelayTaskUsagePriceUnsupported, map[string]any{"Model": billingModelName}))
	}
	fixedPricing := billingexpr.UsesFixedPricingByHash(exprStr, exprHash)
	value, _ := c.Get(jsplugin.ContextKeyRelayEndpoint)
	if endpoint, ok := value.(jsplugin.PinnedEndpoint); ok && !fixedPricing {
		for _, candidate := range endpoint.Candidates {
			pluginKey := candidate.Plugin.Meta.Key
			if _, overridden := billing_setting.GetPluginBillingExpr(pluginKey, endpoint.Model); overridden {
				continue
			}
			if _, overridden := billing_setting.GetPluginBillingExpr(pluginKey, endpoint.MappedModel); endpoint.MappedModel != "" && overridden {
				continue
			}
			taskBillingModel := endpoint.Model
			if billing_setting.GetBillingMode(taskBillingModel) != billing_setting.BillingModeTieredExpr {
				taskBillingModel = endpoint.MappedModel
			}
			// Task expressions return USD; ordinary expressions return USD *
			// 1M. Even a constant without u() cannot safely serve both contracts.
			if taskBillingModel == billingModelName {
				return hosttypes.PriceData{}, errors.New(i18n.T(c, i18n.MsgRelaySharedTaskPriceNeedsOverride, map[string]any{"Model": billingModelName, "Plugin": pluginKey}))
			}
		}
	}
	if info.RelayFormat == types.RelayFormatOpenAIRealtime && fixedPricing {
		return hosttypes.PriceData{}, fmt.Errorf("fixed pricing is not supported for Realtime requests")
	}

	preConsumeMultiplier, err := operation_setting.InputPreConsumeMultiplier()
	if err != nil {
		return hosttypes.PriceData{}, err
	}

	requestInput, err := ResolveIncomingBillingExprRequestInput(c, info, usedVars["param"])
	if err != nil {
		return hosttypes.PriceData{}, err
	}
	if usedVars["image_count"] {
		requestInput, err = ResolveImageBillingRequestInput(c, info, requestInput)
		if err != nil {
			return hosttypes.PriceData{}, err
		}
	}

	rawCost, trace, err := billingexpr.RunExprByHashWithRequest(exprStr, exprHash, billingexpr.TokenParams{
		P:   float64(promptTokens),
		C:   0,
		Len: float64(promptTokens),
	}, requestInput)
	if err != nil {
		return hosttypes.PriceData{}, fmt.Errorf("model %s tiered expr run failed: %w", billingModelName, err)
	}

	// Expression coefficients are $/1M tokens prices; convert to quota the same way per-call billing does.
	quotaBeforeGroup := rawCost / 1_000_000 * common.QuotaPerUnit
	// Scale the reservation, preserving the expression's context-length tier
	// and leaving actual settlement and fixed request prices unchanged.
	if trace.BillingUnit != billingexpr.BillingUnitRequest {
		quotaBeforeGroup *= preConsumeMultiplier
	}
	preConsumedQuota, err := billingexpr.QuotaRoundStrict(quotaBeforeGroup * groupRatioInfo.GroupRatio)
	if err != nil {
		return hosttypes.PriceData{}, err
	}

	freeModel := false
	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		if groupRatioInfo.GroupRatio == 0 {
			preConsumedQuota = 0
			freeModel = true
		}
	}

	snapshot := &billingexpr.BillingSnapshot{
		EstimatedImageCount:       trace.ImageCount,
		BillingMode:               billing_setting.BillingModeTieredExpr,
		ModelName:                 billingModelName,
		ExprString:                exprStr,
		ExprHash:                  exprHash,
		GroupRatio:                groupRatioInfo.GroupRatio,
		EstimatedPromptTokens:     promptTokens,
		EstimatedCompletionTokens: 0,
		PreConsumeMultiplier:      preConsumeMultiplier,
		EstimatedQuotaBeforeGroup: quotaBeforeGroup,
		EstimatedQuotaAfterGroup:  preConsumedQuota,
		EstimatedTier:             trace.MatchedTier,
		EstimatedBillingUnit:      trace.BillingUnit,
		EstimatedFixedPrice:       trace.FixedPrice,
		QuotaPerUnit:              common.QuotaPerUnit,
		ExprVersion:               billingexpr.ExprVersion(exprStr),
	}
	info.TieredBillingSnapshot = snapshot
	info.BillingRequestInput = &requestInput

	priceData := hosttypes.PriceData{
		FreeModel:         freeModel,
		GroupRatioInfo:    groupRatioInfo,
		QuotaToPreConsume: preConsumedQuota,
	}

	logger.LogDebug(c, "model_price_helper_tiered result: model=%s preConsume=%d quotaBeforeGroup=%.2f groupRatio=%.2f tier=%s", billingModelName, preConsumedQuota, quotaBeforeGroup, groupRatioInfo.GroupRatio, trace.MatchedTier)

	info.PriceData = priceData
	return priceData, nil
}

// ReserveCappedSubscriptionCompletion holds the quota a capped subscription
// would owe if this request completed up to its already-validated max tokens.
// Remaining quota below that hold rejects the request before it is sent, and
// refunds a pre-consume that was already posted. Wallet funding is unchanged.
func ReserveCappedSubscriptionCompletion(c *gin.Context, info *relaycommon.RelayInfo, promptTokens, maxCompletionTokens int) *types.NewAPIError {
	if info == nil || info.Billing == nil || maxCompletionTokens <= 0 {
		return nil
	}
	if info.BillingSource != "subscription" || info.SubscriptionAmountTotal <= 0 {
		return nil
	}
	target, err := possibleCompletionQuota(info, promptTokens, maxCompletionTokens)
	if err != nil {
		info.Billing.Refund(c)
		return types.NewErrorWithStatusCode(err, types.ErrorCodeModelPriceError, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if target <= info.Billing.GetPreConsumedQuota() {
		return nil
	}
	if err = info.Billing.Reserve(target); err != nil {
		info.Billing.Refund(c)
		var apiErr *types.NewAPIError
		if errors.As(err, &apiErr) {
			return apiErr
		}
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	return nil
}

// PossibleCompletionQuota returns the full quota hold (prompt + max completion)
// for a capped subscription without mutating the request or billing session.
func PossibleCompletionQuota(info *relaycommon.RelayInfo, promptTokens, maxCompletionTokens int) (int, error) {
	return possibleCompletionQuota(info, promptTokens, maxCompletionTokens)
}

func possibleCompletionQuota(info *relaycommon.RelayInfo, promptTokens, maxCompletionTokens int) (int, error) {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if maxCompletionTokens < 0 {
		maxCompletionTokens = 0
	}
	if snap := info.TieredBillingSnapshot; snap != nil {
		requestInput := billingexpr.RequestInput{}
		if info.BillingRequestInput != nil {
			requestInput = *info.BillingRequestInput
		}
		params := billingexpr.TokenParams{
			P:   float64(promptTokens),
			C:   float64(maxCompletionTokens),
			Len: float64(promptTokens),
		}
		// Premium variables price a slice of the prompt or completion. The
		// same tokens stay in p or c unless the request shows that class, so
		// an expression of p + c is not charged twice.
		seen := billingRequestPremiumTokens(info)
		used := billingexpr.UsedVarsByHash(snap.ExprString, snap.ExprHash)
		if used != nil {
			promptLeft := params.P
			completionLeft := params.C
			if used["cr"] {
				params.CR = takeTokenCount(&promptLeft, seen.cacheRead)
			}
			if used["cc"] {
				params.CC = takeTokenCount(&promptLeft, seen.cacheWrite)
			}
			if used["cc1h"] {
				params.CC1h = takeTokenCount(&promptLeft, seen.cacheWrite1h)
			}
			if used["cc12h"] {
				params.CC12h = takeTokenCount(&promptLeft, seen.cacheWrite12h)
			}
			if used["img"] {
				params.Img = takeTokenCount(&promptLeft, seen.imageIn)
			}
			if used["img_cr"] {
				params.ImgCR = takeTokenCount(&promptLeft, seen.imageCache)
			}
			if used["ai"] {
				params.AI = takeTokenCount(&promptLeft, seen.audioIn)
			}
			if used["p"] {
				params.P = promptLeft
			} else if promptLeft == params.P {
				switch solePremiumVar(used, []string{"cr", "cc", "cc1h", "cc12h", "img", "img_cr", "ai"}) {
				case "cr":
					params.CR = promptLeft
				case "cc":
					params.CC = promptLeft
				case "cc1h":
					params.CC1h = promptLeft
				case "cc12h":
					params.CC12h = promptLeft
				case "img":
					params.Img = promptLeft
				case "img_cr":
					params.ImgCR = promptLeft
				case "ai":
					params.AI = promptLeft
				}
			}
			if used["img_o"] {
				params.ImgO = takeTokenCount(&completionLeft, seen.imageOut)
			}
			if used["ao"] {
				params.AO = takeTokenCount(&completionLeft, seen.audioOut)
			}
			if used["c"] {
				params.C = completionLeft
			} else if completionLeft == params.C {
				switch solePremiumVar(used, []string{"img_o", "ao"}) {
				case "img_o":
					params.ImgO = completionLeft
				case "ao":
					params.AO = completionLeft
				}
			}
		}
		alternatives := []billingexpr.TokenParams(nil)
		if !separatesInputTokens(seen) && params.P > 0 {
			alternatives = cacheWriteUpperBounds(params, used)
			alternatives = append(alternatives, unpricedLongCacheBounds(info, params, used)...)
		}
		alternatives = append(alternatives, unpricedMediaBounds(params, used, seen)...)
		return maxTieredCompletionQuota(snap, params, requestInput, alternatives)
	}
	price := info.PriceData
	if price.UsePrice {
		return price.QuotaToPreConsume, nil
	}
	// Ordinary prompt is reserved at 1 and completion at CompletionRatio.
	// When the request does not split cache-write tokens, the prompt is
	// reserved at the highest cache-write ratio above 1 so a later cache-write
	// settlement cannot exceed the hold.
	seen := billingRequestPremiumTokens(info)
	prompt := reservedPromptAmount(price, promptTokens, seen, geminiInputAudioReserveFactor(info, price))
	completion := reservedCompletionAmount(price, maxCompletionTokens, seen)
	ratio := decimal.NewFromFloat(price.ModelRatio).Mul(decimal.NewFromFloat(price.GroupRatioInfo.GroupRatio))
	amount := price.ApplyOtherRatiosToDecimal(prompt.Add(completion).Mul(ratio))
	if !ratio.IsZero() && amount.LessThanOrEqual(decimal.Zero) && (promptTokens > 0 || maxCompletionTokens > 0) {
		amount = decimal.NewFromInt(1)
	}
	return common.QuotaFromDecimalStrict(amount)
}

// premiumTokenCounts are cache, image, and audio tokens a billing request
// already exposes. PriceData only carries ratios, so a missing count stays 0
// and that class is reserved as ordinary text.
type premiumTokenCounts struct {
	cacheRead     float64
	cacheWrite    float64
	cacheWrite1h  float64
	cacheWrite12h float64
	imageIn       float64
	imageCache    float64
	imageOut      float64
	audioIn       float64
	audioOut      float64
}

func billingRequestPremiumTokens(info *relaycommon.RelayInfo) premiumTokenCounts {
	if info == nil || info.BillingRequestInput == nil {
		return premiumTokenCounts{}
	}
	usage := info.BillingRequestInput.Usage
	return premiumTokenCounts{
		cacheRead:     usageFloat(usage, "cr", "cached_tokens", "cache_tokens"),
		cacheWrite:    usageFloat(usage, "cc", "cache_creation_tokens", "cache_creation_input_tokens"),
		cacheWrite1h:  usageFloat(usage, "cc1h", "cache_creation_tokens_1h"),
		cacheWrite12h: usageFloat(usage, "cc12h", "cache_creation_tokens_12h"),
		imageIn:       usageFloat(usage, "img", "image_tokens"),
		imageCache:    usageFloat(usage, "img_cr", "image_cache_tokens"),
		imageOut:      usageFloat(usage, "img_o", "image_output_tokens"),
		audioIn:       usageFloat(usage, "ai", "audio_tokens", "audio_input_tokens"),
		audioOut:      usageFloat(usage, "ao", "audio_output_tokens"),
	}
}

func usageFloat(usage map[string]any, keys ...string) float64 {
	for _, key := range keys {
		switch n := usage[key].(type) {
		case float64:
			if n > 0 {
				return n
			}
		case int:
			if n > 0 {
				return float64(n)
			}
		case int64:
			if n > 0 {
				return float64(n)
			}
		}
	}
	return 0
}

func takeTokenCount(remaining *float64, count float64) float64 {
	if remaining == nil || count <= 0 || *remaining <= 0 {
		return 0
	}
	if count > *remaining {
		count = *remaining
	}
	*remaining -= count
	return count
}

func solePremiumVar(used map[string]bool, names []string) string {
	found := ""
	for _, name := range names {
		if !used[name] {
			continue
		}
		if found != "" {
			return ""
		}
		found = name
	}
	return found
}

func maxTieredCompletionQuota(snap *billingexpr.BillingSnapshot, base billingexpr.TokenParams, requestInput billingexpr.RequestInput, alternatives []billingexpr.TokenParams) (int, error) {
	best := -1
	for _, params := range append([]billingexpr.TokenParams{base}, alternatives...) {
		result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, params, requestInput)
		if err != nil {
			return 0, err
		}
		if result.Clamp != nil {
			return 0, result.Clamp
		}
		if result.ActualQuotaAfterGroup > best {
			best = result.ActualQuotaAfterGroup
		}
	}
	if best < 0 {
		return 0, nil
	}
	return best, nil
}

// cacheWriteUpperBounds prices the unsplit prompt as each cache-write variable
// the expression uses. The reservation keeps the highest, so a later cache-write
// settlement cannot exceed the hold.
func cacheWriteUpperBounds(base billingexpr.TokenParams, used map[string]bool) []billingexpr.TokenParams {
	if used == nil || base.P <= 0 {
		return nil
	}
	prompt := base.P
	var bounds []billingexpr.TokenParams
	for _, name := range []string{"cc", "cc1h", "cc12h"} {
		if !used[name] {
			continue
		}
		alt := base
		alt.P = 0
		alt.CC = 0
		alt.CC1h = 0
		alt.CC12h = 0
		switch name {
		case "cc":
			alt.CC = prompt
		case "cc1h":
			alt.CC1h = prompt
		case "cc12h":
			alt.CC12h = prompt
		}
		bounds = append(bounds, alt)
	}
	return bounds
}

// unpricedLongCacheBounds covers cache writes that settlement folds into p or
// cc at a duration multiple when the expression does not name that duration.
// OpenAI 12-hour writes double; Claude 1-hour writes use 6/3.75.
func unpricedLongCacheBounds(info *relaycommon.RelayInfo, base billingexpr.TokenParams, used map[string]bool) []billingexpr.TokenParams {
	if base.P <= 0 {
		return nil
	}
	prompt := base.P
	var factor float64
	priced := false
	if info != nil && info.RelayFormat == types.RelayFormatClaude {
		priced = used != nil && used["cc1h"]
		factor = hosttypes.ClaudeCacheCreation1hMultiplier
	} else {
		priced = used != nil && used["cc12h"]
		factor = hosttypes.OpenAICacheCreation12hMultiplier
	}
	if priced || factor <= 1 {
		return nil
	}
	alt := base
	if used != nil && used["cc"] {
		alt.P = 0
		alt.CC = prompt * factor
		alt.CC1h = 0
		alt.CC12h = 0
	} else {
		alt.P = prompt * factor
	}
	return []billingexpr.TokenParams{alt}
}

// unpricedMediaBounds prices an unseen prompt or completion as each audio or
// image variable the expression names. Settlement can move those tokens out of
// p/c onto a higher coefficient, so the reservation keeps the highest result.
func unpricedMediaBounds(base billingexpr.TokenParams, used map[string]bool, seen premiumTokenCounts) []billingexpr.TokenParams {
	if used == nil {
		return nil
	}
	var bounds []billingexpr.TokenParams
	if base.P > 0 && seen.audioIn <= 0 && used["ai"] {
		alt := base
		alt.P = 0
		alt.AI = base.P
		alt.Img = 0
		bounds = append(bounds, alt)
	}
	if base.P > 0 && seen.imageIn <= 0 && used["img"] {
		alt := base
		alt.P = 0
		alt.AI = 0
		alt.Img = base.P
		bounds = append(bounds, alt)
	}
	if base.C > 0 && seen.audioOut <= 0 && used["ao"] {
		alt := base
		alt.C = 0
		alt.AO = base.C
		alt.ImgO = 0
		bounds = append(bounds, alt)
	}
	if base.C > 0 && seen.imageOut <= 0 && used["img_o"] {
		alt := base
		alt.C = 0
		alt.AO = 0
		alt.ImgO = base.C
		bounds = append(bounds, alt)
	}
	return bounds
}

func separatesInputTokens(seen premiumTokenCounts) bool {
	return seen.cacheWrite > 0 || seen.cacheWrite1h > 0 || seen.cacheWrite12h > 0 || seen.imageIn > 0 || seen.audioIn > 0
}

func reservedPromptAmount(price hosttypes.PriceData, promptTokens int, seen premiumTokenCounts, extraFactor float64) decimal.Decimal {
	if !separatesInputTokens(seen) {
		// No split is visible yet. Reserve the prompt at the highest cache-write
		// ratio, audio input ratio, or Gemini audio price the settlement can
		// apply, so a capped subscription cannot be settled past the hold.
		factor := 1.0
		for _, ratio := range []float64{
			price.CacheCreationRatio,
			price.CacheCreation5mRatio,
			price.CacheCreation1hRatio,
			price.CacheCreation12hRatio,
			price.AudioRatio,
			extraFactor,
		} {
			if ratio > factor {
				factor = ratio
			}
		}
		return decimal.NewFromInt(int64(promptTokens)).Mul(decimal.NewFromFloat(factor))
	}

	write := seen.cacheWrite
	write1h := seen.cacheWrite1h
	write12h := seen.cacheWrite12h
	if write > 0 {
		extra := write1h + write12h
		if extra > 0 && write >= extra {
			write -= extra
		} else if extra > 0 {
			write = 0
		}
	}
	writeRatio := price.CacheCreationRatio
	if price.CacheCreation5mRatio > writeRatio {
		writeRatio = price.CacheCreation5mRatio
	}

	remaining := float64(promptTokens)
	amount := decimal.Zero
	for _, part := range []struct {
		tokens float64
		ratio  float64
	}{
		{write12h, price.CacheCreation12hRatio},
		{write1h, price.CacheCreation1hRatio},
		{write, writeRatio},
		{seen.imageIn, price.ImageRatio},
		{seen.audioIn, price.AudioRatio},
	} {
		tokens := part.tokens
		if tokens <= 0 || remaining <= 0 {
			continue
		}
		if tokens > remaining {
			tokens = remaining
		}
		remaining -= tokens
		ratio := part.ratio
		if ratio <= 0 {
			ratio = 1
		}
		amount = amount.Add(decimal.NewFromFloat(tokens).Mul(decimal.NewFromFloat(ratio)))
	}
	if remaining > 0 {
		amount = amount.Add(decimal.NewFromFloat(remaining))
	}
	return amount
}

func reservedCompletionAmount(price hosttypes.PriceData, maxCompletionTokens int, seen premiumTokenCounts) decimal.Decimal {
	completion := decimal.NewFromInt(int64(maxCompletionTokens))
	textRatio := price.CompletionRatio
	audioUnit := audioCompletionUnit(price)
	if seen.audioOut <= 0 {
		ratio := textRatio
		if audioUnit > ratio {
			ratio = audioUnit
		}
		return completion.Mul(decimal.NewFromFloat(ratio))
	}
	audioOut := seen.audioOut
	if audioOut > float64(maxCompletionTokens) {
		audioOut = float64(maxCompletionTokens)
	}
	textOut := float64(maxCompletionTokens) - audioOut
	audioRatio := audioUnit
	if audioRatio <= 0 {
		audioRatio = price.AudioCompletionRatio
	}
	return decimal.NewFromFloat(textOut).Mul(decimal.NewFromFloat(textRatio)).
		Add(decimal.NewFromFloat(audioOut).Mul(decimal.NewFromFloat(audioRatio)))
}

// audioCompletionUnit is the settlement multiplier for audio output tokens.
// Models without an audio price keep the default ratios of 1, which must not
// raise a cheaper text completion hold.
func audioCompletionUnit(price hosttypes.PriceData) float64 {
	if price.AudioRatio <= 1 && price.AudioCompletionRatio <= 1 {
		return 0
	}
	audioRatio := price.AudioRatio
	if audioRatio <= 0 {
		audioRatio = 1
	}
	audioCompletion := price.AudioCompletionRatio
	if audioCompletion <= 0 {
		audioCompletion = 1
	}
	return audioRatio * audioCompletion
}

// geminiInputAudioReserveFactor is the prompt multiplier that covers Gemini's
// separate per-token audio price. Text settlement removes those tokens from
// the model-ratio base and charges AudioPrice / 1e6 * QuotaPerUnit instead.
func geminiInputAudioReserveFactor(info *relaycommon.RelayInfo, price hosttypes.PriceData) float64 {
	if info == nil || price.UsePrice || price.ModelRatio <= 0 {
		return 0
	}
	modelName := info.GetBillingModelName()
	if modelName == "" {
		return 0
	}
	audioPrice := operation_setting.GetGeminiInputAudioPricePerMillionTokens(modelName)
	if audioPrice <= 0 {
		return 0
	}
	factor, _ := decimal.NewFromFloat(audioPrice).
		Div(decimal.NewFromInt(1_000_000)).
		Mul(decimal.NewFromFloat(common.QuotaPerUnit)).
		Div(decimal.NewFromFloat(price.ModelRatio)).
		Float64()
	if factor <= 1 {
		return 0
	}
	return factor
}
