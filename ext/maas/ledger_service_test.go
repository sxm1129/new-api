package maas

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createLedgerTestOrg(t *testing.T, db *gorm.DB, name string, ownerUserID int) Organization {
	t.Helper()
	pubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    pubID,
		Name:        name,
		OwnerUserID: ownerUserID,
		CreatedAt:   1_750_000_000,
		UpdatedAt:   1_750_000_000,
	}
	require.NoError(t, db.Create(&org).Error)
	return org
}

func newLedgerTestService(t *testing.T) (*gorm.DB, *LedgerService, *time.Time) {
	t.Helper()
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))
	clock := time.Unix(1_750_000_000, 0).UTC()
	svc := NewLedgerService(db, func() time.Time { return clock })
	return db, svc, &clock
}

func TestLedgerEnsureAccountAndLowBalanceThreshold(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	// Missing organization fails with ErrNotFound.
	_, err := svc.EnsureAccount(ctx, 99999)
	require.ErrorIs(t, err, ErrNotFound)

	org := createLedgerTestOrg(t, db, "Ledger Org", 101)

	acct1, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	assert.Contains(t, acct1.PublicID, "acct_")
	assert.Equal(t, org.ID, acct1.OrganizationID)
	assert.Equal(t, BillingAccountStatusActive, acct1.Status)
	assert.Equal(t, int64(1), acct1.NextEntrySeq)
	assert.Equal(t, int64(1), acct1.Version)

	// Verify Organization.BillingAccountID was linked.
	var reloadedOrg Organization
	require.NoError(t, db.First(&reloadedOrg, org.ID).Error)
	assert.Equal(t, acct1.ID, reloadedOrg.BillingAccountID)

	// Idempotent EnsureAccount returns the same account.
	acct2, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, acct1.ID, acct2.ID)
	assert.Equal(t, acct1.PublicID, acct2.PublicID)

	// Summary with threshold=0 has no low-balance warning.
	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.False(t, summary.LowBalanceWarning)

	// Update low-balance threshold with optimistic lock.
	updated, err := svc.UpdateLowBalanceThreshold(ctx, org.ID, 500, acct1.Version)
	require.NoError(t, err)
	assert.Equal(t, int64(500), updated.LowBalanceThresholdQuota)
	assert.Equal(t, acct1.Version+1, updated.Version)

	// Stale version fails with ErrVersionConflict.
	_, err = svc.UpdateLowBalanceThreshold(ctx, org.ID, 600, acct1.Version)
	require.ErrorIs(t, err, ErrVersionConflict)

	// Negative threshold fails with ErrInvalidInput.
	_, err = svc.UpdateLowBalanceThreshold(ctx, org.ID, -1, updated.Version)
	require.ErrorIs(t, err, ErrInvalidInput)

	// Available (0) <= Threshold (500) triggers LowBalanceWarning.
	summary, err = svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.True(t, summary.LowBalanceWarning)

	// Deposit 501 clears LowBalanceWarning.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:threshold-clear",
		OrganizationID: org.ID,
		AmountQuota:    501,
	})
	require.NoError(t, err)

	summary, err = svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.False(t, summary.LowBalanceWarning)
	assert.Equal(t, int64(501), summary.Account.AvailableQuota)
}

func TestLedgerDepositIdempotencyAndPaymentEventDedup(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Deposit Org", 102)
	_, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)

	// Basic deposit with PaymentEvent inbox fields.
	depInput := DepositInput{
		BusinessKey:     "dep:stripe:evt_001",
		OrganizationID:  org.ID,
		AmountQuota:     1000,
		Currency:        "USD",
		SourceAmount:    "10.00",
		Provider:        "stripe",
		ProviderEventID: "evt_001",
		ProviderOrderID: "pi_001",
		EventType:       "payment_intent.succeeded",
		Payload:         `{"id":"evt_001"}`,
	}
	op1, err := svc.Deposit(ctx, depInput)
	require.NoError(t, err)
	assert.Equal(t, BillingOpTypeDeposit, op1.Type)
	assert.Equal(t, BillingOpStateApplied, op1.State)
	assert.Equal(t, int64(1000), op1.AppliedQuota)

	// Exact retry by BusinessKey returns existing op with 0 duplicate ledger entries.
	opRetry, err := svc.Deposit(ctx, depInput)
	require.NoError(t, err)
	assert.Equal(t, op1.ID, opRetry.ID)

	// Same BusinessKey with different amount returns ErrBillingIntentMismatch (409).
	mismatchInput := depInput
	mismatchInput.AmountQuota = 2000
	_, err = svc.Deposit(ctx, mismatchInput)
	require.ErrorIs(t, err, ErrBillingIntentMismatch)
	assert.Equal(t, 409, HTTPStatus(err))

	// Duplicate webhook with different BusinessKey but same (Provider, ProviderEventID) deduplicates via PaymentEvent.
	webhookDup := depInput
	webhookDup.BusinessKey = "dep:stripe:evt_001:retry_key"
	opWebhookDup, err := svc.Deposit(ctx, webhookDup)
	require.NoError(t, err)
	assert.Equal(t, op1.ID, opWebhookDup.ID)

	// Duplicate webhook with mismatched amount fails with ErrBillingIntentMismatch.
	webhookTamper := depInput
	webhookTamper.BusinessKey = "dep:stripe:evt_001:tamper"
	webhookTamper.AmountQuota = 9999
	_, err = svc.Deposit(ctx, webhookTamper)
	require.ErrorIs(t, err, ErrBillingIntentMismatch)

	// Verify only 1 ledger entry and balance is still 1000.
	entries, total, err := svc.ListLedgerEntries(ctx, org.ID, PageRequest{Page: 1, Size: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(1), entries[0].EntrySeq)
	assert.Equal(t, int64(1000), entries[0].AvailableDelta)
	assert.Equal(t, int64(1000), entries[0].AvailableAfter)

	// Overflow guard: deposit that would exceed MaxWalletQuota is rejected.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:overflow",
		OrganizationID: org.ID,
		AmountQuota:    int64(common.MaxWalletQuota),
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), summary.Account.AvailableQuota)
}

func TestLedgerReserveSettleReleaseAndBudgetHolds(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Reserve Org", 103)
	projPubID, err := NewPublicID(PrefixProject)
	require.NoError(t, err)
	proj := Project{
		PublicID:       projPubID,
		OrganizationID: org.ID,
		Name:           "Reserve Project",
		CreatedAt:      1_750_000_000,
		UpdatedAt:      1_750_000_000,
	}
	require.NoError(t, db.Create(&proj).Error)

	acct, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)

	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:init",
		OrganizationID: org.ID,
		AmountQuota:    500,
	})
	require.NoError(t, err)

	// Reserve 100 for op 1001 with two budget scopes (org cap 500, project cap 120).
	// Intentionally pass scopes unsorted to verify canonical ordering in IntentHash.
	reserveInput := ReserveFundsInput{
		BusinessKey:    "res:op:1001",
		OrganizationID: org.ID,
		OperationID:    1001,
		AmountQuota:    100,
		ExpiresAt:      1_750_003_600,
		BudgetScopes: []BudgetScopeInput{
			{ScopeType: BudgetScopeProject, ScopeID: proj.ID, PeriodKey: "2026-12", LimitQuota: 120},
			{ScopeType: BudgetScopeOrganization, ScopeID: org.ID, PeriodKey: "2026-12", LimitQuota: 500},
		},
	}
	res1, resOp1, err := svc.ReserveFunds(ctx, reserveInput)
	require.NoError(t, err)
	assert.Equal(t, ReservationStateReserved, res1.State)
	assert.Equal(t, int64(100), res1.ReservedQuota)
	assert.Equal(t, BillingOpTypeReserve, resOp1.Type)

	// Retry ReserveFunds with reversed BudgetScopes order is idempotent.
	reserveRetry := reserveInput
	reserveRetry.BudgetScopes = []BudgetScopeInput{
		reserveInput.BudgetScopes[1],
		reserveInput.BudgetScopes[0],
	}
	res1Retry, resOp1Retry, err := svc.ReserveFunds(ctx, reserveRetry)
	require.NoError(t, err)
	assert.Equal(t, res1.ID, res1Retry.ID)
	assert.Equal(t, resOp1.ID, resOp1Retry.ID)

	// Second reservation exceeding project budget (100 + 30 > 120) returns ErrBudgetExceeded (402).
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:op:1002:overbudget",
		OrganizationID: org.ID,
		OperationID:    1002,
		AmountQuota:    30,
		BudgetScopes: []BudgetScopeInput{
			{ScopeType: BudgetScopeProject, ScopeID: proj.ID, PeriodKey: "2026-12", LimitQuota: 120},
		},
	})
	require.ErrorIs(t, err, ErrBudgetExceeded)
	assert.Equal(t, 402, HTTPStatus(err))

	// Reservation exceeding available balance returns ErrInsufficientFunds (402).
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:op:1003:nofunds",
		OrganizationID: org.ID,
		OperationID:    1003,
		AmountQuota:    401,
	})
	require.ErrorIs(t, err, ErrInsufficientFunds)
	assert.Equal(t, 402, HTTPStatus(err))

	// SettleReservation rejects CaptureQuota > ReservedQuota (customer cap enforcement).
	_, _, _, err = svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:op:1001:overcap",
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		OperationID:    1001,
		CaptureQuota:   101,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// Partial settle: capture 60, release 40, emit outbox event.
	settleInput := SettleReservationInput{
		BusinessKey:     "settle:op:1001",
		OrganizationID:  org.ID,
		ProjectID:       proj.ID,
		OperationID:     1001,
		AttemptID:       1,
		PriceRevisionID: 7,
		CaptureQuota:    60,
		UsageSnapshot:   `{"tokens":1200}`,
		PriceSnapshot:   `{"rate":"0.05"}`,
		EmitOutboxEvent: true,
	}
	settledRes, settleOp, charge, err := svc.SettleReservation(ctx, settleInput)
	require.NoError(t, err)
	assert.Equal(t, ReservationStateSettled, settledRes.State)
	assert.Equal(t, int64(60), settledRes.CapturedQuota)
	assert.Equal(t, int64(40), settledRes.ReleasedQuota)
	assert.Equal(t, BillingOpTypeCapture, settleOp.Type)
	assert.Equal(t, ChargeTypeSale, charge.RecordType)
	assert.Equal(t, int64(60), charge.AmountQuota)
	assert.Equal(t, charge.PublicID, settleOp.ChargeRef)

	// Verify account balance: 500 - 60 = 440 available, 0 reserved.
	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(440), summary.Account.AvailableQuota)
	assert.Equal(t, int64(0), summary.Account.ReservedQuota)

	// Verify project budget period moved from reserved=100 to reserved=0, spent=60.
	var projPeriod BudgetPeriod
	require.NoError(t, db.Where("scope_type = ? AND scope_id = ? AND period_key = ?", BudgetScopeProject, proj.ID, "2026-12").First(&projPeriod).Error)
	assert.Equal(t, int64(0), projPeriod.ReservedQuota)
	assert.Equal(t, int64(60), projPeriod.SpentQuota)

	// Verify outbox event was persisted atomically.
	var outbox OutboxEvent
	require.NoError(t, db.Where("event_type = ? AND aggregate_id = ?", "maas.billing.settled", settleOp.ID).First(&outbox).Error)
	assert.Equal(t, OutboxStatePending, outbox.State)

	// Idempotent retry of SettleReservation returns identical records.
	settledRes2, settleOp2, charge2, err := svc.SettleReservation(ctx, settleInput)
	require.NoError(t, err)
	assert.Equal(t, settledRes.ID, settledRes2.ID)
	assert.Equal(t, settleOp.ID, settleOp2.ID)
	assert.Equal(t, charge.ID, charge2.ID)

	// Intent mismatch on SettleReservation returns ErrBillingIntentMismatch.
	badSettle := settleInput
	badSettle.CaptureQuota = 50
	_, _, _, err = svc.SettleReservation(ctx, badSettle)
	require.ErrorIs(t, err, ErrBillingIntentMismatch)

	// Reserve 50 for op 1004, then fully ReleaseReservation.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:op:1004",
		OrganizationID: org.ID,
		OperationID:    1004,
		AmountQuota:    50,
		BudgetScopes: []BudgetScopeInput{
			{ScopeType: BudgetScopeProject, ScopeID: proj.ID, PeriodKey: "2026-12", LimitQuota: 120},
		},
	})
	require.NoError(t, err)

	relInput := ReleaseReservationInput{
		BusinessKey:    "rel:op:1004",
		OrganizationID: org.ID,
		OperationID:    1004,
		Reason:         "upstream_timeout",
	}
	relRes, relOp, err := svc.ReleaseReservation(ctx, relInput)
	require.NoError(t, err)
	assert.Equal(t, ReservationStateReleased, relRes.State)
	assert.Equal(t, int64(50), relRes.ReleasedQuota)
	assert.Equal(t, BillingOpTypeRelease, relOp.Type)

	// Idempotent release retry & intent mismatch check.
	relRes2, relOp2, err := svc.ReleaseReservation(ctx, relInput)
	require.NoError(t, err)
	assert.Equal(t, relRes.ID, relRes2.ID)
	assert.Equal(t, relOp.ID, relOp2.ID)

	badRel := relInput
	badRel.Reason = "different_reason"
	_, _, err = svc.ReleaseReservation(ctx, badRel)
	require.ErrorIs(t, err, ErrBillingIntentMismatch)

	// Project budget reserved returns to 0 while spent stays 60.
	require.NoError(t, db.Where("scope_type = ? AND scope_id = ? AND period_key = ?", BudgetScopeProject, proj.ID, "2026-12").First(&projPeriod).Error)
	assert.Equal(t, int64(0), projPeriod.ReservedQuota)
	assert.Equal(t, int64(60), projPeriod.SpentQuota)

	// RefundCharge credits 20 back to available balance.
	refundOp, err := svc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "refund:op:1001",
		OrganizationID: org.ID,
		OperationID:    1001,
		ChargeRef:      charge.PublicID,
		AmountQuota:    20,
	})
	require.NoError(t, err)
	assert.Equal(t, BillingOpTypeRefund, refundOp.Type)
	assert.Equal(t, int64(20), refundOp.AppliedQuota)

	summary, err = svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(460), summary.Account.AvailableQuota)
	assert.Equal(t, int64(0), summary.Account.ReservedQuota)

	// Double-entry reconciliation proves SUM(deltas) == account balances.
	rec, err := svc.ReconcileAccount(ctx, acct.ID)
	require.NoError(t, err)
	assert.False(t, rec.Drifted)
	assert.Equal(t, int64(460), rec.ExpectedAvailable)
	assert.Equal(t, int64(0), rec.ExpectedReserved)
}

func TestLedgerPaymentReversalV5SpecScenario(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Chargeback Spec Org", 104)
	acct, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)

	// Step 1: Deposit 100 -> available=100, reserved=0.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "spec:dep:100",
		OrganizationID: org.ID,
		AmountQuota:    100,
	})
	require.NoError(t, err)

	// Step 2: Reserve 60 & capture 60 -> available=40, reserved=0.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "spec:res:op1",
		OrganizationID: org.ID,
		OperationID:    2001,
		AmountQuota:    60,
	})
	require.NoError(t, err)
	_, _, _, err = svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "spec:settle:op1",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    2001,
		CaptureQuota:   60,
	})
	require.NoError(t, err)

	// Step 3: Reserve 30 (in-flight) -> available=10, reserved=30.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "spec:res:op2",
		OrganizationID: org.ID,
		OperationID:    2002,
		AmountQuota:    30,
	})
	require.NoError(t, err)

	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(10), summary.Account.AvailableQuota)
	assert.Equal(t, int64(30), summary.Account.ReservedQuota)

	// Step 4: Chargeback 100 -> applied=10, uncovered=90, available=0 (never negative!), account frozen.
	revInput := PaymentReversalInput{
		BusinessKey:     "spec:cb:100",
		OrganizationID:  org.ID,
		Type:            BillingOpTypeChargeback,
		RequestedQuota:  100,
		Provider:        "stripe",
		ProviderEventID: "evt_cb_100",
		ProviderOrderID: "ch_100",
	}
	cbOp, err := svc.ApplyPaymentReversal(ctx, revInput)
	require.NoError(t, err)
	assert.Equal(t, BillingOpTypeChargeback, cbOp.Type)
	assert.Equal(t, int64(100), cbOp.RequestedQuota)
	assert.Equal(t, int64(10), cbOp.AppliedQuota)
	assert.Equal(t, int64(90), cbOp.UncoveredQuota)
	assert.Equal(t, BillingOpStateReconcile, cbOp.State)

	summary, err = svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), summary.Account.AvailableQuota)
	assert.Equal(t, int64(30), summary.Account.ReservedQuota)
	assert.Equal(t, BillingAccountStatusFrozen, summary.Account.Status)
	assert.Equal(t, ledgerFreezeReasonUncovered, summary.Account.FreezeReason)

	// Frozen account must reject new reservations with ErrAccountFrozen (403).
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "spec:res:op3:frozen",
		OrganizationID: org.ID,
		OperationID:    2003,
		AmountQuota:    1,
	})
	require.ErrorIs(t, err, ErrAccountFrozen)
	assert.Equal(t, 403, HTTPStatus(err))

	// Idempotent replay of chargeback produces 0 extra ledger entries.
	cbRetry, err := svc.ApplyPaymentReversal(ctx, revInput)
	require.NoError(t, err)
	assert.Equal(t, cbOp.ID, cbRetry.ID)

	// Second chargeback when available==0 records applied=0, uncovered=50, appends no ledger entry.
	entriesBefore, totalBefore, err := svc.ListLedgerEntries(ctx, org.ID, PageRequest{Page: 1, Size: 20})
	require.NoError(t, err)
	assert.Equal(t, int64(len(entriesBefore)), totalBefore)

	cbZero, err := svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:    "spec:cb:50:zero_avail",
		OrganizationID: org.ID,
		Type:           BillingOpTypeChargeback,
		RequestedQuota: 50,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), cbZero.AppliedQuota)
	assert.Equal(t, int64(50), cbZero.UncoveredQuota)
	assert.Equal(t, BillingOpStateReconcile, cbZero.State)

	_, totalAfter, err := svc.ListLedgerEntries(ctx, org.ID, PageRequest{Page: 1, Size: 20})
	require.NoError(t, err)
	assert.Equal(t, totalBefore, totalAfter, "applied=0 reversal must not append a ledger entry")

	// Reconciliation confirms zero drift after chargeback.
	rec, err := svc.ReconcileAccount(ctx, acct.ID)
	require.NoError(t, err)
	assert.False(t, rec.Drifted)
	assert.Equal(t, int64(0), rec.ExpectedAvailable)
	assert.Equal(t, int64(30), rec.ExpectedReserved)
}

func TestLedgerReconciliationWatchdogDriftDetection(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	orgClean := createLedgerTestOrg(t, db, "Clean Org", 105)
	orgDrifted := createLedgerTestOrg(t, db, "Drifted Org", 106)

	acctClean, err := svc.EnsureAccount(ctx, orgClean.ID)
	require.NoError(t, err)
	acctDrifted, err := svc.EnsureAccount(ctx, orgDrifted.ID)
	require.NoError(t, err)

	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "wd:dep:clean",
		OrganizationID: orgClean.ID,
		AmountQuota:    200,
	})
	require.NoError(t, err)

	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "wd:dep:drifted",
		OrganizationID: orgDrifted.ID,
		AmountQuota:    300,
	})
	require.NoError(t, err)

	// Simulate out-of-band balance tampering without a corresponding ledger entry.
	require.NoError(t, db.Model(&BillingAccount{}).
		Where("id = ?", acctDrifted.ID).
		Update("available_quota", 1077).Error)

	results, err := svc.RunReconciliationWatchdog(ctx)
	require.NoError(t, err)
	require.Len(t, results, 2)

	assert.Equal(t, acctClean.ID, results[0].AccountID)
	assert.False(t, results[0].Drifted)
	assert.False(t, results[0].AccountFrozen)
	assert.Equal(t, int64(0), results[0].AvailableDrift)
	assert.Equal(t, int64(0), results[0].ReservedDrift)

	assert.Equal(t, acctDrifted.ID, results[1].AccountID)
	assert.True(t, results[1].Drifted)
	assert.True(t, results[1].AccountFrozen)
	assert.Equal(t, int64(300), results[1].ExpectedAvailable)
	assert.Equal(t, int64(1077), results[1].ActualAvailable)
	assert.Equal(t, int64(777), results[1].AvailableDrift)
	assert.Equal(t, int64(0), results[1].ReservedDrift)
	assert.Equal(t, ledgerFreezeReasonDrift, results[1].FreezeReason)

	// Confirm the drifted account was immediately frozen in the database.
	summary, err := svc.GetAccountSummary(ctx, orgDrifted.ID)
	require.NoError(t, err)
	assert.Equal(t, BillingAccountStatusFrozen, summary.Account.Status)
	assert.Equal(t, ledgerFreezeReasonDrift, summary.Account.FreezeReason)

	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "wd:res:blocked",
		OrganizationID: orgDrifted.ID,
		OperationID:    3001,
		AmountQuota:    10,
	})
	require.ErrorIs(t, err, ErrAccountFrozen)
}

func TestLedgerPaginationListEntriesAndOperations(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	org1 := createLedgerTestOrg(t, db, "Page Org 1", 107)
	org2 := createLedgerTestOrg(t, db, "Page Org 2", 108)

	for i := range 3 {
		_, err := svc.Deposit(ctx, DepositInput{
			BusinessKey:    "pg:org1:" + string(rune('a'+i)),
			OrganizationID: org1.ID,
			AmountQuota:    int64((i + 1) * 100),
		})
		require.NoError(t, err)
	}
	_, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "pg:org2:a",
		OrganizationID: org2.ID,
		AmountQuota:    999,
	})
	require.NoError(t, err)

	entriesPage1, totalEntries, err := svc.ListLedgerEntries(ctx, org1.ID, PageRequest{Page: 1, Size: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(3), totalEntries)
	require.Len(t, entriesPage1, 2)
	assert.Equal(t, int64(3), entriesPage1[0].EntrySeq)
	assert.Equal(t, int64(2), entriesPage1[1].EntrySeq)

	opsPage2, totalOps, err := svc.ListBillingOperations(ctx, org1.ID, PageRequest{Page: 2, Size: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(3), totalOps)
	require.Len(t, opsPage2, 1)
	assert.Equal(t, org1.ID, opsPage2[0].OrganizationID)
}

func TestLedgerDepositCurrencyConsistencyAndRejectedPaymentEvent(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Currency Org", 109)
	acct, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, "USD", acct.Currency)

	// Non-USD deposit against USD account is rejected with ErrInvalidInput.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:     "dep:eur:1",
		OrganizationID:  org.ID,
		AmountQuota:     500,
		Currency:        "EUR",
		SourceAmount:    "1.00",
		Provider:        "stripe",
		ProviderEventID: "evt_eur_1",
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), summary.Account.AvailableQuota)

	// RecordRejectedPaymentEvent persists an idempotent audit row.
	pe1, err := svc.RecordRejectedPaymentEvent(ctx, RecordRejectedPaymentEventInput{
		Provider:        "stripe",
		ProviderEventID: "evt_eur_1",
		ProviderOrderID: "cs_eur_1",
		OrganizationID:  org.ID,
		EventType:       "checkout.session.completed",
		Currency:        "EUR",
		SourceAmount:    "1000",
		State:           PaymentEventStateFailed,
		ErrorMessage:    "unsupported currency EUR",
	})
	require.NoError(t, err)
	assert.Equal(t, PaymentEventStateFailed, pe1.State)
	assert.Equal(t, "EUR", pe1.Currency)

	// Re-recording the same (provider, provider_event_id) is idempotent.
	pe2, err := svc.RecordRejectedPaymentEvent(ctx, RecordRejectedPaymentEventInput{
		Provider:        "stripe",
		ProviderEventID: "evt_eur_1",
		ProviderOrderID: "cs_eur_1",
		OrganizationID:  org.ID,
		EventType:       "checkout.session.completed",
		Currency:        "EUR",
		SourceAmount:    "1000",
		ErrorMessage:    "duplicate call",
	})
	require.NoError(t, err)
	assert.Equal(t, pe1.ID, pe2.ID)
	assert.Equal(t, PaymentEventStateFailed, pe2.State)

	// Valid lowercase "usd" deposit succeeds and cannot be overwritten by RecordRejectedPaymentEvent.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:     "dep:usd:ok",
		OrganizationID:  org.ID,
		AmountQuota:     500,
		Currency:        "usd",
		SourceAmount:    "1.00",
		Provider:        "stripe",
		ProviderEventID: "evt_usd_ok",
		ProviderOrderID: "cs_usd_ok",
	})
	require.NoError(t, err)

	peApplied, err := svc.RecordRejectedPaymentEvent(ctx, RecordRejectedPaymentEventInput{
		Provider:        "stripe",
		ProviderEventID: "evt_usd_ok",
		OrganizationID:  org.ID,
		ErrorMessage:    "should not overwrite applied",
	})
	require.NoError(t, err)
	assert.Equal(t, PaymentEventStateApplied, peApplied.State)
}

func TestLedgerSettleExpiredReservationCoversAndRecordsShortfall(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Expired Res Org", 110)
	acct, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:exp:init",
		OrganizationID: org.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)

	// Reserve 400 with 60s TTL, then expire it.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:exp:op1",
		OrganizationID: org.ID,
		OperationID:    7001,
		AmountQuota:    400,
		ExpiresAt:      clock.Unix() + 60,
	})
	require.NoError(t, err)

	*clock = clock.Add(120 * time.Second)
	expiredCount, err := svc.ExpireStaleReservations(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, expiredCount)

	// 1. Full cover from available_quota when balance is sufficient.
	res1, op1, chg1, err := svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:exp:op1",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    7001,
		CaptureQuota:   250,
	})
	require.NoError(t, err)
	assert.Equal(t, ReservationStateSettled, res1.State)
	assert.Equal(t, int64(250), res1.CapturedQuota)
	assert.Equal(t, int64(250), op1.AppliedQuota)
	assert.Equal(t, int64(0), op1.UncoveredQuota)
	assert.Equal(t, BillingOpStateApplied, op1.State)
	assert.Equal(t, int64(250), chg1.AmountQuota)

	// 2. Partial cover when available_quota < CaptureQuota records UncoveredQuota without negative balance.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:exp:op2",
		OrganizationID: org.ID,
		OperationID:    7002,
		AmountQuota:    750,
		ExpiresAt:      clock.Unix() + 60,
	})
	require.NoError(t, err)
	*clock = clock.Add(120 * time.Second)
	expiredCount, err = svc.ExpireStaleReservations(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, expiredCount)

	// Drain 700 via another operation so only 50 remains available.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:exp:drain",
		OrganizationID: org.ID,
		OperationID:    7003,
		AmountQuota:    700,
		ExpiresAt:      clock.Unix() + 600,
	})
	require.NoError(t, err)
	_, _, _, err = svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:exp:drain",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    7003,
		CaptureQuota:   700,
	})
	require.NoError(t, err)

	res2, op2, _, err := svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:exp:op2",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    7002,
		CaptureQuota:   300,
	})
	require.NoError(t, err)
	assert.Equal(t, ReservationStateSettled, res2.State)
	assert.Equal(t, int64(50), res2.CapturedQuota)
	assert.Equal(t, int64(300), op2.RequestedQuota)
	assert.Equal(t, int64(50), op2.AppliedQuota)
	assert.Equal(t, int64(250), op2.UncoveredQuota)
	assert.Equal(t, BillingOpStateReconcile, op2.State)

	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), summary.Account.AvailableQuota)
	assert.Equal(t, int64(0), summary.Account.ReservedQuota)

	// 3. Expired reservation still enforces CaptureQuota <= ReservedQuota ceiling.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:exp:ceiling",
		OrganizationID: org.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)
	expCeilingRes, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:exp:ceiling",
		OrganizationID: org.ID,
		OperationID:    7004,
		AmountQuota:    200,
		ExpiresAt:      clock.Unix() + 60,
	})
	require.NoError(t, err)
	*clock = clock.Add(120 * time.Second)
	expiredCount, err = svc.ExpireStaleReservations(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, expiredCount)

	_, _, _, err = svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:exp:over-ceiling",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    7004,
		CaptureQuota:   201,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	var unchangedRes FundReservation
	require.NoError(t, db.First(&unchangedRes, expCeilingRes.ID).Error)
	assert.Equal(t, ReservationStateExpired, unchangedRes.State)
	summary, err = svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), summary.Account.AvailableQuota)
	assert.Equal(t, int64(0), summary.Account.ReservedQuota)

	recon, err := svc.ReconcileAccount(ctx, acct.ID)
	require.NoError(t, err)
	assert.False(t, recon.Drifted)
}

func TestLedgerApplyPaymentReversalCumulativeCeiling(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Cumulative Reversal Org", 111)
	acct, err := svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:cum:init",
		OrganizationID: org.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)

	op1, err := svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:            "rev:cum:1",
		OrganizationID:         org.ID,
		Type:                   BillingOpTypeAdjustment,
		RequestedQuota:         300,
		CumulativeCeilingQuota: 300,
		ChargeRef:              "ch_cum_1",
		Provider:               "stripe",
		ProviderEventID:        "evt_cum_1",
		ProviderOrderID:        "ch_cum_1",
		EventType:              "charge.refunded",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(300), op1.RequestedQuota)
	assert.Equal(t, int64(300), op1.AppliedQuota)

	op2, err := svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:            "rev:cum:2",
		OrganizationID:         org.ID,
		Type:                   BillingOpTypeAdjustment,
		RequestedQuota:         500,
		CumulativeCeilingQuota: 500,
		ChargeRef:              "ch_cum_1",
		Provider:               "stripe",
		ProviderEventID:        "evt_cum_2",
		ProviderOrderID:        "ch_cum_1",
		EventType:              "charge.refunded",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(200), op2.RequestedQuota)
	assert.Equal(t, int64(200), op2.AppliedQuota)

	// New event with same cumulative ceiling (500) is an idempotent no-op without creating a new debit.
	op3, err := svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:            "rev:cum:3",
		OrganizationID:         org.ID,
		Type:                   BillingOpTypeAdjustment,
		RequestedQuota:         500,
		CumulativeCeilingQuota: 500,
		ChargeRef:              "ch_cum_1",
		Provider:               "stripe",
		ProviderEventID:        "evt_cum_3",
		ProviderOrderID:        "ch_cum_1",
		EventType:              "charge.refunded",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), op3.RequestedQuota)
	assert.Equal(t, int64(0), op3.AppliedQuota)

	// Replaying op2 by business key returns op2 idempotently.
	op2Replay, err := svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:            "rev:cum:2",
		OrganizationID:         org.ID,
		Type:                   BillingOpTypeAdjustment,
		RequestedQuota:         500,
		CumulativeCeilingQuota: 500,
		ChargeRef:              "ch_cum_1",
		Provider:               "stripe",
		ProviderEventID:        "evt_cum_2",
		ProviderOrderID:        "ch_cum_1",
		EventType:              "charge.refunded",
	})
	require.NoError(t, err)
	assert.Equal(t, op2.ID, op2Replay.ID)
	assert.Equal(t, int64(200), op2Replay.AppliedQuota)

	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(500), summary.Account.AvailableQuota)

	recon, err := svc.ReconcileAccount(ctx, acct.ID)
	require.NoError(t, err)
	assert.False(t, recon.Drifted)
}

func TestLedgerDepositRetriesDeadlockError(t *testing.T) {
	db, svc, _ := newLedgerTestService(t)
	ctx := context.Background()

	assert.True(t, isRetryableDeadlockError(errors.New("Error 1213 (40001): Deadlock found when trying to get lock")))
	assert.True(t, isRetryableDeadlockError(errors.New("ERROR: deadlock detected (SQLSTATE 40P01)")))
	assert.True(t, isRetryableDeadlockError(errors.New("database is locked")))
	assert.False(t, isRetryableDeadlockError(errors.New("connection refused")))

	org := createLedgerTestOrg(t, db, "Deadlock Retry Org", 112)
	attempts := 0
	op, replayed, err := svc.depositWithPreApplyHook(ctx, DepositInput{
		BusinessKey:    "dep:deadlock:retry",
		OrganizationID: org.ID,
		AmountQuota:    250,
	}, func(_ *gorm.DB) error {
		attempts++
		if attempts == 1 {
			return errors.New("Error 1213: Deadlock found when trying to get lock")
		}
		return nil
	})
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, int64(250), op.AppliedQuota)
}

func TestLedgerReserveFundsSoftCapDoesNotBlock(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Soft Cap Org", 113)
	proj := Project{
		PublicID:       "proj_soft_cap_1",
		OrganizationID: org.ID,
		Name:           "Soft Cap Project",
		BudgetConfig:   `{"soft_cap_quota":200,"hard_cap_quota":500}`,
		Status:         StatusActive,
		Version:        1,
		CreatedAt:      clock.Unix(),
		UpdatedAt:      clock.Unix(),
	}
	require.NoError(t, db.Create(&proj).Error)

	_, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:softcap:init",
		OrganizationID: org.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)

	scopes, err := ResolveProjectBudgetScopes(ctx, db, org.ID, proj.ID, clock.Unix())
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	assert.Equal(t, int64(200), scopes[0].SoftCapQuota)
	assert.Equal(t, int64(500), scopes[0].HardCapQuota)

	// Crossing soft_cap_quota (300 >= 200) must succeed without blocking.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:softcap:1",
		OrganizationID: org.ID,
		OperationID:    8101,
		AmountQuota:    300,
		BudgetScopes:   scopes,
	})
	require.NoError(t, err)

	// Crossing hard_cap_quota (300 + 250 > 500) must still block with ErrBudgetExceeded.
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:softcap:2",
		OrganizationID: org.ID,
		OperationID:    8102,
		AmountQuota:    250,
		BudgetScopes:   scopes,
	})
	assert.ErrorIs(t, err, ErrBudgetExceeded)
}

func TestLedgerExpireStaleReservations_PoisonPillCursorAndOpConvergence(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Expiry Cursor Org", 114)
	_, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:cursor:init",
		OrganizationID: org.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)

	now := clock.Unix()
	// Insert 2 poison-pill expired reservations pointing to a non-existent AccountID so they fail every time.
	for i := range 2 {
		poison := FundReservation{
			OperationID:   int64(90001 + i),
			AccountID:     999999,
			ReservedQuota: 100,
			State:         ReservationStateReserved,
			ExpiresAt:     now - 300,
			Version:       1,
			CreatedAt:     now - 600,
			UpdatedAt:     now - 600,
		}
		require.NoError(t, db.Create(&poison).Error)
	}

	// Create 2 real operations: one still admitted, one already running.
	admittedOp := Operation{
		PublicID:       "op_exp_admitted",
		RootRequestID:  "req_exp_admitted",
		RequestID:      "req_exp_admitted",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationType:  OperationChat,
		RequestedModel: "gpt-test",
		PayloadHash:    SHA256Hex("exp-admitted"),
		ExecutionState: ExecStateAdmitted,
		DeliveryState:  DeliveryStatePending,
		FundingState:   FundingStateReserved,
		Version:        1,
		CreatedAt:      now - 400,
		UpdatedAt:      now - 400,
	}
	runningOp := Operation{
		PublicID:       "op_exp_running",
		RootRequestID:  "req_exp_running",
		RequestID:      "req_exp_running",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationType:  OperationChat,
		RequestedModel: "gpt-test",
		PayloadHash:    SHA256Hex("exp-running"),
		ExecutionState: ExecStateRunning,
		DeliveryState:  DeliveryStatePending,
		FundingState:   FundingStateReserved,
		Version:        1,
		CreatedAt:      now - 400,
		UpdatedAt:      now - 400,
	}
	require.NoError(t, db.Create(&admittedOp).Error)
	require.NoError(t, db.Create(&runningOp).Error)

	// Reserve funds for both operations with past ExpiresAt.
	resAdmitted, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:cursor:admitted",
		OrganizationID: org.ID,
		OperationID:    admittedOp.ID,
		AmountQuota:    200,
		ExpiresAt:      now - 4000,
	})
	require.NoError(t, err)
	resRunning, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:cursor:running",
		OrganizationID: org.ID,
		OperationID:    runningOp.ID,
		AmountQuota:    300,
		ExpiresAt:      now - 30,
	})
	require.NoError(t, err)

	// Expire with limit=2: batch 1 hits the 2 poison pills, cursor must advance to batch 2 and expire both healthy reservations.
	expiredCount, err := svc.ExpireStaleReservations(ctx, 2)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrReconciliationRequired)
	assert.Equal(t, 2, expiredCount)

	var reloadedRes1, reloadedRes2 FundReservation
	require.NoError(t, db.First(&reloadedRes1, resAdmitted.ID).Error)
	require.NoError(t, db.First(&reloadedRes2, resRunning.ID).Error)
	assert.Equal(t, ReservationStateExpired, reloadedRes1.State)
	assert.Equal(t, ReservationStateExpired, reloadedRes2.State)

	// Admitted op must converge to failed/released with error_code="reservation_expired".
	var reloadedAdmitted Operation
	require.NoError(t, db.First(&reloadedAdmitted, admittedOp.ID).Error)
	assert.Equal(t, ExecStateFailed, reloadedAdmitted.ExecutionState)
	assert.Equal(t, FundingStateReleased, reloadedAdmitted.FundingState)
	assert.Equal(t, "reservation_expired", reloadedAdmitted.ErrorCode)
	assert.Equal(t, int64(2), reloadedAdmitted.Version)

	// Running op must remain running (only ExecStateAdmitted converges on expiry).
	var reloadedRunning Operation
	require.NoError(t, db.First(&reloadedRunning, runningOp.ID).Error)
	assert.Equal(t, ExecStateRunning, reloadedRunning.ExecutionState)
	assert.Equal(t, FundingStateReserved, reloadedRunning.FundingState)

	summary, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), summary.Account.AvailableQuota)
	assert.Equal(t, int64(0), summary.Account.ReservedQuota)
}

func TestLedgerRunReconciliationWatchdog_PaginatedChunks(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()
	now := clock.Unix()

	// Seed 205 clean billing accounts to exercise multi-chunk pagination (page size = 200).
	const totalAccounts = 205
	accounts := make([]BillingAccount, 0, totalAccounts)
	for i := range totalAccounts {
		accounts = append(accounts, BillingAccount{
			PublicID:       fmt.Sprintf("acct_page_%04d", i+1),
			OrganizationID: int64(1000 + i + 1),
			Currency:       "USD",
			AvailableQuota: 0,
			ReservedQuota:  0,
			Status:         BillingAccountStatusActive,
			NextEntrySeq:   1,
			Version:        1,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}
	require.NoError(t, db.CreateInBatches(&accounts, 100).Error)

	results, err := svc.RunReconciliationWatchdog(ctx)
	require.NoError(t, err)
	require.Len(t, results, totalAccounts)
	for i := range totalAccounts {
		assert.False(t, results[i].Drifted)
		if i > 0 {
			assert.Greater(t, results[i].AccountID, results[i-1].AccountID)
		}
	}
}

func TestLedgerExpireStaleReservations_TwoTickOrphanConvergenceOutcomeUnknownGuardAndCaps(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Two-Tick Expiry Org", 215)
	_, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:twotick:init",
		OrganizationID: org.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)

	baseUnix := clock.Unix()
	expiresAt := baseUnix + 120

	createOp := func(pubID, execState, fundingState string) Operation {
		op := Operation{
			PublicID:       pubID,
			RootRequestID:  "req_" + pubID,
			RequestID:      "req_" + pubID,
			OrganizationID: org.ID,
			ProjectID:      1,
			OperationType:  OperationChat,
			RequestedModel: "gpt-test",
			PayloadHash:    SHA256Hex(pubID),
			ExecutionState: execState,
			DeliveryState:  DeliveryStatePending,
			FundingState:   fundingState,
			Version:        1,
			CreatedAt:      baseUnix,
			UpdatedAt:      baseUnix,
		}
		require.NoError(t, db.Create(&op).Error)
		return op
	}

	admittedOp := createOp("op_twotick_admitted", ExecStateAdmitted, FundingStateReserved)
	unknownOp := createOp("op_twotick_unknown", ExecStateOutcomeUnknown, FundingStateReserved)
	reconcileOp := createOp("op_twotick_reconcile", ExecStateRunning, FundingStateReconciliationRequired)

	resAdmitted, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:twotick:admitted",
		OrganizationID: org.ID,
		OperationID:    admittedOp.ID,
		AmountQuota:    200,
		ExpiresAt:      expiresAt,
	})
	require.NoError(t, err)
	resUnknown, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:twotick:unknown",
		OrganizationID: org.ID,
		OperationID:    unknownOp.ID,
		AmountQuota:    300,
		ExpiresAt:      expiresAt,
	})
	require.NoError(t, err)
	resReconcile, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:twotick:reconcile",
		OrganizationID: org.ID,
		OperationID:    reconcileOp.ID,
		AmountQuota:    150,
		ExpiresAt:      expiresAt,
	})
	require.NoError(t, err)

	// Tick 1 at ExpiresAt + 60s: expires admittedOp's reservation while leaving op admitted during 1h grace window,
	// and preserves reserved funds for outcome_unknown and reconciliation_required ops.
	*clock = time.Unix(expiresAt+60, 0).UTC()
	expired1, err := svc.ExpireStaleReservations(ctx, 20)
	require.NoError(t, err)
	assert.Equal(t, 1, expired1)

	var rAdm, rUnk, rRec FundReservation
	require.NoError(t, db.First(&rAdm, resAdmitted.ID).Error)
	require.NoError(t, db.First(&rUnk, resUnknown.ID).Error)
	require.NoError(t, db.First(&rRec, resReconcile.ID).Error)
	assert.Equal(t, ReservationStateExpired, rAdm.State)
	assert.Equal(t, ReservationStateReserved, rUnk.State, "outcome_unknown reservation must remain reserved")
	assert.Equal(t, ReservationStateReserved, rRec.State, "reconciliation_required reservation must remain reserved")

	var opAdmAfterTick1 Operation
	require.NoError(t, db.First(&opAdmAfterTick1, admittedOp.ID).Error)
	assert.Equal(t, ExecStateAdmitted, opAdmAfterTick1.ExecutionState, "admitted op must stay admitted during 1h grace window")

	summary1, err := svc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(550), summary1.Account.AvailableQuota)
	assert.Equal(t, int64(450), summary1.Account.ReservedQuota)

	// Tick 2 at ExpiresAt + 3700s (>1h past expiry): second sweep converges orphan admitted op to failed/released,
	// while still preserving outcome_unknown and reconciliation_required reservations.
	*clock = time.Unix(expiresAt+3700, 0).UTC()
	expired2, err := svc.ExpireStaleReservations(ctx, 20)
	require.NoError(t, err)
	assert.Equal(t, 0, expired2)

	var opAdmAfterTick2 Operation
	require.NoError(t, db.First(&opAdmAfterTick2, admittedOp.ID).Error)
	assert.Equal(t, ExecStateFailed, opAdmAfterTick2.ExecutionState)
	assert.Equal(t, FundingStateReleased, opAdmAfterTick2.FundingState)
	assert.Equal(t, "reservation_expired", opAdmAfterTick2.ErrorCode)

	require.NoError(t, db.First(&rUnk, resUnknown.ID).Error)
	require.NoError(t, db.First(&rRec, resReconcile.ID).Error)
	assert.Equal(t, ReservationStateReserved, rUnk.State)
	assert.Equal(t, ReservationStateReserved, rRec.State)

	// Bounded error cap: 25 poison-pill rows before a healthy expired reservation stop at maxErrors (20 for limit=2).
	for i := range 25 {
		require.NoError(t, db.Create(&FundReservation{
			OperationID:   int64(98000 + i),
			AccountID:     888888,
			ReservedQuota: 10,
			State:         ReservationStateReserved,
			ExpiresAt:     expiresAt,
			Version:       1,
			CreatedAt:     baseUnix,
			UpdatedAt:     baseUnix,
		}).Error)
	}
	resAfterPoison, _, err := svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:twotick:after-poison",
		OrganizationID: org.ID,
		OperationID:    99999,
		AmountQuota:    50,
		ExpiresAt:      expiresAt,
	})
	require.NoError(t, err)

	cappedCount, capErr := svc.ExpireStaleReservations(ctx, 2)
	require.Error(t, capErr)
	assert.Equal(t, 0, cappedCount, "error cap must bound per-tick poison-pill work before reaching row 26")
	var reloadedAfterPoison FundReservation
	require.NoError(t, db.First(&reloadedAfterPoison, resAfterPoison.ID).Error)
	assert.Equal(t, ReservationStateReserved, reloadedAfterPoison.State)
}

func TestLedgerDeposit_NonUSDCurrencyResolutionAndReconcileRepeatableRead(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "Euro Tenant Org", 216)
	now := clock.Unix()
	acctPubID, err := NewPublicID(ledgerPrefixAccount)
	require.NoError(t, err)
	acct := BillingAccount{
		PublicID:       acctPubID,
		OrganizationID: org.ID,
		Currency:       "EUR",
		Status:         BillingAccountStatusActive,
		NextEntrySeq:   1,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, db.Create(&acct).Error)
	require.NoError(t, db.Model(&Organization{}).Where("id = ?", org.ID).Update("billing_account_id", acct.ID).Error)

	// Omitted currency must resolve to account currency (EUR), never default to USD.
	bop, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:eur:omitted",
		OrganizationID: org.ID,
		AmountQuota:    2500,
	})
	require.NoError(t, err)
	assert.Equal(t, "EUR", bop.Currency)

	// Replaying with either omitted currency or explicit EUR succeeds idempotently.
	replayOmitted, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:eur:omitted",
		OrganizationID: org.ID,
		AmountQuota:    2500,
	})
	require.NoError(t, err)
	assert.Equal(t, bop.ID, replayOmitted.ID)

	replayEUR, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:eur:omitted",
		OrganizationID: org.ID,
		AmountQuota:    2500,
		Currency:       "eur",
	})
	require.NoError(t, err)
	assert.Equal(t, bop.ID, replayEUR.ID)

	// Explicit mismatched currency (USD on EUR account) must be rejected with ErrInvalidInput.
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:eur:mismatch",
		OrganizationID: org.ID,
		AmountQuota:    1000,
		Currency:       "USD",
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// ReconcileAccount Phase 1 (REPEATABLE READ read-only) succeeds cleanly on EUR account.
	recon, err := svc.ReconcileAccount(ctx, acct.ID)
	require.NoError(t, err)
	assert.False(t, recon.Drifted)
	assert.Equal(t, int64(2500), recon.ActualAvailable)
}

func TestLedgerGA11_ReversalCeilingFailedZeroRecoveryRefundBudgetAndOrphanExpiry(t *testing.T) {
	db, svc, clock := newLedgerTestService(t)
	ctx := context.Background()

	org := createLedgerTestOrg(t, db, "GA11 Ledger Org", 410)
	projPubID, err := NewPublicID(PrefixProject)
	require.NoError(t, err)
	proj := Project{
		PublicID:       projPubID,
		OrganizationID: org.ID,
		Name:           "GA11 Project",
		Status:         StatusActive,
		Version:        1,
		CreatedAt:      clock.Unix(),
		UpdatedAt:      clock.Unix(),
	}
	require.NoError(t, db.Create(&proj).Error)
	_, err = svc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)

	// 1. Recover a legacy failed PaymentEvent with AmountQuota=0 via Deposit (including omitted EventType).
	require.NoError(t, db.Create(&PaymentEvent{
		Provider:        "stripe",
		ProviderEventID: "evt_legacy_zero_1",
		ProviderOrderID: "cs_legacy_zero_1",
		OrganizationID:  org.ID,
		EventType:       "checkout.session.completed",
		AmountQuota:     0,
		Currency:        "USD",
		State:           PaymentEventStateFailed,
		ErrorMessage:    "organization suspended",
		CreatedAt:       clock.Unix(),
		UpdatedAt:       clock.Unix(),
	}).Error)

	depOp, err := svc.Deposit(ctx, DepositInput{
		BusinessKey:     "ga11:recover:evt_legacy_zero_1",
		OrganizationID:  org.ID,
		AmountQuota:     10_000,
		Currency:        "USD",
		ChargeRef:       "pi_ga11_1",
		Provider:        "stripe",
		ProviderEventID: "evt_legacy_zero_1",
		ProviderOrderID: "cs_legacy_zero_1",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(10_000), depOp.AppliedQuota)

	var recoveredPE PaymentEvent
	require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_legacy_zero_1").First(&recoveredPE).Error)
	assert.Equal(t, PaymentEventStateApplied, recoveredPE.State)
	assert.Equal(t, int64(10_000), recoveredPE.AmountQuota)
	assert.Equal(t, depOp.ID, recoveredPE.BillingOperationID)
	assert.Empty(t, recoveredPE.ErrorMessage)

	// 2. RefundCharge enforces settled sale charge ceiling and decrements BudgetHold.SettledQuota & BudgetPeriod.SpentQuota.
	scopes := []BudgetScopeInput{{
		ScopeType:  BudgetScopeProject,
		ScopeID:    proj.ID,
		PeriodKey:  "2026-12",
		LimitQuota: 1_000,
	}}
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "ga11:res:9001",
		OrganizationID: org.ID,
		OperationID:    9001,
		AmountQuota:    1_000,
		BudgetScopes:   scopes,
	})
	require.NoError(t, err)
	_, _, saleChg, err := svc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "ga11:settle:9001",
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		OperationID:    9001,
		CaptureQuota:   800,
	})
	require.NoError(t, err)

	// Over-refund exceeding settled sale charge (800) must be rejected with ErrConflict.
	_, err = svc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "ga11:refund:over",
		OrganizationID: org.ID,
		OperationID:    9001,
		ChargeRef:      saleChg.PublicID,
		AmountQuota:    801,
	})
	require.ErrorIs(t, err, ErrConflict)

	// Valid partial refund (500) decrements BudgetHold.SettledQuota (800->300) and BudgetPeriod.SpentQuota (800->300).
	_, err = svc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "ga11:refund:part1",
		OrganizationID: org.ID,
		OperationID:    9001,
		ChargeRef:      saleChg.PublicID,
		AmountQuota:    500,
	})
	require.NoError(t, err)

	var bp BudgetPeriod
	require.NoError(t, db.Where("scope_type = ? AND scope_id = ? AND period_key = ?", BudgetScopeProject, proj.ID, "2026-12").First(&bp).Error)
	assert.Equal(t, int64(300), bp.SpentQuota)

	var bh BudgetHold
	require.NoError(t, db.Where("operation_id = ? AND budget_period_id = ?", 9001, bp.ID).First(&bh).Error)
	assert.Equal(t, int64(300), bh.SettledQuota)

	// Released budget cap now allows reserving 700 (300 spent + 700 <= 1000 limit).
	_, _, err = svc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "ga11:res:9002",
		OrganizationID: org.ID,
		OperationID:    9002,
		AmountQuota:    700,
		BudgetScopes:   scopes,
	})
	require.NoError(t, err)
	_, _, err = svc.ReleaseReservation(ctx, ReleaseReservationInput{
		BusinessKey:    "ga11:rel:9002",
		OrganizationID: org.ID,
		OperationID:    9002,
	})
	require.NoError(t, err)

	// Cumulative second refund exceeding remaining 300 must be rejected.
	_, err = svc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "ga11:refund:part2:over",
		OrganizationID: org.ID,
		OperationID:    9001,
		AmountQuota:    301,
	})
	require.ErrorIs(t, err, ErrConflict)

	// Unreferenced refund without operation_id or existing sale charge_ref must be rejected.
	_, err = svc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "ga11:refund:unreferenced",
		OrganizationID: org.ID,
		AmountQuota:    10,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// 3. ApplyPaymentReversal cross-type ceiling + delta<=0 transitions received PaymentEvent to applied.
	_, err = svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:     "ga11:rev:cb:1",
		OrganizationID:  org.ID,
		Type:            BillingOpTypeChargeback,
		RequestedQuota:  10_000,
		ChargeRef:       "pi_ga11_1",
		Provider:        "stripe",
		ProviderEventID: "evt_ga11_cb_1",
		ProviderOrderID: "pi_ga11_1",
		EventType:       "charge.dispute.created",
		FreezeAccount:   false,
	})
	require.NoError(t, err)

	require.NoError(t, db.Create(&PaymentEvent{
		Provider:        "stripe",
		ProviderEventID: "evt_ga11_ref_noop",
		ProviderOrderID: "pi_ga11_1",
		OrganizationID:  org.ID,
		EventType:       "charge.refunded",
		AmountQuota:     10_000,
		Currency:        "USD",
		State:           PaymentEventStateReceived,
		CreatedAt:       clock.Unix() - 600,
		UpdatedAt:       clock.Unix() - 600,
	}).Error)

	noopOp, err := svc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:            "ga11:rev:ref:noop",
		OrganizationID:         org.ID,
		Type:                   BillingOpTypeAdjustment,
		RequestedQuota:         10_000,
		CumulativeCeilingQuota: 10_000,
		ChargeRef:              "pi_ga11_1",
		Provider:               "stripe",
		ProviderEventID:        "evt_ga11_ref_noop",
		ProviderOrderID:        "pi_ga11_1",
		EventType:              "charge.refunded",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), noopOp.AppliedQuota)

	var updatedNoopPE PaymentEvent
	require.NoError(t, db.Where("provider = ? AND provider_event_id = ?", "stripe", "evt_ga11_ref_noop").First(&updatedNoopPE).Error)
	assert.Equal(t, PaymentEventStateApplied, updatedNoopPE.State)

	outboxSvc := NewOutboxService(db)
	stuck, err := outboxSvc.FindStuckPaymentEvents(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, stuck, "zero-delta reversal must transition received PaymentEvent to applied")

	// 4. ExpireStaleReservations converges orphaned dispatching and crashed-submitting cancel_requested ops
	// past 1h grace window, while leaving already-submitted cancel_requested ops untouched.
	org2 := createLedgerTestOrg(t, db, "GA11 Expiry Org", 411)
	_, err = svc.Deposit(ctx, DepositInput{
		BusinessKey:    "ga11:exp:dep",
		OrganizationID: org2.ID,
		AmountQuota:    5_000,
	})
	require.NoError(t, err)

	seedOrphanOp := func(pubID, execState, submitState, providerTaskID string, reserveNow bool) int64 {
		op := Operation{
			PublicID:       pubID,
			RootRequestID:  pubID,
			RequestID:      pubID,
			OrganizationID: org2.ID,
			ProjectID:      1,
			OperationType:  OperationVideoGenerate,
			Scenario:       DefaultScenario,
			RequestedModel: "video/test",
			PayloadHash:    SHA256Hex(pubID),
			ExecutionState: execState,
			FundingState:   FundingStateReserved,
			Version:        1,
			CreatedAt:      clock.Unix(),
			UpdatedAt:      clock.Unix(),
		}
		require.NoError(t, db.Create(&op).Error)
		require.NoError(t, db.Create(&OperationAttempt{
			OperationID:    op.ID,
			AttemptNo:      1,
			BindingID:      1,
			ChannelID:      1,
			ProviderTaskID: providerTaskID,
			SubmitState:    submitState,
			LeaseVersion:   1,
			CreatedAt:      clock.Unix(),
			UpdatedAt:      clock.Unix(),
		}).Error)
		_, _, rErr := svc.ReserveFunds(ctx, ReserveFundsInput{
			BusinessKey:    "ga11:res:" + pubID,
			OrganizationID: org2.ID,
			OperationID:    op.ID,
			AmountQuota:    100,
			ExpiresAt:      clock.Unix() + 60,
		})
		require.NoError(t, rErr)
		if !reserveNow {
			// Transition reservation to expired earlier so second sweep owns convergence.
			*clock = clock.Add(120 * time.Second)
			_, expErr := svc.ExpireStaleReservations(ctx, 20)
			require.NoError(t, expErr)
		}
		return op.ID
	}

	crashedCancelOpID := seedOrphanOp("op_ga11_cancel_sub", ExecStateCancelRequested, AttemptSubmitSubmitting, "", false)
	submittedCancelOpID := seedOrphanOp("op_ga11_cancel_done", ExecStateCancelRequested, AttemptSubmitSubmitted, "task_live_123", false)
	dispatchingOpID := seedOrphanOp("op_ga11_disp", ExecStateDispatching, AttemptSubmitPending, "", true)

	// Advance past the 1h orphan grace window and run ExpireStaleReservations.
	*clock = clock.Add(2 * time.Hour)
	expiredCount, err := svc.ExpireStaleReservations(ctx, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, expiredCount, "first sweep expires the still-reserved dispatching op")

	var dispOp, crashedOp, submittedOp Operation
	require.NoError(t, db.First(&dispOp, dispatchingOpID).Error)
	assert.Equal(t, ExecStateFailed, dispOp.ExecutionState)
	assert.Equal(t, FundingStateReleased, dispOp.FundingState)

	// In-flight submitting attempt without provider_task_id must NOT release funds or mark failed;
	// past the 1h grace window it must escalate to outcome_unknown / reconciliation_required.
	require.NoError(t, db.First(&crashedOp, crashedCancelOpID).Error)
	assert.Equal(t, ExecStateOutcomeUnknown, crashedOp.ExecutionState)
	assert.Equal(t, FundingStateReconciliationRequired, crashedOp.FundingState)
	assert.Equal(t, "submitting_expired", crashedOp.ErrorCode)

	var crashedAtt OperationAttempt
	require.NoError(t, db.Where("operation_id = ?", crashedCancelOpID).First(&crashedAtt).Error)
	assert.Equal(t, AttemptSubmitUnknown, crashedAtt.SubmitState)

	var crashedRes FundReservation
	require.NoError(t, db.Where("operation_id = ?", crashedCancelOpID).First(&crashedRes).Error)
	assert.Equal(t, ReservationStateReserved, crashedRes.State, "held funds must remain reserved for operator reconciliation")

	require.NoError(t, db.First(&submittedOp, submittedCancelOpID).Error)
	assert.Equal(t, ExecStateCancelRequested, submittedOp.ExecutionState, "submitted cancel_requested op with provider_task_id must remain untouched")
}
