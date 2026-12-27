package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

const (
	maxMaaSVideoResponseBytes    = 16 * 1024 * 1024
	redisJobStatusCacheOpTimeout = 200 * time.Millisecond
)

type redisJobStatusCacheStore struct {
	fallback *maas.MemoryStatusCacheStore
}

// NewRedisJobStatusCacheStore returns a non-nil lazy maas.StatusCacheStore backed by
// common.RDB when Redis is enabled, with an embedded MemoryStatusCacheStore fallback.
// Each operation dynamically checks common.RedisEnabled && common.RDB != nil and applies
// a strict 200ms timeout, degrading gracefully to the in-memory store when Redis is
// disabled or returns an error.
func NewRedisJobStatusCacheStore() maas.StatusCacheStore {
	return &redisJobStatusCacheStore{
		fallback: maas.NewMemoryStatusCacheStore(maas.DefaultMemoryStatusCacheMaxEntries),
	}
}

func (r *redisJobStatusCacheStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if r == nil {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if common.RedisEnabled && common.RDB != nil {
		opCtx, cancel := context.WithTimeout(ctx, redisJobStatusCacheOpTimeout)
		defer cancel()
		raw, err := common.RDB.Get(opCtx, key).Bytes()
		if err == nil {
			return raw, true, nil
		}
		if errors.Is(err, redis.Nil) {
			return nil, false, nil
		}
	}
	return r.fallback.Get(ctx, key)
}

func (r *redisJobStatusCacheStore) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if common.RedisEnabled && common.RDB != nil {
		opCtx, cancel := context.WithTimeout(ctx, redisJobStatusCacheOpTimeout)
		defer cancel()
		if err := common.RDB.Set(opCtx, key, val, ttl).Err(); err == nil {
			return nil
		}
	}
	return r.fallback.Set(ctx, key, val, ttl)
}

func (r *redisJobStatusCacheStore) Delete(ctx context.Context, key string) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_ = r.fallback.Delete(ctx, key)
	if common.RedisEnabled && common.RDB != nil {
		opCtx, cancel := context.WithTimeout(ctx, redisJobStatusCacheOpTimeout)
		defer cancel()
		_ = common.RDB.Del(opCtx, key).Err()
	}
	return nil
}

func validateMaaSVideoProviderTaskID(raw string) (string, error) {
	taskID := strings.TrimSpace(raw)
	if taskID == "" {
		return "", fmt.Errorf("%w: provider_task_id is required", maas.ErrInvalidInput)
	}
	if taskID == "." || taskID == ".." {
		return "", fmt.Errorf("%w: invalid provider_task_id", maas.ErrInvalidInput)
	}
	for _, r := range taskID {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: invalid provider_task_id", maas.ErrInvalidInput)
		}
	}
	return taskID, nil
}

func resolveMaaSVideoChannelEndpoint(channelID int, subPath string) (string, string, error) {
	if channelID <= 0 {
		return "", "", fmt.Errorf("%w: channel_id must be positive", maas.ErrInvalidInput)
	}
	if model.DB == nil {
		return "", "", fmt.Errorf("%w: channel database is unavailable", maas.ErrMaaSUnavailable)
	}

	ch, err := model.GetChannelById(channelID, true)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", fmt.Errorf("%w: channel %d not found", maas.ErrNotFound, channelID)
		}
		return "", "", fmt.Errorf("%w: load channel %d: %v", maas.ErrMaaSUnavailable, channelID, err)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return "", "", fmt.Errorf("%w: channel %d is disabled", maas.ErrMaaSUnavailable, channelID)
	}

	baseURL := strings.TrimSpace(ch.GetBaseURL())
	if baseURL == "" {
		baseURL = strings.TrimSpace(constant.GetChannelBaseURL(ch.Type))
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		return "", "", fmt.Errorf("%w: channel %d has no base URL configured", maas.ErrInvalidInput, channelID)
	}

	apiKey := strings.TrimSpace(ch.Key)
	if ch.ChannelInfo.IsMultiKey {
		nextKey, _, keyErr := ch.GetNextEnabledKey()
		if keyErr != nil {
			return "", "", fmt.Errorf("%w: channel %d has no enabled key", maas.ErrMaaSUnavailable, channelID)
		}
		apiKey = strings.TrimSpace(nextKey)
	}

	endpointPath := subPath
	if !strings.HasSuffix(baseURL, "/v1") {
		endpointPath = "/v1" + endpointPath
	}
	return baseURL + endpointPath, apiKey, nil
}

func doMaaSVideoHTTPRequest(ctx context.Context, method, targetURL, apiKey, idempotencyKey string, body []byte) (int, http.Header, []byte, int64, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, nil, 0, fmt.Errorf("%w: build upstream video request: %v", maas.ErrInvalidInput, err)
	}
	if len(body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if idempotencyKey = strings.TrimSpace(idempotencyKey); idempotencyKey != "" {
		httpReq.Header.Set("Idempotency-Key", idempotencyKey)
	}

	client := GetHttpClient()
	if client == nil {
		client = http.DefaultClient
	}

	start := time.Now()
	resp, err := client.Do(httpReq)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		return 0, nil, nil, latencyMs, fmt.Errorf("%w: upstream video request failed: %v", maas.ErrMaaSUnavailable, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxMaaSVideoResponseBytes+1))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, latencyMs, fmt.Errorf("%w: read upstream video response: %v", maas.ErrMaaSUnavailable, err)
	}
	if len(respBody) > maxMaaSVideoResponseBytes {
		return resp.StatusCode, resp.Header, nil, latencyMs, fmt.Errorf("%w: upstream video response exceeds %d bytes", maas.ErrMaaSUnavailable, maxMaaSVideoResponseBytes)
	}
	return resp.StatusCode, resp.Header, respBody, latencyMs, nil
}

// SubmitMaaSVideoJob submits an admitted async P4 video generation job to the bound
// upstream channel via an OpenAI-compatible POST /v1/videos request.
func SubmitMaaSVideoJob(ctx context.Context, req maas.VideoJobSubmitRequest) (*maas.VideoJobSubmitResult, error) {
	targetURL, apiKey, err := resolveMaaSVideoChannelEndpoint(req.ChannelID, "/videos")
	if err != nil {
		return nil, err
	}

	payload := make(map[string]any)
	if raw := strings.TrimSpace(req.RequestBody); raw != "" {
		_ = common.UnmarshalJsonStr(raw, &payload)
	}
	var cleanedParams map[string]any
	for topKey, rawVal := range payload {
		switch {
		case strings.EqualFold(topKey, "model_id"),
			strings.EqualFold(topKey, "operation"),
			strings.EqualFold(topKey, "scenario"),
			strings.EqualFold(topKey, "duration_seconds"),
			strings.EqualFold(topKey, "seconds"),
			strings.EqualFold(topKey, "input_asset_ids"),
			strings.EqualFold(topKey, "idempotency_key"),
			strings.EqualFold(topKey, "parent_request_id"):
			delete(payload, topKey)
		case strings.EqualFold(topKey, "parameters"):
			delete(payload, topKey)
			if rawVal == nil {
				continue
			}
			var paramsMap map[string]any
			switch typed := rawVal.(type) {
			case map[string]any:
				paramsMap = typed
			case string:
				trimmedStr := strings.TrimSpace(typed)
				if trimmedStr == "" {
					continue
				}
				if err := common.UnmarshalJsonStr(trimmedStr, &paramsMap); err != nil || paramsMap == nil {
					return nil, fmt.Errorf("%w: parameters must be a JSON object", maas.ErrInvalidInput)
				}
			default:
				return nil, fmt.Errorf("%w: parameters must be a JSON object", maas.ErrInvalidInput)
			}
			for k := range paramsMap {
				if strings.EqualFold(k, "seconds") || strings.EqualFold(k, "duration_seconds") {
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
	if req.DurationSeconds > 0 {
		payload["seconds"] = strconv.Itoa(min(req.DurationSeconds, maas.MaxVideoDurationSeconds))
	}
	if len(req.InputAssetIDs) > 0 {
		if _, hasRef := payload["input_reference"]; !hasRef {
			var assetPubID string
			for _, id := range req.InputAssetIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					assetPubID = trimmed
					break
				}
			}
			if assetPubID != "" {
				var asset maas.Asset
				if err := model.DB.WithContext(ctx).
					Where("public_id = ? AND organization_id = ? AND project_id = ? AND delivery_state = ? AND deleted_at = 0",
						assetPubID, req.OrganizationID, req.ProjectID, maas.DeliveryStateReady).
					First(&asset).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return nil, fmt.Errorf("%w: ready input video asset %q not found", maas.ErrInvalidInput, assetPubID)
					}
					return nil, fmt.Errorf("%w: load input video asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, err)
				}
				now := time.Now().UTC().Unix()
				expiresAt := now + int64(maas.DefaultAssetSupplierDownloadTokenTTL.Seconds())
				if asset.ExpiresAt > 0 && expiresAt > asset.ExpiresAt {
					expiresAt = asset.ExpiresAt
				}
				if expiresAt <= now {
					return nil, fmt.Errorf("%w: input video asset %q has expired", maas.ErrInvalidInput, assetPubID)
				}
				token, signErr := maas.SignAssetToken(asset.PublicID, maas.AssetTokenScopeDownloadSupplier, now, expiresAt, nil)
				if signErr != nil {
					return nil, fmt.Errorf("%w: sign supplier download token for asset %q: %v", maas.ErrMaaSUnavailable, assetPubID, signErr)
				}
				serverAddr := strings.TrimRight(strings.TrimSpace(system_setting.ServerAddress), "/")
				if serverAddr == "" {
					return nil, fmt.Errorf("%w: server address must be configured to forward input asset references to upstream video provider", maas.ErrInvalidInput)
				}
				refURL := fmt.Sprintf("%s/maas/v1/assets/%s/download?token=%s", serverAddr, url.PathEscape(asset.PublicID), url.QueryEscape(token))
				payload["input_reference"] = refURL
			}
		}
	}

	bodyBytes, err := common.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal upstream video request: %v", maas.ErrInvalidInput, err)
	}

	statusCode, headers, respBody, latencyMs, err := doMaaSVideoHTTPRequest(ctx, http.MethodPost, targetURL, apiKey, req.IdempotencyKey, bodyBytes)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusTooManyRequests || statusCode >= 500 {
		return nil, fmt.Errorf("%w: upstream video submit returned status %d", maas.ErrMaaSUnavailable, statusCode)
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("%w: upstream video submit returned status %d", maas.ErrInvalidInput, statusCode)
	}

	providerReqID := strings.TrimSpace(headers.Get("X-Request-Id"))
	if providerReqID == "" {
		providerReqID = strings.TrimSpace(headers.Get("Request-Id"))
	}

	parsed := parseMaaSOpenAIVideoPayload(respBody)
	status := parsed.status
	if status == "" {
		status = maas.ExecStateQueued
	}
	return &maas.VideoJobSubmitResult{
		ProviderRequestID:     providerReqID,
		ProviderTaskID:        parsed.taskID,
		Status:                status,
		HTTPStatus:            statusCode,
		LatencyMs:             latencyMs,
		OutputURLs:            parsed.outputURLs,
		ActualDurationSeconds: parsed.durationSeconds,
	}, nil
}

// PollMaaSVideoJob queries an in-flight P4 video job at the bound upstream channel
// via an OpenAI-compatible GET /v1/videos/{task_id} request.
func PollMaaSVideoJob(ctx context.Context, req maas.VideoJobPollRequest) (*maas.VideoJobPollResult, error) {
	taskID, err := validateMaaSVideoProviderTaskID(req.ProviderTaskID)
	if err != nil {
		return nil, err
	}
	targetURL, apiKey, err := resolveMaaSVideoChannelEndpoint(req.ChannelID, "/videos/"+url.PathEscape(taskID))
	if err != nil {
		return nil, err
	}

	statusCode, _, respBody, latencyMs, err := doMaaSVideoHTTPRequest(ctx, http.MethodGet, targetURL, apiKey, "", nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusTooManyRequests || statusCode >= 500 {
		return nil, fmt.Errorf("%w: upstream video poll returned status %d", maas.ErrMaaSUnavailable, statusCode)
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("%w: upstream video poll returned status %d", maas.ErrInvalidInput, statusCode)
	}

	parsed := parseMaaSOpenAIVideoPayload(respBody)
	status := parsed.status
	if status == "" {
		status = maas.ExecStateRunning
	}
	return &maas.VideoJobPollResult{
		Status:                status,
		HTTPStatus:            statusCode,
		LatencyMs:             latencyMs,
		OutputURLs:            parsed.outputURLs,
		ActualDurationSeconds: parsed.durationSeconds,
		ErrorCode:             parsed.errorCode,
		ErrorMessage:          parsed.errorMessage,
	}, nil
}

// CancelMaaSVideoJob requests cancellation of an in-flight P4 video job at the bound
// upstream channel via an OpenAI-compatible POST /v1/videos/{task_id}/cancel request.
func CancelMaaSVideoJob(ctx context.Context, req maas.VideoJobCancelRequest) (*maas.VideoJobCancelResult, error) {
	taskID, err := validateMaaSVideoProviderTaskID(req.ProviderTaskID)
	if err != nil {
		return nil, err
	}
	targetURL, apiKey, err := resolveMaaSVideoChannelEndpoint(req.ChannelID, "/videos/"+url.PathEscape(taskID)+"/cancel")
	if err != nil {
		return nil, err
	}

	statusCode, _, respBody, latencyMs, err := doMaaSVideoHTTPRequest(ctx, http.MethodPost, targetURL, apiKey, "", nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusTooManyRequests || statusCode >= 500 {
		return nil, fmt.Errorf("%w: upstream video cancel returned status %d", maas.ErrMaaSUnavailable, statusCode)
	}

	parsed := parseMaaSOpenAIVideoPayload(respBody)
	if parsed.status == maas.ExecStateSucceeded {
		return &maas.VideoJobCancelResult{
			AlreadySucceeded:      true,
			HTTPStatus:            statusCode,
			LatencyMs:             latencyMs,
			OutputURLs:            parsed.outputURLs,
			ActualDurationSeconds: parsed.durationSeconds,
		}, nil
	}
	if statusCode >= 200 && statusCode < 300 {
		confirmed := parsed.status == "" || parsed.status == maas.ExecStateCancelled
		return &maas.VideoJobCancelResult{
			ConfirmedCancelled:    confirmed,
			HTTPStatus:            statusCode,
			LatencyMs:             latencyMs,
			OutputURLs:            parsed.outputURLs,
			ActualDurationSeconds: parsed.durationSeconds,
		}, nil
	}
	return nil, fmt.Errorf("%w: upstream video cancel returned status %d", maas.ErrInvalidInput, statusCode)
}

type parsedMaaSVideoPayload struct {
	taskID          string
	status          string
	outputURLs      []string
	durationSeconds int
	errorCode       string
	errorMessage    string
}

func parseMaaSOpenAIVideoPayload(respBody []byte) parsedMaaSVideoPayload {
	var out parsedMaaSVideoPayload
	if len(respBody) == 0 {
		return out
	}

	for _, idField := range []string{"id", "task_id"} {
		if v := strings.TrimSpace(ojson.GetBytesNoCopy(respBody, idField).String()); v != "" {
			out.taskID = v
			break
		}
	}

	rawStatus := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(respBody, "status").String()))
	switch rawStatus {
	case "queued", "pending", "submitted":
		out.status = maas.ExecStateQueued
	case "running", "in_progress", "processing":
		out.status = maas.ExecStateRunning
	case "succeeded", "completed", "success":
		out.status = maas.ExecStateSucceeded
	case "failed", "error":
		out.status = maas.ExecStateFailed
	case "cancelled", "canceled":
		out.status = maas.ExecStateCancelled
	}

	for _, durField := range []string{"seconds", "duration_seconds", "duration"} {
		res := ojson.GetBytesNoCopy(respBody, durField)
		if !res.Exists() {
			continue
		}
		var (
			f        float64
			ok       bool
			overflow bool
		)
		switch res.Type {
		case ojson.Number:
			f = res.Float()
			if math.IsInf(f, 1) {
				overflow = true
			} else {
				ok = true
			}
		case ojson.String:
			parsed, err := strconv.ParseFloat(strings.TrimSpace(res.Str), 64)
			if err == nil {
				f = parsed
				ok = true
			} else if errors.Is(err, strconv.ErrRange) && math.IsInf(parsed, 1) {
				overflow = true
			}
		}
		if overflow {
			out.durationSeconds = maas.MaxVideoDurationSeconds
			break
		}
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			continue
		}
		if f >= float64(maas.MaxVideoDurationSeconds) {
			out.durationSeconds = maas.MaxVideoDurationSeconds
		} else {
			rounded, clamp := common.QuotaRoundChecked(math.Ceil(f))
			if clamp != nil || rounded >= maas.MaxVideoDurationSeconds {
				out.durationSeconds = maas.MaxVideoDurationSeconds
			} else {
				out.durationSeconds = rounded
			}
		}
		break
	}

	seenURLs := make(map[string]struct{})
	addURL := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if _, exists := seenURLs[trimmed]; exists {
			return
		}
		seenURLs[trimmed] = struct{}{}
		out.outputURLs = append(out.outputURLs, trimmed)
	}

	for _, urlField := range []string{"url", "video_url", "output_url"} {
		if v := ojson.GetBytesNoCopy(respBody, urlField); v.Type == ojson.String {
			addURL(v.Str)
		}
	}
	for _, listField := range []string{"data", "outputs", "videos"} {
		arr := ojson.GetBytesNoCopy(respBody, listField)
		if arr.IsArray() {
			arr.ForEach(func(_, item ojson.Result) bool {
				for _, f := range []string{"url", "video_url"} {
					if v := item.Get(f); v.Type == ojson.String {
						addURL(v.Str)
					}
				}
				return true
			})
		} else if arr.IsObject() {
			for _, f := range []string{"url", "video_url"} {
				if v := arr.Get(f); v.Type == ojson.String {
					addURL(v.Str)
				}
			}
		}
	}

	errObj := ojson.GetBytesNoCopy(respBody, "error")
	if errObj.IsObject() {
		out.errorCode = strings.TrimSpace(errObj.Get("code").String())
		out.errorMessage = strings.TrimSpace(errObj.Get("message").String())
	} else if errObj.Type == ojson.String {
		out.errorMessage = strings.TrimSpace(errObj.Str)
	}

	return out
}
