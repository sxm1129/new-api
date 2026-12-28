package relay

import (
	"errors"
	"math"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// PrepareRequestBilling estimates and reserves one request's charge. Transports
// provide the current request body through BodyStorage or BillingRequestInput;
// channel retries retain the resulting billing session and pricing snapshot.
func PrepareRequestBilling(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if service.HasMaaSAdmittedOperation(c) {
		if c != nil {
			if est := c.GetInt64("maas_estimated_prompt_tokens"); est > 0 {
				if est > math.MaxInt {
					est = math.MaxInt
				}
				info.SetEstimatePromptTokens(int(est))
			}
		}
		return nil
	}
	if info != nil && info.OriginModelName != "" && isChatCapabilityGuardRequest(c, info) {
		if pin, pinned, _ := service.GetChannelConstraints(c).ResolvedPin(); pinned {
			ch, err := model.ChannelForRelay(pin.ChannelId)
			if err != nil {
				logger.LogError(c, common.LogText("failed to load pinned channel %d for chat capability check: %s", pin.ChannelId, err.Error()))
				return types.NewError(errors.New(i18n.T(c, i18n.MsgDatabaseError)), types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
			}
			if !service.ChannelSupportsChatForModel(ch, info.OriginModelName) {
				return types.NewError(errors.New(i18n.T(c, i18n.MsgRelayVideoModelChatUnsupported, map[string]any{"Model": info.OriginModelName})), types.ErrorCodeInvalidRequest, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
			}
		} else if info.UsingGroup != "" {
			available, capabilityErr := service.ChatOperationAvailableForRequest(c, info.UsingGroup, info.UserGroup, info.OriginModelName)
			if capabilityErr != nil {
				logger.LogError(c, common.LogText("failed to check chat operation availability for group %s model %s: %s", info.UsingGroup, info.OriginModelName, capabilityErr.Error()))
				return types.NewError(errors.New(i18n.T(c, i18n.MsgDatabaseError)), types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
			}
			if !available {
				return types.NewError(errors.New(i18n.T(c, i18n.MsgRelayVideoModelChatUnsupported, map[string]any{"Model": info.OriginModelName})), types.ErrorCodeInvalidRequest, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
			}
		}
	}
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	if info.Request != nil && constant.CountToken {
		meta = info.Request.GetTokenCountMeta()
	} else {
		// Avoid building CombineText when only the pricing quantities are needed.
		switch request := info.Request.(type) {
		case *dto.GeneralOpenAIRequest:
			meta.MaxTokens = int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxCompletionTokens)))
		case *dto.OpenAIResponsesRequest:
			meta.MaxTokens = int(lo.FromPtr(request.MaxOutputTokens))
		case *dto.ClaudeRequest:
			meta.MaxTokens = int(lo.FromPtr(request.MaxTokens))
		case *dto.ImageRequest:
			meta = request.GetTokenCountMeta()
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, info)
	if err != nil {
		if service.IsMediaInputError(err) {
			return types.NewError(err, types.ErrorCodeCountTokenFailed, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
		}
		return types.NewError(err, types.ErrorCodeCountTokenFailed)
	}
	info.SetEstimatePromptTokens(tokens)

	priceData, err := helper.ModelPriceHelper(c, info, tokens, meta)
	if err != nil {
		return types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
	}
	if priceData.FreeModel {
		logger.LogInfo(c, common.LogText("model %s is free, skipping pre-consume", info.OriginModelName))
		return nil
	}
	policy := cappedSubscriptionPolicy(c, info, tokens)
	if apiErr := service.PreConsumeBillingWithCappedPolicy(c, priceData.QuotaToPreConsume, info, policy); apiErr != nil {
		return apiErr
	}
	// Capped subscriptions must hold the possible completion before the upstream
	// request is sent. The max-token fields are already bounded by validation.
	return ReserveSelectedGroupCompletion(c, info)
}

// PrepareSelectedGroupBilling refreshes routing-dependent billing state for the
// selected group and supplies the capped-subscription policy when a free
// initial group transitions to a paid group.
func PrepareSelectedGroupBilling(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	return service.PrepareTieredBillingForSelectedGroupWithCappedPolicy(c, info, func() service.CappedSubscriptionPolicy {
		if info == nil {
			return service.CappedSubscriptionPolicy{}
		}
		return cappedSubscriptionPolicy(c, info, info.GetEstimatePromptTokens())
	})
}

func cappedSubscriptionPolicy(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int) service.CappedSubscriptionPolicy {
	if info == nil {
		return service.CappedSubscriptionPolicy{}
	}
	if unboundedCappedFormat(info.RelayFormat) || passthroughDropsCompletionBound(c, info) {
		return service.CappedSubscriptionPolicy{Unbounded: true}
	}
	maxCompletion := cappedCompletionTokensFor(info, false)
	if maxCompletion <= 0 {
		return service.CappedSubscriptionPolicy{}
	}
	holdQuota, err := helper.PossibleCompletionQuota(info, promptTokens, maxCompletion)
	if err != nil {
		return service.CappedSubscriptionPolicy{HoldError: err}
	}
	return service.CappedSubscriptionPolicy{RequiredQuota: holdQuota}
}

func isChatCapabilityGuardRequest(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if info.RelayMode == relayconstant.RelayModeChatCompletions ||
		info.RelayMode == relayconstant.RelayModeCompletions ||
		info.RelayFormat == types.RelayFormatClaude {
		return true
	}
	if info.RelayFormat == types.RelayFormatGemini || info.RelayMode == relayconstant.RelayModeGemini {
		path := info.RequestURLPath
		if path == "" && c != nil && c.Request != nil && c.Request.URL != nil {
			path = c.Request.URL.Path
		}
		cleanPath, _, _ := strings.Cut(path, "?")
		action := relayconstant.GeminiAction(cleanPath)
		return action != "embedcontent" &&
			action != "batchembedcontents" &&
			action != "predictlongrunning" &&
			action != "predict" &&
			!strings.HasSuffix(strings.ToLower(cleanPath), "/embeddings")
	}
	return false
}

// ReserveSelectedGroupCompletion holds a capped subscription's possible
// completion at the group ratio currently on the relay info. Channel retry
// can change that ratio after the first hold, so each attempt calls this
// again before the request is sent.
func ReserveSelectedGroupCompletion(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if info == nil {
		return nil
	}
	if cappedSubscription(info) && (unboundedCappedFormat(info.RelayFormat) || passthroughDropsCompletionBound(c, info)) {
		if info.Billing != nil {
			info.Billing.Refund(c)
		}
		return types.NewErrorWithStatusCode(
			errors.New("capped subscription cannot bound this request"),
			types.ErrorCodeInsufficientUserQuota,
			http.StatusForbidden,
			types.ErrOptionWithSkipRetry(),
		)
	}
	return helper.ReserveCappedSubscriptionCompletion(c, info, info.GetEstimatePromptTokens(), cappedCompletionTokens(info))
}

// passthroughDropsCompletionBound is true when a capped subscription omitted
// max tokens and the outbound body is the original client JSON. Writing the
// ceiling onto the in-memory request would not reach upstream.
func passthroughDropsCompletionBound(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if info == nil || !boundedCompletionFormat(info.RelayFormat) || clientDeclaredCompletion(info) > 0 {
		return false
	}
	if service.HasMaaSAdmittedOperation(c) {
		return false
	}
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	// ChannelMeta is assigned in InitChannelMeta, which runs after the first
	// pre-consume. Reading ChannelSetting before that panics on the nil embed.
	if info.ChannelMeta == nil {
		return relaycommon.ResolvePassThroughBodyEnabled(c, info)
	}
	return info.ChannelSetting.PassThroughBodyEnabled
}

func clientDeclaredCompletion(info *relaycommon.RelayInfo) int {
	if info == nil || info.Request == nil {
		return 0
	}
	// A ceiling this gateway wrote is not a client max-token field.
	if info.GatewayCompletionCeiling > 0 {
		return 0
	}
	switch request := info.Request.(type) {
	case *dto.GeneralOpenAIRequest:
		return int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxCompletionTokens)))
	case *dto.OpenAIResponsesRequest:
		return int(lo.FromPtr(request.MaxOutputTokens))
	case *dto.ClaudeRequest:
		return int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxTokensToSample)))
	case *dto.GeminiChatRequest:
		return int(lo.FromPtr(request.GenerationConfig.MaxOutputTokens))
	default:
		return 0
	}
}

func cappedSubscription(info *relaycommon.RelayInfo) bool {
	return info != nil && info.BillingSource == "subscription" && info.SubscriptionAmountTotal > 0
}

func unboundedCappedFormat(format types.RelayFormat) bool {
	return format == types.RelayFormatOpenAIRealtime || format == types.RelayFormatOpenAIAudio
}

func boundedCompletionFormat(format types.RelayFormat) bool {
	switch format {
	case types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini,
		types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction:
		return true
	default:
		return false
	}
}

// omittedCappedCompletionTokens is the completion ceiling written onto a
// capped-subscription request that did not declare one. Claude uses its
// configured default instead. The same value is what upstream will see.
const omittedCappedCompletionTokens = 8192

// cappedCompletionTokens is the request's max completion, already rejected
// when it exceeds the validator cap. Image token-count metadata is not a
// completion limit and is left out. A capped subscription with no declared
// completion receives the gateway ceiling, written back onto the request.
func cappedCompletionTokens(info *relaycommon.RelayInfo) int {
	return cappedCompletionTokensFor(info, true)
}

func cappedCompletionTokensFor(info *relaycommon.RelayInfo, mutate bool) int {
	if info == nil || info.Request == nil {
		return 0
	}
	switch request := info.Request.(type) {
	case *dto.GeneralOpenAIRequest:
		if helper.ExceedsMaxTokensLimit(request.MaxTokens, request.MaxCompletionTokens) {
			return 0
		}
		declared := int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxCompletionTokens)))
		if declared == 0 {
			if mutate {
				declared = bindOmittedCompletion(info, func(cap uint) { request.MaxCompletionTokens = &cap })
			} else {
				declared = omittedCompletionCeiling(info)
			}
		}
		return scaleCompletion(declared, completionChoiceCount(request.N))
	case *dto.OpenAIResponsesRequest:
		if helper.ExceedsMaxTokensLimit(request.MaxOutputTokens) {
			return 0
		}
		declared := int(lo.FromPtr(request.MaxOutputTokens))
		if declared == 0 {
			if mutate {
				declared = bindOmittedCompletion(info, func(cap uint) { request.MaxOutputTokens = &cap })
			} else {
				declared = omittedCompletionCeiling(info)
			}
		}
		return declared
	case *dto.ClaudeRequest:
		if helper.ExceedsMaxTokensLimit(request.MaxTokens, request.MaxTokensToSample) {
			return 0
		}
		declared := int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxTokensToSample)))
		if declared == 0 {
			if mutate {
				declared = bindOmittedCompletion(info, func(cap uint) { request.MaxTokens = &cap })
			} else {
				declared = omittedCompletionCeiling(info)
			}
		}
		return declared
	case *dto.GeminiChatRequest:
		if helper.ExceedsMaxTokensLimit(request.GenerationConfig.MaxOutputTokens) {
			return 0
		}
		declared := int(lo.FromPtr(request.GenerationConfig.MaxOutputTokens))
		if declared == 0 {
			if mutate {
				declared = bindOmittedCompletion(info, func(cap uint) { request.GenerationConfig.MaxOutputTokens = &cap })
			} else {
				declared = omittedCompletionCeiling(info)
			}
		}
		return scaleCompletion(declared, geminiCandidateCount(request.GenerationConfig.CandidateCount))
	case *dto.OpenAIResponsesCompactionRequest:
		if !mutate {
			if info.RelayFormat != types.RelayFormatOpenAIResponsesCompaction {
				return 0
			}
			return omittedCappedCompletionTokens
		}
		ceiling := cappedCompactionCeiling(info)
		if ceiling <= 0 {
			return 0
		}
		info.GatewayCompletionCeiling = ceiling
		return ceiling
	default:
		return 0
	}
}

func omittedCompletionCeiling(info *relaycommon.RelayInfo) int {
	if info == nil || !boundedCompletionFormat(info.RelayFormat) {
		return 0
	}
	ceiling := omittedCappedCompletionTokens
	if info.RelayFormat == types.RelayFormatClaude {
		modelName := ""
		if request, ok := info.Request.(*dto.ClaudeRequest); ok {
			modelName = request.Model
		}
		if configured := model_setting.GetClaudeSettings().GetDefaultMaxTokens(modelName); configured > 0 {
			ceiling = configured
		}
	}
	if ceiling <= 0 {
		return 0
	}
	return ceiling
}

// cappedCompactionCeiling is the completion limit written onto a forwarded
// compact request. The compact DTO has no max_output_tokens field, so a
// capped subscription otherwise reserves only the prompt.
func cappedCompactionCeiling(info *relaycommon.RelayInfo) int {
	if !cappedSubscription(info) || info.RelayFormat != types.RelayFormatOpenAIResponsesCompaction {
		return 0
	}
	return omittedCappedCompletionTokens
}

func geminiCandidateCount(count *int) int {
	if count == nil || *count <= 1 {
		return 1
	}
	return *count
}

func bindOmittedCompletion(info *relaycommon.RelayInfo, write func(uint)) int {
	if !cappedSubscription(info) {
		return 0
	}
	ceiling := omittedCompletionCeiling(info)
	if ceiling <= 0 {
		return 0
	}
	write(uint(ceiling))
	info.GatewayCompletionCeiling = ceiling
	return ceiling
}

func completionChoiceCount(n *int) int {
	if n == nil || *n <= 1 {
		return 1
	}
	return *n
}

func scaleCompletion(tokens, choices int) int {
	if tokens <= 0 || choices <= 1 {
		return tokens
	}
	if tokens > math.MaxInt/choices {
		return math.MaxInt
	}
	return tokens * choices
}

// RefundFailedRequestBilling applies the common final-failure policy after all
// eligible attempts have ended. A settled BillingSession never refunds again.
func RefundFailedRequestBilling(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) *types.NewAPIError {
	if apiErr == nil {
		return nil
	}
	if service.HasMaaSAdmittedOperation(c) {
		service.FailAndReleaseMaaSAdmittedOperation(c, info, apiErr)
		return apiErr
	}
	apiErr = service.NormalizeViolationFeeError(apiErr)
	if info.Billing != nil {
		info.Billing.Refund(c)
	}
	service.ChargeViolationFeeIfNeeded(c, info, apiErr)
	return apiErr
}

// WaiveEmptyStreamFailure 只保留上游一条 SSE 事件都未发送时原有的报错和重试逻辑。
// 收到过事件但无输出的请求仍须正常响应，由 service.settleUsageQuota 判断是否免扣费。
func WaiveEmptyStreamFailure(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if !info.ChannelSetting.NoChargeEmptyFailure || !info.StreamStatus.EndedWithoutEvent() {
		return nil
	}
	message := i18n.T(c, i18n.MsgRelayUpstreamNoOutput)
	if text := info.StreamStatus.NonEventText(); text != "" {
		detail := text
		var errResponse dto.GeneralErrorResponse
		if common.UnmarshalJsonStr(text, &errResponse) == nil {
			if msg := errResponse.ToMessage(); msg != "" {
				detail = msg
			}
		}
		message += ": " + detail
	}
	var options []types.NewAPIErrorOptions
	if info.StreamStatus.WroteAfterNoEvent(c.Writer.Size()) {
		options = append(options, types.ErrOptionWithSkipRetry())
	}
	return types.NewErrorWithStatusCode(errors.New(message), types.ErrorCodeEmptyResponse, http.StatusBadGateway, options...)
}
