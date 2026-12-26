package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// LogTaskConsumption 记录任务消费日志和统计信息（仅记录，不涉及实际扣费）。
// 实际扣费已完成。各项独立执行，仅返回可持久化的失败类别，避免按失败日志重放资金。
func LogTaskConsumption(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) []string {
	tokenName := c.GetString("token_name")
	logContent := []*common.Message{common.NewMessage("Action {{action}}", map[string]any{"action": info.Action})}
	// 支持任务仅按次计费
	if common.StringsContains(constant.TaskPricePatches, info.OriginModelName) {
		logContent = append(logContent, common.NewMessage("Billed per request"))
	} else {
		var contents []string
		if otherRatios := info.PriceData.OtherRatios(); len(otherRatios) > 0 {
			for key, ra := range otherRatios {
				if 1.0 != ra {
					contents = append(contents, fmt.Sprintf("%s: %.2f", key, ra))
				}
			}
		}
		if snap := info.TieredBillingSnapshot; snap != nil {
			for key, value := range snap.UsageFacts {
				contents = append(contents, fmt.Sprintf("%s: %v", key, value))
			}
		}
		if len(contents) > 0 {
			logContent = append(logContent, common.NewMessage("Billing parameters: {{params}}", map[string]any{"params": strings.Join(contents, ", ")}))
		}
	}
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("request_path", c.Request.URL.Path)
	if taskDeliveredInline(c, task) {
		other.SetPublic("task_sync", true)
	}
	other.SetPublic("model_price", info.PriceData.ModelPrice)
	if info.PriceData.ModelRatio > 0 {
		other.SetPublic("model_ratio", info.PriceData.ModelRatio)
	}
	other.SetPublic("group_ratio", info.PriceData.GroupRatioInfo.GroupRatio)
	if info.PriceData.GroupRatioInfo.HasSpecialRatio {
		other.SetPublic("user_group_ratio", info.PriceData.GroupRatioInfo.GroupSpecialRatio)
	}
	if info.IsModelMapped {
		other.SetPublic("is_model_mapped", true)
		other.SetPublic("upstream_model_name", info.UpstreamModelName)
	}
	if snap := info.TieredBillingSnapshot; snap != nil {
		other.SetPublic("billing_mode", "tiered_expr")
		other.SetPublic("expr_b64", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)))
		other.SetPublic("matched_tier", snap.EstimatedTier)
		if len(snap.UsageFacts) > 0 {
			other.SetPublic("usage_facts", snap.UsageFacts)
		}
		setTaskImageCount(other, snap.UsageFacts["image_count"])
	} else {
		setTaskImageCount(other, info.PriceData.OtherRatios()["image_count"])
	}
	appendTaskLogInfo(task, other)
	attachQuotaSaturation(c, info, other)
	if len(info.RequestPluginSteps) > 0 {
		other.SetAdmin("request_plugins", info.RequestPluginSteps)
	}
	appendRequestPluginRecord(info, other)
	var failed []string
	if err := model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId,
		ModelName: info.OriginModelName,
		TokenName: tokenName,
		Quota:     info.PriceData.Quota,
		Content:   logContent,
		TokenId:   info.TokenId,
		Group:     info.UsingGroup,
		Other:     other,
	}); err != nil {
		failed = append(failed, "log")
	}
	if err := model.DirectQuotaWrites.UpdateUserUsedQuotaAndRequestCount(info.UserId, info.PriceData.Quota); err != nil {
		failed = append(failed, "user_usage")
	}
	if err := model.DirectQuotaWrites.UpdateChannelUsedQuota(info.ChannelId, info.PriceData.Quota); err != nil {
		failed = append(failed, "channel_usage")
	}
	return failed
}

// ---------------------------------------------------------------------------
// 异步任务计费辅助函数
// ---------------------------------------------------------------------------

// resolveTokenKey 通过 TokenId 运行时获取令牌 Key（用于 Redis 缓存操作）。
// 如果令牌已被删除或查询失败，返回空字符串。
func resolveTokenKey(ctx context.Context, tokenId int, taskID string) string {
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("failed to get token key (tokenId=%d, task=%s): %s", tokenId, taskID, err.Error()))
		return ""
	}
	return token.Key
}

// taskAdjustFunding 调整任务的资金来源（钱包或订阅），delta > 0 表示扣费，delta < 0 表示退还。
func taskAdjustFunding(task *model.Task, delta int) error {
	if task.PrivateData.BillingSource == BillingSourceSubscription {
		if task.PrivateData.SubscriptionId <= 0 {
			return fmt.Errorf("missing subscription for task %d", task.ID)
		}
		// Cap subscription overrun to AmountTotal and log the uncovered part,
		// matching SubscriptionFunding.Settle so exhausted plans stop passing
		// subsequent small pre-consumes while token/usage record the full cost.
		_, err := model.SettleUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta))
		return err
	}
	if task.PrivateData.BillingSource != "" && task.PrivateData.BillingSource != BillingSourceWallet {
		return fmt.Errorf("unknown funding source for task %d", task.ID)
	}
	return model.DirectQuotaWrites.ApplyUserQuotaDelta(task.UserId, -delta)
}

// taskAdjustTokenQuota 调整任务的令牌额度，delta > 0 表示扣费，delta < 0 表示退还。
// 需要通过 resolveTokenKey 运行时获取 key（不从 PrivateData 中读取）。
func taskAdjustTokenQuota(ctx context.Context, task *model.Task, delta int) error {
	if task.PrivateData.TokenId <= 0 || delta == 0 {
		return nil
	}
	tokenKey := resolveTokenKey(ctx, task.PrivateData.TokenId, task.TaskID)
	if tokenKey == "" {
		return fmt.Errorf("task token %d is unavailable", task.PrivateData.TokenId)
	}
	return model.DirectQuotaWrites.ApplyTokenQuotaDelta(task.PrivateData.TokenId, tokenKey, -delta)
}

// taskBillingOther 从 task 的 BillingContext 构建日志 Other 字段。
func taskBillingOther(task *model.Task) *model.LogOther {
	other := model.NewLogOther()
	// 前端列表按 is_task 选择任务档位渲染分支,缺失会把差额/退款日志误判成普通 relay 动态计费
	other.SetPublic("is_task", true)
	if bc := task.PrivateData.BillingContext; bc != nil {
		other.SetPublic("model_price", bc.ModelPrice)
		if bc.ModelRatio > 0 {
			other.SetPublic("model_ratio", bc.ModelRatio)
		}
		other.SetPublic("group_ratio", bc.GroupRatio)
		if priceData := taskBillingContextPriceData(bc); priceData != nil {
			for k, v := range priceData.OtherRatios() {
				if !other.SetPublic(k, v) {
					common.SysError(common.LogText("task billing other ratio key rejected: %s", k))
				}
			}
		}
		if snap := bc.TieredSnapshot; snap != nil {
			other.SetPublic("billing_mode", "tiered_expr")
			other.SetPublic("expr_b64", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)))
			other.SetPublic("matched_tier", snap.EstimatedTier)
			if len(snap.UsageFacts) > 0 {
				other.SetPublic("usage_facts", snap.UsageFacts)
			}
			setTaskImageCount(other, snap.UsageFacts["image_count"])
		} else if priceData := taskBillingContextPriceData(bc); priceData != nil {
			setTaskImageCount(other, priceData.OtherRatios()["image_count"])
		}
	}
	props := task.Properties
	if props.UpstreamModelName != "" && props.UpstreamModelName != props.OriginModelName {
		other.SetPublic("is_model_mapped", true)
		other.SetPublic("upstream_model_name", props.UpstreamModelName)
	}
	appendTaskLogInfo(task, other)
	return other
}

// setTaskImageCount publishes the billed image quantity of an image task as
// other.image_count, the same field the HTTP image relay writes, so the log
// detail shows one "billable image count" regardless of the serving path. The
// value is a host-validated count fact (at most dto.MaxImageN), never a quota.
func setTaskImageCount(other *model.LogOther, value any) {
	count, ok := value.(float64)
	if !ok || count < 0 || count > float64(dto.MaxImageN) {
		return
	}
	other.SetPublic("image_count", common.QuotaRound(count))
}

// taskDeliveredInline reports whether the submitting HTTP request itself
// returns the task deliverable: the upstream completed immediately, or the
// request came through the synchronous OpenAI Images protocol, where the host
// waits for an asynchronous upstream task before answering. The usage log
// presents such requests as synchronous instead of as asynchronous jobs.
func taskDeliveredInline(c *gin.Context, task *model.Task) bool {
	if task != nil && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
		return true
	}
	pinnedValue, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint)
	if !exists {
		return false
	}
	pinned, ok := pinnedValue.(jsplugin.PinnedEndpoint)
	return ok && pinned.Protocol == jsplugin.ProtocolOpenAIImage
}

func appendTaskLogInfo(task *model.Task, other *model.LogOther) {
	if task == nil || other == nil {
		return
	}
	if task.TaskID != "" {
		other.SetPublic("task_id", task.TaskID)
	}
	if task.PrivateData.ResultDiscarded {
		// The result was delivered inline and the upstream snapshot was not
		// persisted, so no artifact can be retrieved for this task.
		other.SetPublic("result_discarded", true)
	}
	if task.PrivateData.Execution != nil {
		AppendTaskPluginAuditInfo(other, task.PrivateData.Execution.TaskPlugin)
	}
	if task.PrivateData.UpstreamTaskID == "" && task.PrivateData.NodeName == "" {
		return
	}
	if task.PrivateData.UpstreamTaskID != "" {
		other.SetRoot("upstream_task_id", task.PrivateData.UpstreamTaskID)
	}
	if task.PrivateData.NodeName != "" {
		other.SetRoot("node_name", task.PrivateData.NodeName)
	}
}

func taskBillingContextPriceData(bc *model.TaskBillingContext) *types.PriceData {
	if bc == nil || len(bc.OtherRatios) == 0 {
		return nil
	}
	priceData := &types.PriceData{}
	if !priceData.ReplaceOtherRatios(bc.OtherRatios) {
		return nil
	}
	return priceData
}

// taskModelName 从 BillingContext 或 Properties 中获取模型名称。
func taskModelName(task *model.Task) string {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		return bc.OriginModelName
	}
	return task.Properties.OriginModelName
}

// RefundTaskQuota reports whether the funding source accepted the refund.
// An error in later accounting must never trigger a second refund.
func RefundTaskQuota(ctx context.Context, task *model.Task, reason string) bool {
	return applyTaskSettlement(ctx, task, taskQuotaAdjustment{refundReason: reason})
}

// RecalculateTaskQuota reports funding acceptance, independently of whether
// the billing rule handled this task or later accounting needs review.
func RecalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason *common.Message, clamps ...*common.QuotaClamp) bool {
	return applyTaskSettlement(ctx, task, taskQuotaAdjustment{target: actualQuota, reason: reason, clamps: clamps})
}

type taskQuotaAdjustment struct {
	target       int
	reason       *common.Message
	refundReason string
	clamps       []*common.QuotaClamp
	ratioSource  string
	modelRatio   float64
	groupRatio   float64
	completion   *billingexpr.BillingSnapshot
}

// Only the terminal CAS winner holds a fresh in-memory claim. Never act on a
// pending or failed marker loaded from storage, even after a restart.
func applyTaskSettlement(ctx context.Context, task *model.Task, adjustment taskQuotaAdjustment) bool {
	target := adjustment.target
	if target < 0 || task.SubmitBillingPending() || (task.PrivateData.FinalBilling != nil && task.PrivateData.FinalBilling.State != "") {
		return false
	}
	delta := target - task.Quota
	submit := task.PrivateData.SubmitBilling
	if submit != nil && submit.State == model.TaskSubmitQueued && submit.ConfirmedQuota == nil {
		task.PrivateData.FinalBilling = &model.TaskFinalBilling{
			State: "unconfirmed_submit_error", PreConsumedQuota: task.Quota, TargetQuota: &target, UpdatedAt: common.GetTimestamp(),
		}
		finishTaskBilling(ctx, task, false)
		return false
	}
	if delta == 0 {
		if adjustment.completion != nil {
			*task.PrivateData.BillingContext.TieredSnapshot = *adjustment.completion
			// Write the completion evidence with the new snapshot. A submit
			// log alone cannot distinguish a zero delta from a missing event.
			if task.ID != 0 {
				task.PrivateData.FinalBilling = &model.TaskFinalBilling{
					State: "settled", PreConsumedQuota: task.Quota, TargetQuota: &target, UpdatedAt: common.GetTimestamp(),
				}
			}
		}
		finishTaskBilling(ctx, task, false)
		return true
	}
	outcome := &model.TaskFinalBilling{
		PreConsumedQuota: task.Quota, TargetQuota: &target, UpdatedAt: common.GetTimestamp(),
	}
	task.PrivateData.FinalBilling = outcome
	if err := taskAdjustFunding(task, delta); err != nil {
		outcome.State = "funding_error"
		finishTaskBilling(ctx, task, false)
		return false
	}
	task.Quota = target
	if adjustment.completion != nil {
		*task.PrivateData.BillingContext.TieredSnapshot = *adjustment.completion
	}
	var failed, initialErrors []string
	if submit != nil {
		initialErrors = submit.AccountingErrors
	}
	if err := taskAdjustTokenQuota(ctx, task, delta); err != nil {
		failed = append(failed, "token")
	}
	// A missing initial usage entry cannot safely be adjusted by a delta.
	if slices.Contains(initialErrors, "user_usage") || model.DirectQuotaWrites.UpdateUserUsedQuota(task.UserId, delta) != nil {
		failed = append(failed, "user_usage")
	}
	if slices.Contains(initialErrors, "channel_usage") || model.DirectQuotaWrites.UpdateChannelUsedQuota(task.ChannelId, delta) != nil {
		failed = append(failed, "channel_usage")
	}
	other := taskBillingOther(task)
	if adjustment.ratioSource != "" {
		other.SetPublic("model_ratio", adjustment.modelRatio)
		other.SetPublic("group_ratio", adjustment.groupRatio)
		other.SetAdmin("ratio_source", adjustment.ratioSource)
	}
	other.SetPublic("task_id", task.TaskID)
	log := model.RecordTaskBillingLogParams{
		UserId: task.UserId, ChannelId: task.ChannelId, TokenId: task.PrivateData.TokenId,
		Group: task.Group, ModelName: taskModelName(task), Other: other,
		LogType: model.LogTypeConsume, Quota: delta,
	}
	if delta < 0 {
		log.LogType, log.Quota = model.LogTypeRefund, -delta
	}
	if adjustment.reason == nil {
		other.SetPublic("reason", adjustment.refundReason)
	} else {
		other.SetPublic("pre_consumed_quota", outcome.PreConsumedQuota)
		other.SetPublic("actual_quota", target)
		for _, clamp := range adjustment.clamps {
			attachQuotaSaturationToOther(other, clamp)
		}
		log.Content, log.NodeName = []*common.Message{adjustment.reason}, task.PrivateData.NodeName
	}
	if err := model.RecordTaskBillingLog(log); err != nil {
		failed = append(failed, "log")
	}

	switch {
	case len(failed) != 0:
		outcome.State = strings.Join(failed, "+") + "_error"
	case task.ID != 0 && (adjustment.completion != nil || submit != nil):
		outcome.State = "settled"
	}
	finishTaskBilling(ctx, task, true)
	return true
}

func finishTaskBilling(ctx context.Context, task *model.Task, quotaChanged bool) {
	outcome := task.PrivateData.FinalBilling
	if outcome == nil {
		return
	}
	if outcome.State == "" {
		task.PrivateData.FinalBilling = nil
	}
	var err error
	if quotaChanged {
		err = task.UpdateQuotaAndPrivateData()
	} else {
		err = task.UpdatePrivateData()
	}
	if err != nil || strings.HasSuffix(outcome.State, "_error") {
		target := task.Quota
		if outcome.TargetQuota != nil {
			target = *outcome.TargetQuota
		}
		logger.LogError(ctx, common.LogText("task settlement needs review (id=%d, source=%s, reserved=%d, target=%v, state=%s, write_failed=%t)",
			task.ID, task.PrivateData.BillingSource, outcome.PreConsumedQuota, target, outcome.State, err != nil))
	}
}

// RecalculateTaskQuotaByTokens 根据实际 token 消耗重新计费（异步差额结算）。
// 当任务成功且返回了 totalTokens 时，根据模型倍率和分组倍率重新计算实际扣费额度，
// 与预扣费的差额进行补扣或退还。支持钱包和订阅计费来源。
func RecalculateTaskQuotaByTokens(ctx context.Context, task *model.Task, totalTokens int, completionFacts map[string]any) bool {
	if totalTokens <= 0 {
		return false
	}

	bc := task.PrivateData.BillingContext
	var modelRatio, finalGroupRatio float64
	var source string
	switch {
	case bc != nil && bc.RatioSnapshotVersion == 1:
		modelRatio, finalGroupRatio, source = bc.ModelRatio, bc.GroupRatio, "snapshot"
	case bc != nil && bc.RatioSnapshotVersion != 0:
		return false
	case bc != nil && bc.ModelRatio > 0 && bc.GroupRatio > 0:
		modelRatio, finalGroupRatio, source = bc.ModelRatio, bc.GroupRatio, "legacy_snapshot"
	default:
		// Old omitempty rows cannot distinguish a free ratio from a missing
		// one. Keep their original fallback and flag it for reconciliation.
		source = "legacy_live"
		logger.LogWarn(ctx, common.LogText("Task id=%d has incomplete frozen ratios, using legacy token pricing", task.ID))
		var configured bool
		modelRatio, configured, _ = ratio_setting.GetModelRatio(taskModelName(task))
		if !configured || modelRatio <= 0 {
			return false
		}
		group := task.Group
		if group == "" {
			user, err := model.GetUserById(task.UserId, false)
			if err != nil || user == nil || user.Group == "" {
				return false
			}
			group = user.Group
		}
		finalGroupRatio = ratio_setting.GetGroupRatio(group)
		if special, ok := ratio_setting.GetGroupGroupRatio(group, group); ok {
			finalGroupRatio = special
		}
	}
	if modelRatio < 0 || finalGroupRatio < 0 || math.IsNaN(modelRatio) || math.IsNaN(finalGroupRatio) || math.IsInf(modelRatio, 0) || math.IsInf(finalGroupRatio, 0) {
		return false
	}

	// 计算 OtherRatios 乘积（视频折扣、时长等）
	otherMultiplier := 1.0
	if priceData := taskBillingContextPriceData(task.PrivateData.BillingContext); priceData != nil {
		otherMultiplier = priceData.OtherRatioMultiplier()
	}

	// 计算实际应扣费额度: totalTokens * modelRatio * groupRatio * otherMultiplier（饱和转换，防止溢出成负数）
	actualQuota, clamp := common.QuotaFromFloatChecked(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)

	reason := common.NewMessage("Recalculated from tokens: tokens {{tokens}}, model ratio {{model_ratio}}, group ratio {{group_ratio}}, other multiplier {{other_multiplier}}", map[string]any{
		"tokens":           totalTokens,
		"model_ratio":      fmt.Sprintf("%.2f", modelRatio),
		"group_ratio":      fmt.Sprintf("%.2f", finalGroupRatio),
		"other_multiplier": fmt.Sprintf("%.4f", otherMultiplier),
	})
	var completion *billingexpr.BillingSnapshot
	if bc := task.PrivateData.BillingContext; bc != nil && bc.TieredSnapshot != nil && len(completionFacts) > 0 {
		snap := *bc.TieredSnapshot
		if len(snap.UsageFacts) > 0 {
			snap.UsageFacts = maps.Clone(snap.UsageFacts)
		} else {
			snap.UsageFacts = make(map[string]any)
		}
		maps.Copy(snap.UsageFacts, completionFacts)
		completion = &snap
	}
	return applyTaskSettlement(ctx, task, taskQuotaAdjustment{
		target: actualQuota, reason: reason, clamps: []*common.QuotaClamp{clamp},
		ratioSource: source, modelRatio: modelRatio, groupRatio: finalGroupRatio,
		completion: completion,
	})
}

// EvaluateTaskCompletionUsage evaluates actual facts against the frozen task
// expression. It neither mutates the snapshot nor moves funds: synchronous
// submission and polling have different persistence and settlement barriers.
func EvaluateTaskCompletionUsage(snap *billingexpr.BillingSnapshot, facts map[string]any) (billingexpr.TieredResult, map[string]any, error) {
	if snap == nil {
		return billingexpr.TieredResult{}, nil, fmt.Errorf("task billing snapshot is missing")
	}
	usage := make(map[string]any, len(snap.UsageFacts)+len(facts))
	maps.Copy(usage, snap.UsageFacts)
	maps.Copy(usage, facts)
	result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
	if err == nil && (result.ActualQuotaBeforeGroup < 0 || math.IsNaN(result.ActualQuotaBeforeGroup) || math.IsInf(result.ActualQuotaBeforeGroup, 0)) {
		err = fmt.Errorf("task completion expression produced an invalid cost")
	}
	return result, usage, err
}
