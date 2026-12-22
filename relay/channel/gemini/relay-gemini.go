package gemini

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
)

func buildUsageFromGeminiMetadata(metadata *dto.GeminiUsageMetadata, fallbackPromptTokens int) dto.Usage {
	usage := relayconvert.UsageFromGeminiMetadata(metadata, fallbackPromptTokens)
	if usage == nil {
		return dto.Usage{}
	}
	return *usage
}

func attachEstimatedGeminiBillingUsage(usage *dto.Usage) *dto.Usage {
	if usage != nil && usage.BillingUsage == nil {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
	return usage
}

const (
	geminiInlineImageFallbackTokens = 1400
	minGeminiImageTokenDelta        = 200
	geminiImageTokensPerImage       = 1000
)

func addBillingUsageFallbackImageTokens(billingUsage *dto.BillingUsage, imageTokens int) {
	if billingUsage == nil || imageTokens <= 0 {
		return
	}
	if metadata := billingUsage.GeminiUsageMetadata; metadata != nil {
		found := false
		for i := range metadata.CandidatesTokensDetails {
			if strings.EqualFold(strings.TrimSpace(metadata.CandidatesTokensDetails[i].Modality), "IMAGE") {
				metadata.CandidatesTokensDetails[i].TokenCount += imageTokens
				found = true
				break
			}
		}
		if !found {
			metadata.CandidatesTokensDetails = append(metadata.CandidatesTokensDetails, dto.GeminiPromptTokensDetails{
				Modality:   "IMAGE",
				TokenCount: imageTokens,
			})
		}
	}
	if billingUsage.OpenAIUsage != nil {
		billingUsage.OpenAIUsage.CompletionTokenDetails.ImageTokens += imageTokens
		if billingUsage.OpenAIUsage.OutputTokensDetails != nil {
			billingUsage.OpenAIUsage.OutputTokensDetails.ImageTokens += imageTokens
		}
	}
}

// patchGeminiZeroCompletionUsage estimates completion tokens locally when upstream
// usageMetadata was billable but reported zero completion tokens even though output
// content was actually received. Typical case: the client aborts a stream before the
// final chunk that carries candidatesTokenCount, leaving prompt-only metadata; without
// this patch the output side would settle at zero quota.
func patchGeminiZeroCompletionUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, responseText string, imageCount int) {
	if usage == nil || usage.CompletionTokens > 0 {
		return
	}
	if responseText == "" && imageCount == 0 {
		return
	}
	modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
	estimated := service.ResponseText2Usage(c, responseText, modelName, usage.PromptTokens)
	usage.CompletionTokens = estimated.CompletionTokens
	imageTokens := 0
	if imageCount > 0 {
		imageTokens = imageCount * geminiInlineImageFallbackTokens
		usage.CompletionTokens += imageTokens
		usage.CompletionTokenDetails.ImageTokens += imageTokens
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	// Settlement prefers BillingUsage, so fill the missing completion in the
	// original upstream dialect without discarding cache or modality details.
	if usage.BillingUsage != nil {
		clone := dto.CloneBillingUsageWithEstimatedCompletion(usage.BillingUsage, usage.CompletionTokens)
		addBillingUsageFallbackImageTokens(clone, imageTokens)
		usage.BillingUsage = clone
	} else {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
}

func patchGeminiUnaccountedImages(c *gin.Context, usage *dto.Usage, unaccountedImageCount int) {
	if usage == nil || unaccountedImageCount <= 0 {
		return
	}
	addedTokens := unaccountedImageCount * geminiInlineImageFallbackTokens
	usage.CompletionTokens += addedTokens
	usage.CompletionTokenDetails.ImageTokens += addedTokens
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if usage.BillingUsage != nil {
		clone := dto.CloneBillingUsage(usage.BillingUsage)
		if clone != nil && clone.GeminiUsageMetadata != nil {
			metadata := clone.GeminiUsageMetadata
			metadata.CandidatesTokenCount += addedTokens
			addBillingUsageFallbackImageTokens(clone, addedTokens)
			totalTokens := metadata.PromptTokenCount + metadata.ToolUsePromptTokenCount + metadata.CandidatesTokenCount + metadata.ThoughtsTokenCount
			if metadata.TotalTokenCount < totalTokens {
				metadata.TotalTokenCount = totalTokens
			}
			clone.Estimated = true
		} else if clone != nil {
			if clone.OpenAIUsage != nil {
				clone.OpenAIUsage.CompletionTokens += addedTokens
				if clone.OpenAIUsage.OutputTokens > 0 {
					clone.OpenAIUsage.OutputTokens += addedTokens
				}
				clone.OpenAIUsage.TotalTokens += addedTokens
				if minTotal := max(clone.OpenAIUsage.PromptTokens, clone.OpenAIUsage.InputTokens) + max(clone.OpenAIUsage.CompletionTokens, clone.OpenAIUsage.OutputTokens); clone.OpenAIUsage.TotalTokens < minTotal {
					clone.OpenAIUsage.TotalTokens = minTotal
				}
			}
			addBillingUsageFallbackImageTokens(clone, addedTokens)
			clone.Estimated = true
		}
		usage.BillingUsage = clone
	} else {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
	if c != nil {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	}
}

func geminiImageModalityTokens(metadata *dto.GeminiUsageMetadata) int {
	if metadata == nil {
		return 0
	}
	total := 0
	for _, detail := range metadata.CandidatesTokensDetails {
		if strings.EqualFold(strings.TrimSpace(detail.Modality), "IMAGE") && detail.TokenCount > 0 {
			total += detail.TokenCount
		}
	}
	return total
}

func geminiResponseUsageText(response *dto.GeminiChatResponse) string {
	return geminiResponseUsageTextFiltered(response, true)
}

func geminiResponseCandidateUsageText(response *dto.GeminiChatResponse) string {
	return geminiResponseUsageTextFiltered(response, false)
}

func geminiResponseUsageTextFiltered(response *dto.GeminiChatResponse, includeThoughts bool) string {
	if response == nil {
		return ""
	}
	var text strings.Builder
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if !includeThoughts && part.Thought {
				continue
			}
			if part.Text != "" {
				text.WriteString(part.Text)
			}
			// Function calls are most of an agent turn's output.
			if part.FunctionCall != nil {
				text.WriteString(part.FunctionCall.FunctionName)
				args, _ := common.Marshal(part.FunctionCall.Arguments)
				text.Write(args)
			}
		}
	}
	return text.String()
}

// geminiGroundingCounter accumulates Google Search grounding across one
// upstream response (every stream frame and candidate). Gemini 3 bills each
// unique non-empty search query ("we ignore the empty web search queries when
// counting unique queries", ai.google.dev/gemini-api/docs/google-search);
// Gemini 2.5 and older bill once per grounded prompt, counted here when the
// response carries any search query. Both quantities are recorded and the
// tool price table decides which one costs money for a model. Image-search
// queries count like web-search queries; Google documents no separate rule.
// Google documents no response field holding the billed count, so the unique
// query set is the best available evidence, not a guaranteed match.
type geminiGroundingCounter struct {
	queries map[string]struct{}
}

func (g *geminiGroundingCounter) observe(response *dto.GeminiChatResponse) {
	for _, candidate := range response.Candidates {
		metadata := candidate.GroundingMetadata
		if metadata == nil {
			continue
		}
		for _, query := range slices.Concat(metadata.WebSearchQueries, metadata.ImageSearchQueries) {
			query = strings.TrimSpace(query)
			if query == "" {
				continue
			}
			if g.queries == nil {
				g.queries = make(map[string]struct{})
			}
			g.queries[query] = struct{}{}
		}
	}
}

func (g *geminiGroundingCounter) commit(info *relaycommon.RelayInfo) {
	if len(g.queries) == 0 {
		return
	}
	info.SetBillableToolCount(dto.BuildInToolGoogleSearch, len(g.queries))
	info.SetBillableToolCount(relaycommon.GoogleSearchGroundedPromptTool, 1)
}

func countGeminiBillableFunctionCalls(info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) {
	if info == nil || response == nil {
		return
	}
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.FunctionCall == nil {
				continue
			}
			if part.FunctionCall.WillContinue != nil && *part.FunctionCall.WillContinue {
				continue
			}
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, part.FunctionCall.FunctionName)
		}
	}
}

func buildUsageFromGeminiResponse(c *gin.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) dto.Usage {
	return buildUsageFromGeminiResponseWithImageCount(c, info, response, -1)
}

func geminiUnaccountedInlineImageCount(info *relaycommon.RelayInfo, response *dto.GeminiChatResponse, usage *dto.Usage, validImageCount int) int {
	if usage == nil || validImageCount <= 0 {
		return 0
	}
	if usage.CompletionTokenDetails.ImageTokens > 0 {
		accounted := max(1, usage.CompletionTokenDetails.ImageTokens/geminiImageTokensPerImage)
		return max(validImageCount-accounted, 0)
	}
	candidateCompletionTokens := max(usage.CompletionTokens-usage.CompletionTokenDetails.ReasoningTokens, 0)
	if candidateCompletionTokens >= validImageCount*geminiImageTokensPerImage {
		return 0
	}
	estTextTokens := 0
	if text := geminiResponseCandidateUsageText(response); text != "" {
		modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
		estTextTokens = tokenkit.Estimate(modelName, text)
	}
	extraTokens := max(candidateCompletionTokens-estTextTokens, 0)
	accounted := 0
	if extraTokens >= minGeminiImageTokenDelta {
		accounted = max(1, extraTokens/geminiImageTokensPerImage)
	}
	return max(validImageCount-accounted, 0)
}

func buildUsageFromGeminiResponseWithImageCount(c *gin.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse, knownImageCount int) dto.Usage {
	imageCount := func() int {
		if knownImageCount >= 0 {
			return knownImageCount
		}
		return geminiResponseInlineImageCount(response)
	}
	metadata := response.GetUsageMetadata()
	if dto.HasGeminiUsageMetadataTokens(metadata) {
		usage := buildUsageFromGeminiMetadata(metadata, info.GetEstimatePromptTokens())
		validImages := imageCount()
		if usage.CompletionTokens == 0 {
			patchGeminiZeroCompletionUsage(c, info, &usage, geminiResponseUsageText(response), validImages)
		} else if unaccounted := geminiUnaccountedInlineImageCount(info, response, &usage, validImages); unaccounted > 0 {
			patchGeminiUnaccountedImages(c, &usage, unaccounted)
		}
		return usage
	}
	modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
	usage := service.ResponseText2Usage(c, geminiResponseUsageText(response), modelName, info.GetEstimatePromptTokens())
	if count := imageCount(); count > 0 {
		addedImageTokens := count * geminiInlineImageFallbackTokens
		usage.CompletionTokens += addedImageTokens
		usage.CompletionTokenDetails.ImageTokens += addedImageTokens
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}
	attachEstimatedGeminiBillingUsage(usage)
	return *usage
}

func isValidNonEmptyBase64(rawData string) bool {
	if n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(rawData))); err == nil && n > 0 {
		return true
	}
	n, err := io.Copy(io.Discard, base64.NewDecoder(base64.RawStdEncoding, strings.NewReader(rawData)))
	return err == nil && n > 0
}

func geminiInlineImagePayload(part dto.GeminiPart) (string, bool) {
	if part.Thought || part.InlineData == nil {
		return "", false
	}
	mediaType, _, _ := strings.Cut(part.InlineData.MimeType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !strings.HasPrefix(mediaType, "image/") {
		return "", false
	}
	rawData := strings.TrimSpace(part.InlineData.Data)
	if rawData == "" || !isValidNonEmptyBase64(rawData) {
		return "", false
	}
	return rawData, true
}

func geminiResponseInlineImageCount(response *dto.GeminiChatResponse) int {
	if response == nil {
		return 0
	}
	count := 0
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if _, ok := geminiInlineImagePayload(part); ok {
				count++
			}
		}
	}
	return count
}

func responseGeminiChat2OpenAI(c *gin.Context, response *dto.GeminiChatResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseGeminiChat2OpenAI(helper.GetResponseID(c), common.GetTimestamp(), response)
}

func streamResponseGeminiChat2OpenAI(geminiResponse *dto.GeminiChatResponse) (*dto.ChatCompletionsStreamResponse, bool) {
	return relayconvert.StreamResponseGeminiChat2OpenAI(geminiResponse)
}

func handleStream(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ChatCompletionsStreamResponse) error {
	streamData, err := common.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal stream response: %w", err)
	}
	err = openai.HandleStreamFormat(c, info, string(streamData), info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent)
	if err != nil {
		return fmt.Errorf("failed to handle stream format: %w", err)
	}
	return nil
}

func handleFinalStream(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ChatCompletionsStreamResponse) error {
	streamData, err := common.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal stream response: %w", err)
	}
	openai.HandleFinalResponse(c, info, string(streamData), resp.Id, resp.Created, resp.Model, resp.GetSystemFingerprint(), resp.Usage, false)
	return nil
}

func geminiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, callback func(data string, geminiResponse *dto.GeminiChatResponse) bool) (*dto.Usage, *types.NewAPIError) {
	var usage = &dto.Usage{}
	var imageCount int
	var unaccountedImageCount int
	var lastCandidatesTokens int
	var lastImageModalityTokens int
	var hasBillableUsageMetadata bool
	var hasDeliveredOutput bool
	var streamErr error
	var accumulatedUsageMetadata *dto.GeminiUsageMetadata
	var grounding geminiGroundingCounter
	responseText := strings.Builder{}
	unaccountedText := strings.Builder{}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var geminiResponse dto.GeminiChatResponse
		if err := common.UnmarshalJsonStr(data, &geminiResponse); err != nil {
			streamErr = fmt.Errorf("unmarshal Gemini stream response: %w", err)
			sr.Stop(streamErr)
			return
		}

		if len(geminiResponse.Candidates) == 0 && geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
		}
		info.ObserveResponseModel(ojson.Get(data, "modelVersion").Str)
		if !callback(data, &geminiResponse) {
			if isGeminiDownstreamStop(c, info) {
				sr.Stop(nil)
				return
			}
			streamErr = errors.New("Gemini stream callback stopped")
			sr.Stop(streamErr)
			return
		}
		for _, candidate := range geminiResponse.Candidates {
			for _, part := range candidate.Content.Parts {
				if part.ExecutableCode != nil || part.CodeExecutionResult != nil || len(part.ThoughtSignature) > 0 {
					hasDeliveredOutput = true
				}
			}
			if candidate.FinishReason == nil || *candidate.FinishReason == "" || *candidate.FinishReason == "FINISH_REASON_UNSPECIFIED" {
				continue
			}
			switch *candidate.FinishReason {
			case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
				info.PerformanceBusinessRejection = true
			}
			info.StreamStatus.MarkCompleted()
		}

		// Count a frame only after the callback has written it. A client abort
		// keeps queries and tokens from frames that already reached the client.
		grounding.observe(&geminiResponse)
		grounding.commit(info)
		countGeminiBillableFunctionCalls(info, &geminiResponse)

		chunkImageCount := geminiResponseInlineImageCount(&geminiResponse)
		imageCount += chunkImageCount
		unaccountedImageCount += chunkImageCount
		chunkText := geminiResponseUsageText(&geminiResponse)
		chunkCandidateText := geminiResponseCandidateUsageText(&geminiResponse)
		if chunkText != "" || imageCount > 0 {
			hasDeliveredOutput = true
		}
		if chunkText != "" {
			responseText.WriteString(chunkText)
		}
		if chunkCandidateText != "" {
			unaccountedText.WriteString(chunkCandidateText)
		}

		if metadata := geminiResponse.GetUsageMetadata(); dto.HasGeminiUsageMetadataTokens(metadata) {
			accumulatedUsageMetadata = dto.MergeGeminiUsageMetadataNonZero(accumulatedUsageMetadata, metadata)
			mappedUsage := buildUsageFromGeminiMetadata(accumulatedUsageMetadata, info.GetEstimatePromptTokens())
			*usage = mappedUsage
			hasBillableUsageMetadata = true

			currImageModalityTokens := geminiImageModalityTokens(accumulatedUsageMetadata)
			currCandidates := accumulatedUsageMetadata.CandidatesTokenCount
			imageModalityAdvanced := currImageModalityTokens > lastImageModalityTokens
			candidatesAdvanced := currCandidates > lastCandidatesTokens
			if unaccountedImageCount > 0 {
				if imageModalityAdvanced {
					accounted := max(1, (currImageModalityTokens-lastImageModalityTokens)/geminiImageTokensPerImage)
					unaccountedImageCount = max(0, unaccountedImageCount-accounted)
				} else if candidatesAdvanced {
					deltaCandidates := currCandidates - lastCandidatesTokens
					estTextTokens := 0
					if unaccountedText.Len() > 0 {
						modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
						estTextTokens = tokenkit.Estimate(modelName, unaccountedText.String())
					}
					if extraTokens := deltaCandidates - estTextTokens; extraTokens >= minGeminiImageTokenDelta {
						accounted := min(unaccountedImageCount, max(1, extraTokens/geminiImageTokensPerImage))
						unaccountedImageCount -= accounted
					}
				}
			}
			if candidatesAdvanced {
				unaccountedText.Reset()
				lastCandidatesTokens = currCandidates
			}
			if imageModalityAdvanced {
				lastImageModalityTokens = currImageModalityTokens
			}
		}
	})
	info.StreamStatus.RequireTerminal()
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}

	if usage.CompletionTokens > 0 || responseText.Len() > 0 || imageCount > 0 {
		hasDeliveredOutput = true
	}

	zeroOutputFailed := !hasDeliveredOutput && (streamErr != nil ||
		info.PerformanceBusinessRejection ||
		(info.StreamStatus != nil && (info.StreamStatus.ResponseFailed() ||
			info.StreamStatus.HasErrors() ||
			!info.StreamStatus.IsNormalEnd() ||
			(info.StreamStatus.ResponseOutcome() == "" && info.StreamStatus.EndReason != relaycommon.StreamEndReasonDone))))

	cutoff := info.StreamStatus != nil && info.StreamStatus.CutOff()
	if zeroOutputFailed {
		if info.StreamStatus != nil {
			info.StreamStatus.MarkResponseFailed()
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
			}
		}
		if streamErr != nil {
			apiErr := types.NewOpenAIError(streamErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			if info.StreamStatus != nil {
				info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
			}
			return &dto.Usage{}, apiErr
		}
		if cutoff && !info.PerformanceBusinessRejection {
			return &dto.Usage{}, helper.UpstreamStreamCutOffError()
		}
		return &dto.Usage{}, nil
	}

	if !hasBillableUsageMetadata {
		modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
		usage = service.ResponseText2Usage(c, responseText.String(), modelName, info.GetEstimatePromptTokens())
		if imageCount > 0 {
			addedImageTokens := imageCount * geminiInlineImageFallbackTokens
			usage.CompletionTokens += addedImageTokens
			usage.CompletionTokenDetails.ImageTokens += addedImageTokens
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
			}
		}
		attachEstimatedGeminiBillingUsage(usage)
	} else if usage.CompletionTokens == 0 {
		patchGeminiZeroCompletionUsage(c, info, usage, responseText.String(), imageCount)
	} else if unaccountedImageCount > 0 {
		patchGeminiUnaccountedImages(c, usage, unaccountedImageCount)
	}

	if streamErr != nil {
		apiErr := types.NewOpenAIError(streamErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		if info.StreamStatus != nil {
			info.StreamStatus.MarkResponseFailed()
			info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
			}
		}
		// Output already reached the client. Bill the estimate and append one
		// protocol error instead of failing the request, which would refund it.
		if hasDeliveredOutput {
			format := types.RelayFormatOpenAI
			if info != nil && info.RelayFormat != "" {
				format = info.RelayFormat
			}
			helper.WriteStreamProtocolError(c, format, apiErr)
			return usage, nil
		}
		return usage, apiErr
	}
	if info.StreamStatus != nil && !info.StreamStatus.IsNormalEnd() {
		logger.LogWarn(c, common.LogText("Gemini stream ended unexpectedly: %s", info.StreamStatus.Summary()))
	}

	return usage, nil
}

func isGeminiDownstreamStop(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
		return true
	}
	return info != nil && info.StreamStatus != nil &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone
}

func GeminiChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	id := helper.GetResponseID(c)
	createAt := common.GetTimestamp()
	finishReason := constant.FinishReasonStop
	toolCallIndexByChoice := make(map[int]map[string]int)
	nextToolCallIndexByChoice := make(map[int]int)

	usage, err := geminiStreamHandler(c, info, resp, func(data string, geminiResponse *dto.GeminiChatResponse) bool {
		response, isStop := streamResponseGeminiChat2OpenAI(geminiResponse)

		response.Id = id
		response.Created = createAt
		response.Model = info.UpstreamModelName
		if response.IsToolCall() {
			finishReason = constant.FinishReasonToolCalls
			if info.RelayFormat == types.RelayFormatClaude {
				for choiceIdx := range response.Choices {
					response.Choices[choiceIdx].FinishReason = nil
				}
			}
		}
		for choiceIdx := range response.Choices {
			choiceKey := response.Choices[choiceIdx].Index
			for toolIdx := range response.Choices[choiceIdx].Delta.ToolCalls {
				tool := &response.Choices[choiceIdx].Delta.ToolCalls[toolIdx]
				if tool.ID == "" {
					continue
				}
				m := toolCallIndexByChoice[choiceKey]
				if m == nil {
					m = make(map[string]int)
					toolCallIndexByChoice[choiceKey] = m
				}
				if idx, ok := m[tool.ID]; ok {
					tool.SetIndex(idx)
					continue
				}
				idx := nextToolCallIndexByChoice[choiceKey]
				nextToolCallIndexByChoice[choiceKey] = idx + 1
				m[tool.ID] = idx
				tool.SetIndex(idx)
			}
		}

		logger.LogDebug(c, "info.SendResponseCount = %d", info.SendResponseCount)
		if info.SendResponseCount == 0 {
			// send first response
			emptyResponse := helper.GenerateStartEmptyResponse(id, createAt, info.UpstreamModelName, nil)
			// Claude message_start is emitted from this first OpenAI chunk.
			// Carry upstream usage when the current Gemini frame provided it.
			emptyResponse.Usage = response.Usage
			if response.IsToolCall() {
				if len(emptyResponse.Choices) > 0 && len(response.Choices) > 0 {
					toolCalls := response.Choices[0].Delta.ToolCalls
					copiedToolCalls := make([]dto.ToolCallResponse, len(toolCalls))
					for idx := range toolCalls {
						copiedToolCalls[idx] = toolCalls[idx]
						copiedToolCalls[idx].Function.Arguments = ""
					}
					emptyResponse.Choices[0].Delta.ToolCalls = copiedToolCalls
				}
				finishReason = constant.FinishReasonToolCalls
				response.ClearToolCalls()
				if response.IsFinished() {
					response.Choices[0].FinishReason = nil
				}
			}
			if err := handleStream(c, info, emptyResponse); err != nil {
				logger.LogError(c, err.Error())
				return false
			}
		}

		if err := handleStream(c, info, response); err != nil {
			logger.LogError(c, err.Error())
			return false
		}
		if isStop && info.RelayFormat != types.RelayFormatClaude {
			if err := handleStream(c, info, helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason)); err != nil {
				// The model frame is already on the wire. A failed stop marker
				// must not drop that frame from the bill.
				logger.LogError(c, err.Error())
			}
		}
		return true
	})

	if err != nil {
		return usage, err
	}
	if info.StreamStatus != nil && info.StreamStatus.ResponseFailed() {
		return usage, nil
	}
	if info.StreamStatus != nil && info.StreamStatus.CutOff() {
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		if helper.ResponseBodyStarted(c) {
			helper.WriteStreamProtocolError(c, info.RelayFormat, helper.UpstreamStreamCutOffError())
			return usage, nil
		}
		return nil, helper.UpstreamStreamCutOffError()
	}

	response := helper.GenerateFinalUsageResponse(id, createAt, info.UpstreamModelName, *usage)
	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo != nil && !info.ClaudeConvertInfo.Done {
		response = helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason)
		response.Usage = usage
	}
	handleErr := handleFinalStream(c, info, response)
	if handleErr != nil {
		common.SysLog(common.LogText("send final response failed: %s", handleErr.Error()))
	}
	return usage, nil
}

func GeminiChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "Gemini response body: %s", responseBody)
	var geminiResponse dto.GeminiChatResponse
	err = common.Unmarshal(responseBody, &geminiResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(ojson.GetBytes(responseBody, "modelVersion").Str)
	var grounding geminiGroundingCounter
	grounding.observe(&geminiResponse)
	grounding.commit(info)
	countGeminiBillableFunctionCalls(info, &geminiResponse)
	if len(geminiResponse.Candidates) == 0 {
		usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)

		var newAPIError *types.NewAPIError
		if geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
			newAPIError = types.NewOpenAIError(
				errors.New("request blocked by Gemini API: "+*geminiResponse.PromptFeedback.BlockReason),
				types.ErrorCodePromptBlocked,
				http.StatusBadRequest,
			)
		} else {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "gemini_empty_candidates")
			newAPIError = types.NewOpenAIError(
				errors.New("empty response from Gemini API"),
				types.ErrorCodeEmptyResponse,
				http.StatusInternalServerError,
			)
		}

		service.ResetStatusCode(newAPIError, c.GetString("status_code_mapping"))
		return &usage, newAPIError
	}
	fullTextResponse := responseGeminiChat2OpenAI(c, &geminiResponse)
	fullTextResponse.Model = info.UpstreamModelName
	usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)

	fullTextResponse.Usage = usage

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		responseBody, err = common.Marshal(fullTextResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatClaude, fullTextResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		break
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &usage, nil
}

func GeminiEmbeddingHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewOpenAIError(readErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	var geminiResponse dto.GeminiBatchEmbeddingResponse
	if jsonErr := common.Unmarshal(responseBody, &geminiResponse); jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	// convert to openai format response
	openAIResponse := dto.OpenAIEmbeddingResponse{
		Object: "list",
		Data:   make([]dto.OpenAIEmbeddingResponseItem, 0, len(geminiResponse.Embeddings)),
		Model:  info.UpstreamModelName,
	}

	for i, embedding := range geminiResponse.Embeddings {
		openAIResponse.Data = append(openAIResponse.Data, dto.OpenAIEmbeddingResponseItem{
			Object:    "embedding",
			Embedding: embedding.Values,
			Index:     i,
		})
	}

	// calculate usage
	// https://ai.google.dev/gemini-api/docs/pricing?hl=zh-cn#text-embedding-004
	// Google has not yet clarified how embedding models will be billed
	// refer to openai billing method to use input tokens billing
	// https://platform.openai.com/docs/guides/embeddings#what-are-embeddings
	var usage *dto.Usage
	if upstream := geminiResponse.UsageMetadata.GeminiUsageMetadata(); upstream != nil {
		upstreamUsage := buildUsageFromGeminiMetadata(upstream, info.GetEstimatePromptTokens())
		usage = &upstreamUsage
	} else {
		usage = service.ResponseText2Usage(c, "", info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	openAIResponse.Usage = *usage

	jsonResponse, jsonErr := common.Marshal(openAIResponse)
	if jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, jsonResponse)
	return usage, nil
}

func GeminiImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewOpenAIError(readErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	var geminiResponse dto.GeminiImageResponse
	if jsonErr := common.Unmarshal(responseBody, &geminiResponse); jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if len(geminiResponse.Predictions) == 0 {
		return nil, types.NewOpenAIError(errors.New("no images generated"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	// convert to openai format response
	openAIResponse := dto.ImageResponse{
		Created: common.GetTimestamp(),
		Data:    make([]dto.ImageData, 0, len(geminiResponse.Predictions)),
	}

	filteredCount := 0
	for _, prediction := range geminiResponse.Predictions {
		if prediction.RaiFilteredReason != "" {
			filteredCount++
			continue // skip filtered image
		}
		if strings.TrimSpace(prediction.BytesBase64Encoded) == "" {
			continue
		}
		openAIResponse.Data = append(openAIResponse.Data, dto.ImageData{
			B64Json: prediction.BytesBase64Encoded,
		})
	}
	if len(openAIResponse.Data) == 0 {
		if filteredCount == len(geminiResponse.Predictions) {
			info.PerformanceBusinessRejection = true
			return nil, types.NewOpenAIError(
				errors.New("image generation blocked by Gemini safety filter"),
				types.ErrorCodePromptBlocked,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		return nil, types.NewOpenAIError(errors.New("no valid images generated"), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
	}
	info.UpdateImageCount(int64(len(openAIResponse.Data)))

	jsonResponse, jsonErr := common.Marshal(openAIResponse)
	if jsonErr != nil {
		return nil, types.NewError(jsonErr, types.ErrorCodeBadResponseBody)
	}

	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(statusCode)
	_, _ = c.Writer.Write(jsonResponse)

	// https://github.com/google-gemini/cookbook/blob/719a27d752aac33f39de18a8d3cb42a70874917e/quickstarts/Counting_Tokens.ipynb
	// each image has fixed 258 tokens
	const imageTokens = 258
	generatedImages := len(openAIResponse.Data)

	usage := &dto.Usage{
		PromptTokens:     imageTokens * generatedImages, // each generated image has fixed 258 tokens
		CompletionTokens: 0,                             // image generation does not calculate completion tokens
		TotalTokens:      imageTokens * generatedImages,
	}

	return usage, nil
}

func GeminiGenerateContentImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewOpenAIError(readErr, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "Gemini image response body length: %d", len(responseBody))

	var geminiResponse dto.GeminiChatResponse
	if jsonErr := common.Unmarshal(responseBody, &geminiResponse); jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(ojson.GetBytes(responseBody, "modelVersion").Str)

	if len(geminiResponse.Candidates) == 0 && geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
		info.PerformanceBusinessRejection = true
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
		}
		return nil, types.NewOpenAIError(
			errors.New("request blocked by Gemini API: "+*geminiResponse.PromptFeedback.BlockReason),
			types.ErrorCodePromptBlocked,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	openAIResponse := dto.ImageResponse{
		Created: common.GetTimestamp(),
		Data:    make([]dto.ImageData, 0),
	}
	hasSafetyRejection := false
	for _, candidate := range geminiResponse.Candidates {
		if candidate.FinishReason != nil {
			switch *candidate.FinishReason {
			case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
				hasSafetyRejection = true
			}
		}
		for _, part := range candidate.Content.Parts {
			rawData, ok := geminiInlineImagePayload(part)
			if !ok {
				continue
			}
			openAIResponse.Data = append(openAIResponse.Data, dto.ImageData{
				B64Json: rawData,
			})
		}
	}

	if len(openAIResponse.Data) == 0 {
		if hasSafetyRejection {
			info.PerformanceBusinessRejection = true
			return nil, types.NewOpenAIError(
				errors.New("image generation blocked by Gemini safety filter"),
				types.ErrorCodePromptBlocked,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		return nil, types.NewOpenAIError(
			errors.New("no valid images generated by Gemini API"),
			types.ErrorCodeEmptyResponse,
			http.StatusBadGateway,
		)
	}

	info.UpdateImageCount(int64(len(openAIResponse.Data)))
	usage := buildUsageFromGeminiResponseWithImageCount(c, info, &geminiResponse, len(openAIResponse.Data))

	jsonResponse, jsonErr := common.Marshal(openAIResponse)
	if jsonErr != nil {
		return nil, types.NewError(jsonErr, types.ErrorCodeBadResponseBody)
	}

	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(statusCode)
	_, _ = c.Writer.Write(jsonResponse)

	return &usage, nil
}

type GeminiModelsResponse struct {
	Models        []dto.GeminiModel `json:"models"`
	NextPageToken string            `json:"nextPageToken"`
}

func FetchGeminiModels(baseURL, apiKey string, setting dto.ChannelSettings) ([]string, error) {
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %v", err)
	}

	allModels := make([]string, 0)
	nextPageToken := ""
	maxPages := 100 // Safety limit to prevent infinite loops

	for range maxPages {
		url := fmt.Sprintf("%s/v1beta/models", baseURL)
		if nextPageToken != "" {
			url = fmt.Sprintf("%s?pageToken=%s", url, nextPageToken)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("failed to create request: %v", err)
		}

		request.Header.Set("x-goog-api-key", apiKey)

		response, err := client.Do(request)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("request failed: %v", err)
		}

		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			cancel()
			return nil, fmt.Errorf("server returned error %d: %s", response.StatusCode, string(body))
		}

		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		cancel()
		if err != nil {
			return nil, fmt.Errorf("failed to read response: %v", err)
		}

		var modelsResponse GeminiModelsResponse
		if err = common.Unmarshal(body, &modelsResponse); err != nil {
			return nil, fmt.Errorf("failed to parse response: %v", err)
		}

		for _, model := range modelsResponse.Models {
			modelNameValue, ok := model.Name.(string)
			if !ok {
				continue
			}
			modelName := strings.TrimPrefix(modelNameValue, "models/")
			allModels = append(allModels, modelName)
		}

		nextPageToken = modelsResponse.NextPageToken
		if nextPageToken == "" {
			break
		}
	}

	return allModels, nil
}
