package maas

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	ledgerPrefixAccount   = "acct_"
	ledgerPrefixBillingOp = "bop_"
	ledgerPrefixCharge    = "chg_"

	ledgerMaxBusinessKeyLen = 128
	ledgerMaxPeriodKeyLen   = 32
	ledgerMaxProviderLen    = 32
	ledgerMaxEventTypeLen   = 48
	ledgerMaxCurrencyLen    = 12
	ledgerMaxSourceAmount   = 48
	ledgerMaxChargeRefLen   = 128
	ledgerMaxFreezeReason   = 255
	ledgerMaxTextBytes      = 65535

	ledgerFreezeReasonDrift     = "ledger_drift_detected"
	ledgerFreezeReasonUncovered = "payment_reversal_uncovered"
	ledgerFreezeReasonReversal  = "payment_reversal"
)

// LedgerService manages authoritative MaaS billing accounts, double-entry ledger entries,
// fund reservations, budget holds, payment reversals, and balance-vs-ledger reconciliation.
type LedgerService struct {
	db  *gorm.DB
	now func() time.Time
}

// NewLedgerService creates a LedgerService backed by db and an optional clock function.
func NewLedgerService(db *gorm.DB, now func() time.Time) *LedgerService {
	if now == nil {
		now = time.Now
	}
	return &LedgerService{
		db:  db,
		now: now,
	}
}

func (s *LedgerService) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *LedgerService) currentUnix() int64 {
	return s.currentTime().Unix()
}

func (s *LedgerService) requireDB(ctx context.Context) (*gorm.DB, error) {
	if s == nil || s.db == nil {
		return nil, ErrMaaSUnavailable
	}
	return s.db.WithContext(ctx), nil
}

// BillingAccountSummary returns a billing account alongside its computed low-balance warning flag.
type BillingAccountSummary struct {
	Account           BillingAccount `json:"account"`
	LowBalanceWarning bool           `json:"low_balance_warning"`
}

// DepositInput defines an idempotent credit to an organization's billing account.
type DepositInput struct {
	BusinessKey     string `json:"business_key"`
	OrganizationID  int64  `json:"organization_id"`
	AmountQuota     int64  `json:"amount_quota"`
	Currency        string `json:"currency,omitempty"`
	SourceAmount    string `json:"source_amount,omitempty"`
	ChargeRef       string `json:"charge_ref,omitempty"`
	Metadata        string `json:"metadata,omitempty"`
	Provider        string `json:"provider,omitempty"`
	ProviderEventID string `json:"provider_event_id,omitempty"`
	ProviderOrderID string `json:"provider_order_id,omitempty"`
	EventType       string `json:"event_type,omitempty"`
	Payload         string `json:"payload,omitempty"`
}

// RecordRejectedPaymentEventInput defines an idempotent audit record for a payment
// gateway webhook that could not be applied to a billing account.
type RecordRejectedPaymentEventInput struct {
	Provider        string `json:"provider"`
	ProviderEventID string `json:"provider_event_id"`
	ProviderOrderID string `json:"provider_order_id,omitempty"`
	OrganizationID  int64  `json:"organization_id,omitempty"`
	EventType       string `json:"event_type,omitempty"`
	AmountQuota     int64  `json:"amount_quota,omitempty"`
	Currency        string `json:"currency,omitempty"`
	SourceAmount    string `json:"source_amount,omitempty"`
	Payload         string `json:"payload,omitempty"`
	State           string `json:"state,omitempty"`
	ErrorMessage    string `json:"error_message"`
}

// BudgetScopeInput specifies a budget period to check and hold during fund reservation.
type BudgetScopeInput struct {
	ScopeType      string `json:"scope_type"`
	ScopeID        int64  `json:"scope_id"`
	PeriodKey      string `json:"period_key"`
	LimitQuota     int64  `json:"limit_quota"`
	HardCapQuota   int64  `json:"hard_cap_quota,omitempty"`
	SoftCapQuota   int64  `json:"soft_cap_quota,omitempty"`
	ConfigSnapshot string `json:"config_snapshot,omitempty"`
}

// ResolveProjectBudgetScopes loads a project's live budget_config JSON and converts any active
// hard/monthly quota cap into a monthly BudgetScopeInput for ReserveFunds.
// Returns nil, nil when the project has no budget_config or no positive hard/monthly cap.
func ResolveProjectBudgetScopes(ctx context.Context, db *gorm.DB, orgID, projectID int64, nowUnix int64) ([]BudgetScopeInput, error) {
	if db == nil {
		return nil, ErrMaaSUnavailable
	}
	if orgID <= 0 || projectID <= 0 {
		return nil, nil
	}

	var proj Project
	if err := db.WithContext(ctx).
		Select("id", "organization_id", "budget_config").
		Where("id = ? AND organization_id = ?", projectID, orgID).
		First(&proj).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: load project budget config: %v", ErrMaaSUnavailable, err)
	}

	raw := strings.TrimSpace(proj.BudgetConfig)
	if raw == "" || raw == "{}" {
		return nil, nil
	}

	var cfg struct {
		SoftCapQuota    int64 `json:"soft_cap_quota"`
		HardCapQuota    int64 `json:"hard_cap_quota"`
		MonthlyCapQuota int64 `json:"monthly_cap_quota"`
	}
	if err := common.UnmarshalJsonStr(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%w: parse project budget_config: %v", ErrInvalidInput, err)
	}

	var effectiveCap int64
	switch {
	case cfg.HardCapQuota > 0 && cfg.MonthlyCapQuota > 0:
		effectiveCap = min(cfg.HardCapQuota, cfg.MonthlyCapQuota)
	case cfg.HardCapQuota > 0:
		effectiveCap = cfg.HardCapQuota
	case cfg.MonthlyCapQuota > 0:
		effectiveCap = cfg.MonthlyCapQuota
	}
	if effectiveCap > int64(common.MaxWalletQuota) {
		effectiveCap = int64(common.MaxWalletQuota)
	}

	var softCap int64
	if cfg.SoftCapQuota > 0 {
		softCap = min(cfg.SoftCapQuota, int64(common.MaxWalletQuota))
	}
	if effectiveCap == 0 && softCap == 0 {
		return nil, nil
	}

	if nowUnix <= 0 {
		nowUnix = time.Now().UTC().Unix()
	}
	periodKey := time.Unix(nowUnix, 0).UTC().Format("2006-01")

	return []BudgetScopeInput{
		{
			ScopeType:      BudgetScopeProject,
			ScopeID:        projectID,
			PeriodKey:      periodKey,
			LimitQuota:     effectiveCap,
			HardCapQuota:   effectiveCap,
			SoftCapQuota:   softCap,
			ConfigSnapshot: raw,
		},
	}, nil
}

// ReserveFundsInput defines an idempotent reservation of funds and optional budget holds.
type ReserveFundsInput struct {
	BusinessKey    string             `json:"business_key"`
	OrganizationID int64              `json:"organization_id"`
	OperationID    int64              `json:"operation_id"`
	AmountQuota    int64              `json:"amount_quota"`
	ExpiresAt      int64              `json:"expires_at,omitempty"`
	Metadata       string             `json:"metadata,omitempty"`
	BudgetScopes   []BudgetScopeInput `json:"budget_scopes,omitempty"`
}

// SettleReservationInput defines an idempotent capture/release settlement for a fund reservation.
type SettleReservationInput struct {
	BusinessKey     string `json:"business_key"`
	OrganizationID  int64  `json:"organization_id"`
	ProjectID       int64  `json:"project_id"`
	OperationID     int64  `json:"operation_id"`
	AttemptID       int64  `json:"attempt_id,omitempty"`
	PriceRevisionID int64  `json:"price_revision_id,omitempty"`
	CaptureQuota    int64  `json:"capture_quota"`
	UsageSnapshot   string `json:"usage_snapshot,omitempty"`
	PriceSnapshot   string `json:"price_snapshot,omitempty"`
	Confidence      string `json:"confidence,omitempty"`
	Metadata        string `json:"metadata,omitempty"`
	EmitOutboxEvent bool   `json:"emit_outbox_event,omitempty"`
	OutboxEventKey  string `json:"outbox_event_key,omitempty"`
	OutboxPayload   string `json:"outbox_payload,omitempty"`
}

// ReleaseReservationInput defines an idempotent full release of a fund reservation and its budget holds.
type ReleaseReservationInput struct {
	BusinessKey    string `json:"business_key"`
	OrganizationID int64  `json:"organization_id"`
	OperationID    int64  `json:"operation_id"`
	Reason         string `json:"reason,omitempty"`
	Metadata       string `json:"metadata,omitempty"`
}

// RefundChargeInput defines an idempotent credit refund back to an organization's available balance.
type RefundChargeInput struct {
	BusinessKey    string `json:"business_key"`
	OrganizationID int64  `json:"organization_id"`
	OperationID    int64  `json:"operation_id,omitempty"`
	ChargeRef      string `json:"charge_ref,omitempty"`
	AmountQuota    int64  `json:"amount_quota"`
	Metadata       string `json:"metadata,omitempty"`
}

// PaymentReversalInput defines an idempotent refund/chargeback/dispute debit against available balance.
type PaymentReversalInput struct {
	BusinessKey            string `json:"business_key"`
	OrganizationID         int64  `json:"organization_id"`
	Type                   string `json:"type,omitempty"`
	RequestedQuota         int64  `json:"requested_quota"`
	CumulativeCeilingQuota int64  `json:"cumulative_ceiling_quota,omitempty"`
	ChargeRef              string `json:"charge_ref,omitempty"`
	FreezeAccount          bool   `json:"freeze_account,omitempty"`
	FreezeReason           string `json:"freeze_reason,omitempty"`
	Currency               string `json:"currency,omitempty"`
	SourceAmount           string `json:"source_amount,omitempty"`
	Metadata               string `json:"metadata,omitempty"`
	Provider               string `json:"provider,omitempty"`
	ProviderEventID        string `json:"provider_event_id,omitempty"`
	ProviderOrderID        string `json:"provider_order_id,omitempty"`
	EventType              string `json:"event_type,omitempty"`
	Payload                string `json:"payload,omitempty"`
}

// ReconciliationResult reports the comparison between a BillingAccount's stored balances,
// the aggregate sum of its append-only LedgerEntry rows, and active FundReservation rows.
type ReconciliationResult struct {
	AccountID           int64  `json:"account_id"`
	OrganizationID      int64  `json:"organization_id"`
	ExpectedAvailable   int64  `json:"expected_available"`
	ActualAvailable     int64  `json:"actual_available"`
	ExpectedReserved    int64  `json:"expected_reserved"`
	ActualReserved      int64  `json:"actual_reserved"`
	ActiveReserved      int64  `json:"active_reserved,omitempty"`
	AvailableDrift      int64  `json:"available_drift"`
	ReservedDrift       int64  `json:"reserved_drift"`
	ActiveReservedDrift int64  `json:"active_reserved_drift,omitempty"`
	Drifted             bool   `json:"drifted"`
	AccountFrozen       bool   `json:"account_frozen"`
	FreezeReason        string `json:"freeze_reason,omitempty"`
	LedgerEntryCount    int64  `json:"ledger_entry_count"`
}

// EnsureAccount idempotently creates or loads the organization's BillingAccount (prefixed acct_)
// and links Organization.BillingAccountID in the same transaction.
func (s *LedgerService) EnsureAccount(ctx context.Context, orgID int64) (*BillingAccount, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	if orgID <= 0 {
		return nil, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}

	now := s.currentUnix()
	var result BillingAccount
	for attempt := range 2 {
		err = db.Transaction(func(tx *gorm.DB) error {
			acct, txErr := s.ensureAccountTx(tx, orgID, now)
			if txErr != nil {
				return txErr
			}
			result = *acct
			return nil
		})
		if err == nil {
			return &result, nil
		}
		if attempt == 0 && isUniqueConstraintError(err) {
			continue
		}
		return nil, err
	}
	return &result, nil
}

func (s *LedgerService) ensureAccountTx(tx *gorm.DB, orgID int64, now int64) (*BillingAccount, error) {
	var org Organization
	if err := lockForUpdate(tx).Where("id = ?", orgID).First(&org).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load organization: %v", ErrMaaSUnavailable, err)
	}

	var acct BillingAccount
	err := lockForUpdate(tx).Where("organization_id = ?", orgID).First(&acct).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
	}

	if errors.Is(err, gorm.ErrRecordNotFound) {
		pubID, idErr := NewPublicID(ledgerPrefixAccount)
		if idErr != nil {
			return nil, fmt.Errorf("%w: generate billing account id: %v", ErrMaaSUnavailable, idErr)
		}
		acct = BillingAccount{
			PublicID:                 pubID,
			OrganizationID:           orgID,
			Currency:                 "USD",
			AvailableQuota:           0,
			ReservedQuota:            0,
			LowBalanceThresholdQuota: 0,
			NextEntrySeq:             1,
			Status:                   BillingAccountStatusActive,
			Version:                  1,
			CreatedAt:                now,
			UpdatedAt:                now,
		}
		if createErr := tx.Create(&acct).Error; createErr != nil {
			// Return immediately so PostgreSQL never executes further statements in an aborted (25P02) transaction.
			// Callers handle unique-constraint races outside the rolled-back transaction.
			return nil, fmt.Errorf("%w: create billing account: %w", ErrMaaSUnavailable, createErr)
		}
	}

	if org.BillingAccountID != acct.ID {
		if err := tx.Model(&Organization{}).
			Where("id = ?", org.ID).
			Updates(map[string]any{
				"billing_account_id": acct.ID,
				"version":            org.Version + 1,
				"updated_at":         now,
			}).Error; err != nil {
			return nil, fmt.Errorf("%w: link organization billing account: %v", ErrMaaSUnavailable, err)
		}
	}

	return &acct, nil
}

// GetAccountSummary loads the organization's billing account and evaluates LowBalanceWarning.
func (s *LedgerService) GetAccountSummary(ctx context.Context, orgID int64) (*BillingAccountSummary, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	if orgID <= 0 {
		return nil, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}

	var acct BillingAccount
	if err := db.Where("organization_id = ?", orgID).First(&acct).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
	}

	return &BillingAccountSummary{
		Account:           acct,
		LowBalanceWarning: acct.LowBalanceThresholdQuota > 0 && acct.AvailableQuota <= acct.LowBalanceThresholdQuota,
	}, nil
}

// UpdateLowBalanceThreshold updates the account's low-balance warning threshold with optimistic locking.
func (s *LedgerService) UpdateLowBalanceThreshold(ctx context.Context, orgID, thresholdQuota, expectedVersion int64) (*BillingAccount, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	if orgID <= 0 {
		return nil, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}
	if thresholdQuota < 0 || thresholdQuota > int64(common.MaxWalletQuota) {
		return nil, fmt.Errorf("%w: threshold_quota out of range", ErrInvalidInput)
	}
	if expectedVersion <= 0 {
		return nil, fmt.Errorf("%w: expected_version must be positive", ErrInvalidInput)
	}

	now := s.currentUnix()
	var updated BillingAccount
	err = db.Transaction(func(tx *gorm.DB) error {
		var acct BillingAccount
		if err := lockForUpdate(tx).Where("organization_id = ?", orgID).First(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
		}
		if acct.Version != expectedVersion {
			return ErrVersionConflict
		}

		res := tx.Model(&BillingAccount{}).
			Where("id = ? AND version = ?", acct.ID, expectedVersion).
			Updates(map[string]any{
				"low_balance_threshold_quota": thresholdQuota,
				"version":                     expectedVersion + 1,
				"updated_at":                  now,
			})
		if res.Error != nil {
			return fmt.Errorf("%w: update low balance threshold: %v", ErrMaaSUnavailable, res.Error)
		}
		if res.RowsAffected == 0 {
			return ErrVersionConflict
		}

		acct.LowBalanceThresholdQuota = thresholdQuota
		acct.Version = expectedVersion + 1
		acct.UpdatedAt = now
		updated = acct
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// Deposit credits AvailableQuota idempotently by BusinessKey (and optional PaymentEvent inbox dedup),
// appending a BillingOperation and LedgerEntry in the same transaction.
func (s *LedgerService) Deposit(ctx context.Context, input DepositInput) (*BillingOperation, error) {
	op, _, err := s.depositWithPreApplyHook(ctx, input, nil)
	return op, err
}

// depositWithPreApplyHook executes Deposit and, for non-replayed operations, invokes preApplyTx
// inside the same database transaction after locking BillingAccount and validating balances.
// Returns the BillingOperation, whether the operation was replayed idempotently, and any error.
func (s *LedgerService) depositWithPreApplyHook(
	ctx context.Context,
	input DepositInput,
	preApplyTx func(tx *gorm.DB) error,
) (*BillingOperation, bool, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, false, err
	}

	businessKey, err := ledgerValidateBusinessKey(input.BusinessKey)
	if err != nil {
		return nil, false, err
	}
	if input.OrganizationID <= 0 {
		return nil, false, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}
	if input.AmountQuota <= 0 || input.AmountQuota > int64(common.MaxWalletQuota) {
		return nil, false, fmt.Errorf("%w: amount_quota must be between 1 and %d", ErrInvalidInput, int64(common.MaxWalletQuota))
	}
	if len(input.Metadata) > ledgerMaxTextBytes || len(input.Payload) > ledgerMaxTextBytes {
		return nil, false, fmt.Errorf("%w: metadata or payload exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
	}
	provider, providerEventID, providerOrderID, err := ledgerValidatePaymentInbox(input.Provider, input.ProviderEventID, input.ProviderOrderID)
	if err != nil {
		return nil, false, err
	}

	rawCurrency := strings.TrimSpace(input.Currency)
	requestedCurrency := strings.ToUpper(rawCurrency)
	if len(requestedCurrency) > ledgerMaxCurrencyLen {
		return nil, false, fmt.Errorf("%w: currency exceeds %d characters", ErrInvalidInput, ledgerMaxCurrencyLen)
	}
	sourceAmount := strings.TrimSpace(input.SourceAmount)
	if len(sourceAmount) > ledgerMaxSourceAmount {
		return nil, false, fmt.Errorf("%w: source_amount exceeds %d characters", ErrInvalidInput, ledgerMaxSourceAmount)
	}
	chargeRef := strings.TrimSpace(input.ChargeRef)
	if len(chargeRef) > ledgerMaxChargeRefLen {
		return nil, false, fmt.Errorf("%w: charge_ref exceeds %d characters", ErrInvalidInput, ledgerMaxChargeRefLen)
	}
	eventType := strings.TrimSpace(input.EventType)
	if eventType == "" && provider != "" {
		eventType = BillingOpTypeDeposit
	}
	if len(eventType) > ledgerMaxEventTypeLen {
		return nil, false, fmt.Errorf("%w: event_type exceeds %d characters", ErrInvalidInput, ledgerMaxEventTypeLen)
	}

	computeIntentHash := func(effectiveCurrency string) (string, error) {
		return ledgerComputeIntentHash(struct {
			OpType          string `json:"op_type"`
			OrganizationID  int64  `json:"organization_id"`
			AmountQuota     int64  `json:"amount_quota"`
			Currency        string `json:"currency"`
			SourceAmount    string `json:"source_amount"`
			ChargeRef       string `json:"charge_ref"`
			Provider        string `json:"provider"`
			ProviderOrderID string `json:"provider_order_id"`
		}{
			OpType:          BillingOpTypeDeposit,
			OrganizationID:  input.OrganizationID,
			AmountQuota:     input.AmountQuota,
			Currency:        effectiveCurrency,
			SourceAmount:    sourceAmount,
			ChargeRef:       chargeRef,
			Provider:        provider,
			ProviderOrderID: providerOrderID,
		})
	}
	resolveCheckCurrency := func(q *gorm.DB) (string, error) {
		if requestedCurrency != "" {
			return requestedCurrency, nil
		}
		var acctCurrRow struct {
			Currency string `gorm:"column:currency"`
		}
		lookupErr := q.Table(BillingAccount{}.TableName()).
			Select("currency").
			Where("organization_id = ?", input.OrganizationID).
			Take(&acctCurrRow).Error
		if lookupErr != nil && !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return "", fmt.Errorf("%w: load billing account currency: %v", ErrMaaSUnavailable, lookupErr)
		}
		curr := strings.ToUpper(strings.TrimSpace(acctCurrRow.Currency))
		if curr == "" {
			curr = "USD"
		}
		return curr, nil
	}

	const maxDepositAttempts = 3
	var (
		result   BillingOperation
		replayed bool
	)
	hookState := legacyQuotaTxStateFromContext(ctx)
	for attempt := range maxDepositAttempts {
		replayed = false
		if hookState != nil {
			hookState.resetAttempt()
		}
		err = db.Transaction(func(tx *gorm.DB) error {
			existing, found, err := ledgerFindBillingOpByKeyTx(tx, businessKey)
			if err != nil {
				return err
			}
			if found {
				checkCurrency, currErr := resolveCheckCurrency(tx)
				if currErr != nil {
					return currErr
				}
				intentHash, hashErr := computeIntentHash(checkCurrency)
				if hashErr != nil {
					return hashErr
				}
				if existing.IntentHash != intentHash {
					return ErrBillingIntentMismatch
				}
				result = *existing
				replayed = true
				return nil
			}

			var existingPayEvent *PaymentEvent
			if provider != "" {
				var pe PaymentEvent
				peErr := lockForUpdate(tx).
					Where("provider = ? AND provider_event_id = ?", provider, providerEventID).
					First(&pe).Error
				if peErr != nil && !errors.Is(peErr, gorm.ErrRecordNotFound) {
					return fmt.Errorf("%w: load payment event: %v", ErrMaaSUnavailable, peErr)
				}
				if peErr == nil {
					canRecoverFailedZero := pe.State == PaymentEventStateFailed && pe.AmountQuota == 0 && input.AmountQuota > 0
					canInheritUnappliedEventType := strings.TrimSpace(input.EventType) == "" &&
						(pe.State == PaymentEventStateReceived || pe.State == PaymentEventStateFailed) &&
						pe.BillingOperationID == 0 &&
						pe.EventType != BillingOpTypeChargeback &&
						pe.EventType != BillingOpTypeAdjustment &&
						!strings.HasPrefix(pe.EventType, "charge.refund") &&
						!strings.HasPrefix(pe.EventType, "charge.dispute")
					if pe.OrganizationID != input.OrganizationID ||
						(!canRecoverFailedZero && pe.AmountQuota != input.AmountQuota) ||
						(!canInheritUnappliedEventType && pe.EventType != eventType) {
						return ErrBillingIntentMismatch
					}
					if pe.BillingOperationID > 0 {
						var linkedOp BillingOperation
						if err := tx.Where("id = ?", pe.BillingOperationID).First(&linkedOp).Error; err != nil {
							return fmt.Errorf("%w: load linked billing operation: %v", ErrMaaSUnavailable, err)
						}
						if linkedOp.Type != BillingOpTypeDeposit {
							return ErrBillingIntentMismatch
						}
						if pe.State == PaymentEventStateApplied {
							result = linkedOp
							replayed = true
							return nil
						}
					}
					existingPayEvent = &pe
				}
			}

			acct, err := s.loadOrEnsureAccountTx(tx, input.OrganizationID, s.currentUnix())
			if err != nil {
				return err
			}
			now, err := s.monotonicAccountNowTx(tx, acct)
			if err != nil {
				return err
			}
			acctCurrency := strings.ToUpper(strings.TrimSpace(acct.Currency))
			if acctCurrency == "" {
				acctCurrency = "USD"
			}
			if requestedCurrency != "" && requestedCurrency != acctCurrency {
				return fmt.Errorf("%w: deposit currency %s does not match billing account currency %s", ErrInvalidInput, requestedCurrency, acctCurrency)
			}
			effectiveCurrency := acctCurrency
			intentHash, hashErr := computeIntentHash(effectiveCurrency)
			if hashErr != nil {
				return hashErr
			}

			newAvail, err := ledgerSafeAddQuota(acct.AvailableQuota, input.AmountQuota)
			if err != nil {
				return err
			}
			if _, err := ledgerSafeAddQuota(newAvail, acct.ReservedQuota); err != nil {
				return err
			}

			if preApplyTx != nil {
				if err := preApplyTx(tx); err != nil {
					return err
				}
			}

			entrySeq := acct.NextEntrySeq
			if err := tx.Model(&BillingAccount{}).
				Where("id = ?", acct.ID).
				Updates(map[string]any{
					"available_quota": newAvail,
					"next_entry_seq":  entrySeq + 1,
					"version":         acct.Version + 1,
					"updated_at":      now,
				}).Error; err != nil {
				return fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
			}

			opPubID, err := NewPublicID(ledgerPrefixBillingOp)
			if err != nil {
				return fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
			}
			op := BillingOperation{
				PublicID:       opPubID,
				BusinessKey:    businessKey,
				OrganizationID: acct.OrganizationID,
				AccountID:      acct.ID,
				OperationID:    0,
				Type:           BillingOpTypeDeposit,
				IntentHash:     intentHash,
				ChargeRef:      chargeRef,
				RequestedQuota: input.AmountQuota,
				AppliedQuota:   input.AmountQuota,
				UncoveredQuota: 0,
				Currency:       effectiveCurrency,
				SourceAmount:   sourceAmount,
				Metadata:       input.Metadata,
				State:          BillingOpStateApplied,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			if err := tx.Create(&op).Error; err != nil {
				return fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
			}

			entry := LedgerEntry{
				BillingOperationID: op.ID,
				OrganizationID:     acct.OrganizationID,
				AccountID:          acct.ID,
				EntrySeq:           entrySeq,
				AvailableDelta:     input.AmountQuota,
				ReservedDelta:      0,
				AvailableAfter:     newAvail,
				ReservedAfter:      acct.ReservedQuota,
				BusinessRef:        businessKey,
				CreatedAt:          now,
			}
			if err := tx.Create(&entry).Error; err != nil {
				return fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
			}

			if provider != "" {
				if existingPayEvent != nil {
					peUpdates := map[string]any{
						"amount_quota":         input.AmountQuota,
						"currency":             effectiveCurrency,
						"state":                PaymentEventStateApplied,
						"billing_operation_id": op.ID,
						"error_message":        "",
						"updated_at":           now,
					}
					if providerOrderID != "" {
						peUpdates["provider_order_id"] = providerOrderID
					}
					if sourceAmount != "" {
						peUpdates["source_amount"] = sourceAmount
					}
					if input.Payload != "" {
						peUpdates["payload"] = input.Payload
					}
					if err := tx.Model(&PaymentEvent{}).
						Where("id = ?", existingPayEvent.ID).
						Updates(peUpdates).Error; err != nil {
						return fmt.Errorf("%w: update payment event: %v", ErrMaaSUnavailable, err)
					}
				} else {
					pe := PaymentEvent{
						Provider:           provider,
						ProviderEventID:    providerEventID,
						ProviderOrderID:    providerOrderID,
						OrganizationID:     acct.OrganizationID,
						EventType:          eventType,
						AmountQuota:        input.AmountQuota,
						Currency:           effectiveCurrency,
						SourceAmount:       sourceAmount,
						Payload:            input.Payload,
						State:              PaymentEventStateApplied,
						BillingOperationID: op.ID,
						CreatedAt:          now,
						UpdatedAt:          now,
					}
					if err := tx.Create(&pe).Error; err != nil {
						return fmt.Errorf("%w: create payment event: %w", ErrMaaSUnavailable, err)
					}
				}
			}

			result = op
			return nil
		})
		if err == nil {
			return &result, replayed, nil
		}
		if hookState != nil {
			hookState.runRollback()
		}
		if isRetryableDeadlockError(err) {
			if attempt < maxDepositAttempts-1 {
				continue
			}
			return nil, false, err
		}
		if !isUniqueConstraintError(err) {
			return nil, false, err
		}

		// Transaction rolled back cleanly; recover concurrent duplicate race outside tx (PG 25P02-safe).
		var existing BillingOperation
		if reloadErr := db.Where("business_key = ?", businessKey).First(&existing).Error; reloadErr == nil {
			checkCurrency, currErr := resolveCheckCurrency(db)
			if currErr != nil {
				return nil, false, currErr
			}
			intentHash, hashErr := computeIntentHash(checkCurrency)
			if hashErr != nil {
				return nil, false, hashErr
			}
			if existing.IntentHash != intentHash {
				return nil, false, ErrBillingIntentMismatch
			}
			return &existing, true, nil
		} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
			return nil, false, fmt.Errorf("%w: reload billing operation: %v", ErrMaaSUnavailable, reloadErr)
		}

		if provider != "" {
			var pe PaymentEvent
			if peErr := db.Where("provider = ? AND provider_event_id = ?", provider, providerEventID).First(&pe).Error; peErr == nil {
				canRecoverFailedZero := pe.State == PaymentEventStateFailed && pe.AmountQuota == 0 && input.AmountQuota > 0
				canInheritUnappliedEventType := strings.TrimSpace(input.EventType) == "" &&
					(pe.State == PaymentEventStateReceived || pe.State == PaymentEventStateFailed) &&
					pe.BillingOperationID == 0 &&
					pe.EventType != BillingOpTypeChargeback &&
					pe.EventType != BillingOpTypeAdjustment &&
					!strings.HasPrefix(pe.EventType, "charge.refund") &&
					!strings.HasPrefix(pe.EventType, "charge.dispute")
				if pe.OrganizationID != input.OrganizationID ||
					(!canRecoverFailedZero && pe.AmountQuota != input.AmountQuota) ||
					(!canInheritUnappliedEventType && pe.EventType != eventType) {
					return nil, false, ErrBillingIntentMismatch
				}
				if pe.State == PaymentEventStateApplied && pe.BillingOperationID > 0 {
					var linkedOp BillingOperation
					if opErr := db.Where("id = ?", pe.BillingOperationID).First(&linkedOp).Error; opErr != nil {
						return nil, false, fmt.Errorf("%w: load linked billing operation: %v", ErrMaaSUnavailable, opErr)
					}
					if linkedOp.Type != BillingOpTypeDeposit {
						return nil, false, ErrBillingIntentMismatch
					}
					return &linkedOp, true, nil
				}
			} else if !errors.Is(peErr, gorm.ErrRecordNotFound) {
				return nil, false, fmt.Errorf("%w: reload payment event: %v", ErrMaaSUnavailable, peErr)
			}
		}

		// Neither business_key nor payment_event existed (e.g. concurrent ensureAccountTx race); retry within bound.
		if attempt < maxDepositAttempts-1 {
			continue
		}
		return nil, false, err
	}
	return &result, replayed, nil
}

// RecordRejectedPaymentEvent idempotently persists a maas_payment_events audit row for a
// rejected or unapplied payment gateway event keyed by (provider, provider_event_id).
// An already applied PaymentEvent is never overwritten.
func (s *LedgerService) RecordRejectedPaymentEvent(ctx context.Context, input RecordRejectedPaymentEventInput) (*PaymentEvent, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}

	provider, providerEventID, providerOrderID, err := ledgerValidatePaymentInbox(input.Provider, input.ProviderEventID, input.ProviderOrderID)
	if err != nil {
		return nil, err
	}
	if provider == "" || providerEventID == "" {
		return nil, fmt.Errorf("%w: provider and provider_event_id are required", ErrInvalidInput)
	}
	if input.OrganizationID < 0 {
		return nil, fmt.Errorf("%w: organization_id must be non-negative", ErrInvalidInput)
	}
	if input.AmountQuota < 0 {
		return nil, fmt.Errorf("%w: amount_quota must be non-negative", ErrInvalidInput)
	}

	state := strings.TrimSpace(input.State)
	if state == "" {
		state = PaymentEventStateFailed
	}
	switch state {
	case PaymentEventStateFailed, PaymentEventStateReconcile:
	default:
		return nil, fmt.Errorf("%w: invalid rejected payment event state %q", ErrInvalidInput, state)
	}

	currency := ledgerTruncateBytes(strings.ToUpper(strings.TrimSpace(input.Currency)), ledgerMaxCurrencyLen)
	if currency == "" {
		currency = "USD"
	}
	sourceAmount := ledgerTruncateBytes(strings.TrimSpace(input.SourceAmount), ledgerMaxSourceAmount)
	eventType := ledgerTruncateBytes(strings.TrimSpace(input.EventType), ledgerMaxEventTypeLen)
	if eventType == "" {
		eventType = BillingOpTypeDeposit
	}
	payload := ledgerTruncateBytes(input.Payload, ledgerMaxTextBytes)
	errMsg := ledgerTruncateBytes(strings.TrimSpace(input.ErrorMessage), ledgerMaxTextBytes)

	now := s.currentUnix()
	var result PaymentEvent
	err = db.Transaction(func(tx *gorm.DB) error {
		var existing PaymentEvent
		peErr := lockForUpdate(tx).
			Where("provider = ? AND provider_event_id = ?", provider, providerEventID).
			First(&existing).Error
		if peErr == nil {
			if existing.State == PaymentEventStateApplied || existing.State == PaymentEventStateReconcile {
				result = existing
				return nil
			}
			if existing.State == PaymentEventStateFailed {
				if existing.AmountQuota == 0 && input.AmountQuota > 0 {
					peUpdates := map[string]any{
						"amount_quota": input.AmountQuota,
						"updated_at":   now,
					}
					if sourceAmount != "" {
						peUpdates["source_amount"] = sourceAmount
					}
					if updErr := tx.Model(&PaymentEvent{}).Where("id = ?", existing.ID).Updates(peUpdates).Error; updErr != nil {
						return fmt.Errorf("%w: backfill failed payment event quota: %v", ErrMaaSUnavailable, updErr)
					}
					existing.AmountQuota = input.AmountQuota
					if sourceAmount != "" {
						existing.SourceAmount = sourceAmount
					}
					existing.UpdatedAt = now
				}
				result = existing
				return nil
			}
			if updErr := tx.Model(&PaymentEvent{}).
				Where("id = ?", existing.ID).
				Updates(map[string]any{
					"state":         state,
					"error_message": errMsg,
					"updated_at":    now,
				}).Error; updErr != nil {
				return fmt.Errorf("%w: update rejected payment event: %v", ErrMaaSUnavailable, updErr)
			}
			existing.State = state
			existing.ErrorMessage = errMsg
			existing.UpdatedAt = now
			result = existing
			return nil
		}
		if !errors.Is(peErr, gorm.ErrRecordNotFound) {
			return fmt.Errorf("%w: load payment event: %v", ErrMaaSUnavailable, peErr)
		}

		pe := PaymentEvent{
			Provider:           provider,
			ProviderEventID:    providerEventID,
			ProviderOrderID:    providerOrderID,
			OrganizationID:     input.OrganizationID,
			EventType:          eventType,
			AmountQuota:        input.AmountQuota,
			Currency:           currency,
			SourceAmount:       sourceAmount,
			Payload:            payload,
			State:              state,
			BillingOperationID: 0,
			ErrorMessage:       errMsg,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if createErr := tx.Create(&pe).Error; createErr != nil {
			return fmt.Errorf("%w: create rejected payment event: %w", ErrMaaSUnavailable, createErr)
		}
		result = pe
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			var existing PaymentEvent
			if reloadErr := db.Where("provider = ? AND provider_event_id = ?", provider, providerEventID).First(&existing).Error; reloadErr == nil {
				return &existing, nil
			} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
				return nil, fmt.Errorf("%w: reload payment event: %v", ErrMaaSUnavailable, reloadErr)
			}
		}
		return nil, err
	}
	return &result, nil
}

// ReserveFunds atomically moves AmountQuota from AvailableQuota to ReservedQuota,
// enforces active account status and optional budget period caps, and records
// FundReservation, BudgetHold, BillingOperation, and LedgerEntry rows in one transaction.
func (s *LedgerService) ReserveFunds(ctx context.Context, input ReserveFundsInput) (*FundReservation, *BillingOperation, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, nil, err
	}

	businessKey, err := ledgerValidateBusinessKey(input.BusinessKey)
	if err != nil {
		return nil, nil, err
	}
	if input.OrganizationID <= 0 || input.OperationID <= 0 {
		return nil, nil, fmt.Errorf("%w: organization_id and operation_id must be positive", ErrInvalidInput)
	}
	if input.AmountQuota <= 0 || input.AmountQuota > int64(common.MaxWalletQuota) {
		return nil, nil, fmt.Errorf("%w: amount_quota must be between 1 and %d", ErrInvalidInput, int64(common.MaxWalletQuota))
	}
	if len(input.Metadata) > ledgerMaxTextBytes {
		return nil, nil, fmt.Errorf("%w: metadata exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
	}

	canonicalScopes, err := ledgerNormalizeBudgetScopes(input.BudgetScopes)
	if err != nil {
		return nil, nil, err
	}

	intentHash, err := ledgerComputeIntentHash(struct {
		OpType         string             `json:"op_type"`
		OrganizationID int64              `json:"organization_id"`
		OperationID    int64              `json:"operation_id"`
		AmountQuota    int64              `json:"amount_quota"`
		ExpiresAt      int64              `json:"expires_at"`
		BudgetScopes   []BudgetScopeInput `json:"budget_scopes,omitempty"`
	}{
		OpType:         BillingOpTypeReserve,
		OrganizationID: input.OrganizationID,
		OperationID:    input.OperationID,
		AmountQuota:    input.AmountQuota,
		ExpiresAt:      input.ExpiresAt,
		BudgetScopes:   canonicalScopes,
	})
	if err != nil {
		return nil, nil, err
	}

	type softCapWarning struct {
		scopeType string
		scopeID   int64
		periodKey string
		softCap   int64
		projected int64
		hardCap   int64
	}
	var (
		resResult       FundReservation
		opResult        BillingOperation
		softCapWarnings []softCapWarning
	)
	err = db.Transaction(func(tx *gorm.DB) error {
		softCapWarnings = nil
		existing, found, err := ledgerFindBillingOpByKeyTx(tx, businessKey)
		if err != nil {
			return err
		}
		if found {
			if existing.IntentHash != intentHash {
				return ErrBillingIntentMismatch
			}
			var existingRes FundReservation
			if err := tx.Where("operation_id = ?", existing.OperationID).First(&existingRes).Error; err != nil {
				return fmt.Errorf("%w: load existing reservation: %v", ErrMaaSUnavailable, err)
			}
			resResult = existingRes
			opResult = *existing
			return nil
		}

		var acct BillingAccount
		if err := lockForUpdate(tx).Where("organization_id = ?", input.OrganizationID).First(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
		}
		now, err := s.monotonicAccountNowTx(tx, &acct)
		if err != nil {
			return err
		}
		if acct.Status != BillingAccountStatusActive {
			return ErrAccountFrozen
		}
		if acct.AvailableQuota < input.AmountQuota {
			return ErrInsufficientFunds
		}

		newAvail := acct.AvailableQuota - input.AmountQuota
		newReserved, err := ledgerSafeAddQuota(acct.ReservedQuota, input.AmountQuota)
		if err != nil {
			return err
		}

		var dupRes FundReservation
		dupErr := lockForUpdate(tx).Where("operation_id = ?", input.OperationID).First(&dupRes).Error
		if dupErr == nil {
			return fmt.Errorf("%w: reservation already exists for operation %d", ErrConflict, input.OperationID)
		}
		if !errors.Is(dupErr, gorm.ErrRecordNotFound) {
			return fmt.Errorf("%w: check existing reservation: %v", ErrMaaSUnavailable, dupErr)
		}

		// Lock and validate budget periods in canonical (scope_type, scope_id, period_key) order to avoid deadlocks.
		for _, scope := range canonicalScopes {
			switch scope.ScopeType {
			case BudgetScopeOrganization:
				if scope.ScopeID != input.OrganizationID {
					return ErrForbidden
				}
			case BudgetScopeProject:
				var proj Project
				if pErr := tx.Select("id", "organization_id").Where("id = ?", scope.ScopeID).First(&proj).Error; pErr != nil {
					if errors.Is(pErr, gorm.ErrRecordNotFound) {
						return ErrNotFound
					}
					return fmt.Errorf("%w: load project for budget scope: %v", ErrMaaSUnavailable, pErr)
				}
				if proj.OrganizationID != input.OrganizationID {
					return ErrForbidden
				}
			case BudgetScopeProjectKey:
				var key ProjectKey
				if kErr := tx.Select("id", "organization_id").Where("id = ?", scope.ScopeID).First(&key).Error; kErr != nil {
					if errors.Is(kErr, gorm.ErrRecordNotFound) {
						return ErrNotFound
					}
					return fmt.Errorf("%w: load project key for budget scope: %v", ErrMaaSUnavailable, kErr)
				}
				if key.OrganizationID != input.OrganizationID {
					return ErrForbidden
				}
			default:
				return fmt.Errorf("%w: invalid budget scope_type %q", ErrInvalidInput, scope.ScopeType)
			}

			var period BudgetPeriod
			pErr := lockForUpdate(tx).
				Where("scope_type = ? AND scope_id = ? AND period_key = ?", scope.ScopeType, scope.ScopeID, scope.PeriodKey).
				First(&period).Error
			if pErr != nil && !errors.Is(pErr, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: load budget period: %v", ErrMaaSUnavailable, pErr)
			}
			if errors.Is(pErr, gorm.ErrRecordNotFound) {
				period = BudgetPeriod{
					OrganizationID: input.OrganizationID,
					ScopeType:      scope.ScopeType,
					ScopeID:        scope.ScopeID,
					PeriodKey:      scope.PeriodKey,
					LimitQuota:     scope.LimitQuota,
					ReservedQuota:  0,
					SpentQuota:     0,
					ConfigSnapshot: scope.ConfigSnapshot,
					Version:        1,
					CreatedAt:      now,
					UpdatedAt:      now,
				}
				if err := tx.Create(&period).Error; err != nil {
					return fmt.Errorf("%w: create budget period: %w", ErrMaaSUnavailable, err)
				}
			} else if period.OrganizationID != input.OrganizationID {
				return ErrForbidden
			}

			effectiveLimit := period.LimitQuota
			if scope.ConfigSnapshot != "" || scope.LimitQuota > 0 {
				effectiveLimit = scope.LimitQuota
			}

			used, usedErr := ledgerSafeAddInt64(period.SpentQuota, period.ReservedQuota)
			projected, projErr := ledgerSafeAddInt64(used, input.AmountQuota)
			if effectiveLimit > 0 && (usedErr != nil || projErr != nil || projected > effectiveLimit) {
				return ErrBudgetExceeded
			}
			if usedErr != nil || projErr != nil {
				return fmt.Errorf("%w: budget period quota overflow", ErrInvalidInput)
			}
			if scope.SoftCapQuota > 0 && used < scope.SoftCapQuota && projected >= scope.SoftCapQuota {
				softCapWarnings = append(softCapWarnings, softCapWarning{
					scopeType: scope.ScopeType,
					scopeID:   scope.ScopeID,
					periodKey: scope.PeriodKey,
					softCap:   scope.SoftCapQuota,
					projected: projected,
					hardCap:   effectiveLimit,
				})
			}

			nextPeriodReserved, err := ledgerSafeAddQuota(period.ReservedQuota, input.AmountQuota)
			if err != nil {
				return err
			}
			periodUpdates := map[string]any{
				"limit_quota":    effectiveLimit,
				"reserved_quota": nextPeriodReserved,
				"version":        period.Version + 1,
				"updated_at":     now,
			}
			if scope.ConfigSnapshot != "" {
				periodUpdates["config_snapshot"] = scope.ConfigSnapshot
			}
			if err := tx.Model(&BudgetPeriod{}).
				Where("id = ?", period.ID).
				Updates(periodUpdates).Error; err != nil {
				return fmt.Errorf("%w: update budget period: %v", ErrMaaSUnavailable, err)
			}

			hold := BudgetHold{
				OperationID:    input.OperationID,
				BudgetPeriodID: period.ID,
				HeldQuota:      input.AmountQuota,
				SettledQuota:   0,
				State:          BudgetHoldStateHeld,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			if err := tx.Create(&hold).Error; err != nil {
				return fmt.Errorf("%w: create budget hold: %w", ErrMaaSUnavailable, err)
			}
		}

		entrySeq := acct.NextEntrySeq
		if err := tx.Model(&BillingAccount{}).
			Where("id = ?", acct.ID).
			Updates(map[string]any{
				"available_quota": newAvail,
				"reserved_quota":  newReserved,
				"next_entry_seq":  entrySeq + 1,
				"version":         acct.Version + 1,
				"updated_at":      now,
			}).Error; err != nil {
			return fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
		}

		res := FundReservation{
			OperationID:   input.OperationID,
			AccountID:     acct.ID,
			ReservedQuota: input.AmountQuota,
			CapturedQuota: 0,
			ReleasedQuota: 0,
			State:         ReservationStateReserved,
			ExpiresAt:     input.ExpiresAt,
			Version:       1,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := tx.Create(&res).Error; err != nil {
			return fmt.Errorf("%w: create fund reservation: %w", ErrMaaSUnavailable, err)
		}

		opPubID, err := NewPublicID(ledgerPrefixBillingOp)
		if err != nil {
			return fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
		}
		op := BillingOperation{
			PublicID:       opPubID,
			BusinessKey:    businessKey,
			OrganizationID: acct.OrganizationID,
			AccountID:      acct.ID,
			OperationID:    input.OperationID,
			Type:           BillingOpTypeReserve,
			IntentHash:     intentHash,
			RequestedQuota: input.AmountQuota,
			AppliedQuota:   input.AmountQuota,
			UncoveredQuota: 0,
			Currency:       acct.Currency,
			Metadata:       input.Metadata,
			State:          BillingOpStateApplied,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := tx.Create(&op).Error; err != nil {
			return fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
		}

		entry := LedgerEntry{
			BillingOperationID: op.ID,
			OrganizationID:     acct.OrganizationID,
			AccountID:          acct.ID,
			EntrySeq:           entrySeq,
			AvailableDelta:     -input.AmountQuota,
			ReservedDelta:      input.AmountQuota,
			AvailableAfter:     newAvail,
			ReservedAfter:      newReserved,
			BusinessRef:        businessKey,
			CreatedAt:          now,
		}
		if err := tx.Create(&entry).Error; err != nil {
			return fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
		}

		resResult = res
		opResult = op
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			var existing BillingOperation
			if reloadErr := db.Where("business_key = ?", businessKey).First(&existing).Error; reloadErr == nil {
				if existing.IntentHash != intentHash {
					return nil, nil, ErrBillingIntentMismatch
				}
				var existingRes FundReservation
				if resErr := db.Where("operation_id = ?", existing.OperationID).First(&existingRes).Error; resErr != nil {
					return nil, nil, fmt.Errorf("%w: load existing reservation: %v", ErrMaaSUnavailable, resErr)
				}
				return &existingRes, &existing, nil
			} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
				return nil, nil, fmt.Errorf("%w: reload billing operation: %v", ErrMaaSUnavailable, reloadErr)
			}

			var dupRes FundReservation
			if dupErr := db.Where("operation_id = ?", input.OperationID).First(&dupRes).Error; dupErr == nil {
				return nil, nil, fmt.Errorf("%w: reservation already exists for operation %d", ErrConflict, input.OperationID)
			}
		}
		return nil, nil, err
	}
	for _, w := range softCapWarnings {
		common.SysLog(common.LogText(
			"maas budget soft_cap_quota crossed: org_id=%d scope_type=%s scope_id=%d period_key=%s projected_quota=%d soft_cap_quota=%d hard_cap_quota=%d operation_id=%d",
			input.OrganizationID, w.scopeType, w.scopeID, w.periodKey, w.projected, w.softCap, w.hardCap, input.OperationID,
		))
	}
	return &resResult, &opResult, nil
}

type preparedSettleReservation struct {
	businessKey    string
	confidence     string
	outboxEventKey string
	intentHash     string
}

func ledgerResolveSettlementOutboxKey(businessKey, outboxEventKey string) string {
	if outboxEventKey != "" {
		return outboxEventKey
	}
	candidate := "maas.billing.settled:" + businessKey
	if len(candidate) <= ledgerMaxBusinessKeyLen {
		return candidate
	}
	return "maas.billing.settled:" + SHA256Hex(businessKey)
}

func prepareSettleReservationInput(input SettleReservationInput) (preparedSettleReservation, error) {
	businessKey, err := ledgerValidateBusinessKey(input.BusinessKey)
	if err != nil {
		return preparedSettleReservation{}, err
	}
	if input.OrganizationID <= 0 || input.ProjectID <= 0 || input.OperationID <= 0 {
		return preparedSettleReservation{}, fmt.Errorf("%w: organization_id, project_id, and operation_id must be positive", ErrInvalidInput)
	}
	if input.CaptureQuota < 0 || input.CaptureQuota > int64(common.MaxWalletQuota) {
		return preparedSettleReservation{}, fmt.Errorf("%w: capture_quota out of range", ErrInvalidInput)
	}
	if len(input.UsageSnapshot) > ledgerMaxTextBytes ||
		len(input.PriceSnapshot) > ledgerMaxTextBytes ||
		len(input.Metadata) > ledgerMaxTextBytes ||
		len(input.OutboxPayload) > ledgerMaxTextBytes {
		return preparedSettleReservation{}, fmt.Errorf("%w: snapshot, metadata, or outbox payload exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
	}

	confidence := strings.TrimSpace(input.Confidence)
	if confidence == "" {
		confidence = ChargeConfidenceConfirmed
	}
	if !IsValidChargeConfidence(confidence) {
		return preparedSettleReservation{}, fmt.Errorf("%w: invalid charge confidence %q", ErrInvalidInput, confidence)
	}

	outboxEventKey := strings.TrimSpace(input.OutboxEventKey)
	if len(outboxEventKey) > ledgerMaxBusinessKeyLen {
		return preparedSettleReservation{}, fmt.Errorf("%w: outbox_event_key exceeds %d characters", ErrInvalidInput, ledgerMaxBusinessKeyLen)
	}

	intentHash, err := ledgerComputeIntentHash(struct {
		OpType          string `json:"op_type"`
		OrganizationID  int64  `json:"organization_id"`
		ProjectID       int64  `json:"project_id"`
		OperationID     int64  `json:"operation_id"`
		AttemptID       int64  `json:"attempt_id"`
		PriceRevisionID int64  `json:"price_revision_id"`
		CaptureQuota    int64  `json:"capture_quota"`
		Confidence      string `json:"confidence"`
		EmitOutboxEvent bool   `json:"emit_outbox_event"`
		OutboxEventKey  string `json:"outbox_event_key"`
	}{
		OpType:          BillingOpTypeCapture,
		OrganizationID:  input.OrganizationID,
		ProjectID:       input.ProjectID,
		OperationID:     input.OperationID,
		AttemptID:       input.AttemptID,
		PriceRevisionID: input.PriceRevisionID,
		CaptureQuota:    input.CaptureQuota,
		Confidence:      confidence,
		EmitOutboxEvent: input.EmitOutboxEvent,
		OutboxEventKey:  outboxEventKey,
	})
	if err != nil {
		return preparedSettleReservation{}, err
	}

	return preparedSettleReservation{
		businessKey:    businessKey,
		confidence:     confidence,
		outboxEventKey: outboxEventKey,
		intentHash:     intentHash,
	}, nil
}

// settleReservationTx executes reservation settlement inside an existing transaction following
// global lock order: BillingAccount -> FundReservation -> BudgetPeriod (canonical scope order).
// When the reservation already expired (e.g. long-running stream > reservation TTL), it debits
// available_quota up to CaptureQuota and records any shortfall in BillingOperation.UncoveredQuota
// so settlement completes without free inference and with zero ledger drift.
func (s *LedgerService) settleReservationTx(
	tx *gorm.DB,
	input SettleReservationInput,
	prepared preparedSettleReservation,
	now int64,
) (*FundReservation, *BillingOperation, *ChargeRecord, *OutboxEvent, error) {
	existing, found, err := ledgerFindBillingOpByKeyTx(tx, prepared.businessKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if found {
		if existing.IntentHash != prepared.intentHash {
			return nil, nil, nil, nil, ErrBillingIntentMismatch
		}
		var existingRes FundReservation
		if err := tx.Where("operation_id = ?", existing.OperationID).First(&existingRes).Error; err != nil {
			return nil, nil, nil, nil, fmt.Errorf("%w: load existing reservation: %v", ErrMaaSUnavailable, err)
		}
		var existingCharge ChargeRecord
		if err := tx.Where("business_key = ?", prepared.businessKey).First(&existingCharge).Error; err != nil {
			return nil, nil, nil, nil, fmt.Errorf("%w: load existing charge record: %v", ErrMaaSUnavailable, err)
		}
		var existingOutbox *OutboxEvent
		if input.EmitOutboxEvent {
			evKey := ledgerResolveSettlementOutboxKey(prepared.businessKey, prepared.outboxEventKey)
			var oe OutboxEvent
			if err := tx.Where("event_key = ?", evKey).First(&oe).Error; err != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: load existing outbox event: %v", ErrMaaSUnavailable, err)
			}
			existingOutbox = &oe
		}
		return &existingRes, existing, &existingCharge, existingOutbox, nil
	}

	// Global lock order: BillingAccount -> FundReservation -> BudgetPeriod (canonical scope order).
	var acct BillingAccount
	if err := lockForUpdate(tx).Where("organization_id = ?", input.OrganizationID).First(&acct).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, nil, ErrNotFound
		}
		return nil, nil, nil, nil, fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
	}
	monoNow, err := s.monotonicAccountNowTx(tx, &acct)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if monoNow > now {
		now = monoNow
	}

	var res FundReservation
	if err := lockForUpdate(tx).Where("operation_id = ?", input.OperationID).First(&res).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, nil, ErrNotFound
		}
		return nil, nil, nil, nil, fmt.Errorf("%w: load fund reservation: %v", ErrMaaSUnavailable, err)
	}
	if res.AccountID != acct.ID {
		return nil, nil, nil, nil, ErrForbidden
	}

	var (
		appliedQuota   int64
		uncoveredQuota int64
		releasedQuota  int64
		newAvail       int64
		newReserved    int64
		availDelta     int64
		reservedDelta  int64
		writeLedger    bool
		entrySeq       int64
		billingOpState = BillingOpStateApplied
	)

	switch res.State {
	case ReservationStateReserved:
		if input.CaptureQuota < 0 || input.CaptureQuota > res.ReservedQuota {
			return nil, nil, nil, nil, fmt.Errorf("%w: capture_quota %d exceeds reserved_quota %d", ErrInvalidInput, input.CaptureQuota, res.ReservedQuota)
		}
		if acct.ReservedQuota < res.ReservedQuota {
			return nil, nil, nil, nil, fmt.Errorf("%w: account reserved_quota %d is less than reservation %d", ErrReconciliationRequired, acct.ReservedQuota, res.ReservedQuota)
		}

		appliedQuota = input.CaptureQuota
		releasedQuota = res.ReservedQuota - input.CaptureQuota
		newAvail, err = ledgerSafeAddQuota(acct.AvailableQuota, releasedQuota)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		newReserved = acct.ReservedQuota - res.ReservedQuota
		availDelta = releasedQuota
		reservedDelta = -res.ReservedQuota
		writeLedger = true

		// Settle all held budget holds for this operation in canonical (scope_type, scope_id, period_key) order.
		heldPeriods, err := ledgerLockHeldBudgetPeriodsTx(tx, input.OperationID)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		for _, hp := range heldPeriods {
			hold := hp.hold
			period := hp.period
			if period.ReservedQuota < hold.HeldQuota {
				return nil, nil, nil, nil, fmt.Errorf("%w: budget period %d reserved_quota %d is less than hold %d", ErrReconciliationRequired, period.ID, period.ReservedQuota, hold.HeldQuota)
			}
			nextSpent, err := ledgerSafeAddQuota(period.SpentQuota, appliedQuota)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if err := tx.Model(&BudgetPeriod{}).
				Where("id = ?", period.ID).
				Updates(map[string]any{
					"reserved_quota": period.ReservedQuota - hold.HeldQuota,
					"spent_quota":    nextSpent,
					"version":        period.Version + 1,
					"updated_at":     now,
				}).Error; err != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: settle budget period: %v", ErrMaaSUnavailable, err)
			}
			if err := tx.Model(&BudgetHold{}).
				Where("id = ?", hold.ID).
				Updates(map[string]any{
					"settled_quota": appliedQuota,
					"state":         BudgetHoldStateSettled,
					"updated_at":    now,
				}).Error; err != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: settle budget hold: %v", ErrMaaSUnavailable, err)
			}
		}

		entrySeq = acct.NextEntrySeq
		if err := tx.Model(&BillingAccount{}).
			Where("id = ?", acct.ID).
			Updates(map[string]any{
				"available_quota": newAvail,
				"reserved_quota":  newReserved,
				"next_entry_seq":  entrySeq + 1,
				"version":         acct.Version + 1,
				"updated_at":      now,
			}).Error; err != nil {
			return nil, nil, nil, nil, fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
		}

	case ReservationStateExpired:
		// Reservation expired while the operation was still running; debit available_quota
		// up to CaptureQuota and record any shortfall as uncovered_quota.
		appliedQuota = min(acct.AvailableQuota, input.CaptureQuota)
		if appliedQuota < 0 {
			appliedQuota = 0
		}
		uncoveredQuota = input.CaptureQuota - appliedQuota
		if uncoveredQuota > 0 {
			billingOpState = BillingOpStateReconcile
		}
		releasedQuota = max(res.ReservedQuota-appliedQuota, 0)
		newAvail = acct.AvailableQuota - appliedQuota
		newReserved = acct.ReservedQuota
		availDelta = -appliedQuota
		reservedDelta = 0
		writeLedger = appliedQuota > 0

		if appliedQuota > 0 {
			releasedPeriods, err := ledgerLockBudgetPeriodsByStateTx(tx, input.OperationID, BudgetHoldStateReleased)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			for _, hp := range releasedPeriods {
				hold := hp.hold
				period := hp.period
				nextSpent, err := ledgerSafeAddQuota(period.SpentQuota, appliedQuota)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				if err := tx.Model(&BudgetPeriod{}).
					Where("id = ?", period.ID).
					Updates(map[string]any{
						"spent_quota": nextSpent,
						"version":     period.Version + 1,
						"updated_at":  now,
					}).Error; err != nil {
					return nil, nil, nil, nil, fmt.Errorf("%w: settle expired budget period: %v", ErrMaaSUnavailable, err)
				}
				if err := tx.Model(&BudgetHold{}).
					Where("id = ?", hold.ID).
					Updates(map[string]any{
						"settled_quota": appliedQuota,
						"state":         BudgetHoldStateSettled,
						"updated_at":    now,
					}).Error; err != nil {
					return nil, nil, nil, nil, fmt.Errorf("%w: settle expired budget hold: %v", ErrMaaSUnavailable, err)
				}
			}

			entrySeq = acct.NextEntrySeq
			if err := tx.Model(&BillingAccount{}).
				Where("id = ?", acct.ID).
				Updates(map[string]any{
					"available_quota": newAvail,
					"next_entry_seq":  entrySeq + 1,
					"version":         acct.Version + 1,
					"updated_at":      now,
				}).Error; err != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
			}
		}

	default:
		return nil, nil, nil, nil, fmt.Errorf("%w: reservation is in state %s", ErrConflict, res.State)
	}

	if err := tx.Model(&FundReservation{}).
		Where("id = ?", res.ID).
		Updates(map[string]any{
			"captured_quota": appliedQuota,
			"released_quota": releasedQuota,
			"state":          ReservationStateSettled,
			"version":        res.Version + 1,
			"updated_at":     now,
		}).Error; err != nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: update fund reservation: %v", ErrMaaSUnavailable, err)
	}
	res.CapturedQuota = appliedQuota
	res.ReleasedQuota = releasedQuota
	res.State = ReservationStateSettled
	res.Version++
	res.UpdatedAt = now

	chargePubID, err := NewPublicID(ledgerPrefixCharge)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: generate charge record id: %v", ErrMaaSUnavailable, err)
	}
	charge := ChargeRecord{
		PublicID:        chargePubID,
		BusinessKey:     prepared.businessKey,
		RecordType:      ChargeTypeSale,
		OrganizationID:  acct.OrganizationID,
		ProjectID:       input.ProjectID,
		OperationID:     input.OperationID,
		AttemptID:       input.AttemptID,
		PriceRevisionID: input.PriceRevisionID,
		UsageSnapshot:   input.UsageSnapshot,
		PriceSnapshot:   input.PriceSnapshot,
		AmountQuota:     input.CaptureQuota,
		Currency:        acct.Currency,
		Confidence:      prepared.confidence,
		CorrectionOfID:  0,
		CreatedAt:       now,
	}
	if err := tx.Create(&charge).Error; err != nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: create charge record: %w", ErrMaaSUnavailable, err)
	}

	opPubID, err := NewPublicID(ledgerPrefixBillingOp)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
	}
	op := BillingOperation{
		PublicID:       opPubID,
		BusinessKey:    prepared.businessKey,
		OrganizationID: acct.OrganizationID,
		AccountID:      acct.ID,
		OperationID:    input.OperationID,
		Type:           BillingOpTypeCapture,
		IntentHash:     prepared.intentHash,
		ChargeRef:      charge.PublicID,
		RequestedQuota: input.CaptureQuota,
		AppliedQuota:   appliedQuota,
		UncoveredQuota: uncoveredQuota,
		Currency:       acct.Currency,
		Metadata:       input.Metadata,
		State:          billingOpState,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := tx.Create(&op).Error; err != nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
	}

	if writeLedger {
		entry := LedgerEntry{
			BillingOperationID: op.ID,
			OrganizationID:     acct.OrganizationID,
			AccountID:          acct.ID,
			EntrySeq:           entrySeq,
			AvailableDelta:     availDelta,
			ReservedDelta:      reservedDelta,
			AvailableAfter:     newAvail,
			ReservedAfter:      newReserved,
			BusinessRef:        prepared.businessKey,
			CreatedAt:          now,
		}
		if err := tx.Create(&entry).Error; err != nil {
			return nil, nil, nil, nil, fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
		}
	}

	var outboxResult *OutboxEvent
	if input.EmitOutboxEvent {
		evKey := ledgerResolveSettlementOutboxKey(prepared.businessKey, prepared.outboxEventKey)
		payload := input.OutboxPayload
		if strings.TrimSpace(payload) == "" {
			raw, marshalErr := common.Marshal(struct {
				OrganizationID     int64  `json:"organization_id"`
				OperationID        int64  `json:"operation_id"`
				BillingOperationID int64  `json:"billing_operation_id"`
				ChargeRecordID     int64  `json:"charge_record_id"`
				CapturedQuota      int64  `json:"captured_quota"`
				ReleasedQuota      int64  `json:"released_quota"`
				UncoveredQuota     int64  `json:"uncovered_quota,omitempty"`
				Currency           string `json:"currency"`
			}{
				OrganizationID:     acct.OrganizationID,
				OperationID:        input.OperationID,
				BillingOperationID: op.ID,
				ChargeRecordID:     charge.ID,
				CapturedQuota:      appliedQuota,
				ReleasedQuota:      releasedQuota,
				UncoveredQuota:     uncoveredQuota,
				Currency:           acct.Currency,
			})
			if marshalErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: marshal outbox payload: %v", ErrMaaSUnavailable, marshalErr)
			}
			payload = string(raw)
		}
		outbox := OutboxEvent{
			EventKey:      evKey,
			AggregateType: "billing_operation",
			AggregateID:   op.ID,
			EventType:     "maas.billing.settled",
			Destination:   "internal",
			Payload:       payload,
			State:         OutboxStatePending,
			Attempts:      0,
			MaxAttempts:   10,
			NextRunAt:     now,
			LeaseVersion:  1,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := tx.Create(&outbox).Error; err != nil {
			return nil, nil, nil, nil, fmt.Errorf("%w: create outbox event: %w", ErrMaaSUnavailable, err)
		}
		outboxResult = &outbox
	}

	return &res, &op, &charge, outboxResult, nil
}

// SettleReservation atomically captures CaptureQuota (bounded by ReservedQuota), releases any
// remainder back to AvailableQuota, settles associated BudgetHold rows, records an immutable
// ChargeRecord, BillingOperation, LedgerEntry, and optional OutboxEvent in one transaction.
func (s *LedgerService) SettleReservation(ctx context.Context, input SettleReservationInput) (*FundReservation, *BillingOperation, *ChargeRecord, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	prepared, err := prepareSettleReservationInput(input)
	if err != nil {
		return nil, nil, nil, err
	}

	now := s.currentUnix()
	var (
		resResult    FundReservation
		opResult     BillingOperation
		chargeResult ChargeRecord
	)
	err = db.Transaction(func(tx *gorm.DB) error {
		res, op, charge, _, txErr := s.settleReservationTx(tx, input, prepared, now)
		if txErr != nil {
			return txErr
		}
		resResult = *res
		opResult = *op
		chargeResult = *charge
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			var existing BillingOperation
			if reloadErr := db.Where("business_key = ?", prepared.businessKey).First(&existing).Error; reloadErr == nil {
				if existing.IntentHash != prepared.intentHash {
					return nil, nil, nil, ErrBillingIntentMismatch
				}
				var existingRes FundReservation
				if resErr := db.Where("operation_id = ?", existing.OperationID).First(&existingRes).Error; resErr != nil {
					return nil, nil, nil, fmt.Errorf("%w: load existing reservation: %v", ErrMaaSUnavailable, resErr)
				}
				var existingCharge ChargeRecord
				if chgErr := db.Where("business_key = ?", prepared.businessKey).First(&existingCharge).Error; chgErr != nil {
					return nil, nil, nil, fmt.Errorf("%w: load existing charge record: %v", ErrMaaSUnavailable, chgErr)
				}
				return &existingRes, &existing, &existingCharge, nil
			} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
				return nil, nil, nil, fmt.Errorf("%w: reload billing operation: %v", ErrMaaSUnavailable, reloadErr)
			}
		}
		return nil, nil, nil, err
	}
	return &resResult, &opResult, &chargeResult, nil
}

// ReleaseReservation atomically releases all reserved funds and budget holds for an operation.
func (s *LedgerService) ReleaseReservation(ctx context.Context, input ReleaseReservationInput) (*FundReservation, *BillingOperation, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, nil, err
	}

	businessKey, intentHash, err := prepareReleaseReservationInput(input)
	if err != nil {
		return nil, nil, err
	}

	now := s.currentUnix()
	var (
		resResult FundReservation
		opResult  BillingOperation
	)
	err = db.Transaction(func(tx *gorm.DB) error {
		res, op, txErr := s.releaseReservationTx(tx, input, businessKey, intentHash, now, false)
		if txErr != nil {
			return txErr
		}
		resResult = *res
		if op != nil {
			opResult = *op
		}
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			var existing BillingOperation
			if reloadErr := db.Where("business_key = ?", businessKey).First(&existing).Error; reloadErr == nil {
				if existing.IntentHash != intentHash {
					return nil, nil, ErrBillingIntentMismatch
				}
				var existingRes FundReservation
				if resErr := db.Where("operation_id = ?", existing.OperationID).First(&existingRes).Error; resErr != nil {
					return nil, nil, fmt.Errorf("%w: load existing reservation: %v", ErrMaaSUnavailable, resErr)
				}
				return &existingRes, &existing, nil
			} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
				return nil, nil, fmt.Errorf("%w: reload billing operation: %v", ErrMaaSUnavailable, reloadErr)
			}
		}
		return nil, nil, err
	}
	return &resResult, &opResult, nil
}

// releaseReservationOrExpiredTx releases an active reservation inside an existing transaction
// (following global lock order: BillingAccount -> FundReservation -> BudgetPeriod) and treats
// already-expired or already-released reservations as idempotently released without error.
func (s *LedgerService) releaseReservationOrExpiredTx(tx *gorm.DB, input ReleaseReservationInput) (*FundReservation, error) {
	businessKey, intentHash, err := prepareReleaseReservationInput(input)
	if err != nil {
		return nil, err
	}
	res, _, err := s.releaseReservationTx(tx, input, businessKey, intentHash, s.currentUnix(), true)
	return res, err
}

func prepareReleaseReservationInput(input ReleaseReservationInput) (string, string, error) {
	businessKey, err := ledgerValidateBusinessKey(input.BusinessKey)
	if err != nil {
		return "", "", err
	}
	if input.OrganizationID <= 0 || input.OperationID <= 0 {
		return "", "", fmt.Errorf("%w: organization_id and operation_id must be positive", ErrInvalidInput)
	}
	if len(input.Metadata) > ledgerMaxTextBytes {
		return "", "", fmt.Errorf("%w: metadata exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
	}
	reason := strings.TrimSpace(input.Reason)

	intentHash, err := ledgerComputeIntentHash(struct {
		OpType         string `json:"op_type"`
		OrganizationID int64  `json:"organization_id"`
		OperationID    int64  `json:"operation_id"`
		Reason         string `json:"reason"`
	}{
		OpType:         BillingOpTypeRelease,
		OrganizationID: input.OrganizationID,
		OperationID:    input.OperationID,
		Reason:         reason,
	})
	if err != nil {
		return "", "", err
	}
	return businessKey, intentHash, nil
}

func (s *LedgerService) releaseReservationTx(
	tx *gorm.DB,
	input ReleaseReservationInput,
	businessKey string,
	intentHash string,
	now int64,
	allowAlreadyExpiredOrReleased bool,
) (*FundReservation, *BillingOperation, error) {
	existing, found, err := ledgerFindBillingOpByKeyTx(tx, businessKey)
	if err != nil {
		return nil, nil, err
	}
	if found {
		if existing.IntentHash != intentHash {
			return nil, nil, ErrBillingIntentMismatch
		}
		var existingRes FundReservation
		if err := tx.Where("operation_id = ?", existing.OperationID).First(&existingRes).Error; err != nil {
			return nil, nil, fmt.Errorf("%w: load existing reservation: %v", ErrMaaSUnavailable, err)
		}
		return &existingRes, existing, nil
	}

	// Global lock order: BillingAccount -> FundReservation -> BudgetPeriod (canonical scope order).
	var acct BillingAccount
	if err := lockForUpdate(tx).Where("organization_id = ?", input.OrganizationID).First(&acct).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
	}
	monoNow, err := s.monotonicAccountNowTx(tx, &acct)
	if err != nil {
		return nil, nil, err
	}
	if monoNow > now {
		now = monoNow
	}

	var res FundReservation
	if err := lockForUpdate(tx).Where("operation_id = ?", input.OperationID).First(&res).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("%w: load fund reservation: %v", ErrMaaSUnavailable, err)
	}
	if res.AccountID != acct.ID {
		return nil, nil, ErrForbidden
	}
	switch res.State {
	case ReservationStateReserved:
		// Active reservation; proceed with release below.
	case ReservationStateExpired, ReservationStateReleased:
		if allowAlreadyExpiredOrReleased {
			return &res, nil, nil
		}
		return nil, nil, fmt.Errorf("%w: reservation is in state %s", ErrConflict, res.State)
	default:
		return nil, nil, fmt.Errorf("%w: reservation is in state %s", ErrConflict, res.State)
	}
	if acct.ReservedQuota < res.ReservedQuota {
		return nil, nil, fmt.Errorf("%w: account reserved_quota %d is less than reservation %d", ErrReconciliationRequired, acct.ReservedQuota, res.ReservedQuota)
	}

	newAvail, err := ledgerSafeAddQuota(acct.AvailableQuota, res.ReservedQuota)
	if err != nil {
		return nil, nil, err
	}
	newReserved := acct.ReservedQuota - res.ReservedQuota

	// Release all held budget holds for this operation in canonical (scope_type, scope_id, period_key) order.
	heldPeriods, err := ledgerLockHeldBudgetPeriodsTx(tx, input.OperationID)
	if err != nil {
		return nil, nil, err
	}
	for _, hp := range heldPeriods {
		hold := hp.hold
		period := hp.period
		if period.ReservedQuota < hold.HeldQuota {
			return nil, nil, fmt.Errorf("%w: budget period %d reserved_quota %d is less than hold %d", ErrReconciliationRequired, period.ID, period.ReservedQuota, hold.HeldQuota)
		}
		if err := tx.Model(&BudgetPeriod{}).
			Where("id = ?", period.ID).
			Updates(map[string]any{
				"reserved_quota": period.ReservedQuota - hold.HeldQuota,
				"version":        period.Version + 1,
				"updated_at":     now,
			}).Error; err != nil {
			return nil, nil, fmt.Errorf("%w: release budget period: %v", ErrMaaSUnavailable, err)
		}
		if err := tx.Model(&BudgetHold{}).
			Where("id = ?", hold.ID).
			Updates(map[string]any{
				"settled_quota": 0,
				"state":         BudgetHoldStateReleased,
				"updated_at":    now,
			}).Error; err != nil {
			return nil, nil, fmt.Errorf("%w: release budget hold: %v", ErrMaaSUnavailable, err)
		}
	}

	entrySeq := acct.NextEntrySeq
	if err := tx.Model(&BillingAccount{}).
		Where("id = ?", acct.ID).
		Updates(map[string]any{
			"available_quota": newAvail,
			"reserved_quota":  newReserved,
			"next_entry_seq":  entrySeq + 1,
			"version":         acct.Version + 1,
			"updated_at":      now,
		}).Error; err != nil {
		return nil, nil, fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
	}

	if err := tx.Model(&FundReservation{}).
		Where("id = ?", res.ID).
		Updates(map[string]any{
			"captured_quota": 0,
			"released_quota": res.ReservedQuota,
			"state":          ReservationStateReleased,
			"version":        res.Version + 1,
			"updated_at":     now,
		}).Error; err != nil {
		return nil, nil, fmt.Errorf("%w: update fund reservation: %v", ErrMaaSUnavailable, err)
	}
	res.CapturedQuota = 0
	res.ReleasedQuota = res.ReservedQuota
	res.State = ReservationStateReleased
	res.Version++
	res.UpdatedAt = now

	opPubID, err := NewPublicID(ledgerPrefixBillingOp)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
	}
	op := BillingOperation{
		PublicID:       opPubID,
		BusinessKey:    businessKey,
		OrganizationID: acct.OrganizationID,
		AccountID:      acct.ID,
		OperationID:    input.OperationID,
		Type:           BillingOpTypeRelease,
		IntentHash:     intentHash,
		RequestedQuota: res.ReservedQuota,
		AppliedQuota:   res.ReservedQuota,
		UncoveredQuota: 0,
		Currency:       acct.Currency,
		Metadata:       input.Metadata,
		State:          BillingOpStateApplied,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := tx.Create(&op).Error; err != nil {
		return nil, nil, fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
	}

	entry := LedgerEntry{
		BillingOperationID: op.ID,
		OrganizationID:     acct.OrganizationID,
		AccountID:          acct.ID,
		EntrySeq:           entrySeq,
		AvailableDelta:     res.ReservedQuota,
		ReservedDelta:      -res.ReservedQuota,
		AvailableAfter:     newAvail,
		ReservedAfter:      newReserved,
		BusinessRef:        businessKey,
		CreatedAt:          now,
	}
	if err := tx.Create(&entry).Error; err != nil {
		return nil, nil, fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
	}

	return &res, &op, nil
}

// ExpireStaleReservations releases expired reserved FundReservation rows (ExpiresAt > 0 && ExpiresAt <= now),
// restoring AvailableQuota, releasing associated BudgetHold rows in strict global lock order, and converging
// still-admitted maas_operations rows to failed/released. Uses an id > lastID cursor across batches so
// poison-pill rows that fail cannot starve newer expired reservations within the same tick.
func (s *LedgerService) ExpireStaleReservations(ctx context.Context, limit int) (int, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = 100
	}

	const (
		maxExpireBatchSize         = 200
		orphanAdmittedGraceSeconds = int64(3600)
	)
	batchSize := min(limit, maxExpireBatchSize)
	maxScanned := max(limit*5, 50)
	maxErrors := max(limit*2, 20)
	now := s.currentUnix()
	expiredCount := 0
	scannedCount := 0
	errorCount := 0
	var (
		lastID int64
		errs   []error
	)

	for expiredCount < limit && scannedCount < maxScanned && errorCount < maxErrors {
		if ctx != nil && ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}

		var stale []FundReservation
		if err := db.Where("state = ? AND expires_at > 0 AND expires_at <= ? AND id > ?", ReservationStateReserved, now, lastID).
			Order("id ASC").
			Limit(batchSize).
			Find(&stale).Error; err != nil {
			errs = append(errs, fmt.Errorf("%w: list expired reservations: %v", ErrMaaSUnavailable, err))
			break
		}
		if len(stale) == 0 {
			break
		}

		for _, candidate := range stale {
			lastID = candidate.ID
			if expiredCount >= limit || scannedCount >= maxScanned || errorCount >= maxErrors {
				break
			}
			if ctx != nil && ctx.Err() != nil {
				errs = append(errs, ctx.Err())
				break
			}
			scannedCount++

			// Fast read pre-check: preserve held funds for outcome_unknown / reconciliation_required
			// or in-flight submitting ops without contending on BillingAccount row locks.
			// Re-verified inside the transaction below.
			if candidate.OperationID > 0 {
				var opState Operation
				opCheckErr := db.Select("id", "execution_state", "funding_state").
					Where("id = ?", candidate.OperationID).
					First(&opState).Error
				if opCheckErr == nil && (opState.ExecutionState == ExecStateOutcomeUnknown || opState.FundingState == FundingStateReconciliationRequired) {
					continue
				}
				if opCheckErr != nil && !errors.Is(opCheckErr, gorm.ErrRecordNotFound) {
					errs = append(errs, fmt.Errorf("check operation %d state for expired reservation: %w", candidate.OperationID, opCheckErr))
					errorCount++
					continue
				}
				var attState OperationAttempt
				attCheckErr := db.Select("id", "submit_state", "provider_task_id").
					Where("operation_id = ?", candidate.OperationID).
					Order("attempt_no DESC, id DESC").
					First(&attState).Error
				if attCheckErr == nil && attState.SubmitState == AttemptSubmitSubmitting && strings.TrimSpace(attState.ProviderTaskID) == "" {
					if candidate.ExpiresAt > now-orphanAdmittedGraceSeconds {
						continue
					}
				}
				if attCheckErr != nil && !errors.Is(attCheckErr, gorm.ErrRecordNotFound) {
					errs = append(errs, fmt.Errorf("check attempt state for operation %d expired reservation: %w", candidate.OperationID, attCheckErr))
					errorCount++
					continue
				}
			}

			var acctRef struct {
				OrganizationID int64 `gorm:"column:organization_id"`
			}
			if err := db.Table(BillingAccount{}.TableName()).
				Select("organization_id").
				Where("id = ?", candidate.AccountID).
				Scan(&acctRef).Error; err != nil {
				errs = append(errs, fmt.Errorf("load account %d for expired reservation %d: %w", candidate.AccountID, candidate.OperationID, err))
				errorCount++
				continue
			}
			if acctRef.OrganizationID <= 0 {
				errs = append(errs, fmt.Errorf("missing account %d for expired reservation %d: %w", candidate.AccountID, candidate.OperationID, ErrReconciliationRequired))
				errorCount++
				continue
			}

			businessKey := fmt.Sprintf("expire:res:%d", candidate.OperationID)
			intentHash, hashErr := ledgerComputeIntentHash(struct {
				OpType         string `json:"op_type"`
				OrganizationID int64  `json:"organization_id"`
				OperationID    int64  `json:"operation_id"`
				Reason         string `json:"reason"`
			}{
				OpType:         BillingOpTypeRelease,
				OrganizationID: acctRef.OrganizationID,
				OperationID:    candidate.OperationID,
				Reason:         "reservation_expired",
			})
			if hashErr != nil {
				errs = append(errs, hashErr)
				errorCount++
				continue
			}

			var (
				expired           bool
				convergedOpOrgID  int64
				convergedOpProjID int64
				convergedOpPubID  string
			)
			txErr := db.Transaction(func(tx *gorm.DB) error {
				// Global lock order: BillingAccount -> FundReservation -> BudgetPeriod -> Operation -> OperationAttempt.
				var acct BillingAccount
				if err := lockForUpdate(tx).Where("organization_id = ?", acctRef.OrganizationID).First(&acct).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return ErrNotFound
					}
					return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
				}
				now, err := s.monotonicAccountNowTx(tx, &acct)
				if err != nil {
					return err
				}

				var res FundReservation
				if err := lockForUpdate(tx).Where("operation_id = ?", candidate.OperationID).First(&res).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return nil
					}
					return fmt.Errorf("%w: load fund reservation: %v", ErrMaaSUnavailable, err)
				}
				if res.AccountID != acct.ID {
					return ErrForbidden
				}
				if res.State != ReservationStateReserved || res.ExpiresAt <= 0 || res.ExpiresAt > now {
					return nil
				}
				if acct.ReservedQuota < res.ReservedQuota {
					return fmt.Errorf("%w: account reserved_quota %d is less than reservation %d", ErrReconciliationRequired, acct.ReservedQuota, res.ReservedQuota)
				}

				newAvail, err := ledgerSafeAddQuota(acct.AvailableQuota, res.ReservedQuota)
				if err != nil {
					return err
				}
				newReserved := acct.ReservedQuota - res.ReservedQuota

				heldPeriods, err := ledgerLockHeldBudgetPeriodsTx(tx, res.OperationID)
				if err != nil {
					return err
				}

				var (
					lockedOp Operation
					hasOp    bool
				)
				if res.OperationID > 0 {
					opErr := lockForUpdate(tx).
						Select("id", "public_id", "organization_id", "project_id", "execution_state", "funding_state", "version").
						Where("id = ?", res.OperationID).
						First(&lockedOp).Error
					if opErr != nil && !errors.Is(opErr, gorm.ErrRecordNotFound) {
						return fmt.Errorf("%w: lock operation %d for reservation expiry: %v", ErrMaaSUnavailable, res.OperationID, opErr)
					}
					if opErr == nil {
						hasOp = true
						// Never silently release funds while an operation is in outcome_unknown,
						// reconciliation_required, or has an in-flight submitting attempt without
						// a recorded provider_task_id; operator reconciliation owns these funds.
						if lockedOp.ExecutionState == ExecStateOutcomeUnknown || lockedOp.FundingState == FundingStateReconciliationRequired {
							return nil
						}
						var latestAtt OperationAttempt
						attErr := lockForUpdate(tx).
							Select("id", "submit_state", "provider_task_id").
							Where("operation_id = ?", lockedOp.ID).
							Order("attempt_no DESC, id DESC").
							First(&latestAtt).Error
						if attErr != nil && !errors.Is(attErr, gorm.ErrRecordNotFound) {
							return fmt.Errorf("%w: lock latest attempt for op %d reservation expiry: %v", ErrMaaSUnavailable, lockedOp.ID, attErr)
						}
						if attErr == nil && latestAtt.SubmitState == AttemptSubmitSubmitting && strings.TrimSpace(latestAtt.ProviderTaskID) == "" {
							// Keep funds held; after the grace window, escalate to outcome_unknown
							// so operators reconcile without unlocking a blind retry.
							if res.ExpiresAt <= now-orphanAdmittedGraceSeconds {
								if _, escErr := convergeExpiredOrphanOperationTx(tx, &lockedOp, now); escErr != nil {
									return escErr
								}
							}
							return nil
						}
					}
				}

				for _, hp := range heldPeriods {
					hold := hp.hold
					period := hp.period
					if period.ReservedQuota < hold.HeldQuota {
						return fmt.Errorf("%w: budget period %d reserved_quota %d is less than hold %d", ErrReconciliationRequired, period.ID, period.ReservedQuota, hold.HeldQuota)
					}
					if err := tx.Model(&BudgetPeriod{}).
						Where("id = ?", period.ID).
						Updates(map[string]any{
							"reserved_quota": period.ReservedQuota - hold.HeldQuota,
							"version":        period.Version + 1,
							"updated_at":     now,
						}).Error; err != nil {
						return fmt.Errorf("%w: release budget period: %v", ErrMaaSUnavailable, err)
					}
					if err := tx.Model(&BudgetHold{}).
						Where("id = ?", hold.ID).
						Updates(map[string]any{
							"settled_quota": 0,
							"state":         BudgetHoldStateReleased,
							"updated_at":    now,
						}).Error; err != nil {
						return fmt.Errorf("%w: release budget hold: %v", ErrMaaSUnavailable, err)
					}
				}

				entrySeq := acct.NextEntrySeq
				if err := tx.Model(&BillingAccount{}).
					Where("id = ?", acct.ID).
					Updates(map[string]any{
						"available_quota": newAvail,
						"reserved_quota":  newReserved,
						"next_entry_seq":  entrySeq + 1,
						"version":         acct.Version + 1,
						"updated_at":      now,
					}).Error; err != nil {
					return fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
				}

				if err := tx.Model(&FundReservation{}).
					Where("id = ?", res.ID).
					Updates(map[string]any{
						"captured_quota": 0,
						"released_quota": res.ReservedQuota,
						"state":          ReservationStateExpired,
						"version":        res.Version + 1,
						"updated_at":     now,
					}).Error; err != nil {
					return fmt.Errorf("%w: expire fund reservation: %v", ErrMaaSUnavailable, err)
				}

				// Only auto-fail truly orphaned operations (>1h past reservation expiry)
				// so slow in-flight requests whose reservation recently expired can still late-settle
				// via SettleLanguageOperation + settleReservationTx(ReservationStateExpired).
				if hasOp && lockedOp.FundingState != FundingStateReconciliationRequired && res.ExpiresAt > 0 && res.ExpiresAt <= now-orphanAdmittedGraceSeconds {
					opConverged, convOpErr := convergeExpiredOrphanOperationTx(tx, &lockedOp, now)
					if convOpErr != nil {
						return convOpErr
					}
					if opConverged {
						convergedOpOrgID = lockedOp.OrganizationID
						convergedOpProjID = lockedOp.ProjectID
						convergedOpPubID = lockedOp.PublicID
					}
				}

				opPubID, err := NewPublicID(ledgerPrefixBillingOp)
				if err != nil {
					return fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
				}
				op := BillingOperation{
					PublicID:       opPubID,
					BusinessKey:    businessKey,
					OrganizationID: acct.OrganizationID,
					AccountID:      acct.ID,
					OperationID:    res.OperationID,
					Type:           BillingOpTypeRelease,
					IntentHash:     intentHash,
					RequestedQuota: res.ReservedQuota,
					AppliedQuota:   res.ReservedQuota,
					UncoveredQuota: 0,
					Currency:       acct.Currency,
					State:          BillingOpStateApplied,
					CreatedAt:      now,
					UpdatedAt:      now,
				}
				if err := tx.Create(&op).Error; err != nil {
					return fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
				}

				entry := LedgerEntry{
					BillingOperationID: op.ID,
					OrganizationID:     acct.OrganizationID,
					AccountID:          acct.ID,
					EntrySeq:           entrySeq,
					AvailableDelta:     res.ReservedQuota,
					ReservedDelta:      -res.ReservedQuota,
					AvailableAfter:     newAvail,
					ReservedAfter:      newReserved,
					BusinessRef:        businessKey,
					CreatedAt:          now,
				}
				if err := tx.Create(&entry).Error; err != nil {
					return fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
				}

				expired = true
				return nil
			})
			if txErr != nil {
				errs = append(errs, fmt.Errorf("expire reservation op %d: %w", candidate.OperationID, txErr))
				errorCount++
				continue
			}
			if expired {
				expiredCount++
				if convergedOpPubID != "" {
					InvalidateJobStatusCache(ctx, convergedOpOrgID, convergedOpProjID, convergedOpPubID)
				}
			}
		}

		if len(stale) < batchSize {
			break
		}
	}

	// Second bounded sweep: converge orphaned operations whose reservations already
	// transitioned to expired in an earlier tick and are now past the 1h late-settle grace window.
	orphanCutoff := now - orphanAdmittedGraceSeconds
	if orphanCutoff > 0 && (ctx == nil || ctx.Err() == nil) {
		resTable := FundReservation{}.TableName()
		opTable := Operation{}.TableName()
		attTable := OperationAttempt{}.TableName()
		var (
			orphanLastID    int64
			orphanConverged int
			orphanScanned   int
			orphanErrors    int
		)
		orphanExecPredicate := "(" + opTable + ".execution_state IN ? OR (" + opTable + ".execution_state = ? AND EXISTS (" +
			"SELECT 1 FROM " + attTable + " a WHERE a.operation_id = " + opTable + ".id AND a.submit_state IN ? AND a.provider_task_id = '' AND NOT EXISTS (" +
			"SELECT 1 FROM " + attTable + " a2 WHERE a2.operation_id = " + opTable + ".id AND (a2.attempt_no > a.attempt_no OR (a2.attempt_no = a.attempt_no AND a2.id > a.id))" +
			"))))"
		for orphanConverged < limit && orphanScanned < maxScanned && orphanErrors < maxErrors {
			if ctx != nil && ctx.Err() != nil {
				errs = append(errs, ctx.Err())
				break
			}
			var candidates []struct {
				ReservationID int64 `gorm:"column:reservation_id"`
				OperationID   int64 `gorm:"column:operation_id"`
			}
			if qErr := db.Table(resTable).
				Select(resTable+".id AS reservation_id, "+resTable+".operation_id AS operation_id").
				Joins("JOIN "+opTable+" ON "+opTable+".id = "+resTable+".operation_id").
				Where(
					resTable+".state = ? AND "+resTable+".expires_at > 0 AND "+resTable+".expires_at <= ? AND "+resTable+".id > ? AND "+opTable+".funding_state <> ? AND "+orphanExecPredicate,
					ReservationStateExpired,
					orphanCutoff,
					orphanLastID,
					FundingStateReconciliationRequired,
					[]string{ExecStateAdmitted, ExecStateDispatching},
					ExecStateCancelRequested,
					[]string{AttemptSubmitPending, AttemptSubmitSubmitting},
				).
				Order(resTable + ".id ASC").
				Limit(batchSize).
				Scan(&candidates).Error; qErr != nil {
				errs = append(errs, fmt.Errorf("%w: list orphan expired operations: %v", ErrMaaSUnavailable, qErr))
				break
			}
			if len(candidates) == 0 {
				break
			}

			for _, cand := range candidates {
				orphanLastID = cand.ReservationID
				if orphanConverged >= limit || orphanScanned >= maxScanned || orphanErrors >= maxErrors {
					break
				}
				if ctx != nil && ctx.Err() != nil {
					errs = append(errs, ctx.Err())
					break
				}
				orphanScanned++

				var (
					converged  bool
					opOrgID    int64
					opProjID   int64
					opPublicID string
				)
				convErr := db.Transaction(func(tx *gorm.DB) error {
					// Global lock order: FundReservation -> Operation -> OperationAttempt.
					var res FundReservation
					if err := lockForUpdate(tx).Where("id = ?", cand.ReservationID).First(&res).Error; err != nil {
						if errors.Is(err, gorm.ErrRecordNotFound) {
							return nil
						}
						return fmt.Errorf("%w: lock expired reservation %d: %v", ErrMaaSUnavailable, cand.ReservationID, err)
					}
					if res.State != ReservationStateExpired || res.OperationID <= 0 || res.ExpiresAt <= 0 || res.ExpiresAt > now-orphanAdmittedGraceSeconds {
						return nil
					}

					var op Operation
					if err := lockForUpdate(tx).
						Select("id", "public_id", "organization_id", "project_id", "execution_state", "funding_state", "version").
						Where("id = ?", res.OperationID).
						First(&op).Error; err != nil {
						if errors.Is(err, gorm.ErrRecordNotFound) {
							return nil
						}
						return fmt.Errorf("%w: lock orphan operation %d: %v", ErrMaaSUnavailable, res.OperationID, err)
					}
					if op.FundingState == FundingStateReconciliationRequired {
						return nil
					}

					opConverged, convOpErr := convergeExpiredOrphanOperationTx(tx, &op, now)
					if convOpErr != nil {
						return convOpErr
					}
					if opConverged {
						converged = true
						opOrgID = op.OrganizationID
						opProjID = op.ProjectID
						opPublicID = op.PublicID
					}
					return nil
				})
				if convErr != nil {
					errs = append(errs, fmt.Errorf("converge orphan op %d: %w", cand.OperationID, convErr))
					orphanErrors++
					continue
				}
				if converged {
					orphanConverged++
					if opPublicID != "" {
						InvalidateJobStatusCache(ctx, opOrgID, opProjID, opPublicID)
					}
				}
			}

			if len(candidates) < batchSize {
				break
			}
		}
	}

	return expiredCount, errors.Join(errs...)
}

// convergeExpiredOrphanOperationTx converges an orphaned operation past the 1h reservation-expiry grace
// window to ExecStateFailed / FundingStateReleased — except when the latest attempt is still
// `submitting` without a provider_task_id, which may already have issued a billable upstream RPC
// and must escalate to ExecStateOutcomeUnknown / FundingStateReconciliationRequired instead.
// Global lock order: Operation is already locked by caller; any OperationAttempt lock is acquired
// strictly after Operation.
func convergeExpiredOrphanOperationTx(tx *gorm.DB, op *Operation, now int64) (bool, error) {
	if op == nil || op.FundingState == FundingStateReconciliationRequired {
		return false, nil
	}

	var latestAttempt *OperationAttempt
	switch op.ExecutionState {
	case ExecStateAdmitted, ExecStateDispatching:
		var att OperationAttempt
		attErr := lockForUpdate(tx).
			Select("id", "submit_state", "provider_task_id", "lease_version").
			Where("operation_id = ?", op.ID).
			Order("attempt_no DESC, id DESC").
			First(&att).Error
		if attErr != nil && !errors.Is(attErr, gorm.ErrRecordNotFound) {
			return false, fmt.Errorf("%w: lock latest attempt for orphan op %d: %v", ErrMaaSUnavailable, op.ID, attErr)
		}
		if attErr == nil && (att.SubmitState == AttemptSubmitPending || att.SubmitState == AttemptSubmitSubmitting) && strings.TrimSpace(att.ProviderTaskID) == "" {
			latestAttempt = &att
		}
	case ExecStateCancelRequested:
		var att OperationAttempt
		attErr := lockForUpdate(tx).
			Select("id", "submit_state", "provider_task_id", "lease_version").
			Where("operation_id = ?", op.ID).
			Order("attempt_no DESC, id DESC").
			First(&att).Error
		if attErr != nil {
			if errors.Is(attErr, gorm.ErrRecordNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("%w: lock latest attempt for cancel_requested op %d: %v", ErrMaaSUnavailable, op.ID, attErr)
		}
		if (att.SubmitState != AttemptSubmitPending && att.SubmitState != AttemptSubmitSubmitting) || strings.TrimSpace(att.ProviderTaskID) != "" {
			return false, nil
		}
		latestAttempt = &att
	default:
		return false, nil
	}

	// Never mark an in-flight submitting attempt failed/released (that unlocks RetryJob
	// and risks double-charging an already-sent upstream RPC).
	if latestAttempt != nil && latestAttempt.SubmitState == AttemptSubmitSubmitting {
		upd := tx.Model(&Operation{}).
			Where("id = ? AND execution_state = ? AND version = ?", op.ID, op.ExecutionState, op.Version).
			Updates(map[string]any{
				"execution_state": ExecStateOutcomeUnknown,
				"funding_state":   FundingStateReconciliationRequired,
				"error_code":      "submitting_expired",
				"version":         op.Version + 1,
				"updated_at":      now,
			})
		if upd.Error != nil {
			return false, fmt.Errorf("%w: escalate submitting orphan operation %d: %v", ErrMaaSUnavailable, op.ID, upd.Error)
		}
		if upd.RowsAffected == 0 {
			return false, nil
		}
		if attUpdErr := tx.Model(&OperationAttempt{}).
			Where("id = ? AND lease_version = ?", latestAttempt.ID, latestAttempt.LeaseVersion).
			Updates(map[string]any{
				"submit_state":  AttemptSubmitUnknown,
				"next_run_at":   int64(0),
				"lease_version": latestAttempt.LeaseVersion + 1,
				"updated_at":    now,
			}).Error; attUpdErr != nil {
			return false, fmt.Errorf("%w: mark submitting attempt %d unknown for orphan operation %d: %v", ErrMaaSUnavailable, latestAttempt.ID, op.ID, attUpdErr)
		}
		return true, nil
	}

	upd := tx.Model(&Operation{}).
		Where("id = ? AND execution_state = ? AND version = ?", op.ID, op.ExecutionState, op.Version).
		Updates(map[string]any{
			"execution_state": ExecStateFailed,
			"funding_state":   FundingStateReleased,
			"error_code":      "reservation_expired",
			"version":         op.Version + 1,
			"updated_at":      now,
		})
	if upd.Error != nil {
		return false, fmt.Errorf("%w: converge orphan operation %d: %v", ErrMaaSUnavailable, op.ID, upd.Error)
	}
	if upd.RowsAffected == 0 {
		return false, nil
	}

	if latestAttempt != nil {
		if attUpdErr := tx.Model(&OperationAttempt{}).
			Where("id = ? AND lease_version = ?", latestAttempt.ID, latestAttempt.LeaseVersion).
			Updates(map[string]any{
				"submit_state":  AttemptSubmitFailed,
				"next_run_at":   int64(0),
				"lease_version": latestAttempt.LeaseVersion + 1,
				"updated_at":    now,
			}).Error; attUpdErr != nil {
			return false, fmt.Errorf("%w: fail attempt %d for orphan operation %d: %v", ErrMaaSUnavailable, latestAttempt.ID, op.ID, attUpdErr)
		}
	}
	return true, nil
}

// RefundCharge idempotently credits a settled charge refund back to AvailableQuota.
func (s *LedgerService) RefundCharge(ctx context.Context, input RefundChargeInput) (*BillingOperation, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}

	businessKey, err := ledgerValidateBusinessKey(input.BusinessKey)
	if err != nil {
		return nil, err
	}
	if input.OrganizationID <= 0 {
		return nil, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}
	if input.OperationID < 0 {
		return nil, fmt.Errorf("%w: operation_id must be non-negative", ErrInvalidInput)
	}
	if input.AmountQuota <= 0 || input.AmountQuota > int64(common.MaxWalletQuota) {
		return nil, fmt.Errorf("%w: amount_quota must be between 1 and %d", ErrInvalidInput, int64(common.MaxWalletQuota))
	}
	if len(input.Metadata) > ledgerMaxTextBytes {
		return nil, fmt.Errorf("%w: metadata exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
	}
	chargeRef := strings.TrimSpace(input.ChargeRef)
	if len(chargeRef) > ledgerMaxChargeRefLen {
		return nil, fmt.Errorf("%w: charge_ref exceeds %d characters", ErrInvalidInput, ledgerMaxChargeRefLen)
	}

	intentHash, err := ledgerComputeIntentHash(struct {
		OpType         string `json:"op_type"`
		OrganizationID int64  `json:"organization_id"`
		OperationID    int64  `json:"operation_id"`
		ChargeRef      string `json:"charge_ref"`
		AmountQuota    int64  `json:"amount_quota"`
	}{
		OpType:         BillingOpTypeRefund,
		OrganizationID: input.OrganizationID,
		OperationID:    input.OperationID,
		ChargeRef:      chargeRef,
		AmountQuota:    input.AmountQuota,
	})
	if err != nil {
		return nil, err
	}

	var result BillingOperation
	err = db.Transaction(func(tx *gorm.DB) error {
		existing, found, err := ledgerFindBillingOpByKeyTx(tx, businessKey)
		if err != nil {
			return err
		}
		if found {
			if existing.IntentHash != intentHash {
				return ErrBillingIntentMismatch
			}
			result = *existing
			return nil
		}

		// Global lock order: BillingAccount -> FundReservation -> BudgetHold -> BudgetPeriod (canonical scope order).
		var acct BillingAccount
		if err := lockForUpdate(tx).Where("organization_id = ?", input.OrganizationID).First(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
		}
		now, err := s.monotonicAccountNowTx(tx, &acct)
		if err != nil {
			return err
		}

		targetOpID := input.OperationID
		var (
			refCharge    ChargeRecord
			hasRefCharge bool
		)
		if chargeRef != "" {
			refErr := tx.Select("id", "public_id", "organization_id", "operation_id", "record_type", "amount_quota").
				Where("public_id = ?", chargeRef).
				First(&refCharge).Error
			if refErr != nil && !errors.Is(refErr, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: load charge record %s: %v", ErrMaaSUnavailable, chargeRef, refErr)
			}
			if refErr == nil {
				if refCharge.OrganizationID != acct.OrganizationID {
					return ErrForbidden
				}
				if refCharge.RecordType != ChargeTypeSale {
					return fmt.Errorf("%w: charge_ref %s is not a sale charge", ErrInvalidInput, chargeRef)
				}
				if targetOpID > 0 && refCharge.OperationID != targetOpID {
					return fmt.Errorf("%w: charge_ref %s does not belong to operation %d", ErrInvalidInput, chargeRef, targetOpID)
				}
				if targetOpID == 0 && refCharge.OperationID > 0 {
					targetOpID = refCharge.OperationID
				}
				hasRefCharge = true
			} else if strings.HasPrefix(chargeRef, ledgerPrefixCharge) {
				return fmt.Errorf("%w: settled sale charge %s not found", ErrInvalidInput, chargeRef)
			}
		}
		if targetOpID == 0 && !hasRefCharge {
			return fmt.Errorf("%w: refund requires operation_id or existing sale charge_ref", ErrInvalidInput)
		}

		if targetOpID > 0 {
			var (
				res       FundReservation
				resLoaded bool
			)
			resErr := lockForUpdate(tx).Where("operation_id = ?", targetOpID).First(&res).Error
			if resErr != nil && !errors.Is(resErr, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: load fund reservation: %v", ErrMaaSUnavailable, resErr)
			}
			if resErr == nil {
				if res.AccountID != acct.ID {
					return ErrForbidden
				}
				if res.State != ReservationStateSettled {
					return fmt.Errorf("%w: reservation for operation %d is in state %s", ErrConflict, targetOpID, res.State)
				}
				resLoaded = true
			}

			var saleAgg struct {
				TotalSaleQuota int64 `gorm:"column:total_sale_quota"`
			}
			if err := tx.Table(ChargeRecord{}.TableName()).
				Select("COALESCE(SUM(amount_quota), 0) AS total_sale_quota").
				Where("organization_id = ? AND operation_id = ? AND record_type = ?", acct.OrganizationID, targetOpID, ChargeTypeSale).
				Scan(&saleAgg).Error; err != nil {
				return fmt.Errorf("%w: aggregate settled sale charges: %v", ErrMaaSUnavailable, err)
			}
			saleCeiling := saleAgg.TotalSaleQuota
			if resLoaded && res.CapturedQuota >= 0 && res.CapturedQuota < saleCeiling {
				saleCeiling = res.CapturedQuota
			}
			if saleCeiling <= 0 {
				return fmt.Errorf("%w: operation %d has no settled sale charge to refund", ErrConflict, targetOpID)
			}

			var priorRefundAgg struct {
				AlreadyRefundedQuota int64 `gorm:"column:already_refunded_quota"`
			}
			if err := tx.Table(BillingOperation{}.TableName()).
				Select("COALESCE(SUM(applied_quota), 0) AS already_refunded_quota").
				Where("organization_id = ? AND operation_id = ? AND type = ? AND state = ?", acct.OrganizationID, targetOpID, BillingOpTypeRefund, BillingOpStateApplied).
				Scan(&priorRefundAgg).Error; err != nil {
				return fmt.Errorf("%w: aggregate prior refunds: %v", ErrMaaSUnavailable, err)
			}
			nextRefunded, addErr := ledgerSafeAddInt64(priorRefundAgg.AlreadyRefundedQuota, input.AmountQuota)
			if addErr != nil || nextRefunded > saleCeiling {
				return fmt.Errorf("%w: cumulative refund %d exceeds settled sale charge %d for operation %d", ErrConflict, nextRefunded, saleCeiling, targetOpID)
			}

			if hasRefCharge {
				var refPriorAgg struct {
					AlreadyRefundedQuota int64 `gorm:"column:already_refunded_quota"`
				}
				if err := tx.Table(BillingOperation{}.TableName()).
					Select("COALESCE(SUM(applied_quota), 0) AS already_refunded_quota").
					Where("organization_id = ? AND charge_ref = ? AND type = ? AND state = ?", acct.OrganizationID, chargeRef, BillingOpTypeRefund, BillingOpStateApplied).
					Scan(&refPriorAgg).Error; err != nil {
					return fmt.Errorf("%w: aggregate prior charge refunds: %v", ErrMaaSUnavailable, err)
				}
				refCeiling := min(refCharge.AmountQuota, saleCeiling)
				nextRefRefunded, refAddErr := ledgerSafeAddInt64(refPriorAgg.AlreadyRefundedQuota, input.AmountQuota)
				if refAddErr != nil || nextRefRefunded > refCeiling {
					return fmt.Errorf("%w: cumulative refund %d exceeds settled charge %s quota %d", ErrConflict, nextRefRefunded, chargeRef, refCeiling)
				}
			}

			// Lock settled BudgetHold and BudgetPeriod rows in canonical (scope_type, scope_id, period_key) order
			// and decrement SettledQuota / SpentQuota (floored at 0) so refunds release budget caps.
			settledPeriods, err := ledgerLockBudgetPeriodsByStateTx(tx, targetOpID, BudgetHoldStateSettled)
			if err != nil {
				return err
			}
			for _, hp := range settledPeriods {
				hold := hp.hold
				period := hp.period
				newHoldSettled := max(hold.SettledQuota-input.AmountQuota, 0)
				newPeriodSpent := max(period.SpentQuota-input.AmountQuota, 0)
				if err := tx.Model(&BudgetPeriod{}).
					Where("id = ?", period.ID).
					Updates(map[string]any{
						"spent_quota": newPeriodSpent,
						"version":     period.Version + 1,
						"updated_at":  now,
					}).Error; err != nil {
					return fmt.Errorf("%w: decrement budget period spent_quota: %v", ErrMaaSUnavailable, err)
				}
				if err := tx.Model(&BudgetHold{}).
					Where("id = ?", hold.ID).
					Updates(map[string]any{
						"settled_quota": newHoldSettled,
						"updated_at":    now,
					}).Error; err != nil {
					return fmt.Errorf("%w: decrement budget hold settled_quota: %v", ErrMaaSUnavailable, err)
				}
			}
		} else if hasRefCharge {
			var refPriorAgg struct {
				AlreadyRefundedQuota int64 `gorm:"column:already_refunded_quota"`
			}
			if err := tx.Table(BillingOperation{}.TableName()).
				Select("COALESCE(SUM(applied_quota), 0) AS already_refunded_quota").
				Where("organization_id = ? AND charge_ref = ? AND type = ? AND state = ?", acct.OrganizationID, chargeRef, BillingOpTypeRefund, BillingOpStateApplied).
				Scan(&refPriorAgg).Error; err != nil {
				return fmt.Errorf("%w: aggregate prior charge refunds: %v", ErrMaaSUnavailable, err)
			}
			nextRefRefunded, refAddErr := ledgerSafeAddInt64(refPriorAgg.AlreadyRefundedQuota, input.AmountQuota)
			if refAddErr != nil || nextRefRefunded > refCharge.AmountQuota {
				return fmt.Errorf("%w: cumulative refund %d exceeds settled charge %s quota %d", ErrConflict, nextRefRefunded, chargeRef, refCharge.AmountQuota)
			}
		}

		newAvail, err := ledgerSafeAddQuota(acct.AvailableQuota, input.AmountQuota)
		if err != nil {
			return err
		}
		if _, err := ledgerSafeAddQuota(newAvail, acct.ReservedQuota); err != nil {
			return err
		}

		entrySeq := acct.NextEntrySeq
		if err := tx.Model(&BillingAccount{}).
			Where("id = ?", acct.ID).
			Updates(map[string]any{
				"available_quota": newAvail,
				"next_entry_seq":  entrySeq + 1,
				"version":         acct.Version + 1,
				"updated_at":      now,
			}).Error; err != nil {
			return fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
		}

		opPubID, err := NewPublicID(ledgerPrefixBillingOp)
		if err != nil {
			return fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
		}
		op := BillingOperation{
			PublicID:       opPubID,
			BusinessKey:    businessKey,
			OrganizationID: acct.OrganizationID,
			AccountID:      acct.ID,
			OperationID:    targetOpID,
			Type:           BillingOpTypeRefund,
			IntentHash:     intentHash,
			ChargeRef:      chargeRef,
			RequestedQuota: input.AmountQuota,
			AppliedQuota:   input.AmountQuota,
			UncoveredQuota: 0,
			Currency:       acct.Currency,
			Metadata:       input.Metadata,
			State:          BillingOpStateApplied,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := tx.Create(&op).Error; err != nil {
			return fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
		}

		entry := LedgerEntry{
			BillingOperationID: op.ID,
			OrganizationID:     acct.OrganizationID,
			AccountID:          acct.ID,
			EntrySeq:           entrySeq,
			AvailableDelta:     input.AmountQuota,
			ReservedDelta:      0,
			AvailableAfter:     newAvail,
			ReservedAfter:      acct.ReservedQuota,
			BusinessRef:        businessKey,
			CreatedAt:          now,
		}
		if err := tx.Create(&entry).Error; err != nil {
			return fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
		}

		result = op
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			var existing BillingOperation
			if reloadErr := db.Where("business_key = ?", businessKey).First(&existing).Error; reloadErr == nil {
				if existing.IntentHash != intentHash {
					return nil, ErrBillingIntentMismatch
				}
				return &existing, nil
			} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
				return nil, fmt.Errorf("%w: reload billing operation: %v", ErrMaaSUnavailable, reloadErr)
			}
		}
		return nil, err
	}
	return &result, nil
}

// FreezeAccountForDispute immediately freezes an organization's billing account
// on a payment dispute while preserving an existing drift freeze reason.
func (s *LedgerService) FreezeAccountForDispute(ctx context.Context, orgID int64, freezeReason string) error {
	if orgID <= 0 {
		return nil
	}
	db, err := s.requireDB(ctx)
	if err != nil {
		return err
	}
	reason := ledgerTruncateBytes(strings.TrimSpace(freezeReason), ledgerMaxFreezeReason)
	if reason == "" {
		reason = ledgerFreezeReasonReversal
	}
	for attempt := range 2 {
		err = db.Transaction(func(tx *gorm.DB) error {
			var acct BillingAccount
			txErr := lockForUpdate(tx).Where("organization_id = ?", orgID).First(&acct).Error
			if errors.Is(txErr, gorm.ErrRecordNotFound) {
				created, ensureErr := s.ensureAccountTx(tx, orgID, s.currentUnix())
				if ensureErr != nil {
					return ensureErr
				}
				acct = *created
			} else if txErr != nil {
				return fmt.Errorf("%w: load billing account for dispute freeze: %v", ErrMaaSUnavailable, txErr)
			}
			targetReason := reason
			if acct.FreezeReason == ledgerFreezeReasonDrift {
				targetReason = ledgerFreezeReasonDrift
			}
			if acct.Status == BillingAccountStatusFrozen && acct.FreezeReason == targetReason {
				return nil
			}
			now, nowErr := s.monotonicAccountNowTx(tx, &acct)
			if nowErr != nil {
				return nowErr
			}
			if updErr := tx.Model(&BillingAccount{}).
				Where("id = ?", acct.ID).
				Updates(map[string]any{
					"status":        BillingAccountStatusFrozen,
					"freeze_reason": targetReason,
					"version":       acct.Version + 1,
					"updated_at":    now,
				}).Error; updErr != nil {
				return fmt.Errorf("%w: freeze billing account for dispute: %v", ErrMaaSUnavailable, updErr)
			}
			return nil
		})
		if err == nil {
			return nil
		}
		if attempt == 0 && (isRetryableDeadlockError(err) || isUniqueConstraintError(err)) {
			continue
		}
		return err
	}
	return err
}

// ApplyPaymentReversal handles a payment refund, chargeback, or dispute by debiting at most
// AvailableQuota (never producing a negative balance), recording any UncoveredQuota, freezing
// the account when UncoveredQuota > 0 or FreezeAccount is set, and appending a LedgerEntry
// when AppliedQuota > 0.
func (s *LedgerService) ApplyPaymentReversal(ctx context.Context, input PaymentReversalInput) (*BillingOperation, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}

	businessKey, err := ledgerValidateBusinessKey(input.BusinessKey)
	if err != nil {
		return nil, err
	}
	if input.OrganizationID <= 0 {
		return nil, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}
	if input.RequestedQuota <= 0 || input.RequestedQuota > int64(common.MaxWalletQuota) {
		return nil, fmt.Errorf("%w: requested_quota must be between 1 and %d", ErrInvalidInput, int64(common.MaxWalletQuota))
	}
	if input.CumulativeCeilingQuota < 0 || input.CumulativeCeilingQuota > int64(common.MaxWalletQuota) {
		return nil, fmt.Errorf("%w: cumulative_ceiling_quota must be between 0 and %d", ErrInvalidInput, int64(common.MaxWalletQuota))
	}
	if len(input.Metadata) > ledgerMaxTextBytes || len(input.Payload) > ledgerMaxTextBytes {
		return nil, fmt.Errorf("%w: metadata or payload exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
	}
	provider, providerEventID, providerOrderID, err := ledgerValidatePaymentInbox(input.Provider, input.ProviderEventID, input.ProviderOrderID)
	if err != nil {
		return nil, err
	}

	opType := strings.TrimSpace(input.Type)
	if opType == "" {
		opType = BillingOpTypeChargeback
	}
	switch opType {
	case BillingOpTypeChargeback, BillingOpTypeAdjustment:
	default:
		return nil, fmt.Errorf("%w: invalid payment reversal type %q", ErrInvalidInput, opType)
	}

	freezeReason := strings.TrimSpace(input.FreezeReason)
	if len(freezeReason) > ledgerMaxFreezeReason {
		return nil, fmt.Errorf("%w: freeze_reason exceeds %d characters", ErrInvalidInput, ledgerMaxFreezeReason)
	}
	rawCurrency := strings.TrimSpace(input.Currency)
	currencyInput := strings.ToUpper(rawCurrency)
	if len(currencyInput) > ledgerMaxCurrencyLen {
		return nil, fmt.Errorf("%w: currency exceeds %d characters", ErrInvalidInput, ledgerMaxCurrencyLen)
	}
	chargeRef := strings.TrimSpace(input.ChargeRef)
	if len(chargeRef) > ledgerMaxChargeRefLen {
		return nil, fmt.Errorf("%w: charge_ref exceeds %d characters", ErrInvalidInput, ledgerMaxChargeRefLen)
	}
	sourceAmount := strings.TrimSpace(input.SourceAmount)
	if len(sourceAmount) > ledgerMaxSourceAmount {
		return nil, fmt.Errorf("%w: source_amount exceeds %d characters", ErrInvalidInput, ledgerMaxSourceAmount)
	}
	eventType := strings.TrimSpace(input.EventType)
	if eventType == "" && provider != "" {
		eventType = opType
	}
	if len(eventType) > ledgerMaxEventTypeLen {
		return nil, fmt.Errorf("%w: event_type exceeds %d characters", ErrInvalidInput, ledgerMaxEventTypeLen)
	}

	intentHash, err := ledgerComputeIntentHash(struct {
		OpType                 string `json:"op_type"`
		OrganizationID         int64  `json:"organization_id"`
		RequestedQuota         int64  `json:"requested_quota"`
		CumulativeCeilingQuota int64  `json:"cumulative_ceiling_quota,omitempty"`
		ChargeRef              string `json:"charge_ref"`
		FreezeAccount          bool   `json:"freeze_account"`
		FreezeReason           string `json:"freeze_reason"`
		Provider               string `json:"provider"`
		ProviderEventID        string `json:"provider_event_id"`
		ProviderOrderID        string `json:"provider_order_id"`
	}{
		OpType:                 opType,
		OrganizationID:         input.OrganizationID,
		RequestedQuota:         input.RequestedQuota,
		CumulativeCeilingQuota: input.CumulativeCeilingQuota,
		ChargeRef:              chargeRef,
		FreezeAccount:          input.FreezeAccount,
		FreezeReason:           freezeReason,
		Provider:               provider,
		ProviderEventID:        providerEventID,
		ProviderOrderID:        providerOrderID,
	})
	if err != nil {
		return nil, err
	}

	var result BillingOperation
	err = db.Transaction(func(tx *gorm.DB) error {
		existing, found, err := ledgerFindBillingOpByKeyTx(tx, businessKey)
		if err != nil {
			return err
		}
		if found {
			if existing.IntentHash != intentHash {
				return ErrBillingIntentMismatch
			}
			result = *existing
			return nil
		}

		var existingPayEvent *PaymentEvent
		if provider != "" {
			var pe PaymentEvent
			peErr := lockForUpdate(tx).
				Where("provider = ? AND provider_event_id = ?", provider, providerEventID).
				First(&pe).Error
			if peErr != nil && !errors.Is(peErr, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: load payment event: %v", ErrMaaSUnavailable, peErr)
			}
			if peErr == nil {
				canRecoverFailedZero := pe.State == PaymentEventStateFailed && pe.AmountQuota == 0 && input.RequestedQuota > 0
				hasCeilingRef := input.CumulativeCeilingQuota > 0 || chargeRef != "" || (providerOrderID != "" && providerOrderID != providerEventID)
				canMatchCappedApplied := (pe.State == PaymentEventStateApplied || pe.State == PaymentEventStateReconcile) &&
					hasCeilingRef && pe.AmountQuota >= 0 && pe.AmountQuota <= input.RequestedQuota
				amountMismatch := pe.AmountQuota != input.RequestedQuota && !canRecoverFailedZero && !canMatchCappedApplied
				if pe.OrganizationID != input.OrganizationID || amountMismatch || pe.EventType != eventType {
					return ErrBillingIntentMismatch
				}
				if pe.BillingOperationID > 0 {
					var linkedOp BillingOperation
					if err := tx.Where("id = ?", pe.BillingOperationID).First(&linkedOp).Error; err != nil {
						return fmt.Errorf("%w: load linked billing operation: %v", ErrMaaSUnavailable, err)
					}
					if linkedOp.Type != opType {
						return ErrBillingIntentMismatch
					}
					if pe.State == PaymentEventStateApplied || pe.State == PaymentEventStateReconcile {
						result = linkedOp
						return nil
					}
				} else if pe.State == PaymentEventStateApplied {
					curr := pe.Currency
					if curr == "" {
						curr = currencyInput
					}
					if curr == "" {
						curr = "USD"
					}
					result = BillingOperation{
						BusinessKey:    businessKey,
						OrganizationID: input.OrganizationID,
						Type:           opType,
						IntentHash:     intentHash,
						ChargeRef:      chargeRef,
						RequestedQuota: 0,
						AppliedQuota:   0,
						UncoveredQuota: 0,
						Currency:       curr,
						SourceAmount:   sourceAmount,
						State:          BillingOpStateApplied,
					}
					return nil
				}
				existingPayEvent = &pe
			}
		}

		var acct BillingAccount
		if err := lockForUpdate(tx).Where("organization_id = ?", input.OrganizationID).First(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
		}
		now, err := s.monotonicAccountNowTx(tx, &acct)
		if err != nil {
			return err
		}
		acctCurrency := strings.ToUpper(strings.TrimSpace(acct.Currency))
		if acctCurrency == "" {
			acctCurrency = "USD"
		}
		if rawCurrency != "" && currencyInput != acctCurrency {
			return fmt.Errorf("%w: reversal currency %s does not match billing account currency %s", ErrInvalidInput, currencyInput, acctCurrency)
		}

		effectiveRequested := input.RequestedQuota
		lookupRefs := make([]string, 0, 4)
		if chargeRef != "" {
			lookupRefs = append(lookupRefs, chargeRef)
		}
		if providerOrderID != "" && providerOrderID != providerEventID && !slices.Contains(lookupRefs, providerOrderID) {
			lookupRefs = append(lookupRefs, providerOrderID)
		}

		if len(lookupRefs) > 0 {
			// Bridge linked PaymentEvent.provider_order_id <-> BillingOperation.charge_ref in BOTH directions
			// for this org so charge IDs (ch_...) and payment_intent IDs (pi_...) share one ceiling.
			bopTable := BillingOperation{}.TableName()
			peTable := PaymentEvent{}.TableName()
			var bridgedOrders []string
			if err := tx.Table(peTable).
				Select(peTable+".provider_order_id").
				Joins("JOIN "+bopTable+" ON "+bopTable+".id = "+peTable+".billing_operation_id").
				Where(
					bopTable+".organization_id = ? AND "+bopTable+".charge_ref IN ? AND "+peTable+".provider_order_id <> '' AND "+peTable+".provider_order_id <> "+peTable+".provider_event_id",
					acct.OrganizationID, lookupRefs,
				).
				Pluck(peTable+".provider_order_id", &bridgedOrders).Error; err != nil {
				return fmt.Errorf("%w: load bridged payment order refs: %v", ErrMaaSUnavailable, err)
			}
			var bridgedChargeRefs []string
			if err := tx.Table(bopTable).
				Select(bopTable+".charge_ref").
				Joins("JOIN "+peTable+" ON "+peTable+".billing_operation_id = "+bopTable+".id").
				Where(
					bopTable+".organization_id = ? AND "+peTable+".provider_order_id IN ? AND "+bopTable+".charge_ref <> ''",
					acct.OrganizationID, lookupRefs,
				).
				Pluck(bopTable+".charge_ref", &bridgedChargeRefs).Error; err != nil {
				return fmt.Errorf("%w: load bridged charge refs: %v", ErrMaaSUnavailable, err)
			}
			for _, ref := range append(bridgedOrders, bridgedChargeRefs...) {
				ref = strings.TrimSpace(ref)
				if ref != "" && !slices.Contains(lookupRefs, ref) {
					lookupRefs = append(lookupRefs, ref)
				}
			}

			var priorAgg struct {
				AlreadyReversedQuota int64 `gorm:"column:already_reversed_quota"`
			}
			if err := tx.Table(bopTable).
				Select("COALESCE(SUM(requested_quota), 0) AS already_reversed_quota").
				Where(
					"organization_id = ? AND type IN ? AND charge_ref IN ? AND state IN ?",
					acct.OrganizationID,
					[]string{BillingOpTypeAdjustment, BillingOpTypeChargeback},
					lookupRefs,
					[]string{BillingOpStateApplied, BillingOpStateReconcile},
				).
				Scan(&priorAgg).Error; err != nil {
				return fmt.Errorf("%w: aggregate prior payment reversals: %v", ErrMaaSUnavailable, err)
			}

			var depAgg struct {
				OriginalDepositQuota int64 `gorm:"column:original_deposit_quota"`
			}
			if err := tx.Table(bopTable).
				Select("COALESCE(SUM(applied_quota), 0) AS original_deposit_quota").
				Where(
					"organization_id = ? AND type = ? AND charge_ref IN ? AND state = ?",
					acct.OrganizationID,
					BillingOpTypeDeposit,
					lookupRefs,
					BillingOpStateApplied,
				).
				Scan(&depAgg).Error; err != nil {
				return fmt.Errorf("%w: lookup original deposit ceiling: %v", ErrMaaSUnavailable, err)
			}
			originalDepositQuota := depAgg.OriginalDepositQuota
			if originalDepositQuota == 0 {
				var peDepAgg struct {
					OriginalDepositQuota int64 `gorm:"column:original_deposit_quota"`
				}
				if err := tx.Table(peTable).
					Select("COALESCE(SUM("+bopTable+".applied_quota), 0) AS original_deposit_quota").
					Joins("JOIN "+bopTable+" ON "+bopTable+".id = "+peTable+".billing_operation_id").
					Where(
						peTable+".organization_id = ? AND "+peTable+".provider_order_id IN ? AND "+peTable+".state = ? AND "+bopTable+".type = ? AND "+bopTable+".state = ?",
						acct.OrganizationID,
						lookupRefs,
						PaymentEventStateApplied,
						BillingOpTypeDeposit,
						BillingOpStateApplied,
					).
					Scan(&peDepAgg).Error; err != nil {
					return fmt.Errorf("%w: lookup original deposit ceiling via payment event: %v", ErrMaaSUnavailable, err)
				}
				originalDepositQuota = peDepAgg.OriginalDepositQuota
			}
			if originalDepositQuota == 0 {
				originalDepositQuota = extractChargeTotalQuotaFromJSON(input.Metadata)
			}
			if originalDepositQuota == 0 {
				originalDepositQuota = extractChargeTotalQuotaFromJSON(input.Payload)
			}
			if originalDepositQuota == 0 {
				var priorMetaRows []string
				if err := tx.Table(bopTable).
					Where(
						"organization_id = ? AND type IN ? AND charge_ref IN ? AND state IN ? AND metadata <> ''",
						acct.OrganizationID,
						[]string{BillingOpTypeAdjustment, BillingOpTypeChargeback},
						lookupRefs,
						[]string{BillingOpStateApplied, BillingOpStateReconcile},
					).
					Order("id DESC").
					Limit(5).
					Pluck("metadata", &priorMetaRows).Error; err != nil {
					return fmt.Errorf("%w: load prior reversal metadata for charge ceiling: %v", ErrMaaSUnavailable, err)
				}
				for _, m := range priorMetaRows {
					if q := extractChargeTotalQuotaFromJSON(m); q > 0 {
						originalDepositQuota = q
						break
					}
				}
			}

			var effectiveCeiling int64
			switch {
			case input.CumulativeCeilingQuota > 0 && originalDepositQuota > 0:
				effectiveCeiling = min(input.CumulativeCeilingQuota, originalDepositQuota)
			case input.CumulativeCeilingQuota > 0:
				effectiveCeiling = input.CumulativeCeilingQuota
			case originalDepositQuota > 0:
				effectiveCeiling = originalDepositQuota
			}

			if effectiveCeiling > 0 {
				delta := effectiveCeiling - priorAgg.AlreadyReversedQuota
				if delta <= 0 {
					if input.FreezeAccount {
						targetReason := freezeReason
						if targetReason == "" {
							targetReason = ledgerFreezeReasonReversal
						}
						if acct.FreezeReason == ledgerFreezeReasonDrift {
							targetReason = ledgerFreezeReasonDrift
						}
						if acct.Status != BillingAccountStatusFrozen || acct.FreezeReason != targetReason {
							if err := tx.Model(&BillingAccount{}).
								Where("id = ?", acct.ID).
								Updates(map[string]any{
									"status":        BillingAccountStatusFrozen,
									"freeze_reason": targetReason,
									"version":       acct.Version + 1,
									"updated_at":    now,
								}).Error; err != nil {
								return fmt.Errorf("%w: freeze billing account on zero-delta reversal: %v", ErrMaaSUnavailable, err)
							}
						}
					}
					currency := currencyInput
					if currency == "" {
						currency = acctCurrency
					}
					if provider != "" {
						if existingPayEvent != nil {
							peUpdates := map[string]any{
								"amount_quota":  int64(0),
								"currency":      currency,
								"state":         PaymentEventStateApplied,
								"error_message": "",
								"updated_at":    now,
							}
							if providerOrderID != "" {
								peUpdates["provider_order_id"] = providerOrderID
							}
							if sourceAmount != "" {
								peUpdates["source_amount"] = sourceAmount
							}
							if input.Payload != "" {
								peUpdates["payload"] = input.Payload
							}
							if err := tx.Model(&PaymentEvent{}).
								Where("id = ?", existingPayEvent.ID).
								Updates(peUpdates).Error; err != nil {
								return fmt.Errorf("%w: update noop reversal payment event: %v", ErrMaaSUnavailable, err)
							}
						} else {
							pe := PaymentEvent{
								Provider:           provider,
								ProviderEventID:    providerEventID,
								ProviderOrderID:    providerOrderID,
								OrganizationID:     acct.OrganizationID,
								EventType:          eventType,
								AmountQuota:        0,
								Currency:           currency,
								SourceAmount:       sourceAmount,
								Payload:            input.Payload,
								State:              PaymentEventStateApplied,
								BillingOperationID: 0,
								ErrorMessage:       "",
								CreatedAt:          now,
								UpdatedAt:          now,
							}
							if err := tx.Create(&pe).Error; err != nil {
								return fmt.Errorf("%w: create noop reversal payment event: %w", ErrMaaSUnavailable, err)
							}
						}
					}
					result = BillingOperation{
						BusinessKey:    businessKey,
						OrganizationID: acct.OrganizationID,
						AccountID:      acct.ID,
						Type:           opType,
						IntentHash:     intentHash,
						ChargeRef:      chargeRef,
						RequestedQuota: 0,
						AppliedQuota:   0,
						UncoveredQuota: 0,
						Currency:       currency,
						SourceAmount:   sourceAmount,
						State:          BillingOpStateApplied,
					}
					return nil
				}
				effectiveRequested = min(input.RequestedQuota, delta)
			}
		}

		applied := min(acct.AvailableQuota, effectiveRequested)
		if applied < 0 {
			applied = 0
		}
		uncovered := effectiveRequested - applied
		shouldFreeze := uncovered > 0 || input.FreezeAccount

		opState := BillingOpStateApplied
		payEventState := PaymentEventStateApplied
		if uncovered > 0 {
			opState = BillingOpStateReconcile
			payEventState = PaymentEventStateReconcile
		}

		newAvail := acct.AvailableQuota - applied
		var entrySeq int64
		needsFreezeUpdate := shouldFreeze && (acct.Status != BillingAccountStatusFrozen || acct.FreezeReason != ledgerFreezeReasonDrift)
		if applied > 0 || needsFreezeUpdate {
			updates := map[string]any{
				"version":    acct.Version + 1,
				"updated_at": now,
			}
			if applied > 0 {
				entrySeq = acct.NextEntrySeq
				updates["available_quota"] = newAvail
				updates["next_entry_seq"] = entrySeq + 1
			}
			if needsFreezeUpdate {
				updates["status"] = BillingAccountStatusFrozen
				if acct.FreezeReason != ledgerFreezeReasonDrift {
					reason := freezeReason
					if reason == "" {
						if uncovered > 0 {
							reason = ledgerFreezeReasonUncovered
						} else {
							reason = ledgerFreezeReasonReversal
						}
					}
					updates["freeze_reason"] = reason
				}
			}
			if err := tx.Model(&BillingAccount{}).
				Where("id = ?", acct.ID).
				Updates(updates).Error; err != nil {
				return fmt.Errorf("%w: update billing account: %v", ErrMaaSUnavailable, err)
			}
		}

		currency := currencyInput
		if currency == "" {
			currency = acctCurrency
		}

		opPubID, err := NewPublicID(ledgerPrefixBillingOp)
		if err != nil {
			return fmt.Errorf("%w: generate billing operation id: %v", ErrMaaSUnavailable, err)
		}
		op := BillingOperation{
			PublicID:       opPubID,
			BusinessKey:    businessKey,
			OrganizationID: acct.OrganizationID,
			AccountID:      acct.ID,
			OperationID:    0,
			Type:           opType,
			IntentHash:     intentHash,
			ChargeRef:      chargeRef,
			RequestedQuota: effectiveRequested,
			AppliedQuota:   applied,
			UncoveredQuota: uncovered,
			Currency:       currency,
			SourceAmount:   sourceAmount,
			Metadata:       input.Metadata,
			State:          opState,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := tx.Create(&op).Error; err != nil {
			return fmt.Errorf("%w: create billing operation: %w", ErrMaaSUnavailable, err)
		}

		if applied > 0 {
			entry := LedgerEntry{
				BillingOperationID: op.ID,
				OrganizationID:     acct.OrganizationID,
				AccountID:          acct.ID,
				EntrySeq:           entrySeq,
				AvailableDelta:     -applied,
				ReservedDelta:      0,
				AvailableAfter:     newAvail,
				ReservedAfter:      acct.ReservedQuota,
				BusinessRef:        businessKey,
				CreatedAt:          now,
			}
			if err := tx.Create(&entry).Error; err != nil {
				return fmt.Errorf("%w: create ledger entry: %v", ErrMaaSUnavailable, err)
			}
		}

		if provider != "" {
			if existingPayEvent != nil {
				peUpdates := map[string]any{
					"amount_quota":         effectiveRequested,
					"currency":             currency,
					"state":                payEventState,
					"billing_operation_id": op.ID,
					"error_message":        "",
					"updated_at":           now,
				}
				if providerOrderID != "" {
					peUpdates["provider_order_id"] = providerOrderID
				}
				if sourceAmount != "" {
					peUpdates["source_amount"] = sourceAmount
				}
				if input.Payload != "" {
					peUpdates["payload"] = input.Payload
				}
				if err := tx.Model(&PaymentEvent{}).
					Where("id = ?", existingPayEvent.ID).
					Updates(peUpdates).Error; err != nil {
					return fmt.Errorf("%w: update payment event: %v", ErrMaaSUnavailable, err)
				}
			} else {
				pe := PaymentEvent{
					Provider:           provider,
					ProviderEventID:    providerEventID,
					ProviderOrderID:    providerOrderID,
					OrganizationID:     acct.OrganizationID,
					EventType:          eventType,
					AmountQuota:        effectiveRequested,
					Currency:           currency,
					SourceAmount:       sourceAmount,
					Payload:            input.Payload,
					State:              payEventState,
					BillingOperationID: op.ID,
					CreatedAt:          now,
					UpdatedAt:          now,
				}
				if err := tx.Create(&pe).Error; err != nil {
					return fmt.Errorf("%w: create payment event: %w", ErrMaaSUnavailable, err)
				}
			}
		}

		result = op
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			var existing BillingOperation
			if reloadErr := db.Where("business_key = ?", businessKey).First(&existing).Error; reloadErr == nil {
				if existing.IntentHash != intentHash {
					return nil, ErrBillingIntentMismatch
				}
				return &existing, nil
			} else if !errors.Is(reloadErr, gorm.ErrRecordNotFound) {
				return nil, fmt.Errorf("%w: reload billing operation: %v", ErrMaaSUnavailable, reloadErr)
			}

			if provider != "" {
				var pe PaymentEvent
				if peErr := db.Where("provider = ? AND provider_event_id = ?", provider, providerEventID).First(&pe).Error; peErr == nil {
					canRecoverFailedZero := pe.State == PaymentEventStateFailed && pe.AmountQuota == 0 && input.RequestedQuota > 0
					hasCeilingRef := input.CumulativeCeilingQuota > 0 || chargeRef != "" || (providerOrderID != "" && providerOrderID != providerEventID)
					canMatchCappedApplied := (pe.State == PaymentEventStateApplied || pe.State == PaymentEventStateReconcile) &&
						hasCeilingRef && pe.AmountQuota >= 0 && pe.AmountQuota <= input.RequestedQuota
					amountMismatch := pe.AmountQuota != input.RequestedQuota && !canRecoverFailedZero && !canMatchCappedApplied
					if pe.OrganizationID != input.OrganizationID || amountMismatch || pe.EventType != eventType {
						return nil, ErrBillingIntentMismatch
					}
					if (pe.State == PaymentEventStateApplied || pe.State == PaymentEventStateReconcile) && pe.BillingOperationID > 0 {
						var linkedOp BillingOperation
						if opErr := db.Where("id = ?", pe.BillingOperationID).First(&linkedOp).Error; opErr != nil {
							return nil, fmt.Errorf("%w: load linked billing operation: %v", ErrMaaSUnavailable, opErr)
						}
						if linkedOp.Type != opType {
							return nil, ErrBillingIntentMismatch
						}
						return &linkedOp, nil
					}
					if pe.State == PaymentEventStateApplied && pe.BillingOperationID == 0 {
						curr := pe.Currency
						if curr == "" {
							curr = currencyInput
						}
						if curr == "" {
							curr = "USD"
						}
						return &BillingOperation{
							BusinessKey:    businessKey,
							OrganizationID: input.OrganizationID,
							Type:           opType,
							IntentHash:     intentHash,
							ChargeRef:      chargeRef,
							RequestedQuota: 0,
							AppliedQuota:   0,
							UncoveredQuota: 0,
							Currency:       curr,
							SourceAmount:   sourceAmount,
							State:          BillingOpStateApplied,
						}, nil
					}
				} else if !errors.Is(peErr, gorm.ErrRecordNotFound) {
					return nil, fmt.Errorf("%w: reload payment event: %v", ErrMaaSUnavailable, peErr)
				}
			}
		}
		return nil, err
	}
	return &result, nil
}

func extractChargeTotalQuotaFromJSON(raw string) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed[0] != '{' {
		return 0
	}
	var doc struct {
		ChargeTotalQuota int64 `json:"charge_total_quota"`
	}
	if err := common.UnmarshalJsonStr(trimmed, &doc); err != nil || doc.ChargeTotalQuota <= 0 {
		return 0
	}
	return doc.ChargeTotalQuota
}

func computeAccountReconciliation(q *gorm.DB, acct *BillingAccount) (ReconciliationResult, error) {
	var agg struct {
		ExpectedAvailable int64 `gorm:"column:expected_available"`
		ExpectedReserved  int64 `gorm:"column:expected_reserved"`
		EntryCount        int64 `gorm:"column:entry_count"`
	}
	if err := q.Table(LedgerEntry{}.TableName()).
		Select("COALESCE(SUM(available_delta), 0) AS expected_available, COALESCE(SUM(reserved_delta), 0) AS expected_reserved, COUNT(*) AS entry_count").
		Where("account_id = ?", acct.ID).
		Scan(&agg).Error; err != nil {
		return ReconciliationResult{}, fmt.Errorf("%w: aggregate ledger entries: %v", ErrMaaSUnavailable, err)
	}

	var resAgg struct {
		ActiveReserved int64 `gorm:"column:active_reserved"`
	}
	if err := q.Table(FundReservation{}.TableName()).
		Select("COALESCE(SUM(reserved_quota), 0) AS active_reserved").
		Where("account_id = ? AND state = ?", acct.ID, ReservationStateReserved).
		Scan(&resAgg).Error; err != nil {
		return ReconciliationResult{}, fmt.Errorf("%w: aggregate active fund reservations: %v", ErrMaaSUnavailable, err)
	}

	availDrift := acct.AvailableQuota - agg.ExpectedAvailable
	resDrift := acct.ReservedQuota - agg.ExpectedReserved
	activeResDrift := acct.ReservedQuota - resAgg.ActiveReserved
	negativeBalance := acct.AvailableQuota < 0 || acct.ReservedQuota < 0
	drifted := availDrift != 0 || resDrift != 0 || activeResDrift != 0 || negativeBalance

	return ReconciliationResult{
		AccountID:           acct.ID,
		OrganizationID:      acct.OrganizationID,
		ExpectedAvailable:   agg.ExpectedAvailable,
		ActualAvailable:     acct.AvailableQuota,
		ExpectedReserved:    agg.ExpectedReserved,
		ActualReserved:      acct.ReservedQuota,
		ActiveReserved:      resAgg.ActiveReserved,
		AvailableDrift:      availDrift,
		ReservedDrift:       resDrift,
		ActiveReservedDrift: activeResDrift,
		Drifted:             drifted,
		AccountFrozen:       acct.Status == BillingAccountStatusFrozen,
		FreezeReason:        acct.FreezeReason,
		LedgerEntryCount:    agg.EntryCount,
	}, nil
}

// ReconcileAccount compares SUM(available_delta) and SUM(reserved_delta) in maas_ledger_entries
// and active SUM(reserved_quota) in maas_fund_reservations against BillingAccount.{AvailableQuota,ReservedQuota},
// and checks non-negative balances.
//
// Phase 1 performs a lock-free snapshot read without acquiring FOR UPDATE on BillingAccount so
// healthy high-volume organizations do not block concurrent inference traffic. Only when Phase 1
// observes drift does Phase 2 open a short transaction with lockForUpdate(tx) to re-verify the
// invariant (ruling out concurrent in-flight commit races) and freeze the account if drift holds.
func (s *LedgerService) ReconcileAccount(ctx context.Context, accountID int64) (*ReconciliationResult, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	if accountID <= 0 {
		return nil, fmt.Errorf("%w: account_id must be positive", ErrInvalidInput)
	}

	// Phase 1: lock-free snapshot read inside a REPEATABLE READ read-only transaction (no FOR UPDATE on
	// BillingAccount) so account, ledger, and reservation queries observe a single consistent MVCC snapshot
	// on PostgreSQL, MySQL, and SQLite.
	var snapshot ReconciliationResult
	err = db.Transaction(func(tx *gorm.DB) error {
		var snapshotAcct BillingAccount
		if err := tx.Where("id = ?", accountID).First(&snapshotAcct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
		}
		var snapErr error
		snapshot, snapErr = computeAccountReconciliation(tx, &snapshotAcct)
		return snapErr
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if !snapshot.Drifted {
		return &snapshot, nil
	}

	// Phase 2: drift suspected — acquire FOR UPDATE in a short transaction to re-verify
	// against concurrent in-flight commits before freezing.
	now := s.currentUnix()
	var result ReconciliationResult
	err = db.Transaction(func(tx *gorm.DB) error {
		var acct BillingAccount
		if err := lockForUpdate(tx).Where("id = ?", accountID).First(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
		}

		verified, err := computeAccountReconciliation(tx, &acct)
		if err != nil {
			return err
		}
		if verified.Drifted {
			verified.AccountFrozen = true
			verified.FreezeReason = ledgerFreezeReasonDrift
			if acct.Status != BillingAccountStatusFrozen || acct.FreezeReason != ledgerFreezeReasonDrift {
				if err := tx.Model(&BillingAccount{}).
					Where("id = ?", acct.ID).
					Updates(map[string]any{
						"status":        BillingAccountStatusFrozen,
						"freeze_reason": ledgerFreezeReasonDrift,
						"version":       acct.Version + 1,
						"updated_at":    now,
					}).Error; err != nil {
					return fmt.Errorf("%w: freeze drifted billing account: %v", ErrMaaSUnavailable, err)
				}
			}
		}

		result = verified
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// RunReconciliationWatchdog reconciles all billing accounts in ascending ID order using
// keyset pagination (chunks of 200) so large deployments do not load all account IDs at once.
// If reconciling one account fails, it continues checking remaining accounts and returns
// all collected results alongside the joined error.
func (s *LedgerService) RunReconciliationWatchdog(ctx context.Context) ([]ReconciliationResult, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}

	const reconcileWatchdogPageSize = 200
	results := make([]ReconciliationResult, 0)
	var (
		lastID int64
		errs   []error
	)
	for {
		if ctx != nil && ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		var accountIDs []int64
		if err := db.Model(&BillingAccount{}).
			Where("id > ?", lastID).
			Order("id ASC").
			Limit(reconcileWatchdogPageSize).
			Pluck("id", &accountIDs).Error; err != nil {
			errs = append(errs, fmt.Errorf("%w: list billing account ids: %v", ErrMaaSUnavailable, err))
			return results, errors.Join(errs...)
		}
		if len(accountIDs) == 0 {
			break
		}
		for _, id := range accountIDs {
			res, recErr := s.ReconcileAccount(ctx, id)
			if recErr != nil {
				errs = append(errs, fmt.Errorf("reconcile account %d: %w", id, recErr))
				continue
			}
			results = append(results, *res)
		}
		lastID = accountIDs[len(accountIDs)-1]
		if len(accountIDs) < reconcileWatchdogPageSize {
			break
		}
	}
	return results, errors.Join(errs...)
}

// ListLedgerEntries returns paginated ledger entries for an organization, newest first.
func (s *LedgerService) ListLedgerEntries(ctx context.Context, orgID int64, page PageRequest) ([]LedgerEntry, int64, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, 0, err
	}
	if orgID <= 0 {
		return nil, 0, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}

	_, size, offset := NormalizePage(page)
	query := db.Model(&LedgerEntry{}).Where("organization_id = ?", orgID)

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("%w: count ledger entries: %v", ErrMaaSUnavailable, err)
	}

	var entries []LedgerEntry
	if err := db.Where("organization_id = ?", orgID).
		Order("entry_seq DESC, id DESC").
		Limit(size).
		Offset(offset).
		Find(&entries).Error; err != nil {
		return nil, 0, fmt.Errorf("%w: list ledger entries: %v", ErrMaaSUnavailable, err)
	}
	if entries == nil {
		entries = []LedgerEntry{}
	}
	return entries, total, nil
}

// ListBillingOperations returns paginated billing operations for an organization, newest first.
func (s *LedgerService) ListBillingOperations(ctx context.Context, orgID int64, page PageRequest) ([]BillingOperation, int64, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, 0, err
	}
	if orgID <= 0 {
		return nil, 0, fmt.Errorf("%w: organization_id must be positive", ErrInvalidInput)
	}

	_, size, offset := NormalizePage(page)
	query := db.Model(&BillingOperation{}).Where("organization_id = ?", orgID)

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("%w: count billing operations: %v", ErrMaaSUnavailable, err)
	}

	var ops []BillingOperation
	if err := db.Where("organization_id = ?", orgID).
		Order("id DESC").
		Limit(size).
		Offset(offset).
		Find(&ops).Error; err != nil {
		return nil, 0, fmt.Errorf("%w: list billing operations: %v", ErrMaaSUnavailable, err)
	}
	if ops == nil {
		ops = []BillingOperation{}
	}
	return ops, total, nil
}

func (s *LedgerService) monotonicAccountNowTx(tx *gorm.DB, acct *BillingAccount) (int64, error) {
	now := s.currentUnix()
	if acct == nil || acct.ID <= 0 {
		return now, nil
	}
	if acct.UpdatedAt > now {
		now = acct.UpdatedAt
	}
	if acct.NextEntrySeq > 1 {
		var lastEntry struct {
			CreatedAt int64 `gorm:"column:created_at"`
		}
		if err := tx.Table(LedgerEntry{}.TableName()).
			Select("created_at").
			Where("account_id = ?", acct.ID).
			Order("entry_seq DESC").
			Limit(1).
			Scan(&lastEntry).Error; err != nil {
			return 0, fmt.Errorf("%w: load last ledger entry timestamp: %v", ErrMaaSUnavailable, err)
		}
		if lastEntry.CreatedAt > now {
			now = lastEntry.CreatedAt
		}
	}
	return now, nil
}

func (s *LedgerService) loadOrEnsureAccountTx(tx *gorm.DB, orgID int64, now int64) (*BillingAccount, error) {
	var acct BillingAccount
	err := lockForUpdate(tx).Where("organization_id = ?", orgID).First(&acct).Error
	if err == nil {
		return &acct, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("%w: load billing account: %v", ErrMaaSUnavailable, err)
	}
	return s.ensureAccountTx(tx, orgID, now)
}

func ledgerFindBillingOpByKeyTx(tx *gorm.DB, businessKey string) (*BillingOperation, bool, error) {
	var op BillingOperation
	err := lockForUpdate(tx).Where("business_key = ?", businessKey).First(&op).Error
	if err == nil {
		return &op, true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("%w: load billing operation: %v", ErrMaaSUnavailable, err)
}

type ledgerLockedHoldPeriod struct {
	hold   BudgetHold
	period BudgetPeriod
}

// ledgerLockHeldBudgetPeriodsTx locks all held BudgetHold rows for operationID and acquires
// FOR UPDATE locks on their BudgetPeriod rows in canonical (scope_type, scope_id, period_key)
// order — matching ReserveFunds so concurrent reserve/settle/release/expire never deadlock.
func ledgerLockHeldBudgetPeriodsTx(tx *gorm.DB, operationID int64) ([]ledgerLockedHoldPeriod, error) {
	return ledgerLockBudgetPeriodsByStateTx(tx, operationID, BudgetHoldStateHeld)
}

func ledgerLockBudgetPeriodsByStateTx(tx *gorm.DB, operationID int64, holdState string) ([]ledgerLockedHoldPeriod, error) {
	var holds []BudgetHold
	if err := lockForUpdate(tx).
		Where("operation_id = ? AND state = ?", operationID, holdState).
		Order("budget_period_id ASC").
		Find(&holds).Error; err != nil {
		return nil, fmt.Errorf("%w: load budget holds: %v", ErrMaaSUnavailable, err)
	}
	if len(holds) == 0 {
		return nil, nil
	}

	periodIDs := make([]int64, 0, len(holds))
	holdByPeriodID := make(map[int64]BudgetHold, len(holds))
	for _, h := range holds {
		periodIDs = append(periodIDs, h.BudgetPeriodID)
		holdByPeriodID[h.BudgetPeriodID] = h
	}

	type periodKeyRow struct {
		ID        int64  `gorm:"column:id"`
		ScopeType string `gorm:"column:scope_type"`
		ScopeID   int64  `gorm:"column:scope_id"`
		PeriodKey string `gorm:"column:period_key"`
	}
	var keyRows []periodKeyRow
	if err := tx.Table(BudgetPeriod{}.TableName()).
		Select("id, scope_type, scope_id, period_key").
		Where("id IN ?", periodIDs).
		Scan(&keyRows).Error; err != nil {
		return nil, fmt.Errorf("%w: load budget period keys: %v", ErrMaaSUnavailable, err)
	}
	if len(keyRows) != len(holds) {
		return nil, fmt.Errorf("%w: missing budget period for held operation %d", ErrReconciliationRequired, operationID)
	}
	slices.SortFunc(keyRows, func(a, b periodKeyRow) int {
		if c := cmp.Compare(a.ScopeType, b.ScopeType); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ScopeID, b.ScopeID); c != 0 {
			return c
		}
		return cmp.Compare(a.PeriodKey, b.PeriodKey)
	})

	locked := make([]ledgerLockedHoldPeriod, 0, len(keyRows))
	for _, kr := range keyRows {
		var period BudgetPeriod
		if err := lockForUpdate(tx).Where("id = ?", kr.ID).First(&period).Error; err != nil {
			return nil, fmt.Errorf("%w: load budget period: %v", ErrMaaSUnavailable, err)
		}
		locked = append(locked, ledgerLockedHoldPeriod{
			hold:   holdByPeriodID[kr.ID],
			period: period,
		})
	}
	return locked, nil
}

func ledgerTruncateBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func ledgerValidateBusinessKey(key string) (string, error) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || len(trimmed) > ledgerMaxBusinessKeyLen {
		return "", fmt.Errorf("%w: business_key must be 1..%d characters", ErrInvalidInput, ledgerMaxBusinessKeyLen)
	}
	return trimmed, nil
}

func ledgerValidatePaymentInbox(provider, eventID, orderID string) (string, string, string, error) {
	p := strings.TrimSpace(provider)
	eid := strings.TrimSpace(eventID)
	oid := strings.TrimSpace(orderID)
	if p == "" && eid == "" && oid == "" {
		return "", "", "", nil
	}
	if p == "" || eid == "" {
		return "", "", "", fmt.Errorf("%w: provider and provider_event_id are both required for payment inbox deduplication", ErrInvalidInput)
	}
	if len(p) > ledgerMaxProviderLen || len(eid) > ledgerMaxBusinessKeyLen || len(oid) > ledgerMaxBusinessKeyLen {
		return "", "", "", fmt.Errorf("%w: payment inbox identifiers exceed max length", ErrInvalidInput)
	}
	return p, eid, oid, nil
}

func ledgerNormalizeBudgetScopes(scopes []BudgetScopeInput) ([]BudgetScopeInput, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	type scopeKey struct {
		scopeType string
		scopeID   int64
		periodKey string
	}
	seen := make(map[scopeKey]struct{}, len(scopes))
	normalized := make([]BudgetScopeInput, 0, len(scopes))
	for _, sc := range scopes {
		if !IsValidBudgetScope(sc.ScopeType) {
			return nil, fmt.Errorf("%w: invalid budget scope_type %q", ErrInvalidInput, sc.ScopeType)
		}
		if sc.ScopeID <= 0 {
			return nil, fmt.Errorf("%w: budget scope_id must be positive", ErrInvalidInput)
		}
		periodKey := strings.TrimSpace(sc.PeriodKey)
		if periodKey == "" || len(periodKey) > ledgerMaxPeriodKeyLen {
			return nil, fmt.Errorf("%w: budget period_key must be 1..%d characters", ErrInvalidInput, ledgerMaxPeriodKeyLen)
		}
		if sc.LimitQuota < 0 || sc.LimitQuota > int64(common.MaxWalletQuota) {
			return nil, fmt.Errorf("%w: budget limit_quota out of range", ErrInvalidInput)
		}
		if sc.HardCapQuota < 0 || sc.HardCapQuota > int64(common.MaxWalletQuota) {
			return nil, fmt.Errorf("%w: budget hard_cap_quota out of range", ErrInvalidInput)
		}
		if sc.SoftCapQuota < 0 || sc.SoftCapQuota > int64(common.MaxWalletQuota) {
			return nil, fmt.Errorf("%w: budget soft_cap_quota out of range", ErrInvalidInput)
		}
		if len(sc.ConfigSnapshot) > ledgerMaxTextBytes {
			return nil, fmt.Errorf("%w: budget config_snapshot exceeds %d bytes", ErrInvalidInput, ledgerMaxTextBytes)
		}
		effectiveLimit := sc.LimitQuota
		if sc.HardCapQuota > 0 && (effectiveLimit == 0 || sc.HardCapQuota < effectiveLimit) {
			effectiveLimit = sc.HardCapQuota
		}
		k := scopeKey{scopeType: sc.ScopeType, scopeID: sc.ScopeID, periodKey: periodKey}
		if _, dup := seen[k]; dup {
			return nil, fmt.Errorf("%w: duplicate budget scope (%s, %d, %s)", ErrInvalidInput, sc.ScopeType, sc.ScopeID, periodKey)
		}
		seen[k] = struct{}{}
		normalized = append(normalized, BudgetScopeInput{
			ScopeType:      sc.ScopeType,
			ScopeID:        sc.ScopeID,
			PeriodKey:      periodKey,
			LimitQuota:     effectiveLimit,
			HardCapQuota:   sc.HardCapQuota,
			SoftCapQuota:   sc.SoftCapQuota,
			ConfigSnapshot: sc.ConfigSnapshot,
		})
	}
	slices.SortFunc(normalized, func(a, b BudgetScopeInput) int {
		if c := cmp.Compare(a.ScopeType, b.ScopeType); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ScopeID, b.ScopeID); c != 0 {
			return c
		}
		return cmp.Compare(a.PeriodKey, b.PeriodKey)
	})
	return normalized, nil
}

func ledgerComputeIntentHash(canonical any) (string, error) {
	raw, err := common.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("%w: marshal billing intent: %v", ErrMaaSUnavailable, err)
	}
	return SHA256Hex(string(raw)), nil
}

func ledgerSafeAddInt64(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, fmt.Errorf("%w: negative quota operand", ErrInvalidInput)
	}
	if b > math.MaxInt64-a {
		return 0, fmt.Errorf("%w: quota int64 overflow", ErrInvalidInput)
	}
	return a + b, nil
}

func ledgerSafeAddQuota(a, b int64) (int64, error) {
	sum, err := ledgerSafeAddInt64(a, b)
	if err != nil {
		return 0, err
	}
	if sum > int64(common.MaxWalletQuota) {
		return 0, fmt.Errorf("%w: quota exceeds max wallet quota %d", ErrInvalidInput, int64(common.MaxWalletQuota))
	}
	return sum, nil
}

func isRetryableDeadlockError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "error 1213") ||
		strings.Contains(msg, "deadlock found") ||
		strings.Contains(msg, "sqlstate 40p01") ||
		strings.Contains(msg, "deadlock detected") ||
		strings.Contains(msg, "database is locked")
}
