package service

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const (
	BillingSourceWallet       = "wallet"
	BillingSourceSubscription = "subscription"
)

// PreConsumeBilling 根据用户计费偏好创建 BillingSession 并执行预扣费。
// 会话存储在 relayInfo.Billing 上，供后续 Settle / Refund 使用。
// 会话已存在时（任务重试换到另一个渠道）把预扣补到 preConsumedQuota，
// 和首次预扣一样必须由余额覆盖。
func PreConsumeBilling(c *gin.Context, preConsumedQuota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo != nil && relayInfo.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(
			relayInfo.QuotaClamp,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if preConsumedQuota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("pre-consume quota cannot be negative: %d", preConsumedQuota),
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if relayInfo != nil && relayInfo.Billing != nil {
		if err := relayInfo.Billing.ReserveBeforeSubmit(preConsumedQuota); err != nil {
			var apiErr *types.NewAPIError
			if errors.As(err, &apiErr) {
				return apiErr
			}
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry())
		}
		return nil
	}
	session, apiErr := NewBillingSession(c, relayInfo, preConsumedQuota)
	if apiErr != nil {
		return apiErr
	}
	relayInfo.Billing = session
	return nil
}

// ---------------------------------------------------------------------------
// SettleBilling — 后结算辅助函数
// ---------------------------------------------------------------------------

// SettleBilling 执行计费结算。如果 RelayInfo 上有 BillingSession 则通过 session 结算，
// 否则回退到旧的 PostConsumeQuota 路径（兼容按次计费等场景）。
func SettleBilling(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) error {
	_, err := settleBilling(ctx, relayInfo, actualQuota)
	return err
}

// postedSettleQuota settles actualQuota and returns the amount funding
// actually holds. A failure before fundingSettled leaves only the pre-consumed
// amount posted, and callers must record that amount rather than actualQuota.
func postedSettleQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) int {
	if actualQuota < 0 {
		actualQuota = 0
	}
	funded, err := settleBilling(ctx, relayInfo, actualQuota)
	posted := actualQuota
	if err != nil && !funded {
		posted = preConsumedBillingQuota(relayInfo)
	}
	if posted < 0 {
		posted = 0
	}
	if err != nil {
		logger.LogError(ctx, common.LogText("error settling billing: %s", err.Error()))
	}
	return posted
}

func preConsumedBillingQuota(relayInfo *relaycommon.RelayInfo) int {
	if relayInfo == nil {
		return 0
	}
	if relayInfo.Billing != nil {
		return relayInfo.Billing.GetPreConsumedQuota()
	}
	return relayInfo.FinalPreConsumedQuota
}

// PanicSettlementQuota is the amount to keep when a handler panics after the
// client has received a body. A capped subscription's extra completion hold is
// not usage the client necessarily received, so the settlement stays at the
// original pre-consume. Other funding sources settle the full hold.
func PanicSettlementQuota(relayInfo *relaycommon.RelayInfo) int {
	if relayInfo == nil || relayInfo.Billing == nil {
		return 0
	}
	if relayInfo.BillingSource == BillingSourceSubscription && textCompletionFormat(relayInfo.RelayFormat) {
		if session, ok := relayInfo.Billing.(*BillingSession); ok {
			session.mu.Lock()
			quota := session.preConsumedQuota - session.extraReserved
			session.mu.Unlock()
			if quota < 0 {
				return 0
			}
			return quota
		}
	}
	return relayInfo.Billing.GetPreConsumedQuota()
}

func textCompletionFormat(format types.RelayFormat) bool {
	switch format {
	case types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini,
		types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction:
		return true
	default:
		return false
	}
}

// Funding can succeed even when the token adjustment fails. A caller must
// never refund a second time to compensate for a token error.
func settleBilling(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) (fundingApplied bool, err error) {
	if relayInfo.Billing != nil {
		preConsumed := relayInfo.Billing.GetPreConsumedQuota()
		delta := actualQuota - preConsumed

		if delta > 0 {
			logger.LogInfo(ctx, common.LogText("charging the difference after pre-consume: %s (actual %s, pre-consumed %s)",
				logger.FormatQuota(delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else if delta < 0 {
			logger.LogInfo(ctx, common.LogText("refunding the difference after pre-consume: %s (actual %s, pre-consumed %s)",
				logger.FormatQuota(-delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else {
			logger.LogInfo(ctx, common.LogText("pre-consumed quota matches the actual quota, no adjustment: %s (per-request billing)",
				logger.FormatQuota(actualQuota),
			))
		}

		if err := relayInfo.Billing.Settle(actualQuota); err != nil {
			if session, ok := relayInfo.Billing.(*BillingSession); ok {
				session.mu.Lock()
				fundingApplied = session.fundingSettled
				session.mu.Unlock()
			}
			return fundingApplied, err
		}

		// 发送额度通知（订阅计费使用订阅剩余额度）
		if actualQuota != 0 {
			if relayInfo.BillingSource == BillingSourceSubscription {
				checkAndSendSubscriptionQuotaNotify(relayInfo)
			} else {
				checkAndSendQuotaNotify(relayInfo, actualQuota-preConsumed, preConsumed)
			}
		}
		return true, nil
	}

	// 回退：无 BillingSession 时使用旧路径
	quotaDelta := actualQuota - relayInfo.FinalPreConsumedQuota
	if quotaDelta != 0 {
		result, err := postConsumeQuotaWithResult(relayInfo, quotaDelta, relayInfo.FinalPreConsumedQuota, true)
		return result.FundingApplied, err
	}
	return true, nil
}

// NewTaskSubmitBilling captures the reservation after the last channel attempt
// and any supplemental reserve. No API key or other credential is persisted.
func NewTaskSubmitBilling(info *relaycommon.RelayInfo, target int) *model.TaskSubmitBilling {
	submit := &model.TaskSubmitBilling{
		State:            model.TaskSubmitPending,
		PreConsumedQuota: info.FinalPreConsumedQuota,
		TargetQuota:      target,
		UpdatedAt:        common.GetTimestamp(),
	}
	if session, ok := info.Billing.(*BillingSession); ok {
		session.mu.Lock()
		defer session.mu.Unlock()
		submit.PreConsumedQuota = session.preConsumedQuota
		submit.ExtraReserved = session.extraReserved
		submit.Trusted = session.trusted
		tokenConsumed := session.tokenConsumed
		if info.IsPlayground {
			tokenConsumed = 0
		}
		submit.TokenConsumed = &tokenConsumed
	} else if info.Billing != nil {
		submit.PreConsumedQuota = info.Billing.GetPreConsumedQuota()
	}
	return submit
}

// ErrTaskSubmitBillingWrite means settlement succeeded and only the
// publication of its confirmed result failed.
var ErrTaskSubmitBillingWrite = errors.New("failed to persist confirmed task submission billing")

// SettleTaskSubmission owns the one submission attempt. A failed write leaves
// the pending marker for manual reconciliation; it does not retry money moves.
func SettleTaskSubmission(ctx *gin.Context, info *relaycommon.RelayInfo, task *model.Task) error {
	if !task.ClaimSubmitBilling() {
		return errors.New("missing pending task submission")
	}
	submit := task.PrivateData.SubmitBilling
	funded, settleErr := settleBilling(ctx, info, submit.TargetQuota)
	// Never infer a receipt for an unrelated batch session. All paid task
	// sessions use direct writes from reservation through settlement.
	session, ok := info.Billing.(*BillingSession)
	confirmed := !common.BatchUpdateEnabled || (ok && session.writes == model.DirectQuotaWrites) ||
		(submit.PreConsumedQuota == 0 && submit.TargetQuota == 0)
	if funded && confirmed {
		submit.ConfirmedQuota = new(submit.TargetQuota)
		task.Quota = submit.TargetQuota
	}
	switch {
	case settleErr != nil && funded:
		submit.State = model.TaskSubmitTokenError
	case settleErr != nil:
		submit.State = model.TaskSubmitFundingError
	case !confirmed:
		submit.State = model.TaskSubmitQueued
	default:
		submit.State = model.TaskSubmitSettled
	}
	// The original authenticated request is the only delivery path for an
	// inline result. A confirmed charge must be accounted even if the token
	// was removed while the upstream request was in flight.
	inlineFunded := submit.ConfirmedQuota != nil && task.PrivateData.ResultDiscarded && task.Status == model.TaskStatusSuccess
	if settleErr == nil || inlineFunded {
		// The poller may adjust usage as soon as the task is published. Record
		// the initial usage first, without retrying successful funding on error.
		submit.AccountingErrors = LogTaskConsumption(ctx, info, task)
	}
	submit.UpdatedAt = common.GetTimestamp()
	writeErr := task.UpdateSubmitBilling()
	if settleErr != nil || writeErr != nil || len(submit.AccountingErrors) != 0 {
		logger.LogError(ctx, common.LogText("task submission needs review (id=%d, source=%s, reserved=%d, target=%d, state=%s, accounting_errors=%v, write_failed=%t)",
			task.ID, task.PrivateData.BillingSource, submit.PreConsumedQuota, submit.TargetQuota, submit.State, submit.AccountingErrors, writeErr != nil))
	}
	if settleErr == nil && writeErr != nil && submit.ConfirmedQuota != nil {
		return fmt.Errorf("%w: %w", ErrTaskSubmitBillingWrite, writeErr)
	}
	if inlineFunded && submit.State == model.TaskSubmitTokenError {
		// Keep the token error in the receipt and diagnostics. Neither a
		// retry nor a refund is safe after the wallet has committed.
		return nil
	}
	return errors.Join(settleErr, writeErr)
}
