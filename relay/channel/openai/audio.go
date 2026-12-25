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
		helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
			if service.SundaySearch(data, "usage") {
				var simpleResponse dto.SimpleResponse
				if err := common.Unmarshal([]byte(data), &simpleResponse); err != nil {
					logger.LogError(c, err.Error())
					sr.Error(err)
				} else if simpleResponse.Usage.TotalTokens != 0 {
					usage.PromptTokens = simpleResponse.Usage.InputTokens
					usage.CompletionTokens = simpleResponse.OutputTokens
					usage.TotalTokens = simpleResponse.TotalTokens
				}
			}
			if err := helper.StringData(c, data); err != nil {
				sr.Error(err)
			}
		})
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
		audioFormat := ""
		if audioReq, ok := info.Request.(*dto.AudioRequest); ok && audioReq != nil && strings.TrimSpace(audioReq.ResponseFormat) != "" {
			audioFormat = strings.ToLower(strings.TrimSpace(audioReq.ResponseFormat))
		}
		if audioFormat == "" {
			mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
			switch strings.ToLower(strings.TrimSpace(mediaType)) {
			case "audio/wav", "audio/x-wav", "audio/wave":
				audioFormat = "wav"
			case "audio/ogg", "audio/opus":
				audioFormat = "opus"
			case "audio/flac", "audio/x-flac":
				audioFormat = "flac"
			case "audio/aac", "audio/x-aac":
				audioFormat = "aac"
			case "audio/pcm", "audio/l16":
				audioFormat = "pcm"
			default:
				audioFormat = "mp3"
			}
		}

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
			sizeInKB := float64(len(bodyBytes)) / 1000.0
			estimatedTokens, clamp := common.QuotaFromFloatChecked(math.Ceil(sizeInKB)) // 粗略估算每KB约等于1 token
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
		var parsedUsage dto.Usage
		if err := common.Unmarshal(responseMeta.Usage, &parsedUsage); err == nil && parsedUsage.TotalTokens > 0 {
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
