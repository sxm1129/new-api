package router

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/ext/maas/httpapi"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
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
		Select("id", "name", "type", "status", "key", "models", "setting", "model_mapping", "channel_info").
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
	if apiKey == "" && !service.ChannelSupportsPluginLogin(&ch) && ch.Type != constant.ChannelTypeOllama {
		return &maas.ContractTestProbeResult{
			Passed:          false,
			Summary:         fmt.Sprintf("channel %d has empty credentials", ch.Id),
			LatencyMs:       time.Since(startedAt).Milliseconds(),
			EvidencePayload: payload,
		}, nil
	}

	upstreamModel := strings.TrimSpace(in.Binding.UpstreamModel)
	if strings.TrimSpace(ch.Models) != "" {
		supported := false
		for part := range strings.SplitSeq(ch.Models, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" && trimmed == upstreamModel {
				supported = true
				break
			}
		}
		if !supported {
			if rawMapping := strings.TrimSpace(ch.GetModelMapping()); rawMapping != "" && rawMapping != "{}" {
				var modelMapping map[string]string
				if err := common.UnmarshalJsonStr(rawMapping, &modelMapping); err == nil {
					for _, target := range modelMapping {
						if trimmed := strings.TrimSpace(target); trimmed != "" && trimmed == upstreamModel {
							supported = true
							break
						}
					}
				}
			}
		}
		if !supported {
			return &maas.ContractTestProbeResult{
				Passed:          false,
				Summary:         fmt.Sprintf("channel %d does not support upstream model %q", ch.Id, upstreamModel),
				LatencyMs:       time.Since(startedAt).Milliseconds(),
				EvidencePayload: payload,
			}, nil
		}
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

func flushLegacyUserQuotaBeforeMigration(_ context.Context, _ int64) error {
	if common.BatchUpdateEnabled {
		model.FlushBatchUpdate()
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
	if legacyUserID <= 0 || amountQuota <= 0 {
		return maas.ErrInvalidInput
	}
	res := tx.WithContext(ctx).
		Model(&model.User{}).
		Where("id = ? AND quota >= ?", legacyUserID, amountQuota).
		Update("quota", gorm.Expr("quota - ?", amountQuota))
	if res.Error != nil {
		return fmt.Errorf("%w: debit legacy user quota: %v", maas.ErrMaaSUnavailable, res.Error)
	}
	if res.RowsAffected == 0 {
		return maas.ErrInsufficientFunds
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
