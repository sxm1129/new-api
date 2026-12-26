package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

const maxMaaSImageResponseBytes = 64 * 1024 * 1024

// ExecuteMaaSImageJob dispatches an admitted async MaaS P3 image generation or edit job
// to the bound upstream channel using an OpenAI-compatible HTTP request and parses the
// actual image payloads (URLs and b64_json counts) without relying on data.#.
func ExecuteMaaSImageJob(ctx context.Context, req maas.ImageJobExecutionRequest) (*maas.ImageJobExecutionResult, error) {
	if req.ChannelID <= 0 {
		return nil, fmt.Errorf("%w: channel_id must be positive", maas.ErrInvalidInput)
	}
	if model.DB == nil {
		return nil, fmt.Errorf("%w: channel database is unavailable", maas.ErrMaaSUnavailable)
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

	endpointPath := "/images/generations"
	if req.Operation == maas.OperationImageEdit {
		endpointPath = "/images/edits"
	}
	if !strings.HasSuffix(baseURL, "/v1") {
		endpointPath = "/v1" + endpointPath
	}
	targetURL := baseURL + endpointPath

	payload := make(map[string]any)
	if raw := strings.TrimSpace(req.RequestBody); raw != "" {
		if err := common.UnmarshalJsonStr(raw, &payload); err != nil {
			return nil, fmt.Errorf("%w: invalid image job request body JSON: %v", maas.ErrInvalidInput, err)
		}
	}
	var cleanedParams map[string]any
	for topKey, rawVal := range payload {
		switch {
		case strings.EqualFold(topKey, "model_id"),
			strings.EqualFold(topKey, "operation"),
			strings.EqualFold(topKey, "scenario"),
			strings.EqualFold(topKey, "image_count"),
			strings.EqualFold(topKey, "n"),
			strings.EqualFold(topKey, "input_asset_ids"),
			strings.EqualFold(topKey, "idempotency_key"),
			strings.EqualFold(topKey, "parent_request_id"):
			delete(payload, topKey)
		case strings.EqualFold(topKey, "parameters"):
			delete(payload, topKey)
			if rawVal == nil {
				continue
			}
			paramsMap, ok := rawVal.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: parameters must be a JSON object", maas.ErrInvalidInput)
			}
			for k := range paramsMap {
				if strings.EqualFold(k, "n") || strings.EqualFold(k, "image_count") {
					delete(paramsMap, k)
				}
			}
			if len(paramsMap) > 0 {
				if cleanedParams == nil {
					cleanedParams = make(map[string]any, len(paramsMap))
				}
				maps.Copy(cleanedParams, paramsMap)
			}
		}
	}
	if len(cleanedParams) > 0 {
		payload["parameters"] = cleanedParams
	}
	if upstreamModel := strings.TrimSpace(req.UpstreamModel); upstreamModel != "" {
		payload["model"] = upstreamModel
	}
	imageCount := min(max(req.ImageCount, 1), maas.MaxImageCount)
	payload["n"] = imageCount

	var (
		httpReq     *http.Request
		contentType string
	)
	if req.Operation == maas.OperationImageEdit && len(req.InputAssetIDs) > 0 {
		var cleanAssetIDs []string
		for _, id := range req.InputAssetIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				cleanAssetIDs = append(cleanAssetIDs, trimmed)
			}
		}
		if len(cleanAssetIDs) == 0 {
			return nil, fmt.Errorf("%w: input_asset_ids contains no valid asset id", maas.ErrInvalidInput)
		}

		var multipartBuf bytes.Buffer
		mw := multipart.NewWriter(&multipartBuf)
		storage := maas.DefaultAssetStorage()

		for idx, assetPubID := range cleanAssetIDs {
			if idx > 1 {
				break
			}
			var asset maas.Asset
			if err := model.DB.WithContext(ctx).
				Where("public_id = ? AND organization_id = ? AND project_id = ? AND delivery_state = ? AND deleted_at = 0",
					assetPubID, req.OrganizationID, req.ProjectID, maas.DeliveryStateReady).
				First(&asset).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, fmt.Errorf("%w: ready input image asset %q not found", maas.ErrInvalidInput, assetPubID)
				}
				return nil, fmt.Errorf("%w: load input image asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, err)
			}

			fieldName := "image"
			if idx == 1 {
				if asset.Kind != maas.AssetKindMask {
					continue
				}
				fieldName = "mask"
			}

			rc, err := storage.Open(ctx, asset.StorageKey)
			if err != nil {
				return nil, fmt.Errorf("%w: open input image asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, err)
			}
			assetBytes, readErr := io.ReadAll(io.LimitReader(rc, maas.DefaultMaxAssetBytes+1))
			_ = rc.Close()
			if readErr != nil {
				return nil, fmt.Errorf("%w: read input image asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, readErr)
			}
			if int64(len(assetBytes)) > maas.DefaultMaxAssetBytes {
				return nil, fmt.Errorf("%w: input image asset %q exceeds size limit", maas.ErrInvalidInput, assetPubID)
			}

			mimeType := strings.TrimSpace(asset.MimeType)
			if mimeType == "" {
				mimeType = "image/png"
			}
			filename := fieldName + imageExtensionForMime(mimeType)
			partHeader := make(textproto.MIMEHeader)
			partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, fieldName, filename))
			partHeader.Set("Content-Type", mimeType)
			part, err := mw.CreatePart(partHeader)
			if err != nil {
				return nil, fmt.Errorf("%w: build multipart image part: %v", maas.ErrInvalidInput, err)
			}
			if _, err := part.Write(assetBytes); err != nil {
				return nil, fmt.Errorf("%w: write multipart image bytes: %v", maas.ErrInvalidInput, err)
			}
		}

		if promptVal, ok := payload["prompt"].(string); ok && strings.TrimSpace(promptVal) != "" {
			_ = mw.WriteField("prompt", strings.TrimSpace(promptVal))
		}
		if modelVal, ok := payload["model"].(string); ok && strings.TrimSpace(modelVal) != "" {
			_ = mw.WriteField("model", strings.TrimSpace(modelVal))
		}
		_ = mw.WriteField("n", strconv.Itoa(imageCount))
		for _, optField := range []string{"size", "quality", "response_format", "background"} {
			if v, ok := payload[optField].(string); ok && strings.TrimSpace(v) != "" {
				_ = mw.WriteField(optField, strings.TrimSpace(v))
			}
		}
		if err := mw.Close(); err != nil {
			return nil, fmt.Errorf("%w: finalize multipart image edit request: %v", maas.ErrInvalidInput, err)
		}

		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(multipartBuf.Bytes()))
		if err != nil {
			return nil, fmt.Errorf("%w: build upstream image edit multipart request: %v", maas.ErrInvalidInput, err)
		}
		contentType = mw.FormDataContentType()
	} else {
		bodyBytes, err := common.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("%w: marshal upstream image request: %v", maas.ErrInvalidInput, err)
		}

		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, fmt.Errorf("%w: build upstream image request: %v", maas.ErrInvalidInput, err)
		}
		contentType = "application/json"
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "application/json")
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
		return nil, fmt.Errorf("%w: upstream image request failed: %v", maas.ErrMaaSUnavailable, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxMaaSImageResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read upstream image response: %v", maas.ErrMaaSUnavailable, err)
	}
	if len(respBody) > maxMaaSImageResponseBytes {
		return nil, fmt.Errorf("%w: upstream image response exceeds %d bytes", maas.ErrMaaSUnavailable, maxMaaSImageResponseBytes)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: upstream image endpoint returned status %d", maas.ErrMaaSUnavailable, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: upstream image endpoint returned status %d", maas.ErrInvalidInput, resp.StatusCode)
	}

	providerReqID := strings.TrimSpace(resp.Header.Get("X-Request-Id"))
	if providerReqID == "" {
		providerReqID = strings.TrimSpace(resp.Header.Get("Request-Id"))
	}

	actualCount, outputURLs, b64OnlyCount, b64Payloads := parseMaaSOpenAIImagePayloads(respBody)
	promptTokens, completionTokens, imageInputTokens, imageOutputTokens := parseMaaSImageUsageTokens(respBody)
	var outputAssets []maas.GeneratedOutputAsset
	if len(b64Payloads) > 0 {
		storage := maas.DefaultAssetStorage()
		cleanupWrittenAssets := func() {
			if len(outputAssets) == 0 || storage == nil {
				return
			}
			delCtx, delCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer delCancel()
			for _, a := range outputAssets {
				if key := strings.TrimSpace(a.StorageKey); key != "" {
					_ = storage.Delete(delCtx, key)
				}
			}
		}
		for idx, rawB64 := range b64Payloads {
			mimeType := "image/png"
			encoded := rawB64
			if strings.HasPrefix(encoded, "data:") {
				if meta, dataPart, ok := strings.Cut(encoded, ","); ok {
					encoded = strings.TrimSpace(dataPart)
					if media, _, _ := strings.Cut(strings.TrimPrefix(meta, "data:"), ";"); strings.TrimSpace(media) != "" {
						mimeType = strings.ToLower(strings.TrimSpace(media))
					}
				}
			}
			decoded, decErr := base64.StdEncoding.DecodeString(encoded)
			if decErr != nil {
				decoded, decErr = base64.RawStdEncoding.DecodeString(encoded)
			}
			if decErr != nil {
				cleanupWrittenAssets()
				return nil, fmt.Errorf("%w: decode upstream image b64_json[%d]: %v", maas.ErrMaaSUnavailable, idx, decErr)
			}
			suffix, randErr := randomMaaSOutputAssetSuffix()
			if randErr != nil {
				cleanupWrittenAssets()
				return nil, fmt.Errorf("%w: generate image output storage key: %v", maas.ErrMaaSUnavailable, randErr)
			}
			storageKey := fmt.Sprintf("org_%d/prj_%d/op_%d_att_%d_%s_img_%d%s",
				req.OrganizationID, req.ProjectID, req.OperationID, req.AttemptID, suffix, idx, imageExtensionForMime(mimeType))
			size, sha256Hex, putErr := storage.Put(ctx, storageKey, bytes.NewReader(decoded), maxMaaSImageResponseBytes)
			if putErr != nil {
				cleanupWrittenAssets()
				return nil, fmt.Errorf("%w: persist image b64_json[%d] output asset: %v", maas.ErrMaaSUnavailable, idx, putErr)
			}
			outputAssets = append(outputAssets, maas.GeneratedOutputAsset{
				StorageKey: storageKey,
				MimeType:   mimeType,
				SHA256:     sha256Hex,
				Kind:       maas.AssetKindOutput,
				SizeBytes:  size,
			})
		}
	}

	return &maas.ImageJobExecutionResult{
		ProviderRequestID: providerReqID,
		HTTPStatus:        resp.StatusCode,
		LatencyMs:         latencyMs,
		ActualImageCount:  actualCount,
		PromptTokens:      promptTokens,
		CompletionTokens:  completionTokens,
		ImageInputTokens:  imageInputTokens,
		ImageOutputTokens: imageOutputTokens,
		OutputURLs:        outputURLs,
		OutputBase64Count: b64OnlyCount,
		OutputAssets:      outputAssets,
	}, nil
}

func parseMaaSImageUsageTokens(respBody []byte) (promptTokens, completionTokens, imageInputTokens, imageOutputTokens int64) {
	promptTokens = firstBoundedAudioTokenCount(respBody, "usage.input_tokens", "usage.prompt_tokens")
	completionTokens = firstBoundedAudioTokenCount(respBody, "usage.output_tokens", "usage.completion_tokens")
	imageInputTokens = firstBoundedAudioTokenCount(respBody, "usage.input_tokens_details.image_tokens", "usage.input_token_details.image_tokens", "usage.prompt_tokens_details.image_tokens")
	imageOutputTokens = firstBoundedAudioTokenCount(respBody, "usage.output_tokens_details.image_tokens", "usage.output_token_details.image_tokens", "usage.completion_tokens_details.image_tokens")
	if imageInputTokens > 0 && promptTokens < imageInputTokens {
		promptTokens = imageInputTokens
	}
	if imageOutputTokens > 0 && completionTokens < imageOutputTokens {
		completionTokens = imageOutputTokens
	}
	return promptTokens, completionTokens, imageInputTokens, imageOutputTokens
}

func randomMaaSOutputAssetSuffix() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func imageExtensionForMime(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".png"
	}
}

// parseMaaSOpenAIImagePayloads counts billable image payloads in an OpenAI-format response
// following the billing rule: an object-shaped data counts as 1 when it has a non-empty url
// or b64_json, and an array-shaped data counts max(non-empty url entries, non-empty b64_json
// entries). Entries carrying only revised_prompt or empty strings bill nothing.
func parseMaaSOpenAIImagePayloads(respBody []byte) (int, []string, int, []string) {
	data := ojson.GetBytesNoCopy(respBody, "data")
	if data.IsObject() {
		urlVal, hasURL := nonEmptyOJSONString(data, "url")
		b64Val, hasB64 := nonEmptyOJSONString(data, "b64_json")
		var urls []string
		var b64s []string
		if hasB64 {
			b64s = []string{b64Val}
		} else if hasURL {
			urls = []string{urlVal}
		}
		if hasURL || hasB64 {
			b64Only := 0
			if hasB64 && !hasURL {
				b64Only = 1
			}
			return 1, urls, b64Only, b64s
		}
		return 0, nil, 0, nil
	}
	if !data.IsArray() {
		return 0, nil, 0, nil
	}

	var (
		urlCount int
		b64Count int
		b64Only  int
		urls     []string
		b64s     []string
	)
	data.ForEach(func(_, item ojson.Result) bool {
		urlVal, hasURL := nonEmptyOJSONString(item, "url")
		b64Val, hasB64 := nonEmptyOJSONString(item, "b64_json")
		if hasURL {
			urlCount++
		}
		if hasB64 {
			b64Count++
			b64s = append(b64s, b64Val)
			if !hasURL {
				b64Only++
			}
		} else if hasURL {
			urls = append(urls, urlVal)
		}
		return true
	})
	return max(urlCount, b64Count), urls, b64Only, b64s
}

func nonEmptyOJSONString(item ojson.Result, field string) (string, bool) {
	val := item.Get(field)
	if val.Type != ojson.String {
		return "", false
	}
	trimmed := strings.TrimSpace(val.Str)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}
