package gemini

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaymode "github.com/QuantumNous/new-api/relay/constant"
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
	// geminiInlineImageCompletionTokens is the completion estimate for one
	// inline image when upstream reports no completion tokens.
	geminiInlineImageCompletionTokens = 1400
	// geminiAudioTokensPerSecond is Gemini's audio token rate: "Audio tokens
	// correspond to 25 tokens per second of audio"
	// (ai.google.dev/gemini-api/docs/pricing).
	geminiAudioTokensPerSecond = 25
	minGeminiImageTokenDelta   = 200
	geminiImageTokensPerImage  = 1000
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
func patchGeminiZeroCompletionUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, responseText string, inlineOutput geminiInlineOutput) {
	if usage == nil || usage.CompletionTokens > 0 {
		return
	}
	inlineTokens, _, _ := inlineOutput.estimate()
	if responseText == "" && inlineTokens == 0 {
		return
	}
	modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
	estimated := service.ResponseText2Usage(c, responseText, modelName, usage.PromptTokens)
	usage.CompletionTokens = estimated.CompletionTokens
	usedInline, imageTokens, audioTokens := inlineOutput.addInlineCompletion(usage)
	usage.TotalTokens = common.QuotaFromFloat(float64(usage.PromptTokens) + float64(usage.CompletionTokens))
	// Settlement prefers BillingUsage, so fill the missing completion in the
	// original upstream dialect without discarding cache or modality details.
	if usage.BillingUsage != nil {
		// 回包仍按原逻辑补候选数。计费要保留已含推理或可从总量推导输出的快照，
		// 也不能把全零快照补成仅含输出的有效用量，从而丢掉外层输入。
		if native, ok := usage.BillingUsage.CanonicalUsage(); !ok || native.CompletionTokens > 0 {
			billed := *usage
			if info != nil {
				info.Generation.Usage = &billed
			}
		}
		clone := dto.CloneBillingUsageWithEstimatedCompletion(usage.BillingUsage, usage.CompletionTokens)
		addBillingUsageFallbackImageTokens(clone, imageTokens)
		if usedInline && clone != nil && clone.GeminiUsageMetadata != nil {
			// Settlement sums every AUDIO entry, so the inline estimate replaces
			// any upstream AUDIO entry (or clears it when only images were estimated).
			metadata := clone.GeminiUsageMetadata
			metadata.CandidatesTokensDetails = slices.DeleteFunc(metadata.CandidatesTokensDetails, func(detail dto.GeminiPromptTokensDetails) bool {
				return strings.EqualFold(strings.TrimSpace(detail.Modality), "AUDIO")
			})
			if audioTokens > 0 {
				metadata.CandidatesTokensDetails = append(metadata.CandidatesTokensDetails, dto.GeminiPromptTokensDetails{Modality: "AUDIO", TokenCount: audioTokens})
			}
		}
		usage.BillingUsage = clone
	} else {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
}

func patchGeminiUnaccountedImages(c *gin.Context, usage *dto.Usage, unaccountedImageCount int) {
	if usage == nil || unaccountedImageCount <= 0 {
		return
	}
	addedTokens := common.QuotaFromFloat(float64(unaccountedImageCount) * geminiInlineImageCompletionTokens)
	usage.CompletionTokens = common.QuotaFromFloat(float64(usage.CompletionTokens) + float64(addedTokens))
	usage.CompletionTokenDetails.ImageTokens = common.QuotaFromFloat(float64(usage.CompletionTokenDetails.ImageTokens) + float64(addedTokens))
	usage.TotalTokens = common.QuotaFromFloat(float64(usage.PromptTokens) + float64(usage.CompletionTokens))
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

// observeGeminiResponse 在客户端转换之前读取每个原生响应或流帧。finishReason
// 既可能表示正常结束，也可能是拒绝或生成失败。后续帧不能抹掉已经生成的内容。
func observeGeminiResponse(c *gin.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse, raw []byte, grounding *geminiGroundingCounter) {
	if info == nil || response == nil {
		return
	}
	info.ObserveResponseModel(ojson.GetBytes(raw, "modelVersion").Str)
	if len(response.Candidates) == 0 {
		if feedback := response.PromptFeedback; feedback != nil && feedback.BlockReason != nil {
			info.PerformanceBusinessRejection = true
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *feedback.BlockReason))
			}
		}
		if failure := ojson.GetBytes(raw, "error"); failure.IsObject() {
			info.StreamStatus.MarkFailed(failure.Get("status").Str, "", int(failure.Get("code").Int()))
		}
	}
	finished := false
	for _, candidate := range response.Candidates {
		info.Generation.HasOutput = info.Generation.HasOutput || slices.ContainsFunc(candidate.Content.Parts, geminiPartHasOutput)
		if candidate.FinishReason == nil {
			continue
		}
		switch reason := *candidate.FinishReason; reason {
		case "", "FINISH_REASON_UNSPECIFIED":
			continue
		case "MALFORMED_FUNCTION_CALL", "MALFORMED_RESPONSE", "NO_IMAGE", "IMAGE_OTHER", "UNEXPECTED_TOOL_CALL":
			info.StreamStatus.MarkFailed(reason, "", 0)
			continue
		case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
			info.PerformanceBusinessRejection = true
		}
		finished = true
		info.StreamStatus.MarkCompleted()
	}
	if info.StreamStatus == nil {
		info.Generation.JSONUnfinished = !finished
	}
	// Commit on every frame so a client abort keeps the queries seen so far.
	grounding.observe(response)
	grounding.commit(info)
	countGeminiBillableFunctionCalls(info, response)
}

// Some delivered parts, such as executable code or non-PCM audio, don't
// contribute to the local token estimate. An empty part is just metadata.
func geminiPartHasOutput(part dto.GeminiPart) bool {
	return part.Text != "" || part.FunctionCall != nil || part.FunctionResponse != nil ||
		part.InlineData != nil && strings.TrimSpace(part.InlineData.Data) != "" ||
		part.FileData != nil && part.FileData.FileUri != "" ||
		part.ExecutableCode != nil && part.ExecutableCode.Code != "" ||
		part.CodeExecutionResult != nil && (part.CodeExecutionResult.Output != "" || part.CodeExecutionResult.Outcome != "") ||
		len(part.ThoughtSignature) > 0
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
			info.CountBillableToolCallOnce(dto.BuildInCallFunctionCall, part.FunctionCall.FunctionName, part.FunctionCall.ID)
		}
	}
}

// Only native generation forwards every candidate. Other protocols can discard
// parts during conversion, and a flat request price must not become a unit price.
func billsGeminiImages(info *relaycommon.RelayInfo) bool {
	return info != nil && info.RelayMode == relaymode.RelayModeGemini &&
		info.TieredBillingSnapshot != nil && info.TieredBillingSnapshot.EstimatedImageCount != nil
}

// decodeGeminiResponse 统一处理原生、Chat、Claude 和 Responses 使用的非流式回包。
func decodeGeminiResponse(c *gin.Context, info *relaycommon.RelayInfo, body []byte, response *dto.GeminiChatResponse) (*dto.Usage, *types.NewAPIError) {
	if err := common.Unmarshal(body, response); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	var grounding geminiGroundingCounter
	observeGeminiResponse(c, info, response, body, &grounding)
	usage := buildUsageFromGeminiResponse(c, info, response)
	return &usage, nil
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
	if int64(candidateCompletionTokens) >= int64(validImageCount)*int64(geminiImageTokensPerImage) {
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
	var usage *dto.Usage
	if metadata := response.GetUsageMetadata(); dto.HasGeminiUsageMetadataTokens(metadata) {
		mapped := buildUsageFromGeminiMetadata(metadata, info.GetEstimatePromptTokens())
		usage = &mapped
	}
	perImage := billsGeminiImages(info)
	var inlineOutput geminiInlineOutput
	if knownImageCount >= 0 {
		inlineOutput.images = knownImageCount
		if perImage {
			inlineOutput.observe(response)
		}
	} else {
		inlineOutput.observe(response)
	}
	if perImage {
		info.UpdateImageCount(inlineOutput.rendered)
	}
	if usage != nil {
		if usage.CompletionTokens == 0 {
			patchGeminiZeroCompletionUsage(c, info, usage, geminiResponseUsageText(response), inlineOutput)
		} else if unaccounted := geminiUnaccountedInlineImageCount(info, response, usage, inlineOutput.images); unaccounted > 0 {
			patchGeminiUnaccountedImages(c, usage, unaccounted)
		}
		return *usage
	}
	modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
	usage = service.ResponseText2Usage(c, geminiResponseUsageText(response), modelName, info.GetEstimatePromptTokens())
	if usedInline, _, _ := inlineOutput.addInlineCompletion(usage); usedInline {
		usage.TotalTokens = common.QuotaFromFloat(float64(usage.PromptTokens) + float64(usage.CompletionTokens))
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}
	attachEstimatedGeminiBillingUsage(usage)
	return *usage
}

func isValidNonEmptyBase64(rawData string) bool {
	if n, err := base64.StdEncoding.ValidateString(rawData); err == nil && n > 0 {
		return true
	}
	n, err := base64.RawStdEncoding.ValidateString(rawData)
	return err == nil && n > 0
}

func geminiInlineImagePayload(part dto.GeminiPart) (string, bool) {
	if part.Thought || part.InlineData == nil {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(part.InlineData.MimeType)
	if err != nil || !strings.HasPrefix(mediaType, "image/") {
		return "", false
	}
	rawData := strings.TrimSpace(part.InlineData.Data)
	if rawData == "" || !isValidNonEmptyBase64(rawData) {
		return "", false
	}
	return rawData, true
}

func geminiResponseInlineImageCount(response *dto.GeminiChatResponse) int {
	var inlineOutput geminiInlineOutput
	inlineOutput.observe(response)
	return inlineOutput.images
}

// geminiInlineOutput estimates the completion tokens of inline media when
// upstream usageMetadata does not report them. Each non-thought, valid base64
// image/* part counts geminiInlineImageCompletionTokens. PCM audio (audio/l16
// or audio/pcm with a rate, as Gemini TTS returns) counts
// geminiAudioTokensPerSecond, with its length taken from the 16-bit sample
// count. Other audio has no measurable length here and other media is not
// image output, so both add nothing.
type geminiInlineOutput struct {
	rendered int64 // Excludes thought images and wildcard image/* types.
	images   int
	audio    time.Duration
}

func (o *geminiInlineOutput) observe(response *dto.GeminiChatResponse) {
	if response == nil {
		return
	}
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.InlineData == nil {
				continue
			}
			mediaType, params, err := mime.ParseMediaType(part.InlineData.MimeType)
			if err != nil {
				continue
			}
			if strings.HasPrefix(mediaType, "image/") {
				if part.Thought {
					continue
				}
				rawData := strings.TrimSpace(part.InlineData.Data)
				if rawData != "" && isValidNonEmptyBase64(rawData) {
					o.images++
					if mediaType != "image/*" {
						o.rendered++
					}
				}
				continue
			}
			o.audio += geminiPCMDuration(mediaType, params, part.InlineData.Data)
		}
	}
}

func (o geminiInlineOutput) imageTokens() int {
	if o.images <= 0 {
		return 0
	}
	return common.QuotaFromFloat(float64(o.images) * geminiInlineImageCompletionTokens)
}

func (o geminiInlineOutput) audioTokens() int {
	if o.audio <= 0 {
		return 0
	}
	secs := int64(o.audio / time.Second)
	rem := int64(o.audio % time.Second)
	remTokens := (rem*geminiAudioTokensPerSecond + int64(time.Second) - 1) / int64(time.Second)
	return common.QuotaFromFloat(float64(secs)*geminiAudioTokensPerSecond + float64(remTokens))
}

func (o geminiInlineOutput) estimate() (completionTokens int, imageTokens int, audioTokens int) {
	imageTokens = o.imageTokens()
	audioTokens = o.audioTokens()
	completionTokens = common.QuotaFromFloat(float64(imageTokens) + float64(audioTokens))
	if imageTokens > completionTokens {
		imageTokens = completionTokens
	}
	audioTokens = min(audioTokens, completionTokens-imageTokens)
	return completionTokens, imageTokens, audioTokens
}

// addInlineCompletion adds estimated image and PCM audio output tokens onto
// usage when upstream reported no completion tokens (preserving any locally
// estimated text tokens already in usage.CompletionTokens). It reports whether
// any inline estimate was applied along with the added image and audio tokens.
func (o geminiInlineOutput) addInlineCompletion(usage *dto.Usage) (used bool, imageTokens int, audioTokens int) {
	completionTokens, imageTokens, audioTokens := o.estimate()
	if completionTokens == 0 || usage == nil {
		return false, 0, 0
	}
	usage.CompletionTokens = common.QuotaFromFloat(float64(usage.CompletionTokens) + float64(completionTokens))
	if imageTokens > 0 {
		usage.CompletionTokenDetails.ImageTokens = common.QuotaFromFloat(float64(usage.CompletionTokenDetails.ImageTokens) + float64(imageTokens))
	}
	if audioTokens > 0 {
		usage.CompletionTokenDetails.AudioTokens = common.QuotaFromFloat(float64(usage.CompletionTokenDetails.AudioTokens) + float64(audioTokens))
	}
	return true, imageTokens, audioTokens
}

// geminiPCMDuration returns the length of base64 16-bit PCM audio, or 0 when
// the mediaType is not PCM, its rate or channel count is implausible, or the
// data is not valid base64 holding whole 16-bit samples.
func geminiPCMDuration(mediaType string, params map[string]string, data string) time.Duration {
	if mediaType != "audio/l16" && mediaType != "audio/pcm" {
		return 0
	}
	rate, err := strconv.Atoi(params["rate"])
	if err != nil || rate < 8000 || rate > 192000 {
		return 0
	}
	channels := 1
	if value, ok := params["channels"]; ok {
		channels, err = strconv.Atoi(value)
		if err != nil || channels < 1 || channels > 8 {
			return 0
		}
	}
	decodedLen, err := base64.StdEncoding.ValidateString(data)
	if err != nil || decodedLen == 0 {
		return 0
	}
	pcmBytes := int64(decodedLen)
	bytesPerSecond := int64(rate * channels * 2)
	if pcmBytes%int64(channels*2) != 0 {
		return 0
	}
	return time.Duration(pcmBytes/bytesPerSecond)*time.Second +
		time.Duration(pcmBytes%bytesPerSecond)*time.Second/time.Duration(bytesPerSecond)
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
	var inlineOutput geminiInlineOutput
	var unaccountedImageCount int
	var lastCandidatesTokens int
	var lastImageModalityTokens int
	var hasBillableUsageMetadata bool
	var hasDeliveredOutput bool
	var downstreamStopped bool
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

		if !callback(data, &geminiResponse) {
			if isGeminiDownstreamStop(c, info) {
				downstreamStopped = true
				// Upstream already generated this frame before the client
				// disconnected; observe its metadata and media so settlement
				// keeps charges for work already completed upstream (e.g. extra images).
				observeGeminiResponse(c, info, &geminiResponse, common.StringToByteSlice(data), &grounding)
				inlineOutput.observe(&geminiResponse)
				sr.Stop(nil)
				return
			}
			streamErr = errors.New("Gemini stream callback stopped")
			sr.Stop(streamErr)
			return
		}

		// Count a frame only after the callback has written it. A client abort
		// keeps queries and tokens from frames that already reached the client.
		observeGeminiResponse(c, info, &geminiResponse, common.StringToByteSlice(data), &grounding)

		chunkImagesBefore := inlineOutput.images
		inlineOutput.observe(&geminiResponse)
		chunkImageCount := inlineOutput.images - chunkImagesBefore
		unaccountedImageCount += chunkImageCount

		chunkText := geminiResponseUsageText(&geminiResponse)
		chunkCandidateText := geminiResponseCandidateUsageText(&geminiResponse)
		if info.Generation.HasOutput || chunkText != "" || inlineOutput.images > 0 || inlineOutput.audio > 0 {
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
	info.Generation.DownstreamStopped = downstreamStopped

	if billsGeminiImages(info) {
		end := info.StreamStatus.OutcomeSnapshot()
		// EOF without a finish reason can be a truncated response.
		finished := end.EndReason == relaycommon.StreamEndReasonDone ||
			(end.EndReason == relaycommon.StreamEndReasonEOF && end.Response == relaycommon.ResponseOutcomeCompleted)
		// The scanner can reach DONE or EOF with images still queued for a disconnected client.
		canReduce := finished && !end.HasErrors && !downstreamStopped
		if canReduce || inlineOutput.rendered > int64(info.RequestedImageCount()) {
			info.UpdateImageCount(inlineOutput.rendered)
		}
	}

	if usage.CompletionTokens > 0 || responseText.Len() > 0 || inlineOutput.images > 0 || inlineOutput.audio > 0 || info.Generation.HasOutput {
		hasDeliveredOutput = true
	}

	// Hard transport cutoffs (scanner read error, timeout, panic, ping failure)
	// or an empty upstream stream that ended with zero SSE events (excluding a
	// clean [DONE]) cannot settle as a normal reply when no output was delivered.
	// A stream that delivered 1+ valid JSON SSE frames and closed on clean EOF
	// without finishReason keeps its upstream usage so service.settleUsageQuota
	// can apply NoChargeEmptyFailure uniformly.
	transportCutOff := isGeminiTransportCutOff(info.StreamStatus)
	emptyNoEvent := info.StreamStatus != nil && info.StreamStatus.EndedWithoutEvent() &&
		info.StreamStatus.EndReason != relaycommon.StreamEndReasonDone

	if !hasDeliveredOutput && (streamErr != nil || transportCutOff || emptyNoEvent) {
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
		return &dto.Usage{}, helper.UpstreamStreamCutOffError()
	}

	if !hasBillableUsageMetadata {
		modelName := cmp.Or(info.GetUpstreamModelName(), info.GetOriginModelName())
		usage = service.ResponseText2Usage(c, responseText.String(), modelName, info.GetEstimatePromptTokens())
		if usedInline, _, _ := inlineOutput.addInlineCompletion(usage); usedInline {
			usage.TotalTokens = common.QuotaFromFloat(float64(usage.PromptTokens) + float64(usage.CompletionTokens))
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
			}
		}
		attachEstimatedGeminiBillingUsage(usage)
	} else if usage.CompletionTokens == 0 {
		patchGeminiZeroCompletionUsage(c, info, usage, responseText.String(), inlineOutput)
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
	if !hasDeliveredOutput && info.PerformanceBusinessRejection && info.StreamStatus != nil {
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	if info.StreamStatus != nil && !info.StreamStatus.IsNormalEnd() {
		logger.LogWarn(c, common.LogText("Gemini stream ended unexpectedly: %s", info.StreamStatus.Summary()))
	}

	return usage, nil
}

func isGeminiTransportCutOff(status *relaycommon.StreamStatus) bool {
	if status == nil || status.ResponseFailed() {
		return false
	}
	switch status.ResponseOutcome() {
	case string(relaycommon.ResponseOutcomeCompleted), string(relaycommon.ResponseOutcomeIncomplete), string(relaycommon.ResponseOutcomeCancelled):
		return false
	}
	switch status.EndReason {
	case relaycommon.StreamEndReasonScannerErr, relaycommon.StreamEndReasonTimeout, relaycommon.StreamEndReasonPanic, relaycommon.StreamEndReasonPingFail:
		return true
	default:
		return false
	}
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
	sawToolCall := false
	finishEmitted := false
	toolCallIndexByChoice := make(map[int]map[string]int)
	nextToolCallIndexByChoice := make(map[int]int)

	usage, err := geminiStreamHandler(c, info, resp, func(data string, geminiResponse *dto.GeminiChatResponse) bool {
		response, isStop := streamResponseGeminiChat2OpenAI(geminiResponse)

		response.Id = id
		response.Created = createAt
		response.Model = info.UpstreamModelName

		hasUpstreamFinish := isStop
		upstreamNonStopReason := ""
		hasDelta := false
		for choiceIdx := range response.Choices {
			choice := &response.Choices[choiceIdx]
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				hasUpstreamFinish = true
				if upstreamNonStopReason == "" {
					upstreamNonStopReason = *choice.FinishReason
				}
				choice.FinishReason = nil
			}
			choiceKey := choice.Index
			if len(choice.Delta.ToolCalls) > 0 {
				sawToolCall = true
			}
			for toolIdx := range choice.Delta.ToolCalls {
				tool := &choice.Delta.ToolCalls[toolIdx]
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
			if choice.Delta.GetContentString() != "" ||
				choice.Delta.GetReasoningContent() != "" ||
				len(choice.Delta.ToolCalls) > 0 ||
				len(choice.Delta.Annotations) > 0 {
				hasDelta = true
			}
		}

		if upstreamNonStopReason != "" {
			finishReason = upstreamNonStopReason
		} else if sawToolCall && finishReason == constant.FinishReasonStop {
			finishReason = constant.FinishReasonToolCalls
		}

		logger.LogDebug(c, "info.SendResponseCount = %d", info.SendResponseCount)
		if info.SendResponseCount == 0 && (hasDelta || hasUpstreamFinish) {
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
				response.ClearToolCalls()
			}
			if err := handleStream(c, info, emptyResponse); err != nil {
				logger.LogError(c, err.Error())
				return false
			}
		}

		if hasDelta && !finishEmitted {
			if err := handleStream(c, info, response); err != nil {
				logger.LogError(c, err.Error())
				return false
			}
		}
		if hasUpstreamFinish && !finishEmitted {
			if info.RelayFormat != types.RelayFormatClaude {
				if err := handleStream(c, info, helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason)); err != nil {
					// The model frame is already on the wire. A failed stop marker
					// must not drop that frame from the bill.
					logger.LogError(c, err.Error())
				}
				finishEmitted = true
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
	if isGeminiTransportCutOff(info.StreamStatus) {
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

	if info.RelayFormat != types.RelayFormatClaude && info.SendResponseCount > 0 && !finishEmitted && !isGeminiDownstreamStop(c, info) {
		_ = handleStream(c, info, helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason))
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
	usage, apiErr := decodeGeminiResponse(c, info, responseBody, &geminiResponse)
	if apiErr != nil {
		return nil, apiErr
	}
	if len(geminiResponse.Candidates) == 0 {
		var newAPIError *types.NewAPIError
		if geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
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
		if service.HasMaaSAdmittedOperation(c) {
			return usage, newAPIError
		}

		switch info.RelayFormat {
		case types.RelayFormatClaude:
			c.JSON(newAPIError.StatusCode, gin.H{
				"type":  "error",
				"error": newAPIError.ToClaudeError(common.UpstreamAddresses(c)...),
			})
		default:
			c.JSON(newAPIError.StatusCode, gin.H{
				"error": newAPIError.ToOpenAIError(common.UpstreamAddresses(c)...),
			})
		}
		return usage, nil
	}
	fullTextResponse := responseGeminiChat2OpenAI(c, &geminiResponse)
	fullTextResponse.Model = info.UpstreamModelName

	fullTextResponse.Usage = *usage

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

	return usage, nil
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
	generatedImages := len(openAIResponse.Data)
	info.UpdateImageCount(int64(generatedImages))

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
	promptTokens := common.QuotaFromFloat(float64(imageTokens) * float64(generatedImages))

	usage := &dto.Usage{
		PromptTokens:     promptTokens, // each generated image has fixed 258 tokens
		CompletionTokens: 0,            // image generation does not calculate completion tokens
		TotalTokens:      promptTokens,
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
