package service

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// TieredResultWrapper wraps billingexpr.TieredResult for use at the service layer.
type TieredResultWrapper = billingexpr.TieredResult

// BuildTieredTokenParams constructs billingexpr.TokenParams from a dto.Usage,
// normalizing P and C so they mean "tokens not separately priced by the
// expression". Sub-categories (cache, image, audio) are only subtracted
// when the expression references them via their own variable.
//
// GPT-format APIs report prompt_tokens / completion_tokens as totals that
// include all sub-categories (cache, image, audio). Claude-format APIs
// report them as text-only. This function normalizes to text-only when
// sub-categories are separately priced.
//
// A long-lived cache write (Claude 1h, OpenAI 12h) without its own price
// costs a fixed multiple of the short write price: it is billed in cc, or in
// p when cc has no price either.
func BuildTieredTokenParams(usage *dto.Usage, isClaudeUsageSemantic bool, usedVars map[string]bool) billingexpr.TokenParams {
	p := max(float64(usage.PromptTokens), 0)
	c := max(float64(usage.CompletionTokens), 0)
	cr := max(float64(usage.PromptTokensDetails.CachedTokens), 0)
	cc := max(float64(usage.PromptTokensDetails.CacheCreationTokensTotal()), 0)
	cc1h := float64(0)
	cc12h := float64(0)

	if usage.UsageSemantic == "anthropic" || usage.ClaudeCacheCreation5mTokens > 0 || usage.ClaudeCacheCreation1hTokens > 0 {
		// Upstreams may report the cache-write total without a full 5m/1h
		// split; the unlabelled remainder is billed as 5m writes.
		split5m, split1h := relayconvert.NormalizeCacheCreationSplit(
			max(usage.PromptTokensDetails.CacheCreationTokensTotal(), 0),
			max(usage.ClaudeCacheCreation5mTokens, 0),
			max(usage.ClaudeCacheCreation1hTokens, 0),
		)
		cc = max(float64(split5m), 0)
		cc1h = max(float64(split1h), 0)
	}

	img := max(float64(usage.PromptTokensDetails.ImageTokens), 0)
	imgCR := float64(0)
	if usedVars["img_cr"] && !isClaudeUsageSemantic {
		details := usage.PromptTokensDetails.CachedTokensDetails
		if details != nil && details.ImageTokens != nil {
			cachedImage := *details.ImageTokens
			cached := usage.PromptTokensDetails.CachedTokens
			image := usage.PromptTokensDetails.ImageTokens
			valid := cachedImage >= 0 && cached >= cachedImage && image >= cachedImage &&
				cached <= usage.PromptTokens && image <= usage.PromptTokens-(cached-cachedImage)
			if valid {
				remaining := cached - cachedImage
				for _, count := range []*int{details.TextTokens, details.AudioTokens} {
					if count == nil {
						continue
					}
					if *count < 0 || *count > remaining {
						valid = false
						break
					}
					remaining -= *count
				}
			}
			if valid {
				imgCR = float64(cachedImage)
				cr -= imgCR
				img -= imgCR
			} else {
				common.SysError(common.LogText("invalid image cache token breakdown; using aggregate cache billing"))
			}
		}
	}
	ai := max(float64(usage.PromptTokensDetails.AudioTokens), 0)
	imgO := max(float64(usage.CompletionTokenDetails.ImageTokens), 0)
	ao := max(float64(usage.CompletionTokenDetails.AudioTokens), 0)

	// len = total input context length for tier condition evaluation.
	// Non-Claude: prompt_tokens already includes everything.
	// Claude: input_tokens is text-only, so add cache read + cache creation.
	inputLen := p
	if isClaudeUsageSemantic {
		inputLen = p + cr + cc + cc1h
	}

	if isClaudeUsageSemantic {
		// Anthropic input excludes cache reads and writes. When they have no
		// separate price, merge those tokens into the input category instead.
		if !usedVars["cr"] {
			p += cr
		}
		if !usedVars["cc1h"] {
			cc += cc1h * hosttypes.ClaudeCacheCreation1hMultiplier
			cc1h = 0
		}
		if !usedVars["cc"] {
			p += cc
			cc = 0
		}
	} else {
		if usedVars["cr"] {
			p -= cr
		}
		// prompt_tokens counts every cache write once. Long-lived writes (1h/12h)
		// without their own price join cc at their multiplier; ccTokens keeps the
		// real count that cc takes out of p, and an unpriced cc leaves p the extra.
		cc12h = max(float64(usage.PromptTokensDetails.CacheWrite12hTokens()), 0)
		if cc >= cc12h {
			cc -= cc12h
		} else {
			cc12h = cc
			cc = 0
		}
		ccTokens := cc
		if usedVars["cc1h"] {
			p -= cc1h
		} else {
			ccTokens += cc1h
			cc += cc1h * hosttypes.ClaudeCacheCreation1hMultiplier
			cc1h = 0
		}
		if usedVars["cc12h"] {
			p -= cc12h
		} else {
			ccTokens += cc12h
			cc += cc12h * hosttypes.OpenAICacheCreation12hMultiplier
			cc12h = 0
		}
		if usedVars["cc"] {
			p -= ccTokens
		} else {
			p += cc - ccTokens
			cc = 0
		}
		if usedVars["img"] {
			p -= img
		}
		if usedVars["img_cr"] {
			p -= imgCR
		}
		if usedVars["ai"] {
			p -= ai
		}
		if usedVars["img_o"] {
			c -= imgO
		}
		if usedVars["ao"] {
			c -= ao
		}
	}

	// OpenAI cache-write usage reports unadjusted prefix counts, so cr + cc can
	// exceed the prompt and drive the remainder negative. Clamp every category at zero.
	p = max(p, 0)
	c = max(c, 0)
	cr = max(cr, 0)
	cc = max(cc, 0)
	cc1h = max(cc1h, 0)
	cc12h = max(cc12h, 0)
	img = max(img, 0)
	imgCR = max(imgCR, 0)
	ai = max(ai, 0)
	imgO = max(imgO, 0)
	ao = max(ao, 0)

	return billingexpr.TokenParams{
		P:     p,
		C:     c,
		Len:   inputLen,
		CR:    cr,
		CC:    cc,
		CC1h:  cc1h,
		CC12h: cc12h,
		Img:   img,
		ImgCR: imgCR,
		ImgO:  imgO,
		AI:    ai,
		AO:    ao,
	}
}

// realtimeTieredTokenParams prices realtime usage with the same rule as text:
// audio stays inside p/c unless the expression prices ai/ao on its own.
// A detail count larger than the aggregate is folded in first, so an
// audio-only report with input_tokens == 0 is not settled as zero.
func realtimeTieredTokenParams(usage *dto.RealtimeUsage, usedVars map[string]bool) billingexpr.TokenParams {
	if usage == nil {
		return billingexpr.TokenParams{}
	}
	fullIn := usage.InputTokens
	if detail := usage.InputTokenDetails.TextTokens + usage.InputTokenDetails.AudioTokens + usage.InputTokenDetails.ImageTokens; detail > fullIn {
		fullIn = detail
	}
	fullOut := usage.OutputTokens
	if detail := usage.OutputTokenDetails.TextTokens + usage.OutputTokenDetails.AudioTokens + usage.OutputTokenDetails.ImageTokens; detail > fullOut {
		fullOut = detail
	}
	mapped := &dto.Usage{
		PromptTokens:           fullIn,
		CompletionTokens:       fullOut,
		PromptTokensDetails:    usage.InputTokenDetails.Clone(),
		CompletionTokenDetails: usage.OutputTokenDetails,
	}
	return BuildTieredTokenParams(mapped, false, usedVars)
}

func refreshTieredBillingGroup(relayInfo *relaycommon.RelayInfo) (*billingexpr.BillingSnapshot, error) {
	if relayInfo == nil {
		return nil, nil
	}
	snap := relayInfo.TieredBillingSnapshot
	if snap == nil || snap.BillingMode != "tiered_expr" {
		return nil, nil
	}

	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	if snap.GroupRatio == groupRatio {
		return snap, nil
	}

	estimatedQuotaAfterGroup := snap.EstimatedQuotaBeforeGroup * groupRatio
	estimatedQuota, err := billingexpr.QuotaRoundStrict(estimatedQuotaAfterGroup)
	if err != nil {
		return nil, err
	}
	snap.GroupRatio = groupRatio
	snap.EstimatedQuotaAfterGroup = estimatedQuota
	return snap, nil
}

// PrepareTieredBillingForSelectedGroup refreshes routing-dependent billing
// state before an upstream attempt. An existing session reserves any higher
// estimate before sending. If the initial group was free and skipped
// pre-consume, switching to a paid group creates the session at that point.
func PrepareTieredBillingForSelectedGroup(c *gin.Context, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	return PrepareTieredBillingForSelectedGroupWithCappedPolicy(c, relayInfo, nil)
}

// PrepareTieredBillingForSelectedGroupWithCappedPolicy mirrors
// PrepareTieredBillingForSelectedGroup and invokes policyFn (after refreshing
// the selected group's ratio and target quota) when starting a billing session
// after a free initial group.
func PrepareTieredBillingForSelectedGroupWithCappedPolicy(c *gin.Context, relayInfo *relaycommon.RelayInfo, policyFn func() CappedSubscriptionPolicy) *types.NewAPIError {
	if relayInfo == nil || (c != nil && HasMaaSAdmittedOperation(c)) {
		return nil
	}
	snap, err := refreshTieredBillingGroup(relayInfo)
	if err != nil {
		return types.NewErrorWithStatusCode(
			err,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	var targetQuota int
	if snap != nil {
		if snap.GroupRatio == 0 {
			// Paid-to-free keeps FreeModel as-is: FreeModel means "pre-consume was
			// skipped", which is not true once a session exists, and settlement
			// already yields 0 for a zero group ratio.
			return nil
		}
		targetQuota = snap.EstimatedQuotaAfterGroup
		relayInfo.PriceData.QuotaToPreConsume = targetQuota
	} else {
		if _, isImage := relayInfo.Request.(*dto.ImageRequest); isImage {
			return nil
		}
		groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
		if groupRatio == 0 {
			return nil
		}
		enableFreePreConsume := operation_setting.GetQuotaSetting().EnableFreeModelPreConsume
		if relayInfo.PriceData.UsePrice {
			if relayInfo.PriceData.ModelPrice == 0 && !enableFreePreConsume {
				return nil
			}
			targetQuota, err = common.QuotaFromFloatStrict(
				relayInfo.PriceData.ApplyOtherRatiosToFloat(relayInfo.PriceData.ModelPrice * common.QuotaPerUnit * groupRatio),
			)
		} else {
			if relayInfo.PriceData.ModelRatio == 0 && !enableFreePreConsume {
				return nil
			}
			var mult float64
			mult, err = operation_setting.InputPreConsumeMultiplier()
			if err == nil {
				preConsumedTokens := float64(relayInfo.GetEstimatePromptTokens()) * mult
				targetQuota, err = common.QuotaFromFloatStrict(
					relayInfo.PriceData.ApplyOtherRatiosToFloat(preConsumedTokens * relayInfo.PriceData.ModelRatio * groupRatio),
				)
			}
		}
		if err != nil {
			return types.NewErrorWithStatusCode(
				err,
				types.ErrorCodeModelPriceError,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		relayInfo.PriceData.QuotaToPreConsume = targetQuota
	}

	// The selected group is paid; clear a FreeModel flag frozen when the
	// initial group was free so downstream state stays consistent.
	relayInfo.PriceData.FreeModel = false

	if relayInfo.Billing == nil {
		var policy CappedSubscriptionPolicy
		if policyFn != nil {
			policy = policyFn()
		}
		return PreConsumeBillingWithCappedPolicy(c, targetQuota, relayInfo, policy)
	}
	if err := relayInfo.Billing.Reserve(targetQuota); err != nil {
		var apiErr *types.NewAPIError
		if errors.As(err, &apiErr) {
			return apiErr
		}
		return types.NewErrorWithStatusCode(
			err,
			types.ErrorCodeInsufficientUserQuota,
			http.StatusForbidden,
			types.ErrOptionWithSkipRetry(),
		)
	}
	relayInfo.FinalPreConsumedQuota = relayInfo.Billing.GetPreConsumedQuota()
	return nil
}

// TryTieredSettle checks if the request uses tiered_expr billing and, if so,
// computes the actual quota using the captured BillingSnapshot. Returns:
//   - ok=true, quota, result  when tiered billing applies
//   - ok=false, 0, nil        when it doesn't (caller should fall through to existing logic)
func TryTieredSettle(relayInfo *relaycommon.RelayInfo, params billingexpr.TokenParams) (ok bool, quota int, result *billingexpr.TieredResult) {
	snap := relayInfo.TieredBillingSnapshot
	if snap == nil || snap.BillingMode != "tiered_expr" {
		return false, 0, nil
	}

	requestInput := billingexpr.RequestInput{}
	if relayInfo.BillingRequestInput != nil {
		requestInput = *relayInfo.BillingRequestInput
	}
	if relayInfo.BillingImageCount != nil {
		requestInput.ImageCount = relayInfo.BillingImageCount
	} else if snap.EstimatedImageCount != nil {
		requestInput.ImageCount = snap.EstimatedImageCount
	}

	tr, err := billingexpr.ComputeTieredQuotaWithRequest(snap, params, requestInput)
	if err != nil {
		quota = relayInfo.FinalPreConsumedQuota
		if quota <= 0 {
			quota = snap.EstimatedQuotaAfterGroup
		}
		return true, quota, nil
	}

	// Surface any single-request saturation from settlement onto RelayInfo so the
	// consume log records it under admin_info, regardless of which caller
	// (text, audio, WSS) consumes the returned quota. First non-nil wins.
	noteQuotaClamp(relayInfo, tr.Clamp)

	return true, tr.ActualQuotaAfterGroup, &tr
}

// A failed evaluation retains the reservation and its estimated billing unit.
// Successful evaluations always use the actual branch, including zero prices.
func isFixedPriceSettlement(info *relaycommon.RelayInfo, result *billingexpr.TieredResult) bool {
	if result != nil {
		return result.BillingUnit == billingexpr.BillingUnitRequest
	}
	snap := info.TieredBillingSnapshot
	return snap != nil && snap.BillingMode == "tiered_expr" && snap.EstimatedBillingUnit == billingexpr.BillingUnitRequest
}
