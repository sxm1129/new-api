package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

const maxMaaSAudioResponseBytes = 64 * 1024 * 1024

// ExecuteMaaSAudioJob dispatches an admitted async MaaS P5 audio synthesis (TTS) or
// transcription (ASR) job to the bound upstream channel via an OpenAI-compatible HTTP
// endpoint and returns a bounded AudioJobExecutionResult for deterministic settlement.
func ExecuteMaaSAudioJob(ctx context.Context, req maas.AudioJobExecutionRequest) (*maas.AudioJobExecutionResult, error) {
	if req.ChannelID <= 0 {
		return nil, fmt.Errorf("%w: channel_id must be positive", maas.ErrInvalidInput)
	}
	if model.DB == nil {
		return nil, fmt.Errorf("%w: channel database is unavailable", maas.ErrMaaSUnavailable)
	}

	var endpointPath string
	switch strings.TrimSpace(req.Operation) {
	case maas.OperationAudioSynthesize:
		endpointPath = "/audio/speech"
	case maas.OperationAudioTranscribe:
		endpointPath = "/audio/transcriptions"
	default:
		return nil, fmt.Errorf("%w: unsupported audio operation %q", maas.ErrInvalidInput, req.Operation)
	}

	ch, err := model.GetChannelById(req.ChannelID, true)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: channel %d not found", maas.ErrNotFound, req.ChannelID)
		}
		return nil, fmt.Errorf("%w: load channel %d: %v", maas.ErrMaaSUnavailable, req.ChannelID, err)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return nil, fmt.Errorf("%w: channel %d is disabled", maas.ErrMaaSUnavailable, req.ChannelID)
	}

	baseURL := strings.TrimSpace(ch.GetBaseURL())
	if baseURL == "" {
		baseURL = strings.TrimSpace(constant.GetChannelBaseURL(ch.Type))
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		return nil, fmt.Errorf("%w: channel %d has no base URL configured", maas.ErrInvalidInput, req.ChannelID)
	}

	apiKey := strings.TrimSpace(ch.Key)
	if ch.ChannelInfo.IsMultiKey {
		nextKey, _, keyErr := ch.GetNextEnabledKey()
		if keyErr != nil {
			return nil, fmt.Errorf("%w: channel %d has no enabled key", maas.ErrMaaSUnavailable, req.ChannelID)
		}
		apiKey = strings.TrimSpace(nextKey)
	}

	if !strings.HasSuffix(baseURL, "/v1") {
		endpointPath = "/v1" + endpointPath
	}
	targetURL := baseURL + endpointPath

	payload := make(map[string]any)
	if raw := strings.TrimSpace(req.RequestBody); raw != "" {
		if err := common.UnmarshalJsonStr(raw, &payload); err != nil {
			return nil, fmt.Errorf("%w: invalid audio job request body JSON: %v", maas.ErrInvalidInput, err)
		}
	}
	envelopeFormat := strings.TrimSpace(req.Format)
	if envelopeFormat == "" {
		if v, ok := payload["format"].(string); ok {
			envelopeFormat = strings.TrimSpace(v)
		}
	}
	for _, envelopeKey := range []string{
		"model_id",
		"operation",
		"scenario",
		"input_characters",
		"audio_duration_seconds",
		"duration_seconds",
		"seconds",
		"audio_bytes",
		"input_asset_ids",
		"idempotency_key",
		"parent_request_id",
		"format",
	} {
		delete(payload, envelopeKey)
	}
	if upstreamModel := strings.TrimSpace(req.UpstreamModel); upstreamModel != "" {
		payload["model"] = upstreamModel
	}
	var sentTTSRunes int64
	if req.Operation == maas.OperationAudioSynthesize {
		rawInput, hasInput := payload["input"]
		if !hasInput || rawInput == nil {
			return nil, fmt.Errorf("%w: input is required for audio.synthesize", maas.ErrInvalidInput)
		}
		sentInput, ok := rawInput.(string)
		if !ok || strings.TrimSpace(sentInput) == "" {
			return nil, fmt.Errorf("%w: input must be a non-empty string for audio.synthesize", maas.ErrInvalidInput)
		}
		sentTTSRunes = int64(utf8.RuneCountInString(sentInput))
		if sentTTSRunes < 1 || sentTTSRunes > maas.MaxTTSInputCharacters {
			return nil, fmt.Errorf("%w: input length %d must be between 1 and %d characters", maas.ErrInvalidInput, sentTTSRunes, maas.MaxTTSInputCharacters)
		}
		delete(payload, "prompt")
		if voice := strings.TrimSpace(req.Voice); voice != "" {
			if _, exists := payload["voice"]; !exists {
				payload["voice"] = voice
			}
		}
		if envelopeFormat != "" {
			if _, exists := payload["response_format"]; !exists {
				payload["response_format"] = envelopeFormat
			}
		}
	}

	var (
		httpReq     *http.Request
		contentType string
	)
	if req.Operation == maas.OperationAudioTranscribe && len(req.InputAssetIDs) > 0 {
		var assetPubID string
		for _, id := range req.InputAssetIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				assetPubID = trimmed
				break
			}
		}
		if assetPubID == "" {
			return nil, fmt.Errorf("%w: input_asset_ids contains no valid asset id", maas.ErrInvalidInput)
		}

		var asset maas.Asset
		if err := model.DB.WithContext(ctx).
			Where("public_id = ? AND organization_id = ? AND project_id = ? AND delivery_state = ? AND deleted_at = 0",
				assetPubID, req.OrganizationID, req.ProjectID, maas.DeliveryStateReady).
			First(&asset).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, fmt.Errorf("%w: ready input audio asset %q not found", maas.ErrInvalidInput, assetPubID)
			}
			return nil, fmt.Errorf("%w: load input audio asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, err)
		}

		rc, err := maas.DefaultAssetStorage().Open(ctx, asset.StorageKey)
		if err != nil {
			return nil, fmt.Errorf("%w: open input audio asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, err)
		}
		assetBytes, readErr := io.ReadAll(io.LimitReader(rc, maas.DefaultMaxAssetBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("%w: read input audio asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, readErr)
		}
		if int64(len(assetBytes)) > maas.DefaultMaxAssetBytes {
			return nil, fmt.Errorf("%w: input audio asset %q exceeds size limit", maas.ErrInvalidInput, assetPubID)
		}

		var multipartBuf bytes.Buffer
		mw := multipart.NewWriter(&multipartBuf)

		mimeType := strings.TrimSpace(asset.MimeType)
		if mimeType == "" {
			mimeType = "audio/mpeg"
		}
		filename := "audio" + audioExtensionForMime(mimeType)
		partHeader := make(textproto.MIMEHeader)
		partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
		partHeader.Set("Content-Type", mimeType)
		part, err := mw.CreatePart(partHeader)
		if err != nil {
			return nil, fmt.Errorf("%w: build multipart audio part: %v", maas.ErrInvalidInput, err)
		}
		if _, err := part.Write(assetBytes); err != nil {
			return nil, fmt.Errorf("%w: write multipart audio bytes: %v", maas.ErrInvalidInput, err)
		}

		if modelVal, ok := payload["model"].(string); ok && strings.TrimSpace(modelVal) != "" {
			_ = mw.WriteField("model", strings.TrimSpace(modelVal))
		}
		respFmt := ""
		if v, ok := payload["response_format"].(string); ok && strings.TrimSpace(v) != "" {
			respFmt = strings.TrimSpace(v)
		} else if envelopeFormat != "" {
			respFmt = envelopeFormat
		}
		if respFmt != "" {
			_ = mw.WriteField("response_format", respFmt)
		}
		for _, optField := range []string{"language", "prompt"} {
			if v, ok := payload[optField].(string); ok && strings.TrimSpace(v) != "" {
				_ = mw.WriteField(optField, strings.TrimSpace(v))
			}
		}
		if temp, ok := payload["temperature"]; ok && temp != nil {
			_ = mw.WriteField("temperature", fmt.Sprint(temp))
		}
		if err := mw.Close(); err != nil {
			return nil, fmt.Errorf("%w: finalize multipart audio request: %v", maas.ErrInvalidInput, err)
		}

		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(multipartBuf.Bytes()))
		if err != nil {
			return nil, fmt.Errorf("%w: build upstream audio multipart request: %v", maas.ErrInvalidInput, err)
		}
		contentType = mw.FormDataContentType()
	} else {
		bodyBytes, err := common.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("%w: marshal upstream audio request: %v", maas.ErrInvalidInput, err)
		}
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, fmt.Errorf("%w: build upstream audio request: %v", maas.ErrInvalidInput, err)
		}
		contentType = "application/json"
	}
	httpReq.Header.Set("Content-Type", contentType)
	if req.Operation == maas.OperationAudioTranscribe {
		httpReq.Header.Set("Accept", "application/json")
	}
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	client := GetHttpClient()
	if client == nil {
		client = http.DefaultClient
	}

	start := time.Now()
	resp, err := client.Do(httpReq)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		return nil, fmt.Errorf("%w: upstream audio request failed: %v", maas.ErrMaaSUnavailable, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxMaaSAudioResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read upstream audio response: %v", maas.ErrMaaSUnavailable, err)
	}
	if len(respBody) > maxMaaSAudioResponseBytes {
		return nil, fmt.Errorf("%w: upstream audio response exceeds %d bytes", maas.ErrMaaSUnavailable, maxMaaSAudioResponseBytes)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: upstream audio endpoint returned status %d", maas.ErrMaaSUnavailable, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: upstream audio endpoint returned status %d", maas.ErrInvalidInput, resp.StatusCode)
	}

	providerReqID := strings.TrimSpace(resp.Header.Get("X-Request-Id"))
	if providerReqID == "" {
		providerReqID = strings.TrimSpace(resp.Header.Get("Request-Id"))
	}

	result := &maas.AudioJobExecutionResult{
		ProviderRequestID: providerReqID,
		HTTPStatus:        resp.StatusCode,
		LatencyMs:         latencyMs,
	}

	switch req.Operation {
	case maas.OperationAudioSynthesize:
		result.OutputAudioBytes = int64(len(respBody))
		result.ActualCharacters = sentTTSRunes
		respCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if strings.Contains(strings.ToLower(respCT), "application/json") {
			parseMaaSAudioUsageTokens(respBody, result)
		}
		if len(respBody) > 0 {
			mimeType := "audio/mpeg"
			if mediaType, _, parseErr := mime.ParseMediaType(respCT); parseErr == nil && mediaType != "" && mediaType != "application/octet-stream" {
				mimeType = strings.ToLower(mediaType)
			}
			suffix, randErr := randomMaaSOutputAssetSuffix()
			if randErr != nil {
				return nil, fmt.Errorf("%w: generate tts output storage key: %v", maas.ErrMaaSUnavailable, randErr)
			}
			storageKey := fmt.Sprintf("org_%d/prj_%d/op_%d_att_%d_%s_tts%s",
				req.OrganizationID, req.ProjectID, req.OperationID, req.AttemptID, suffix, audioExtensionForMime(mimeType))
			size, sha256Hex, putErr := maas.DefaultAssetStorage().Put(ctx, storageKey, bytes.NewReader(respBody), maxMaaSAudioResponseBytes)
			if putErr != nil {
				return nil, fmt.Errorf("%w: persist tts output asset: %v", maas.ErrMaaSUnavailable, putErr)
			}
			result.OutputAssets = append(result.OutputAssets, maas.GeneratedOutputAsset{
				StorageKey: storageKey,
				MimeType:   mimeType,
				SHA256:     sha256Hex,
				Kind:       maas.AssetKindOutput,
				SizeBytes:  size,
			})
		}
	case maas.OperationAudioTranscribe:
		result.ActualDurationSeconds = parseMaaSAudioDurationSeconds(respBody)
		parseMaaSAudioUsageTokens(respBody, result)
		if len(respBody) > 0 {
			suffix, randErr := randomMaaSOutputAssetSuffix()
			if randErr != nil {
				return nil, fmt.Errorf("%w: generate asr output storage key: %v", maas.ErrMaaSUnavailable, randErr)
			}
			storageKey := fmt.Sprintf("org_%d/prj_%d/op_%d_att_%d_%s_asr.json",
				req.OrganizationID, req.ProjectID, req.OperationID, req.AttemptID, suffix)
			size, sha256Hex, putErr := maas.DefaultAssetStorage().Put(ctx, storageKey, bytes.NewReader(respBody), maxMaaSAudioResponseBytes)
			if putErr != nil {
				return nil, fmt.Errorf("%w: persist asr output asset: %v", maas.ErrMaaSUnavailable, putErr)
			}
			result.OutputAssets = append(result.OutputAssets, maas.GeneratedOutputAsset{
				StorageKey: storageKey,
				MimeType:   "application/json",
				SHA256:     sha256Hex,
				Kind:       maas.AssetKindOutput,
				SizeBytes:  size,
			})
		}
	}

	return result, nil
}

func audioExtensionForMime(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/ogg":
		return ".ogg"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return ".m4a"
	case "audio/webm":
		return ".webm"
	case "audio/opus":
		return ".opus"
	case "audio/aac":
		return ".aac"
	case "application/json":
		return ".json"
	default:
		return ".mp3"
	}
}

func parseMaaSAudioDurationSeconds(respBody []byte) int64 {
	for _, path := range []string{"duration", "usage.seconds", "usage.audio_seconds"} {
		v := ojson.GetBytesNoCopy(respBody, path)
		if v.Type != ojson.Number {
			continue
		}
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			continue
		}
		rounded, clamp := common.QuotaRoundChecked(math.Ceil(f))
		if clamp != nil || int64(rounded) > maas.MaxASRAudioDurationSeconds {
			return maas.MaxASRAudioDurationSeconds
		}
		if rounded > 0 {
			return int64(rounded)
		}
	}
	return 0
}

func parseMaaSAudioUsageTokens(respBody []byte, result *maas.AudioJobExecutionResult) {
	result.PromptTokens = firstBoundedAudioTokenCount(respBody, "usage.prompt_tokens", "usage.input_tokens")
	result.CompletionTokens = firstBoundedAudioTokenCount(respBody, "usage.completion_tokens", "usage.output_tokens")
	result.AudioInputTokens = firstBoundedAudioTokenCount(respBody, "usage.prompt_tokens_details.audio_tokens", "usage.input_token_details.audio_tokens")
	result.AudioOutputTokens = firstBoundedAudioTokenCount(respBody, "usage.completion_tokens_details.audio_tokens", "usage.output_token_details.audio_tokens")
}

func firstBoundedAudioTokenCount(respBody []byte, paths ...string) int64 {
	for _, path := range paths {
		v := ojson.GetBytesNoCopy(respBody, path)
		if v.Type != ojson.Number {
			continue
		}
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			continue
		}
		rounded, _ := common.QuotaRoundChecked(f)
		if rounded > 0 {
			return int64(rounded)
		}
	}
	return 0
}
