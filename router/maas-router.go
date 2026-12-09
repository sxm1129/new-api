package router

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/ext/maas/httpapi"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

func init() {
	httpapi.SetDefaultControlRouteOptions(httpapi.ControlRouteOptions{
		ChannelLister:         listHostChannelsForMaaSAdmin,
		StripeCheckoutCreator: createMaaSOrgStripeCheckout,
		AuditRecorder:         recordMaaSControlAudit,
	})
	maas.SetDefaultImageJobExecutor(service.ExecuteMaaSImageJob)
	maas.SetDefaultVideoJobExecutors(service.SubmitMaaSVideoJob, service.PollMaaSVideoJob, service.CancelMaaSVideoJob)
	maas.SetDefaultAudioJobExecutor(service.ExecuteMaaSAudioJob)
	maas.SetDefaultJobStatusCacheStore(service.NewRedisJobStatusCacheStore())
	maas.SetDefaultLegacyUserQuotaPreTxHook(flushLegacyUserQuotaBeforeMigration)
	maas.SetDefaultLegacyUserQuotaTxDebiter(debitLegacyUserQuotaTx)
	maas.SetDefaultLegacyUserQuotaPostCommit(invalidateLegacyUserQuotaCache)
	maas.SetDefaultContractTestRunner(runHostBindingContractTest)
	maas.SetDefaultHostUserExistsChecker(checkHostUserExists)
}

const maasUserCacheSchemaVersion = 2

var (
	maasLegacyQuotaReserveLua = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
local quota = tonumber(redis.call('HGET', KEYS[1], 'Quota'))
if quota == nil or quota < tonumber(ARGV[1]) then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'Quota', -tonumber(ARGV[1]))
return 1`)

	maasLegacyQuotaDeltaLua = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[1])
return 1`)
)

func maasOperationProbePaths(operation, protocol string) ([]string, bool) {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	switch strings.TrimSpace(operation) {
	case "", maas.OperationChat:
		if strings.Contains(proto, "claude") || strings.Contains(proto, "anthropic") {
			return []string{"/v1/messages", "/v1/chat/completions"}, false
		}
		return []string{"/v1/chat/completions", "/v1/messages"}, false
	case maas.OperationResponses:
		return []string{"/v1/responses"}, false
	case maas.OperationImageGenerate:
		return []string{"/v1/images/generations"}, true
	case maas.OperationImageEdit:
		return []string{"/v1/images/edits"}, true
	case maas.OperationVideoGenerate:
		return []string{"/v1/videos"}, true
	case maas.OperationAudioSynthesize:
		return []string{"/v1/audio/speech"}, true
	case maas.OperationAudioTranscribe:
		return []string{"/v1/audio/transcriptions"}, true
	default:
		return nil, false
	}
}

func isChannelIncompatibleWithOpenAIAsyncExecutor(channelType int) bool {
	switch channelType {
	case constant.ChannelTypeAnthropic,
		constant.ChannelTypeAws,
		constant.ChannelTypeVertexAi,
		constant.ChannelTypeGemini,
		constant.ChannelTypeAzure,
		constant.ChannelTypeTaskPlugin,
		constant.ChannelTypeBaidu,
		constant.ChannelTypeBaiduV2,
		constant.ChannelTypePaLM,
		constant.ChannelTypeXunfei,
		constant.ChannelTypeTencent,
		constant.ChannelTypeCohere,
		constant.ChannelCloudflare,
		constant.ChannelTypeDify,
		constant.ChannelTypeCoze,
		constant.ChannelTypeReplicate:
		return true
	default:
		return false
	}
}

func runHostBindingContractTest(ctx context.Context, in maas.ContractTestProbeInput) (*maas.ContractTestProbeResult, error) {
	startedAt := time.Now()
	if model.DB == nil {
		return nil, maas.ErrMaaSUnavailable
	}
	if in.Binding.ChannelID <= 0 {
		return &maas.ContractTestProbeResult{
			Passed:    false,
			Summary:   "binding channel_id must be positive",
			LatencyMs: time.Since(startedAt).Milliseconds(),
		}, nil
	}

	var ch model.Channel
	err := model.DB.WithContext(ctx).
		Select("id", "name", "type", "status", "key", "base_url", "other", "models", "other_info", "setting", "settings", "model_mapping", "channel_info").
		Where("id = ?", in.Binding.ChannelID).
		First(&ch).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &maas.ContractTestProbeResult{
				Passed:    false,
				Summary:   fmt.Sprintf("channel %d not found", in.Binding.ChannelID),
				LatencyMs: time.Since(startedAt).Milliseconds(),
				EvidencePayload: map[string]any{
					"channel_id": in.Binding.ChannelID,
				},
			}, nil
		}
		return nil, fmt.Errorf("%w: load channel: %v", maas.ErrMaaSUnavailable, err)
	}

	payload := map[string]any{
		"channel_id":     ch.Id,
		"channel_name":   ch.Name,
		"channel_type":   ch.Type,
		"upstream_model": in.Binding.UpstreamModel,
		"operation":      in.Operation,
		"scenario":       in.Scenario,
	}

	if ch.Status != common.ChannelStatusEnabled {
		return &maas.ContractTestProbeResult{
			Passed:          false,
			Summary:         fmt.Sprintf("channel %d is not enabled (status=%d)", ch.Id, ch.Status),
			LatencyMs:       time.Since(startedAt).Milliseconds(),
			EvidencePayload: payload,
		}, nil
	}
	apiKey := strings.TrimSpace(ch.Key)
	if ch.ChannelInfo.IsMultiKey {
		nextKey, _, keyErr := ch.GetNextEnabledKey()
		if keyErr != nil {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("channel %d has no enabled keys", ch.Id),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
		apiKey = strings.TrimSpace(nextKey)
	}
	if apiKey == "" && ch.Type != constant.ChannelTypeOllama {
		summary := fmt.Sprintf("channel %d has empty credentials", ch.Id)
		if service.ChannelSupportsPluginLogin(&ch) {
			summary = fmt.Sprintf("channel %d requires plugin login credentials", ch.Id)
		}
		return &maas.ContractTestProbeResult{
			Passed:          false,
			Summary:         summary,
			LatencyMs:       time.Since(startedAt).Milliseconds(),
			EvidencePayload: payload,
		}, nil
	}
	if ch.Type == constant.ChannelTypeTaskPlugin {
		if cred, isCred := jsplugin.ParseCredential(apiKey); isCred {
			if cred.NeedsLogin {
				return &maas.ContractTestProbeResult{
					Passed:          false,
					Summary:         fmt.Sprintf("channel %d plugin credential requires re-login", ch.Id),
					LatencyMs:       time.Since(startedAt).Milliseconds(),
					EvidencePayload: payload,
				}, nil
			}
			if expectedPlugin := strings.TrimSpace(ch.GetSetting().TaskPluginKey); expectedPlugin != "" && cred.Plugin != expectedPlugin {
				return &maas.ContractTestProbeResult{
					Passed:          false,
					Summary:         fmt.Sprintf("channel %d credential plugin %q does not match channel plugin %q", ch.Id, cred.Plugin, expectedPlugin),
					LatencyMs:       time.Since(startedAt).Milliseconds(),
					EvidencePayload: payload,
				}, nil
			}
		}
	}

	upstreamModel := strings.TrimSpace(in.Binding.UpstreamModel)
	if upstreamModel == "" {
		return &maas.ContractTestProbeResult{
			Passed:          false,
			Summary:         "binding upstream_model must not be empty",
			LatencyMs:       time.Since(startedAt).Milliseconds(),
			EvidencePayload: payload,
		}, nil
	}
	if strings.TrimSpace(ch.Models) != "" {
		supported := false
		for part := range strings.SplitSeq(ch.Models, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" && trimmed == upstreamModel {
				supported = true
				break
			}
		}
		if !supported {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("channel %d does not support upstream model %q directly in models", ch.Id, upstreamModel),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
	}
	if rawMapping := strings.TrimSpace(ch.GetModelMapping()); rawMapping != "" && rawMapping != "{}" {
		var modelMapping map[string]string
		if err := common.UnmarshalJsonStr(rawMapping, &modelMapping); err != nil {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("channel %d has invalid model_mapping JSON", ch.Id),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
		if target, exists := modelMapping[upstreamModel]; exists {
			if trimmedTarget := strings.TrimSpace(target); trimmedTarget != "" && trimmedTarget != upstreamModel {
				return &maas.ContractTestProbeResult{
					Passed:          false,
					Summary:         fmt.Sprintf("channel %d model_mapping rewrites %q to %q, which conflicts with MaaS raw upstream_model forwarding", ch.Id, upstreamModel, trimmedTarget),
					LatencyMs:       time.Since(startedAt).Milliseconds(),
					EvidencePayload: payload,
				}, nil
			}
		}
	}

	probePaths, usesAsyncOpenAIExecutor := maasOperationProbePaths(in.Operation, in.Binding.Protocol)
	if len(probePaths) == 0 {
		return &maas.ContractTestProbeResult{
			Passed:          false,
			Summary:         fmt.Sprintf("unsupported operation %q for contract probe", in.Operation),
			LatencyMs:       time.Since(startedAt).Milliseconds(),
			EvidencePayload: payload,
		}, nil
	}
	if usesAsyncOpenAIExecutor {
		if isChannelIncompatibleWithOpenAIAsyncExecutor(ch.Type) {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("channel %d (type=%d) is incompatible with MaaS OpenAI HTTP executor for %s", ch.Id, ch.Type, in.Operation),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
		proto := strings.ToLower(strings.TrimSpace(in.Binding.Protocol))
		if strings.Contains(proto, "claude") || strings.Contains(proto, "anthropic") || strings.Contains(proto, "gemini") {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("binding protocol %q is incompatible with MaaS OpenAI HTTP executor for %s", in.Binding.Protocol, in.Operation),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
		baseURL := strings.TrimSpace(ch.GetBaseURL())
		if baseURL == "" {
			baseURL = strings.TrimSpace(constant.GetChannelBaseURL(ch.Type))
		}
		if baseURL == "" || (!strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://")) {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("channel %d has no valid HTTP(S) base URL configured for %s", ch.Id, in.Operation),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
	}

	pathSatisfied := false
	for _, reqPath := range probePaths {
		filters := []taskdto.ChannelFilter{
			{Kind: taskdto.FilterRequestPath, RequestPath: reqPath},
			{Kind: taskdto.FilterTaskPluginIdentity, RequestPath: reqPath},
		}
		if ok, _ := model.ChannelSatisfiesFilters(&ch, upstreamModel, filters); ok {
			pathSatisfied = true
			break
		}
	}
	if !pathSatisfied {
		return &maas.ContractTestProbeResult{
			Passed:          false,
			Summary:         fmt.Sprintf("channel %d does not satisfy runtime route filters for %s (%s)", ch.Id, upstreamModel, in.Operation),
			LatencyMs:       time.Since(startedAt).Milliseconds(),
			EvidencePayload: payload,
		}, nil
	}

	return &maas.ContractTestProbeResult{
		Passed:          true,
		Summary:         fmt.Sprintf("channel %d verified for %s (%s/%s)", ch.Id, upstreamModel, in.Operation, in.Scenario),
		LatencyMs:       time.Since(startedAt).Milliseconds(),
		EvidencePayload: payload,
	}, nil
}

func checkHostUserExists(ctx context.Context, userID int) (bool, error) {
	if model.DB == nil {
		return false, maas.ErrMaaSUnavailable
	}
	if userID <= 0 {
		return false, nil
	}
	var count int64
	if err := model.DB.WithContext(ctx).
		Model(&model.User{}).
		Where("id = ? AND deleted_at IS NULL", userID).
		Count(&count).Error; err != nil {
		return false, fmt.Errorf("%w: check host user existence: %v", maas.ErrMaaSUnavailable, err)
	}
	return count > 0, nil
}

// flushLegacyUserQuotaBeforeMigration flushes local pending BatchUpdate deltas and
// hydrates Redis user:<id> before opening the DB transaction. Across multi-replica
// deployments with BatchUpdateEnabled, peer replicas' unflushed deductions are already
// reflected in Redis user:<id> via model.TryReserveUserQuota; debitLegacyUserQuotaTx
// atomically gates against that Redis balance via Lua so concurrent API consumption or
// peer-replica BatchUpdate queues can never be double-spent during migration.
func flushLegacyUserQuotaBeforeMigration(_ context.Context, legacyUserID int64) error {
	if common.BatchUpdateEnabled {
		model.FlushBatchUpdate()
	}
	if common.RedisEnabled && common.RDB != nil && legacyUserID > 0 && legacyUserID <= int64(math.MaxInt) {
		_, _ = model.GetUserCache(int(legacyUserID))
	}
	return nil
}

func debitLegacyUserQuotaTx(ctx context.Context, tx *gorm.DB, legacyUserID, amountQuota int64) error {
	if tx == nil {
		tx = model.DB
	}
	if tx == nil {
		return maas.ErrMaaSUnavailable
	}
	if legacyUserID <= 0 || legacyUserID > int64(math.MaxInt) || amountQuota <= 0 || amountQuota > int64(common.MaxWalletQuota) {
		return maas.ErrInvalidInput
	}
	if ctx == nil {
		ctx = context.Background()
	}

	userID := int(legacyUserID)
	cacheKey := fmt.Sprintf("user:%d", userID)
	reservedInRedis := false

	if common.RedisEnabled && common.RDB != nil {
		resCode, redisErr := maasLegacyQuotaReserveLua.Run(
			ctx,
			common.RDB,
			[]string{cacheKey},
			amountQuota,
			userID,
			maasUserCacheSchemaVersion,
		).Int()
		if redisErr != nil {
			logger.LogWarn(ctx, common.LogText("legacy quota migration redis reserve unavailable user_id=%d error=%q; falling back to SQL with post-commit eviction", legacyUserID, redisErr.Error()))
		} else {
			switch resCode {
			case 0:
				return maas.ErrInsufficientFunds
			case 1:
				reservedInRedis = true
			}
		}
	}

	compensateRedis := func() {
		if !reservedInRedis || !common.RedisEnabled || common.RDB == nil {
			return
		}
		compCode, compErr := maasLegacyQuotaDeltaLua.Run(
			context.Background(),
			common.RDB,
			[]string{cacheKey},
			amountQuota,
			userID,
			maasUserCacheSchemaVersion,
		).Int()
		if compErr != nil || compCode != 1 {
			_ = common.RedisDelKey(cacheKey)
			common.SysError(common.LogText("failed to compensate reserved legacy user quota in Redis user_id=%d code=%d error=%v", legacyUserID, compCode, compErr))
		}
	}

	res := tx.WithContext(ctx).
		Model(&model.User{}).
		Where("id = ? AND quota >= ?", legacyUserID, amountQuota).
		Update("quota", gorm.Expr("quota - ?", amountQuota))
	if res.Error != nil || res.RowsAffected == 0 {
		compensateRedis()
		if res.Error != nil {
			return fmt.Errorf("%w: debit legacy user quota: %v", maas.ErrMaaSUnavailable, res.Error)
		}
		return maas.ErrInsufficientFunds
	}
	if reservedInRedis {
		maas.SkipLegacyQuotaPostCommitEvict(ctx)
		maas.RegisterLegacyQuotaRollback(ctx, compensateRedis)
	}
	return nil
}

func invalidateLegacyUserQuotaCache(ctx context.Context, legacyUserID, _ int64) {
	if !common.RedisEnabled || legacyUserID <= 0 {
		return
	}
	if err := common.RedisDelKey(fmt.Sprintf("user:%d", legacyUserID)); err != nil {
		logger.LogWarn(ctx, common.LogText("failed to invalidate legacy user quota cache user_id=%d error=%q", legacyUserID, err.Error()))
	}
}

func truncateAuditUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func recordMaaSControlAudit(ctx context.Context, actorUserID int, method, path string, statusCode int, requestID string) {
	route := truncateAuditUTF8Bytes(path, 255)
	requestID = truncateAuditUTF8Bytes(strings.TrimSpace(requestID), 64)
	if actorUserID <= 0 || model.DB == nil || model.LOG_DB == nil {
		common.SysLog(common.LogText("maas control audit: actor_user_id=%d method=%s path=%s status=%d request_id=%s", actorUserID, method, route, statusCode, requestID))
		return
	}

	var (
		actorRole int
		username  string
	)
	if user, err := model.GetUserById(actorUserID, false); err == nil && user != nil {
		actorRole = user.Role
		username = user.Username
	}

	model.RecordAuditLog(nil, model.AuditLog{
		UserId:     actorUserID,
		Username:   username,
		ActorRole:  actorRole,
		Category:   model.AuditCategoryOperation,
		Action:     fmt.Sprintf("maas.%s", strings.ToLower(strings.TrimSpace(method))),
		AuthMethod: "session",
		Method:     method,
		Route:      route,
		Status:     statusCode,
		Success:    statusCode >= 200 && statusCode < 400,
		RequestId:  requestID,
		Content:    fmt.Sprintf("%s %s", method, route),
	})
}

func listHostChannelsForMaaSAdmin(ctx context.Context, query string, limit int) ([]httpapi.ChannelPickerItem, error) {
	if model.DB == nil {
		return nil, maas.ErrMaaSUnavailable
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	db := model.DB.WithContext(ctx).Model(&model.Channel{}).Select("id", "name", "type", "status", "models")
	if q := strings.TrimSpace(query); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		if id, err := strconv.Atoi(q); err == nil && id > 0 {
			db = db.Where("id = ? OR LOWER(name) LIKE ? OR LOWER(models) LIKE ?", id, like, like)
		} else {
			db = db.Where("LOWER(name) LIKE ? OR LOWER(models) LIKE ?", like, like)
		}
	}

	var channels []model.Channel
	if err := db.Order("id DESC").Limit(limit).Find(&channels).Error; err != nil {
		return nil, maas.ErrMaaSUnavailable
	}

	items := make([]httpapi.ChannelPickerItem, 0, len(channels))
	for _, ch := range channels {
		models := make([]string, 0)
		for part := range strings.SplitSeq(ch.Models, ",") {
			if m := strings.TrimSpace(part); m != "" {
				models = append(models, m)
			}
		}
		items = append(items, httpapi.ChannelPickerItem{
			ID:     ch.Id,
			Name:   ch.Name,
			Type:   ch.Type,
			Status: ch.Status,
			Models: models,
		})
	}
	return items, nil
}

func createMaaSOrgStripeCheckout(ctx context.Context, input httpapi.StripeCheckoutInput) (*httpapi.StripeCheckoutResult, error) {
	checkoutURL, sessionID, err := controller.CreateMaaSOrgStripeCheckoutSession(
		ctx,
		input.OrganizationPublicID,
		input.OrganizationName,
		input.ActorUserID,
		input.AmountUSD,
		input.SuccessURL,
		input.CancelURL,
	)
	if err != nil {
		return nil, err
	}
	return &httpapi.StripeCheckoutResult{
		CheckoutURL: checkoutURL,
		SessionID:   sessionID,
	}, nil
}
