package service

import (
	"errors"
	"time"

	"github.com/QuantumNous/new-api/model"
)

// ---------------------------------------------------------------------------
// FundingSource — 资金来源接口（钱包 or 订阅）
// ---------------------------------------------------------------------------

// FundingSource 抽象了预扣费的资金来源。
type FundingSource interface {
	// Source 返回资金来源标识："wallet" 或 "subscription"
	Source() string
	// PreConsume 从该资金来源预扣 amount 额度
	PreConsume(amount int) error
	// Settle 在同一事务内调整资金来源和令牌（正数补扣，负数退还）
	Settle(delta int, token *model.SettlementToken) error
	// Refund 退还所有预扣费
	Refund() error
}

// ---------------------------------------------------------------------------
// WalletFunding — 钱包资金来源实现
// ---------------------------------------------------------------------------

// ErrInsufficientWalletQuota 钱包原子预扣失败（余额不足），未发生任何扣减。
// BillingSession 据此映射为 ErrorCodeInsufficientUserQuota，
// 使 wallet_first 等计费偏好可以回退到订阅。
var ErrInsufficientWalletQuota = errors.New("wallet quota insufficient")

type WalletFunding struct {
	writes   model.QuotaWriteMode
	userId   int
	consumed int // 实际预扣的用户额度
}

func (w *WalletFunding) Source() string { return BillingSourceWallet }

func (w *WalletFunding) PreConsume(amount int) error {
	if amount <= 0 {
		return nil
	}
	reserved, err := w.writes.TryReserveUserQuota(w.userId, amount)
	if err != nil {
		return err
	}
	if !reserved {
		return ErrInsufficientWalletQuota
	}
	// 发送前补扣会再次预扣，累加后退款才能退回全部预扣。
	w.consumed += amount
	return nil
}

func (w *WalletFunding) Settle(delta int, token *model.SettlementToken) error {
	return w.writes.SettleWalletQuota(w.userId, delta, token)
}

func (w *WalletFunding) Refund() error {
	if w.consumed <= 0 {
		return nil
	}
	// IncreaseUserQuota 是 quota += N 的非幂等操作，不能重试，否则会多退额度。
	// 订阅的 RefundSubscriptionPreConsume 有 requestId 幂等保护所以可以重试。
	return w.writes.ApplyUserQuotaDelta(w.userId, w.consumed)
}

// ---------------------------------------------------------------------------
// SubscriptionFunding — 订阅资金来源实现
// ---------------------------------------------------------------------------

type SubscriptionFunding struct {
	writes          model.QuotaWriteMode
	requestId       string
	userId          int
	modelName       string
	amount          int64 // 预扣的订阅额度（subConsume）
	cappedHoldQuota int64 // 封顶订阅需要一次性预留的完整额度（提示词 + 最大输出）
	cappedUnbounded bool  // 请求无法为封顶订阅限制输出时跳过封顶订阅
	cappedHoldErr   error // 仅在命中封顶订阅时返回的最大输出预估错误
	subscriptionId  int
	preConsumed     int64
	settledDelta    int64
	// 以下字段在 PreConsume 成功后填充，供 RelayInfo 同步使用
	AmountTotal     int64
	AmountUsedAfter int64
	PlanId          int
	PlanTitle       string
}

func (s *SubscriptionFunding) Source() string { return BillingSourceSubscription }

func (s *SubscriptionFunding) PreConsume(_ int) error {
	// amount 参数被忽略，使用内部 s.amount（并在封顶订阅时校验/预留 s.cappedHoldQuota）
	var filter func(*model.UserSubscription) (int64, error)
	if s.cappedUnbounded || s.cappedHoldErr != nil || s.cappedHoldQuota > s.amount {
		filter = func(sub *model.UserSubscription) (int64, error) {
			if sub.AmountTotal <= 0 {
				return s.amount, nil
			}
			if s.cappedHoldErr != nil {
				return 0, s.cappedHoldErr
			}
			if s.cappedUnbounded {
				return 0, errors.New("capped subscription cannot bound this request")
			}
			if s.cappedHoldQuota > s.amount {
				return s.cappedHoldQuota, nil
			}
			return s.amount, nil
		}
	}
	res, err := model.PreConsumeUserSubscriptionWithFilter(s.requestId, s.userId, s.modelName, 0, s.amount, filter)
	if err != nil {
		return err
	}
	s.subscriptionId = res.UserSubscriptionId
	s.preConsumed = res.PreConsumed
	s.AmountTotal = res.AmountTotal
	s.AmountUsedAfter = res.AmountUsedAfter
	// 获取订阅计划信息
	if planInfo, err := model.GetSubscriptionPlanInfoByUserSubscriptionId(res.UserSubscriptionId); err == nil && planInfo != nil {
		s.PlanId = planInfo.PlanId
		s.PlanTitle = planInfo.PlanTitle
	}
	return nil
}

func (s *SubscriptionFunding) Settle(delta int, token *model.SettlementToken) error {
	applied, err := s.writes.SettleSubscriptionQuota(s.subscriptionId, int64(delta), token)
	if err != nil {
		return err
	}
	s.settledDelta = applied
	return nil
}

func (s *SubscriptionFunding) Refund() error {
	if s.preConsumed <= 0 {
		return nil
	}
	return refundWithRetry(func() error {
		return model.RefundSubscriptionPreConsume(s.requestId)
	})
}

// refundWithRetry 尝试多次执行退款操作以提高成功率，只能用于基于事务的退款函数！！！！！！
// try to refund with retries, only for refund functions based on transactions!!!
func refundWithRetry(fn func() error) error {
	if fn == nil {
		return nil
	}
	const maxAttempts = 3
	var lastErr error
	for i := range maxAttempts {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if i < maxAttempts-1 {
			time.Sleep(time.Duration(200*(i+1)) * time.Millisecond)
		}
	}
	return lastErr
}
