package openai

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	ttsBillableCharsHeader      = "X-New-API-TTS-Billable-Chars"
	sttDurationSecondsHeader    = "X-New-API-STT-Duration-Seconds"
	sttInputTokensHeader        = "X-New-API-STT-Input-Tokens"
	sttOutputTokensHeader       = "X-New-API-STT-Output-Tokens"
	maxTTSBillableChars         = 10_000_000
	maxPluginSTTDurationSeconds = 86400
	maxPluginSTTTokens          = 100_000_000
	// maxFiniteAudioDurationSeconds keeps ceil(d)/60*1000 strictly finite so
	// absurd upstream durations saturate cleanly through QuotaRoundChecked
	// without overflowing float64 to +Inf.
	maxFiniteAudioDurationSeconds = 1e300
)

func audioDurationToTokens(durationSeconds float64) (int, *common.QuotaClamp) {
	if math.IsNaN(durationSeconds) || durationSeconds <= 0 {
		return 0, nil
	}
	if math.IsInf(durationSeconds, 1) || durationSeconds > maxFiniteAudioDurationSeconds {
		durationSeconds = maxFiniteAudioDurationSeconds
	}
	return common.QuotaRoundChecked(math.Ceil(durationSeconds) / 60.0 * 1000)
}

func stripInternalAudioHeaders(resp *http.Response) {
	if resp == nil || resp.Header == nil {
		return
	}
	for k := range resp.Header {
		if strings.EqualFold(k, ttsBillableCharsHeader) ||
			strings.EqualFold(k, sttDurationSecondsHeader) ||
			strings.EqualFold(k, sttInputTokensHeader) ||
			strings.EqualFold(k, sttOutputTokensHeader) {
			delete(resp.Header, k)
		}
	}
}

func resolveTTSAudioFormat(info *relaycommon.RelayInfo, resp *http.Response) string {
	if info != nil {
		if audioReq, ok := info.Request.(*dto.AudioRequest); ok && audioReq != nil && strings.TrimSpace(audioReq.ResponseFormat) != "" {
			return strings.ToLower(strings.TrimSpace(audioReq.ResponseFormat))
		}
	}
	if resp != nil {
		mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
		switch strings.ToLower(strings.TrimSpace(mediaType)) {
		case "audio/wav", "audio/x-wav", "audio/wave":
			return "wav"
		case "audio/ogg", "audio/opus":
			return "opus"
		case "audio/flac", "audio/x-flac":
			return "flac"
		case "audio/aac", "audio/x-aac":
			return "aac"
		case "audio/pcm", "audio/l16":
			return "pcm"
		}
	}
	return "mp3"
}

func estimateTTSAudioTokensFromBytes(audioBytes int64, audioFormat string) (int, *common.QuotaClamp) {
	if audioBytes <= 0 {
		return 0, nil
	}
	if audioFormat == "pcm" {
		// PCM 格式没有文件头，根据 OpenAI TTS 的 PCM 参数计算时长
		// 采样率: 24000 Hz, 位深度: 16-bit (2 bytes), 声道数: 1
		const sampleRate = 24000
		const bytesPerSample = 2
		const channels = 1
		duration := float64(audioBytes) / float64(sampleRate*bytesPerSample*channels)
		return audioDurationToTokens(duration)
	}
	sizeInKB := float64(audioBytes) / 1000.0
	return common.QuotaFromFloatChecked(math.Ceil(sizeInKB))
}

func base64DecodedLen(encoded string) int64 {
	trimmed := strings.TrimSpace(encoded)
	if len(trimmed) == 0 {
		return 0
	}
	n := int64(len(trimmed))
	var pad int64
	if strings.HasSuffix(trimmed, "==") {
		pad = 2
	} else if strings.HasSuffix(trimmed, "=") {
		pad = 1
	}
	decoded := (n/4)*3 - pad
	if decoded < 0 {
		return 0
	}
	return decoded
}

type openAIAudioUsagePayload struct {
	dto.Usage
	InputTokenDetails  *dto.InputTokenDetails  `json:"input_token_details"`
	OutputTokenDetails *dto.OutputTokenDetails `json:"output_token_details"`
}

func mergeAudioUsageDetails(dst *dto.Usage, src *openAIAudioUsagePayload) {
	inDetails := src.InputTokensDetails
	if inDetails == nil {
		inDetails = src.InputTokenDetails
	}
	if inDetails != nil {
		if inDetails.AudioTokens > 0 && dst.PromptTokensDetails.AudioTokens == 0 {
			dst.PromptTokensDetails.AudioTokens = min(inDetails.AudioTokens, dst.PromptTokens)
		}
		if inDetails.TextTokens > 0 && dst.PromptTokensDetails.TextTokens == 0 {
			dst.PromptTokensDetails.TextTokens = min(inDetails.TextTokens, dst.PromptTokens)
		}
		if inDetails.CachedTokens > 0 && dst.PromptTokensDetails.CachedTokens == 0 {
			dst.PromptTokensDetails.CachedTokens = min(inDetails.CachedTokens, dst.PromptTokens)
		}
	}
	outDetails := src.OutputTokensDetails
	if outDetails == nil {
		outDetails = src.OutputTokenDetails
	}
	if outDetails != nil {
		if outDetails.AudioTokens > 0 && dst.CompletionTokenDetails.AudioTokens == 0 {
			dst.CompletionTokenDetails.AudioTokens = min(outDetails.AudioTokens, dst.CompletionTokens)
		}
		if outDetails.TextTokens > 0 && dst.CompletionTokenDetails.TextTokens == 0 {
			dst.CompletionTokenDetails.TextTokens = min(outDetails.TextTokens, dst.CompletionTokens)
		}
	}
	maxPrompt := max(dst.PromptTokens, 0)
	maxCompletion := max(dst.CompletionTokens, 0)
	if dst.PromptTokensDetails.AudioTokens < 0 {
		dst.PromptTokensDetails.AudioTokens = 0
	} else if dst.PromptTokensDetails.AudioTokens > maxPrompt {
		dst.PromptTokensDetails.AudioTokens = maxPrompt
	}
	if dst.PromptTokensDetails.TextTokens < 0 {
		dst.PromptTokensDetails.TextTokens = 0
	} else if dst.PromptTokensDetails.TextTokens > maxPrompt {
		dst.PromptTokensDetails.TextTokens = maxPrompt
	}
	if dst.PromptTokensDetails.CachedTokens < 0 {
		dst.PromptTokensDetails.CachedTokens = 0
	} else if dst.PromptTokensDetails.CachedTokens > maxPrompt {
		dst.PromptTokensDetails.CachedTokens = maxPrompt
	}
	if dst.CompletionTokenDetails.AudioTokens < 0 {
		dst.CompletionTokenDetails.AudioTokens = 0
	} else if dst.CompletionTokenDetails.AudioTokens > maxCompletion {
		dst.CompletionTokenDetails.AudioTokens = maxCompletion
	}
	if dst.CompletionTokenDetails.TextTokens < 0 {
		dst.CompletionTokenDetails.TextTokens = 0
	} else if dst.CompletionTokenDetails.TextTokens > maxCompletion {
		dst.CompletionTokenDetails.TextTokens = maxCompletion
	}
}

func OpenaiTTSHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	usage := &dto.Usage{}
	usage.PromptTokens = info.GetEstimatePromptTokens()
	usage.TotalTokens = info.GetEstimatePromptTokens()

	// Defense-in-depth: never trust or forward internal billing headers from HTTP responses.
	stripInternalAudioHeaders(resp)

	if info != nil && info.HasChannelMeta() && info.ChannelType == constant.ChannelTypeTaskPlugin &&
		info.PluginTTSBillableChars >= 1 && info.PluginTTSBillableChars <= maxTTSBillableChars {
		usage.PromptTokens = info.PluginTTSBillableChars
		usage.TotalTokens = info.PluginTTSBillableChars
	}
	// When COUNT_TOKEN=false, pre-consume estimation leaves EstimatePromptTokens at 0.
	// Fall back to counting the parsed AudioRequest input so character-billed TTS
	// expressions (e.g. `p * rate`) still settle non-zero prompt tokens on both JSON
	// and multipart /v1/audio/speech requests.
	if usage.PromptTokens <= 0 && info != nil && c != nil {
		if audioReq, ok := info.Request.(*dto.AudioRequest); ok && audioReq != nil && audioReq.Input != "" {
			if tokens, err := service.CountRequestToken(c, audioReq.GetTokenCountMeta(), info); err == nil && tokens > 0 {
				usage.PromptTokens = tokens
				usage.TotalTokens = tokens
			}
		}
	}

	if info.IsStream {
		for k, v := range resp.Header {
			if !service.ShouldCopyUpstreamHeader(c, k, v) {
				continue
			}
			c.Writer.Header().Set(k, v[0])
		}
		c.Writer.WriteHeader(resp.StatusCode)
		var streamedAudioBytes int64
		helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
			if service.SundaySearch(data, `"usage"`) {
				var streamEvent struct {
					Usage *openAIAudioUsagePayload `json:"usage"`
				}
				if err := common.Unmarshal([]byte(data), &streamEvent); err != nil {
					logger.LogError(c, err.Error())
					sr.Error(err)
				} else if streamEvent.Usage != nil {
					raw := streamEvent.Usage
					inTok := raw.InputTokens
					if inTok == 0 {
						inTok = raw.PromptTokens
					}
					outTok := raw.OutputTokens
					if outTok == 0 {
						outTok = raw.CompletionTokens
					}
					if inTok >= 0 && outTok >= 0 &&
						inTok <= maxPluginSTTTokens && outTok <= maxPluginSTTTokens &&
						(inTok > 0 || outTok > 0) {
						if inTok > 0 {
							usage.PromptTokens = inTok
						}
						if outTok > 0 {
							usage.CompletionTokens = outTok
						}
						usage.PromptTokensDetails = raw.PromptTokensDetails
						usage.CompletionTokenDetails = raw.CompletionTokenDetails
						mergeAudioUsageDetails(usage, raw)
						if usage.PromptTokensDetails.TextTokens == 0 && usage.PromptTokensDetails.AudioTokens == 0 {
							usage.PromptTokensDetails.TextTokens = usage.PromptTokens
						}
						if usage.CompletionTokens > 0 && usage.CompletionTokenDetails.AudioTokens == 0 {
							usage.CompletionTokenDetails.AudioTokens = usage.CompletionTokens
						}
						usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
					}
				}
			}
			if usage.CompletionTokens == 0 && service.SundaySearch(data, `"audio"`) {
				var audioDelta struct {
					Type  string `json:"type"`
					Audio string `json:"audio"`
				}
				if err := common.Unmarshal([]byte(data), &audioDelta); err == nil &&
					audioDelta.Audio != "" &&
					(audioDelta.Type == "" || audioDelta.Type == "speech.audio.delta") {
					decoded := base64DecodedLen(audioDelta.Audio)
					if streamedAudioBytes <= math.MaxInt64-decoded {
						streamedAudioBytes += decoded
					} else {
						streamedAudioBytes = math.MaxInt64
					}
				}
			}
			if err := helper.StringData(c, data); err != nil {
				sr.Error(err)
			}
		})
		if usage.PromptTokensDetails.TextTokens == 0 && usage.PromptTokensDetails.AudioTokens == 0 {
			usage.PromptTokensDetails.TextTokens = usage.PromptTokens
		}
		if usage.CompletionTokens == 0 && streamedAudioBytes > 0 {
			estimatedTokens, clamp := estimateTTSAudioTokensFromBytes(streamedAudioBytes, resolveTTSAudioFormat(info, resp))
			if clamp != nil && info != nil && info.QuotaClamp == nil {
				info.QuotaClamp = clamp
			}
			usage.CompletionTokens = estimatedTokens
			usage.CompletionTokenDetails.AudioTokens = estimatedTokens
		}
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	} else {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		// 读取响应体到缓冲区（成功读取后再写入响应头，避免读取失败时仍向客户端返回 200 并按全额字符扣费）
		bodyBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			logger.LogError(c, common.LogText("failed to read TTS response body: %v", err))
			return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
		}

		for k, v := range resp.Header {
			if !service.ShouldCopyUpstreamHeader(c, k, v) {
				continue
			}
			c.Writer.Header().Set(k, v[0])
		}
		c.Writer.WriteHeader(resp.StatusCode)
		c.Writer.WriteHeaderNow()
		_, err = c.Writer.Write(bodyBytes)
		if err != nil {
			logger.LogError(c, common.LogText("failed to write TTS response: %v", err))
		}

		// 计算音频时长并更新 usage
		audioFormat := resolveTTSAudioFormat(info, resp)

		var duration float64
		var durationErr error

		if audioFormat == "pcm" {
			// PCM 格式没有文件头，根据 OpenAI TTS 的 PCM 参数计算时长
			// 采样率: 24000 Hz, 位深度: 16-bit (2 bytes), 声道数: 1
			const sampleRate = 24000
			const bytesPerSample = 2
			const channels = 1
			duration = float64(len(bodyBytes)) / float64(sampleRate*bytesPerSample*channels)
		} else {
			ext := "." + audioFormat
			reader := bytes.NewReader(bodyBytes)
			duration, durationErr = common.GetAudioDuration(c.Request.Context(), reader, ext)
		}

		usage.PromptTokensDetails.TextTokens = usage.PromptTokens

		if durationErr != nil {
			logger.LogWarn(c, common.LogText("failed to get audio duration: %v", durationErr))
			// 如果无法获取时长，则设置保底的 CompletionTokens，根据body大小计算
			estimatedTokens, clamp := estimateTTSAudioTokensFromBytes(int64(len(bodyBytes)), audioFormat)
			if clamp != nil && info != nil && info.QuotaClamp == nil {
				info.QuotaClamp = clamp
			}
			usage.CompletionTokens = estimatedTokens
			usage.CompletionTokenDetails.AudioTokens = estimatedTokens
		} else if duration > 0 {
			// 计算 token: ceil(duration) / 60.0 * 1000，即每分钟 1000 tokens。
			// duration 解析自上游返回的音频元数据，饱和转换防止 int 回绕。
			completionTokens, clamp := audioDurationToTokens(duration)
			if clamp != nil && info != nil && info.QuotaClamp == nil {
				info.QuotaClamp = clamp
			}
			usage.CompletionTokens = completionTokens
			usage.CompletionTokenDetails.AudioTokens = completionTokens
		}
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	return usage, nil
}

func OpenaiSTTHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, responseFormat string) (*types.NewAPIError, *dto.Usage) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError), nil
	}
	// Defense-in-depth: strip internal billing headers before forwarding headers to client.
	stripInternalAudioHeaders(resp)
	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	var pluginDurationSeconds float64
	if info != nil && info.HasChannelMeta() && info.ChannelType == constant.ChannelTypeTaskPlugin &&
		!math.IsNaN(info.PluginSTTDurationSeconds) && !math.IsInf(info.PluginSTTDurationSeconds, 0) &&
		info.PluginSTTDurationSeconds > 0 && info.PluginSTTDurationSeconds <= maxPluginSTTDurationSeconds {
		pluginDurationSeconds = info.PluginSTTDurationSeconds
	}

	var responseMeta struct {
		Duration *float64          `json:"duration"`
		Usage    common.RawMessage `json:"usage"`
	}
	var jsonUsageDuration float64
	var topLevelDuration float64
	parsedJSON := common.Unmarshal(responseBody, &responseMeta) == nil
	if parsedJSON {
		if len(responseMeta.Usage) > 0 {
			var usageDur struct {
				Type    string   `json:"type"`
				Seconds *float64 `json:"seconds"`
			}
			if err := common.Unmarshal(responseMeta.Usage, &usageDur); err == nil &&
				strings.EqualFold(strings.TrimSpace(usageDur.Type), "duration") &&
				usageDur.Seconds != nil &&
				!math.IsNaN(*usageDur.Seconds) &&
				!math.IsInf(*usageDur.Seconds, 0) &&
				*usageDur.Seconds > 0 {
				jsonUsageDuration = *usageDur.Seconds
			}
		}
		if responseMeta.Duration != nil &&
			!math.IsNaN(*responseMeta.Duration) &&
			!math.IsInf(*responseMeta.Duration, 0) &&
			*responseMeta.Duration > 0 {
			topLevelDuration = *responseMeta.Duration
		}
	}

	billingDurationSeconds := pluginDurationSeconds
	if billingDurationSeconds <= 0 {
		billingDurationSeconds = jsonUsageDuration
	}
	if billingDurationSeconds <= 0 {
		billingDurationSeconds = topLevelDuration
	}
	if billingDurationSeconds > 0 && c != nil {
		c.Set(service.MaaSUpstreamAudioDurationContextKey, billingDurationSeconds)
	}

	if info != nil && info.HasChannelMeta() && info.ChannelType == constant.ChannelTypeTaskPlugin {
		inTok := info.PluginSTTInputTokens
		outTok := info.PluginSTTOutputTokens
		if inTok >= 0 && outTok >= 0 && inTok <= maxPluginSTTTokens && outTok <= maxPluginSTTTokens && (inTok > 0 || outTok > 0) {
			return nil, &dto.Usage{
				PromptTokens:     inTok,
				CompletionTokens: outTok,
				TotalTokens:      inTok + outTok,
			}
		}
	}

	if parsedJSON && pluginDurationSeconds <= 0 && len(responseMeta.Usage) > 0 {
		var parsedRaw openAIAudioUsagePayload
		if err := common.Unmarshal(responseMeta.Usage, &parsedRaw); err == nil && parsedRaw.TotalTokens >= 0 {
			parsedUsage := parsedRaw.Usage
			if parsedUsage.PromptTokens == 0 {
				parsedUsage.PromptTokens = parsedUsage.InputTokens
			}
			if parsedUsage.CompletionTokens == 0 {
				parsedUsage.CompletionTokens = parsedUsage.OutputTokens
			}
			if parsedUsage.PromptTokens >= 0 &&
				parsedUsage.CompletionTokens >= 0 &&
				parsedUsage.InputTokens >= 0 &&
				parsedUsage.OutputTokens >= 0 &&
				parsedUsage.PromptTokens <= maxPluginSTTTokens &&
				parsedUsage.CompletionTokens <= maxPluginSTTTokens &&
				parsedUsage.TotalTokens <= maxPluginSTTTokens*2 &&
				(parsedUsage.PromptTokens > 0 || parsedUsage.CompletionTokens > 0) {
				mergeAudioUsageDetails(&parsedUsage, &parsedRaw)
				parsedUsage.TotalTokens = parsedUsage.PromptTokens + parsedUsage.CompletionTokens
				return nil, &parsedUsage
			}
		}
	}

	usage := &dto.Usage{}
	if billingDurationSeconds > 0 {
		promptTokens, clamp := audioDurationToTokens(billingDurationSeconds)
		if clamp != nil && info != nil && info.QuotaClamp == nil {
			info.QuotaClamp = clamp
		}
		usage.PromptTokens = promptTokens
		usage.TotalTokens = promptTokens
		return nil, usage
	}
	usage.PromptTokens = info.GetEstimatePromptTokens()
	// When COUNT_TOKEN=false, pre-consume estimation leaves EstimatePromptTokens at 0.
	// Fall back to measuring the uploaded audio duration so non-JSON responses
	// (text/srt/vtt) never settle at $0.
	if usage.PromptTokens <= 0 && info != nil && c != nil && c.Request != nil {
		var tokenMeta *types.TokenCountMeta
		if info.Request != nil {
			tokenMeta = info.Request.GetTokenCountMeta()
		}
		if tokenMeta == nil {
			tokenMeta = &types.TokenCountMeta{}
		}
		if tokens, countErr := service.CountRequestToken(c, tokenMeta, info); countErr == nil && tokens > 0 {
			usage.PromptTokens = tokens
		}
	}
	usage.CompletionTokens = 0
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return nil, usage
}
