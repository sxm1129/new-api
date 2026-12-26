package service

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const (
	maasAdmittedOperationContextKey     = "maas_admitted_operation"
	maasOperationFinalizedKey           = "maas_operation_finalized"
	maasOperationStartedAtKey           = "maas_operation_started_at"
	maasRequestHeadersContextKey        = "maas_request_headers"
	maasRequestBodyContextKey           = "maas_request_body"
	maasReservedAudioCharsContextKey    = "maas_reserved_audio_chars"
	maasReservedAudioDurationContextKey = "maas_reserved_audio_duration_seconds"

	// MaaSUpstreamAudioDurationContextKey stores the upstream-reported ASR audio duration
	// in seconds (float64) on the Gin context so settlement prefers actual duration over
	// header/size reservation estimates.
	MaaSUpstreamAudioDurationContextKey = "maas_upstream_audio_duration_seconds"

	// MaaSBoundedMaxTokensContextKey stores the per-choice max output token ceiling (int64)
	// to inject when a MaaS language request omitted max_tokens/max_output_tokens/max_completion_tokens.
	MaaSBoundedMaxTokensContextKey = "maas_bounded_max_tokens"

	// MaaSPerChoiceMaxTokensContextKey stores the effective per-choice max output token
	// ceiling (int64) reserved at MaaS language admission.
	MaaSPerChoiceMaxTokensContextKey = "maas_per_choice_max_tokens"
)

var maasSettlementRetryDelay = 25 * time.Millisecond

func isTerminalMaaSSettlementError(err error) bool {
	return errors.Is(err, maas.ErrConflict) ||
		errors.Is(err, maas.ErrNotFound) ||
		errors.Is(err, maas.ErrForbidden)
}

func settleMaaSWithReconciliationFallback(
	c *gin.Context,
	admitted *maas.AdmittedLanguageOperation,
	latencyMs, ttftMs int64,
	kind string,
	usageMeta map[string]any,
	settleFn func(context.Context) error,
) {
	ctx, cancel := maasOperationContext(c)
	err := settleFn(ctx)
	cancel()

	if err != nil && !isTerminalMaaSSettlementError(err) {
		if maasSettlementRetryDelay > 0 {
			time.Sleep(maasSettlementRetryDelay)
		}
		retryCtx, retryCancel := maasOperationContext(c)
		err = settleFn(retryCtx)
		retryCancel()
	}

	if err != nil && !isTerminalMaaSSettlementError(err) {
		deliveryState := strings.TrimSpace(admitted.Operation.DeliveryState)
		if deliveryState == "" {
			deliveryState = maas.DeliveryStatePending
		}
		payloadMap := map[string]any{
			"operation_id":    admitted.Operation.ID,
			"public_id":       admitted.Operation.PublicID,
			"organization_id": admitted.Operation.OrganizationID,
			"project_id":      admitted.Operation.ProjectID,
			"execution_state": maas.ExecStateOutcomeUnknown,
			"delivery_state":  deliveryState,
			"funding_state":   maas.FundingStateReconciliationRequired,
			"error_code":      "settlement_failed",
			"error_message":   "durable settlement failed; requires reconciliation",
		}
		if len(usageMeta) > 0 {
			payloadMap["captured_usage"] = usageMeta
		}
		payloadBytes, _ := common.Marshal(payloadMap)
		fallbackCtx, fallbackCancel := maasOperationContext(c)
		_, _, finErr := maas.NewOperationService(model.DB).FinalizeOperationAndEnqueueOutbox(fallbackCtx, maas.FinalizeOperationInput{
			OperationID:    admitted.Operation.ID,
			ExecutionState: maas.ExecStateOutcomeUnknown,
			DeliveryState:  deliveryState,
			FundingState:   maas.FundingStateReconciliationRequired,
			LatencyMs:      latencyMs,
			TTFTMs:         ttftMs,
			ErrorCode:      "settlement_failed",
			OutboxPayload:  string(payloadBytes),
		})
		fallbackCancel()
		if finErr != nil {
			common.SysError(common.LogText("failed to transition MaaS %s operation %d to reconciliation_required after settlement failure: %v", kind, admitted.Operation.ID, finErr))
		}
	}

	if c != nil {
		c.Set(maasOperationFinalizedKey, true)
	}
	if err != nil {
		common.SysError(common.LogText("failed to settle MaaS %s operation %d: %v", kind, admitted.Operation.ID, err))
	}
}

func maasAdmittedOperation(c *gin.Context) (*maas.AdmittedLanguageOperation, bool) {
	if c == nil {
		return nil, false
	}
	val, exists := c.Get(maasAdmittedOperationContextKey)
	if !exists || val == nil {
		return nil, false
	}
	admitted, ok := val.(*maas.AdmittedLanguageOperation)
	if !ok || admitted == nil {
		return nil, false
	}
	return admitted, true
}

// HasMaaSAdmittedOperation reports whether the current Gin context carries an
// admitted P2 MaaS language operation.
func HasMaaSAdmittedOperation(c *gin.Context) bool {
	_, ok := maasAdmittedOperation(c)
	return ok
}

// MaaSBoundedMaxTokens returns the bounded per-choice max output token cap to
// apply when the client omitted max_tokens / max_output_tokens / max_completion_tokens.
func MaaSBoundedMaxTokens(c *gin.Context) (uint, bool) {
	if c == nil || !HasMaaSAdmittedOperation(c) {
		return 0, false
	}
	v := c.GetInt64(MaaSBoundedMaxTokensContextKey)
	if v <= 0 {
		return 0, false
	}
	const maxTok = int64(math.MaxInt32 / 2)
	if v > maxTok {
		v = maxTok
	}
	return uint(v), true
}

// MaaSPerChoiceMaxTokens returns the per-choice output token ceiling reserved
// for an admitted MaaS language operation so protocol conversions cannot inflate
// outbound max_tokens past the reserved operation ceiling.
func MaaSPerChoiceMaxTokens(c *gin.Context) (uint, bool) {
	admitted, ok := maasAdmittedOperation(c)
	if !ok {
		return 0, false
	}
	v := c.GetInt64(MaaSPerChoiceMaxTokensContextKey)
	if v <= 0 {
		v = admitted.Estimate.BoundedMaxOutTokens
	}
	if v <= 0 {
		return 0, false
	}
	const maxTok = int64(math.MaxInt32 / 2)
	if v > maxTok {
		v = maxTok
	}
	return uint(v), true
}

func maasOperationTimings(c *gin.Context, relayInfo *relaycommon.RelayInfo) (latencyMs int64, ttftMs int64) {
	var startedAt time.Time
	if c != nil {
		if val, exists := c.Get(maasOperationStartedAtKey); exists {
			if t, ok := val.(time.Time); ok {
				startedAt = t
			}
		}
	}
	if startedAt.IsZero() && relayInfo != nil && !relayInfo.StartTime.IsZero() {
		startedAt = relayInfo.StartTime
	}
	if !startedAt.IsZero() {
		latencyMs = max(time.Since(startedAt).Milliseconds(), int64(0))
		if relayInfo != nil && !relayInfo.FirstResponseTime.IsZero() {
			ttftMs = max(relayInfo.FirstResponseTime.Sub(startedAt).Milliseconds(), int64(0))
		}
	}
	return latencyMs, ttftMs
}

func maasOperationContext(c *gin.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if c != nil && c.Request != nil {
		base = context.WithoutCancel(c.Request.Context())
	}
	return context.WithTimeout(base, 5*time.Second)
}

// SettleMaaSAdmittedOperation settles an admitted P2 MaaS language operation using
// upstream usage metrics without mutating legacy user/token quota tables.
func SettleMaaSAdmittedOperation(c *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.Usage, isClaude bool) {
	admitted, ok := maasAdmittedOperation(c)
	if !ok {
		return
	}

	var (
		promptTokens        int64
		completionTokens    int64
		cacheReadTokens     int64
		cacheCreationTokens int64
		cacheCreation1h     int64
		cacheCreation12h    int64
		imageInputTokens    int64
		imageCacheTokens    int64
		imageOutputTokens   int64
		audioInputTokens    int64
		audioOutputTokens   int64
		contextLength       int64
		usageSource         string
		usageCompleteness   string
		chargeConfidence    string
	)
	if usage != nil {
		promptTokens = max(int64(usage.PromptTokens), int64(0))
		if promptTokens == 0 && usage.InputTokens > 0 {
			promptTokens = int64(usage.InputTokens)
		}
		completionTokens = max(int64(usage.CompletionTokens), int64(0))
		if completionTokens == 0 && usage.OutputTokens > 0 {
			completionTokens = int64(usage.OutputTokens)
		}

		cacheReadTokens = max(
			int64(usage.PromptTokensDetails.CachedTokens),
			int64(usage.PromptCacheHitTokens),
			int64(0),
		)
		if usage.InputTokensDetails != nil {
			cacheReadTokens = max(cacheReadTokens, int64(usage.InputTokensDetails.CachedTokens))
		}

		totalCacheCreation := usage.PromptTokensDetails.CacheCreationTokensTotal()
		if usage.InputTokensDetails != nil {
			totalCacheCreation = max(totalCacheCreation, usage.InputTokensDetails.CacheCreationTokensTotal())
		}
		split5m, split1h := relayconvert.NormalizeCacheCreationSplit(
			max(totalCacheCreation, 0),
			max(usage.ClaudeCacheCreation5mTokens, 0),
			max(usage.ClaudeCacheCreation1hTokens, 0),
		)
		cacheCreationTokens = int64(split5m)
		cacheCreation1h = int64(split1h)

		cacheCreation12h = max(int64(usage.PromptTokensDetails.CacheWrite12hTokens()), int64(0))
		if usage.InputTokensDetails != nil {
			cacheCreation12h = max(cacheCreation12h, int64(usage.InputTokensDetails.CacheWrite12hTokens()))
		}
		if cacheCreationTokens >= cacheCreation12h {
			cacheCreationTokens -= cacheCreation12h
		} else {
			cacheCreation12h = cacheCreationTokens
			cacheCreationTokens = 0
		}

		imageInputTokens = max(int64(usage.PromptTokensDetails.ImageTokens), int64(0))
		if usage.InputTokensDetails != nil {
			imageInputTokens = max(imageInputTokens, int64(usage.InputTokensDetails.ImageTokens))
		}
		audioInputTokens = max(int64(usage.PromptTokensDetails.AudioTokens), int64(0))
		if usage.InputTokensDetails != nil {
			audioInputTokens = max(audioInputTokens, int64(usage.InputTokensDetails.AudioTokens))
		}
		imageOutputTokens = max(int64(usage.CompletionTokenDetails.ImageTokens), int64(0))
		if usage.OutputTokensDetails != nil {
			imageOutputTokens = max(imageOutputTokens, int64(usage.OutputTokensDetails.ImageTokens))
		}
		audioOutputTokens = max(int64(usage.CompletionTokenDetails.AudioTokens), int64(0))
		if usage.OutputTokensDetails != nil {
			audioOutputTokens = max(audioOutputTokens, int64(usage.OutputTokensDetails.AudioTokens))
		}

		if !isClaude {
			details := usage.PromptTokensDetails.CachedTokensDetails
			if details == nil && usage.InputTokensDetails != nil {
				details = usage.InputTokensDetails.CachedTokensDetails
			}
			if details != nil && details.ImageTokens != nil {
				cachedImage := int64(*details.ImageTokens)
				valid := cachedImage >= 0 && cacheReadTokens >= cachedImage && imageInputTokens >= cachedImage &&
					cacheReadTokens <= promptTokens && imageInputTokens <= promptTokens-(cacheReadTokens-cachedImage)
				if valid {
					remaining := cacheReadTokens - cachedImage
					for _, count := range []*int{details.TextTokens, details.AudioTokens} {
						if count == nil {
							continue
						}
						if *count < 0 || int64(*count) > remaining {
							valid = false
							break
						}
						remaining -= int64(*count)
					}
				}
				if valid {
					imageCacheTokens = cachedImage
					cacheReadTokens -= imageCacheTokens
					imageInputTokens -= imageCacheTokens
				} else {
					common.SysError(common.LogText("invalid image cache token breakdown; using aggregate cache billing"))
				}
			}
		}

		isOpenRouterClaudeBilling := relayInfo != nil &&
			relayInfo.ChannelMeta != nil &&
			relayInfo.ChannelType == constant.ChannelTypeOpenRouter &&
			isClaude
		if isClaude && !isOpenRouterClaudeBilling {
			// Claude reports prompt_tokens exclusive of cache read/creation tokens;
			// SettleLanguageOperation evaluates expressions using inclusive prompt_tokens.
			// OpenRouter already reports inclusive prompt_tokens, so skip adding cache tokens.
			promptTokens += cacheReadTokens + cacheCreationTokens + cacheCreation1h + cacheCreation12h
		}
		contextLength = promptTokens
	}

	var (
		reqHeaders map[string]string
		reqBody    []byte
	)
	if c != nil {
		if val, exists := c.Get(maasRequestHeadersContextKey); exists {
			if h, ok := val.(map[string]string); ok {
				reqHeaders = h
			}
		}
		if val, exists := c.Get(maasRequestBodyContextKey); exists {
			if b, ok := val.([]byte); ok {
				reqBody = b
			}
		}
	}

	latencyMs, ttftMs := maasOperationTimings(c, relayInfo)
	httpStatus := http.StatusOK
	if c != nil && c.Writer != nil && c.Writer.Status() > 0 {
		httpStatus = c.Writer.Status()
	}

	if admitted.Operation.OperationType == maas.OperationAudioSynthesize || admitted.Operation.OperationType == maas.OperationAudioTranscribe {
		var actualCharacters int64
		var actualDurationSeconds int64
		if c != nil {
			if val, exists := c.Get(maasReservedAudioCharsContextKey); exists {
				if chars, ok := val.(int64); ok && chars > 0 {
					actualCharacters = min(chars, maas.MaxTTSInputCharacters)
				}
			}
			if admitted.Operation.OperationType == maas.OperationAudioTranscribe {
				if val, exists := c.Get(MaaSUpstreamAudioDurationContextKey); exists {
					if rawDur, ok := val.(float64); ok && !math.IsNaN(rawDur) && !math.IsInf(rawDur, 0) && rawDur > 0 {
						if rawDur >= float64(maas.MaxASRAudioDurationSeconds) {
							actualDurationSeconds = maas.MaxASRAudioDurationSeconds
						} else {
							actualDurationSeconds = max(int64(math.Ceil(rawDur)), int64(1))
						}
					}
				}
				if actualDurationSeconds <= 0 {
					if dur := c.GetInt64(maasReservedAudioDurationContextKey); dur > 0 {
						actualDurationSeconds = min(dur, maas.MaxASRAudioDurationSeconds)
					}
				}
			}
		}
		audioUsageMeta := map[string]any{
			"actual_characters":       actualCharacters,
			"actual_duration_seconds": actualDurationSeconds,
			"prompt_tokens":           promptTokens,
			"completion_tokens":       completionTokens,
			"audio_input_tokens":      audioInputTokens,
			"audio_output_tokens":     audioOutputTokens,
		}
		settleMaaSWithReconciliationFallback(c, admitted, latencyMs, ttftMs, "audio", audioUsageMeta, func(settleCtx context.Context) error {
			_, err := maas.NewJobService(model.DB, nil).SettleAudioOperation(settleCtx, maas.SettleAudioInput{
				OrganizationID:        admitted.Operation.OrganizationID,
				OperationID:           admitted.Operation.ID,
				AttemptID:             admitted.Attempt.ID,
				HTTPStatus:            httpStatus,
				LatencyMs:             latencyMs,
				ActualCharacters:      actualCharacters,
				ActualDurationSeconds: actualDurationSeconds,
				PromptTokens:          promptTokens,
				CompletionTokens:      completionTokens,
				AudioInputTokens:      audioInputTokens,
				AudioOutputTokens:     audioOutputTokens,
				Headers:               reqHeaders,
				Body:                  reqBody,
			})
			return err
		})
		return
	}

	zeroOutput := completionTokens == 0 && imageOutputTokens == 0 && audioOutputTokens == 0
	if zeroOutput && relayInfo != nil && relayInfo.StreamStatus.ResponseFailed() {
		FailAndReleaseMaaSAdmittedOperation(c, relayInfo, nil)
		return
	}

	missingUsage := usage == nil || (promptTokens == 0 &&
		completionTokens == 0 &&
		cacheReadTokens == 0 &&
		cacheCreationTokens == 0 &&
		cacheCreation1h == 0 &&
		cacheCreation12h == 0 &&
		imageInputTokens == 0 &&
		imageCacheTokens == 0 &&
		imageOutputTokens == 0 &&
		audioInputTokens == 0 &&
		audioOutputTokens == 0)
	if missingUsage {
		if relayInfo != nil && relayInfo.StreamStatus.ResponseFailed() {
			FailAndReleaseMaaSAdmittedOperation(c, relayInfo, nil)
			return
		}
		estimatedPrompt := int64(0)
		if relayInfo != nil {
			estimatedPrompt = int64(relayInfo.GetEstimatePromptTokens())
		}
		if estimatedPrompt <= 0 && c != nil {
			estimatedPrompt = c.GetInt64("maas_estimated_prompt_tokens")
		}
		promptTokens = max(estimatedPrompt, int64(0))
		contextLength = promptTokens
		usageSource = maas.UsageSourceEstimated
		usageCompleteness = maas.UsageCompletenessPartial
		chargeConfidence = maas.ChargeConfidenceEstimated
	}

	langUsageMeta := map[string]any{
		"prompt_tokens":         promptTokens,
		"completion_tokens":     completionTokens,
		"context_length":        contextLength,
		"cache_read_tokens":     cacheReadTokens,
		"cache_creation_tokens": cacheCreationTokens,
		"cache_creation_1h":     cacheCreation1h,
		"cache_creation_12h":    cacheCreation12h,
		"image_input_tokens":    imageInputTokens,
		"image_cache_tokens":    imageCacheTokens,
		"image_output_tokens":   imageOutputTokens,
		"audio_input_tokens":    audioInputTokens,
		"audio_output_tokens":   audioOutputTokens,
		"usage_source":          usageSource,
		"usage_completeness":    usageCompleteness,
		"confidence":            chargeConfidence,
	}
	settleMaaSWithReconciliationFallback(c, admitted, latencyMs, ttftMs, "language", langUsageMeta, func(settleCtx context.Context) error {
		_, err := maas.NewAdmissionService(model.DB, nil).SettleLanguageOperation(settleCtx, maas.SettleLanguageInput{
			OrganizationID:      admitted.Operation.OrganizationID,
			OperationID:         admitted.Operation.ID,
			AttemptID:           admitted.Attempt.ID,
			HTTPStatus:          httpStatus,
			LatencyMs:           latencyMs,
			TTFTMs:              ttftMs,
			PromptTokens:        promptTokens,
			CompletionTokens:    completionTokens,
			ContextLength:       contextLength,
			CacheReadTokens:     cacheReadTokens,
			CacheCreationTokens: cacheCreationTokens,
			CacheCreation1h:     cacheCreation1h,
			CacheCreation12h:    cacheCreation12h,
			ImageInputTokens:    imageInputTokens,
			ImageCacheTokens:    imageCacheTokens,
			ImageOutputTokens:   imageOutputTokens,
			AudioInputTokens:    audioInputTokens,
			AudioOutputTokens:   audioOutputTokens,
			UsageSource:         usageSource,
			UsageCompleteness:   usageCompleteness,
			Confidence:          chargeConfidence,
			Headers:             reqHeaders,
			Body:                reqBody,
		})
		return err
	})
}

// SettleMaaSAdmittedImageOperation settles an admitted P3 MaaS image operation
// using the payload-derived actual image count and any upstream token usage
// without mutating legacy quota tables.
func SettleMaaSAdmittedImageOperation(c *gin.Context, relayInfo *relaycommon.RelayInfo, actualImageCount int, usage ...*dto.Usage) {
	admitted, ok := maasAdmittedOperation(c)
	if !ok {
		return
	}
	if relayInfo != nil && relayInfo.StreamStatus.ResponseFailed() {
		FailAndReleaseMaaSAdmittedOperation(c, relayInfo, nil)
		return
	}

	if relayInfo != nil {
		if relayInfo.BillingImageCount != nil {
			actualImageCount = *relayInfo.BillingImageCount
		} else if actualImageCount <= 0 {
			if count, hasN := relayInfo.PriceData.OtherRatios()["n"]; hasN && relayInfo.PriceData.UsePrice && count >= 1 && count <= dto.MaxImageN {
				actualImageCount = common.QuotaRound(count)
			} else {
				actualImageCount = relayInfo.RequestedImageCount()
			}
		}
	}

	var (
		promptTokens      int64
		completionTokens  int64
		imageInputTokens  int64
		imageOutputTokens int64
	)
	if len(usage) > 0 && usage[0] != nil {
		u := usage[0]
		promptTokens = max(int64(u.PromptTokens), int64(0))
		if promptTokens == 0 && u.InputTokens > 0 {
			promptTokens = int64(u.InputTokens)
		}
		completionTokens = max(int64(u.CompletionTokens), int64(0))
		if completionTokens == 0 && u.OutputTokens > 0 {
			completionTokens = int64(u.OutputTokens)
		}
		imageInputTokens = max(int64(u.PromptTokensDetails.ImageTokens), int64(0))
		if u.InputTokensDetails != nil {
			imageInputTokens = max(imageInputTokens, int64(u.InputTokensDetails.ImageTokens))
		}
		imageOutputTokens = max(int64(u.CompletionTokenDetails.ImageTokens), int64(0))
		if u.OutputTokensDetails != nil {
			imageOutputTokens = max(imageOutputTokens, int64(u.OutputTokensDetails.ImageTokens))
		}
	}

	var (
		reqHeaders map[string]string
		reqBody    []byte
	)
	if c != nil {
		if val, exists := c.Get(maasRequestHeadersContextKey); exists {
			if h, ok := val.(map[string]string); ok {
				reqHeaders = h
			}
		}
		if val, exists := c.Get(maasRequestBodyContextKey); exists {
			if b, ok := val.([]byte); ok {
				reqBody = b
			}
		}
	}

	latencyMs, ttftMs := maasOperationTimings(c, relayInfo)
	httpStatus := http.StatusOK
	if c != nil && c.Writer != nil && c.Writer.Status() > 0 {
		httpStatus = c.Writer.Status()
	}

	imageUsageMeta := map[string]any{
		"actual_image_count":  actualImageCount,
		"prompt_tokens":       promptTokens,
		"completion_tokens":   completionTokens,
		"image_input_tokens":  imageInputTokens,
		"image_output_tokens": imageOutputTokens,
	}
	settleMaaSWithReconciliationFallback(c, admitted, latencyMs, ttftMs, "image", imageUsageMeta, func(settleCtx context.Context) error {
		_, err := maas.NewJobService(model.DB, nil).SettleImageOperation(settleCtx, maas.SettleImageInput{
			OrganizationID:    admitted.Operation.OrganizationID,
			OperationID:       admitted.Operation.ID,
			AttemptID:         admitted.Attempt.ID,
			HTTPStatus:        httpStatus,
			LatencyMs:         latencyMs,
			ActualImageCount:  actualImageCount,
			PromptTokens:      promptTokens,
			CompletionTokens:  completionTokens,
			ImageInputTokens:  imageInputTokens,
			ImageOutputTokens: imageOutputTokens,
			Headers:           reqHeaders,
			Body:              reqBody,
		})
		return err
	})
}

// FailAndReleaseMaaSAdmittedOperation records a failed P2 MaaS language operation
// and releases its fund reservation without touching legacy quota tables.
func FailAndReleaseMaaSAdmittedOperation(c *gin.Context, relayInfo *relaycommon.RelayInfo, apiErr *types.NewAPIError) {
	if c != nil && c.GetBool(maasOperationFinalizedKey) {
		return
	}
	admitted, ok := maasAdmittedOperation(c)
	if !ok {
		return
	}

	httpStatus := http.StatusBadGateway
	errCode := "upstream_error"
	errMsg := "upstream request failed"
	if apiErr != nil {
		if apiErr.StatusCode > 0 {
			httpStatus = apiErr.StatusCode
		}
		if code := string(apiErr.GetErrorCode()); code != "" {
			errCode = code
		}
		if msg := apiErr.Error(); msg != "" {
			errMsg = msg
		}
	} else if relayInfo != nil && relayInfo.StreamStatus != nil && relayInfo.StreamStatus.ResponseFailed() {
		snap := relayInfo.StreamStatus.OutcomeSnapshot()
		if snap.ErrorStatus > 0 {
			httpStatus = snap.ErrorStatus
		}
		if snap.ErrorCode != "" {
			errCode = snap.ErrorCode
		} else {
			errCode = "response_failed"
		}
		errMsg = "upstream stream failed without billable output"
	} else if c != nil && c.Writer != nil && c.Writer.Status() > 0 {
		httpStatus = c.Writer.Status()
	}

	latencyMs, ttftMs := maasOperationTimings(c, relayInfo)
	ctx, cancel := maasOperationContext(c)
	defer cancel()

	err := maas.NewAdmissionService(model.DB, nil).FailAndReleaseLanguageOperation(ctx, maas.FailLanguageInput{
		OrganizationID: admitted.Operation.OrganizationID,
		OperationID:    admitted.Operation.ID,
		AttemptID:      admitted.Attempt.ID,
		HTTPStatus:     httpStatus,
		LatencyMs:      latencyMs,
		TTFTMs:         ttftMs,
		ErrorCode:      errCode,
		ErrorMessage:   errMsg,
		ReleaseReason:  "relay_failed",
	})
	if err != nil {
		common.SysError(common.LogText("failed to fail/release MaaS operation %d: %v", admitted.Operation.ID, err))
		return
	}
	if c != nil {
		c.Set(maasOperationFinalizedKey, true)
	}
}
