package maas

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatementService_SealIdempotencyAfterOrgRenameAndLateRefund(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()

	// Period 2026-11 in Asia/Shanghai (+08:00):
	// Start: 2026-11-01 00:00:00 +08:00 (2026-10-31 16:00:00 UTC)
	// End:   2026-12-01 00:00:00 +08:00 (2026-11-30 16:00:00 UTC)
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	periodStart := time.Date(2026, 11, 1, 0, 0, 0, 0, shanghai)
	periodEnd := time.Date(2026, 12, 1, 0, 0, 0, 0, shanghai)

	now := periodStart.Add(-24 * time.Hour) // Oct 31 (prior period)
	clock := func() time.Time { return now }

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Original Acme Corp",
		OwnerUserID: 100,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	// Other org for tenant isolation verification.
	otherOrgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	otherOrg := Organization{
		PublicID:    otherOrgPubID,
		Name:        "Other Tenant",
		OwnerUserID: 101,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&otherOrg).Error)

	ledgerSvc := NewLedgerService(db, clock)

	// 1. Prior-period deposit (establishes opening balance = 10,000).
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:oct:1",
		OrganizationID: org.ID,
		AmountQuota:    10000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// 2. Current-period deposit (+5,000) on Nov 5.
	now = periodStart.Add(5 * 24 * time.Hour)
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:nov:1",
		OrganizationID: org.ID,
		AmountQuota:    5000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// 3. Current-period sales: op 101 (project 10, sale 2,400) and op 102 (project 20, sale 1,600).
	now = periodStart.Add(10 * 24 * time.Hour)
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:op:101",
		OrganizationID: org.ID,
		OperationID:    101,
		AmountQuota:    2400,
	})
	require.NoError(t, err)
	_, _, _, err = ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:op:101",
		OrganizationID: org.ID,
		ProjectID:      10,
		OperationID:    101,
		CaptureQuota:   2400,
	})
	require.NoError(t, err)

	now = periodStart.Add(12 * 24 * time.Hour)
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:op:102",
		OrganizationID: org.ID,
		OperationID:    102,
		AmountQuota:    1600,
	})
	require.NoError(t, err)
	_, _, _, err = ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:op:102",
		OrganizationID: org.ID,
		ProjectID:      20,
		OperationID:    102,
		CaptureQuota:   1600,
	})
	require.NoError(t, err)

	// 4. Procurement cost and procurement adjustment ChargeRecords in the same period MUST be excluded from customer statement.
	costPubID, err := NewPublicID(ledgerPrefixCharge)
	require.NoError(t, err)
	require.NoError(t, db.Create(&ChargeRecord{
		PublicID:       costPubID,
		BusinessKey:    "cost:op:101:att:1",
		RecordType:     ChargeTypeCost,
		OrganizationID: org.ID,
		ProjectID:      10,
		OperationID:    101,
		AttemptID:      1,
		AmountQuota:    900,
		Currency:       "USD",
		CreatedAt:      now.Unix(),
	}).Error)
	adjPubID, err := NewPublicID(ledgerPrefixCharge)
	require.NoError(t, err)
	require.NoError(t, db.Create(&ChargeRecord{
		PublicID:       adjPubID,
		BusinessKey:    "vrec:adj:vri_test",
		RecordType:     ChargeRecordTypeAdjustment,
		OrganizationID: org.ID,
		ProjectID:      10,
		OperationID:    101,
		AttemptID:      1,
		AmountQuota:    300,
		Currency:       "USD",
		CreatedAt:      now.Unix(),
	}).Error)

	// 5. In-period refund (400) before watermark.
	now = periodStart.Add(15 * 24 * time.Hour)
	_, err = ledgerSvc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "ref:op:101:part1",
		OrganizationID: org.ID,
		OperationID:    101,
		AmountQuota:    400,
	})
	require.NoError(t, err)

	watermark := periodStart.Add(20 * 24 * time.Hour).Unix()
	now = time.Unix(watermark+60, 0)

	stmtSvc := NewStatementService(db, clock)
	sealedV1, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "usd",
		BusinessTimezone:  "Asia/Shanghai",
		CutoffWatermarkAt: watermark,
		ActorUserID:       9001,
	})
	require.NoError(t, err)
	assert.False(t, sealedV1.Replayed)
	assert.Equal(t, StatementStatusSealed, sealedV1.Status)
	assert.Equal(t, 1, sealedV1.StatementVersion)
	assert.Equal(t, "USD", sealedV1.Currency)
	assert.Equal(t, "Asia/Shanghai", sealedV1.BusinessTimezone)
	assert.Equal(t, periodStart.Unix(), sealedV1.PeriodStartAt)
	assert.Equal(t, periodEnd.Unix(), sealedV1.PeriodEndAt)
	assert.Equal(t, watermark, sealedV1.CutoffWatermarkAt)
	assert.Equal(t, int64(2), sealedV1.TotalOperations)
	assert.Equal(t, int64(4000), sealedV1.GrossSalesQuota)
	assert.Equal(t, int64(400), sealedV1.RefundsAndAdjustmentsQuota)
	assert.Equal(t, int64(3600), sealedV1.NetSalesQuota)
	assert.Equal(t, int64(5000), sealedV1.DepositsQuota)
	assert.Equal(t, int64(10000), sealedV1.OpeningBalanceQuota)
	// Closing balance: 10000 (open) + 5000 (dep) - 2400 - 1600 + 400 (refund) = 11400.
	assert.Equal(t, int64(11400), sealedV1.ClosingBalanceQuota)
	assert.LessOrEqual(t, len(sealedV1.CanonicalPayload), MaxP6TextBytes)
	assert.Equal(t, SHA256Hex(sealedV1.CanonicalPayload), sealedV1.ContentSHA256)
	assert.Contains(t, sealedV1.CanonicalPayload, `"Original Acme Corp"`)

	// Section 3.7 mutation after sealing:
	// 1) Rename organization.
	require.NoError(t, db.Model(&Organization{}).Where("id = ?", org.ID).Update("name", "Renamed Acme Global").Error)

	// 2) Post a late refund AFTER watermark (still inside period, at watermark + 3600).
	now = time.Unix(watermark+3600, 0)
	_, err = ledgerSvc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "ref:op:102:late",
		OrganizationID: org.ID,
		OperationID:    102,
		AmountQuota:    600,
	})
	require.NoError(t, err)

	// Re-sealing with the SAME CutoffWatermarkAt must return the exact sealed v1 idempotently!
	replayedV1, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "USD",
		BusinessTimezone:  "Asia/Shanghai",
		CutoffWatermarkAt: watermark,
		ActorUserID:       9002,
	})
	require.NoError(t, err)
	assert.True(t, replayedV1.Replayed)
	assert.Equal(t, sealedV1.PublicID, replayedV1.PublicID)
	assert.Equal(t, sealedV1.ContentSHA256, replayedV1.ContentSHA256)
	assert.Equal(t, sealedV1.CanonicalPayload, replayedV1.CanonicalPayload)
	assert.Equal(t, sealedV1.GrossSalesQuota, replayedV1.GrossSalesQuota)
	assert.Equal(t, sealedV1.RefundsAndAdjustmentsQuota, replayedV1.RefundsAndAdjustmentsQuota)
	assert.Equal(t, sealedV1.NetSalesQuota, replayedV1.NetSalesQuota)
	assert.Equal(t, sealedV1.ClosingBalanceQuota, replayedV1.ClosingBalanceQuota)

	// DownloadMonthlyStatement must return the stored immutable payload and SHA256 without recomputing.
	dlBytes, dlSHA, err := stmtSvc.DownloadMonthlyStatement(ctx, org.ID, sealedV1.PublicID)
	require.NoError(t, err)
	assert.Equal(t, sealedV1.CanonicalPayload, string(dlBytes))
	assert.Equal(t, sealedV1.ContentSHA256, dlSHA)

	// Cross-tenant download and get must be rejected with ErrNotFound.
	_, err = stmtSvc.GetMonthlyStatement(ctx, otherOrg.ID, sealedV1.PublicID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, _, err = stmtSvc.DownloadMonthlyStatement(ctx, otherOrg.ID, sealedV1.PublicID)
	assert.ErrorIs(t, err, ErrNotFound)

	// Sealing at a NEW later watermark supersedes v1 and produces v2 incorporating the late refund and new org name.
	laterWatermark := periodEnd.Unix()
	sealedV2, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "USD",
		BusinessTimezone:  "Asia/Shanghai",
		CutoffWatermarkAt: laterWatermark,
		ActorUserID:       9002,
	})
	require.NoError(t, err)
	assert.False(t, sealedV2.Replayed)
	assert.Equal(t, 2, sealedV2.StatementVersion)
	assert.Equal(t, StatementStatusSealed, sealedV2.Status)
	assert.NotEqual(t, sealedV1.PublicID, sealedV2.PublicID)
	assert.Equal(t, int64(1000), sealedV2.RefundsAndAdjustmentsQuota) // 400 + 600 late refund
	assert.Equal(t, int64(3000), sealedV2.NetSalesQuota)              // 4000 - 1000
	assert.Equal(t, int64(12000), sealedV2.ClosingBalanceQuota)       // 11400 + 600
	assert.Contains(t, sealedV2.CanonicalPayload, `"Renamed Acme Global"`)

	// v1 is now marked superseded, yet its immutable payload and SHA256 remain unchanged.
	loadedV1, err := stmtSvc.GetMonthlyStatement(ctx, org.ID, sealedV1.PublicID)
	require.NoError(t, err)
	assert.Equal(t, StatementStatusSuperseded, loadedV1.Status)
	assert.Equal(t, sealedV1.ContentSHA256, loadedV1.ContentSHA256)

	// ListMonthlyStatements returns both versions newest-first and supports status filtering.
	page, err := stmtSvc.ListMonthlyStatements(ctx, ListMonthlyStatementsInput{
		OrganizationID: org.ID,
		PeriodKey:      "2026-11",
		Page:           PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), page.Total)
	require.Len(t, page.Items, 2)
	assert.Equal(t, 2, page.Items[0].StatementVersion)
	assert.Equal(t, 1, page.Items[1].StatementVersion)

	sealedOnly, err := stmtSvc.ListMonthlyStatements(ctx, ListMonthlyStatementsInput{
		OrganizationID: org.ID,
		Status:         StatementStatusSealed,
		Page:           PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sealedOnly.Total)
	require.Len(t, sealedOnly.Items, 1)
	assert.Equal(t, sealedV2.PublicID, sealedOnly.Items[0].PublicID)
}

func TestStatementService_ValidationAndPayloadBound(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	stmtSvc := NewStatementService(db, func() time.Time { return now })

	// Invalid inputs.
	_, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{OrganizationID: 0, PeriodKey: "2026-11"})
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{OrganizationID: 1, PeriodKey: "2026-13"})
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{OrganizationID: 1, PeriodKey: "2026-11", BusinessTimezone: "Invalid/Zone"})
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{OrganizationID: 999999, PeriodKey: "2026-11"})
	assert.ErrorIs(t, err, ErrNotFound)

	// Payload bounding test: insert many sale charges so raw JSON exceeds 65,535 bytes.
	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{PublicID: orgPubID, Name: "High Volume Org", OwnerUserID: 200, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	require.NoError(t, db.Create(&org).Error)

	charges := make([]ChargeRecord, 0, 700)
	baseTs := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	for i := range 700 {
		pubID, idErr := NewPublicID(ledgerPrefixCharge)
		require.NoError(t, idErr)
		charges = append(charges, ChargeRecord{
			PublicID:       pubID,
			BusinessKey:    fmt.Sprintf("sale:hv:%d", i),
			RecordType:     ChargeTypeSale,
			OrganizationID: org.ID,
			ProjectID:      1,
			OperationID:    int64(i + 1),
			AmountQuota:    100,
			Currency:       "USD",
			CreatedAt:      baseTs + int64(i),
		})
	}
	require.NoError(t, db.CreateInBatches(&charges, 200).Error)

	sealed, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		BusinessTimezone:  "UTC",
		CutoffWatermarkAt: now.Unix(),
		ActorUserID:       200,
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(sealed.CanonicalPayload), MaxP6TextBytes)
	assert.Equal(t, int64(700), sealed.TotalOperations)
	assert.Equal(t, int64(70000), sealed.GrossSalesQuota)

	var decoded canonicalStatementDocument
	require.NoError(t, common.UnmarshalJsonStr(sealed.CanonicalPayload, &decoded))
	assert.True(t, decoded.LineItemsTruncated)
	assert.Equal(t, 700, decoded.TotalLineItems)
	assert.Less(t, len(decoded.LineItems), 700)
}

func TestStatementService_AccountingConservationWithReversalsAndTimezoneReplay(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	periodStart := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	now := periodStart.Add(-24 * time.Hour)
	clock := func() time.Time { return now }

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Conservation Corp",
		OwnerUserID: 500,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	ledgerSvc := NewLedgerService(db, clock)

	// Prior-period deposit: opening balance = 10,000.
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "cons:dep:oct",
		OrganizationID: org.ID,
		AmountQuota:    10000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// In-period deposit: +5,000 (balance = 15,000).
	now = periodStart.Add(2 * 24 * time.Hour)
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "cons:dep:nov",
		OrganizationID: org.ID,
		AmountQuota:    5000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// In-period sale: -3,000 (balance = 12,000).
	now = periodStart.Add(4 * 24 * time.Hour)
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "cons:res:1",
		OrganizationID: org.ID,
		OperationID:    501,
		AmountQuota:    3000,
	})
	require.NoError(t, err)
	_, _, _, err = ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "cons:settle:1",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    501,
		CaptureQuota:   3000,
	})
	require.NoError(t, err)

	// In-period service refund: +500 (balance = 12,500).
	now = periodStart.Add(6 * 24 * time.Hour)
	_, err = ledgerSvc.RefundCharge(ctx, RefundChargeInput{
		BusinessKey:    "cons:ref:1",
		OrganizationID: org.ID,
		OperationID:    501,
		AmountQuota:    500,
	})
	require.NoError(t, err)

	// In-period chargeback (fully applied): -2,000 (balance = 10,500).
	now = periodStart.Add(8 * 24 * time.Hour)
	cbOp, err := ledgerSvc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:    "cons:cb:1",
		OrganizationID: org.ID,
		Type:           BillingOpTypeChargeback,
		RequestedQuota: 2000,
		Currency:       "USD",
	})
	require.NoError(t, err)
	assert.Equal(t, BillingOpStateApplied, cbOp.State)
	assert.Equal(t, int64(2000), cbOp.AppliedQuota)

	// In-period partial adjustment (reconciliation_required): requested 15,000, applied 10,500 (balance = 0).
	now = periodStart.Add(10 * 24 * time.Hour)
	adjOp, err := ledgerSvc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:    "cons:adj:1",
		OrganizationID: org.ID,
		Type:           BillingOpTypeAdjustment,
		RequestedQuota: 15000,
		Currency:       "USD",
	})
	require.NoError(t, err)
	assert.Equal(t, BillingOpStateReconcile, adjOp.State)
	assert.Equal(t, int64(10500), adjOp.AppliedQuota)
	assert.Equal(t, int64(4500), adjOp.UncoveredQuota)

	watermark := periodStart.Add(15 * 24 * time.Hour).Unix()
	now = time.Unix(watermark+10, 0)

	stmtSvc := NewStatementService(db, clock)
	stmtUTC, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "USD",
		BusinessTimezone:  "UTC",
		CutoffWatermarkAt: watermark,
		ActorUserID:       9001,
	})
	require.NoError(t, err)
	assert.False(t, stmtUTC.Replayed)
	assert.Equal(t, int64(10000), stmtUTC.OpeningBalanceQuota)
	assert.Equal(t, int64(5000-2000-10500), stmtUTC.DepositsQuota)
	assert.Equal(t, int64(3000), stmtUTC.GrossSalesQuota)
	assert.Equal(t, int64(500), stmtUTC.RefundsAndAdjustmentsQuota)
	assert.Equal(t, int64(2500), stmtUTC.NetSalesQuota)
	assert.Equal(t, int64(0), stmtUTC.ClosingBalanceQuota)
	assert.Equal(t, stmtUTC.ClosingBalanceQuota, stmtUTC.OpeningBalanceQuota+stmtUTC.DepositsQuota-stmtUTC.NetSalesQuota,
		"accounting conservation identity Opening + Deposits - NetSales == Closing must hold")

	// Same watermark + same timezone replays idempotently.
	replayUTC, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "USD",
		BusinessTimezone:  "UTC",
		CutoffWatermarkAt: watermark,
		ActorUserID:       9001,
	})
	require.NoError(t, err)
	assert.True(t, replayUTC.Replayed)
	assert.Equal(t, stmtUTC.PublicID, replayUTC.PublicID)

	// Same watermark + different BusinessTimezone must NOT replay; it supersedes v1 with v2.
	stmtShanghai, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "USD",
		BusinessTimezone:  "Asia/Shanghai",
		CutoffWatermarkAt: watermark,
		ActorUserID:       9001,
	})
	require.NoError(t, err)
	assert.False(t, stmtShanghai.Replayed)
	assert.Equal(t, 2, stmtShanghai.StatementVersion)
	assert.Equal(t, "Asia/Shanghai", stmtShanghai.BusinessTimezone)
	assert.NotEqual(t, stmtUTC.PublicID, stmtShanghai.PublicID)
}

func TestStatementService_UncoveredShortfallConservationAndLedgerGuards(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	periodStart := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	now := periodStart.Add(24 * time.Hour)
	clock := func() time.Time { return now }

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Shortfall Conservation Org",
		OwnerUserID: 600,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	ledgerSvc := NewLedgerService(db, clock)

	// Deposit 1,000 USD quota.
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "sf:dep:1",
		OrganizationID: org.ID,
		AmountQuota:    1000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// ApplyPaymentReversal must reject mismatched currency.
	_, err = ledgerSvc.ApplyPaymentReversal(ctx, PaymentReversalInput{
		BusinessKey:    "sf:rev:eur",
		OrganizationID: org.ID,
		Type:           BillingOpTypeAdjustment,
		RequestedQuota: 100,
		Currency:       "EUR",
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// Reserve 500 for op 601 with short TTL, then expire it.
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "sf:res:601",
		OrganizationID: org.ID,
		OperationID:    601,
		AmountQuota:    500,
		ExpiresAt:      now.Unix() + 60,
	})
	require.NoError(t, err)

	now = now.Add(2 * time.Minute)
	expired, err := ledgerSvc.ExpireStaleReservations(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, expired)

	// Spend 800 on op 602 (leaving available = 200).
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "sf:res:602",
		OrganizationID: org.ID,
		OperationID:    602,
		AmountQuota:    800,
	})
	require.NoError(t, err)
	_, _, _, err = ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "sf:settle:602",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    602,
		CaptureQuota:   800,
	})
	require.NoError(t, err)

	// Now settle expired op 601 for 500 -> collects remaining 200 and records UncoveredQuota = 300.
	_, bop601, _, err := ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "sf:settle:601",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    601,
		CaptureQuota:   500,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(200), bop601.AppliedQuota)
	assert.Equal(t, int64(300), bop601.UncoveredQuota)
	assert.Equal(t, BillingOpStateReconcile, bop601.State)

	watermark := now.Add(time.Hour).Unix()
	now = time.Unix(watermark+10, 0)
	stmtSvc := NewStatementService(db, clock)
	stmt, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		Currency:          "USD",
		BusinessTimezone:  "UTC",
		CutoffWatermarkAt: watermark,
		ActorUserID:       9001,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), stmt.OpeningBalanceQuota)
	assert.Equal(t, int64(1000), stmt.DepositsQuota)
	assert.Equal(t, int64(1300), stmt.GrossSalesQuota)
	assert.Equal(t, int64(300), stmt.UncoveredQuota)
	assert.Equal(t, int64(1000), stmt.NetSalesQuota)
	assert.Equal(t, int64(0), stmt.ClosingBalanceQuota)
	assert.Equal(t, stmt.ClosingBalanceQuota, stmt.OpeningBalanceQuota+stmt.DepositsQuota-stmt.NetSalesQuota)

	fetched, err := stmtSvc.GetMonthlyStatement(ctx, org.ID, stmt.PublicID)
	require.NoError(t, err)
	assert.Equal(t, int64(300), fetched.UncoveredQuota)

	var decoded canonicalStatementDocument
	require.NoError(t, common.UnmarshalJsonStr(stmt.CanonicalPayload, &decoded))
	assert.Equal(t, int64(300), decoded.Summary.UncoveredQuota)

	// UTF-8 rune-boundary safety for ledgerTruncateBytes.
	truncated := ledgerTruncateBytes("你好世界", 5)
	assert.True(t, utf8.ValidString(truncated))
	assert.Equal(t, "你", truncated)
}

func TestStatementService_MonotonicLedgerTimestampsAndProjectBudgetBridge(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Budget & Monotonic Org",
		OwnerUserID: 700,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	projPubID, err := NewPublicID(PrefixProject)
	require.NoError(t, err)
	proj := Project{
		PublicID:       projPubID,
		OrganizationID: org.ID,
		Name:           "Capped Project",
		BudgetConfig:   `{"soft_cap_quota":400,"hard_cap_quota":800,"monthly_cap_quota":600}`,
		Status:         StatusActive,
		Version:        1,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&proj).Error)

	ledgerSvc := NewLedgerService(db, clock)

	// First deposit at T0.
	t0 := now.Unix()
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "mono:dep:1",
		OrganizationID: org.ID,
		AmountQuota:    2000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// Move clock backward by 30 seconds; next ledger entry must remain monotonic (>= t0).
	now = now.Add(-30 * time.Second)
	scopes, err := ResolveProjectBudgetScopes(ctx, db, org.ID, proj.ID, now.Unix())
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	assert.Equal(t, BudgetScopeProject, scopes[0].ScopeType)
	assert.Equal(t, proj.ID, scopes[0].ScopeID)
	assert.Equal(t, "2026-11", scopes[0].PeriodKey)
	assert.Equal(t, int64(600), scopes[0].LimitQuota)
	assert.Equal(t, int64(600), scopes[0].HardCapQuota)
	assert.Equal(t, int64(400), scopes[0].SoftCapQuota)

	// Reserve 400 succeeds and auto-creates the monthly BudgetPeriod.
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "mono:res:1",
		OrganizationID: org.ID,
		OperationID:    701,
		AmountQuota:    400,
		BudgetScopes:   scopes,
	})
	require.NoError(t, err)

	// Second reservation of 250 exceeds effective cap 600 -> ErrBudgetExceeded.
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "mono:res:2",
		OrganizationID: org.ID,
		OperationID:    702,
		AmountQuota:    250,
		BudgetScopes:   scopes,
	})
	assert.ErrorIs(t, err, ErrBudgetExceeded)

	// Verify LedgerEntry timestamps are monotonically non-decreasing with entry_seq.
	var entries []LedgerEntry
	require.NoError(t, db.Where("organization_id = ?", org.ID).Order("entry_seq ASC").Find(&entries).Error)
	require.Len(t, entries, 2)
	assert.Equal(t, int64(1), entries[0].EntrySeq)
	assert.Equal(t, t0, entries[0].CreatedAt)
	assert.Equal(t, int64(2), entries[1].EntrySeq)
	assert.GreaterOrEqual(t, entries[1].CreatedAt, entries[0].CreatedAt)
}

func TestStatementService_ParsePeriodKeyBoundsStrictDigits(t *testing.T) {
	invalidKeys := []string{
		"",
		"2026-+1",
		"2026--1",
		"+026-01",
		"2026-1",
		"2026-00",
		"2026-13",
		"2026/01",
		"202a-01",
		"2026-0a",
		"2026-01-01",
	}
	for _, key := range invalidKeys {
		_, _, _, err := parsePeriodKeyBounds(key, "UTC")
		assert.ErrorIs(t, err, ErrInvalidInput, "expected ErrInvalidInput for period_key %q", key)
	}

	start, end, tz, err := parsePeriodKeyBounds("2026-01", "UTC")
	require.NoError(t, err)
	assert.Equal(t, "UTC", tz)
	assert.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), start)
	assert.Equal(t, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).Unix(), end)
}

func TestStatementService_NonUSDResolutionAndConcurrentSealIdempotency(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	periodStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := periodStart.Add(2 * 24 * time.Hour)
	clock := func() time.Time { return now }

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Euro Billing Org",
		OwnerUserID: 810,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	acctPubID, err := NewPublicID(ledgerPrefixAccount)
	require.NoError(t, err)
	acct := BillingAccount{
		PublicID:       acctPubID,
		OrganizationID: org.ID,
		Currency:       "EUR",
		Status:         BillingAccountStatusActive,
		NextEntrySeq:   1,
		Version:        1,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&acct).Error)
	require.NoError(t, db.Model(&Organization{}).Where("id = ?", org.ID).Update("billing_account_id", acct.ID).Error)

	ledgerSvc := NewLedgerService(db, clock)
	// Deposit with omitted currency must inherit EUR from the billing account.
	depOp, err := ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "eur:stmt:dep:1",
		OrganizationID: org.ID,
		AmountQuota:    8000,
	})
	require.NoError(t, err)
	assert.Equal(t, "EUR", depOp.Currency)

	now = periodStart.Add(5 * 24 * time.Hour)
	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "eur:stmt:res:1",
		OrganizationID: org.ID,
		OperationID:    811,
		AmountQuota:    2500,
	})
	require.NoError(t, err)
	_, _, _, err = ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "eur:stmt:settle:1",
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    811,
		CaptureQuota:   2500,
	})
	require.NoError(t, err)

	// Seal historical closed period with omitted Currency -> resolves EUR automatically and preserves conservation.
	now = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	watermark := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Unix()
	stmtSvc := NewStatementService(db, clock)

	const workers = 4
	results := make([]*MonthlyStatementView, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			results[i], errs[i] = stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
				OrganizationID:    org.ID,
				PeriodKey:         "2026-10",
				BusinessTimezone:  "UTC",
				CutoffWatermarkAt: watermark,
				ActorUserID:       810,
			})
		})
	}
	wg.Wait()

	var firstPubID, firstSHA string
	for i := range workers {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		assert.Equal(t, "EUR", results[i].Currency)
		assert.Equal(t, int64(8000), results[i].DepositsQuota)
		assert.Equal(t, int64(2500), results[i].GrossSalesQuota)
		assert.Equal(t, int64(2500), results[i].NetSalesQuota)
		assert.Equal(t, int64(0), results[i].OpeningBalanceQuota)
		assert.Equal(t, int64(5500), results[i].ClosingBalanceQuota)
		assert.Equal(t, results[i].ClosingBalanceQuota, results[i].OpeningBalanceQuota+results[i].DepositsQuota-results[i].NetSalesQuota)
		if i == 0 {
			firstPubID = results[i].PublicID
			firstSHA = results[i].ContentSHA256
		} else {
			assert.Equal(t, firstPubID, results[i].PublicID)
			assert.Equal(t, firstSHA, results[i].ContentSHA256)
		}
	}

	var stmtCount int64
	require.NoError(t, db.Model(&MonthlyStatement{}).Where("organization_id = ? AND period_key = ?", org.ID, "2026-10").Count(&stmtCount).Error)
	assert.Equal(t, int64(1), stmtCount)
}

func TestStatementService_GA11MonotonicWatermarkSafeCutoffAndChunkedStreaming(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	baseTs := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	stmtSvc := NewStatementService(db, func() time.Time { return now })

	org := Organization{
		PublicID:    "org_stmt_ga11",
		Name:        "GA11 Streaming Org",
		OwnerUserID: 910,
		CreatedAt:   baseTs,
		UpdatedAt:   baseTs,
	}
	require.NoError(t, db.Create(&org).Error)

	// Seed 1250 sale charges (> 1000 chunk size) + 1 same-second charge at exact now.Unix().
	const totalSeed = 1250
	charges := make([]ChargeRecord, 0, totalSeed+1)
	for i := range totalSeed {
		charges = append(charges, ChargeRecord{
			PublicID:       fmt.Sprintf("chg_ga11_stream_%04d", i),
			BusinessKey:    fmt.Sprintf("sale:ga11:stream:%d", i),
			RecordType:     ChargeTypeSale,
			OrganizationID: org.ID,
			ProjectID:      1,
			OperationID:    int64(i + 1),
			AmountQuota:    100,
			Currency:       "USD",
			CreatedAt:      baseTs + int64(i),
		})
	}
	// Same-second settlement at now.Unix() must be excluded when default safe cutoff (now-1) is used.
	charges = append(charges, ChargeRecord{
		PublicID:       "chg_ga11_same_sec",
		BusinessKey:    "sale:ga11:same_sec",
		RecordType:     ChargeTypeSale,
		OrganizationID: org.ID,
		ProjectID:      1,
		OperationID:    999999,
		AmountQuota:    50_000,
		Currency:       "USD",
		CreatedAt:      now.Unix(),
	})
	require.NoError(t, db.CreateInBatches(&charges, 250).Error)

	// 1. Default cutoff uses min(periodEnd, now-1) and streams all 1250 rows across 2 chunks.
	v1, err := stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID: org.ID,
		PeriodKey:      "2026-11",
		ActorUserID:    910,
	})
	require.NoError(t, err)
	assert.Equal(t, now.Unix()-1, v1.CutoffWatermarkAt, "default cutoff must be now-1 when period is still open")
	assert.Equal(t, int64(totalSeed), v1.TotalOperations)
	assert.Equal(t, int64(totalSeed*100), v1.GrossSalesQuota)
	assert.LessOrEqual(t, len(v1.CanonicalPayload), MaxP6TextBytes)

	var decoded canonicalStatementDocument
	require.NoError(t, common.UnmarshalJsonStr(v1.CanonicalPayload, &decoded))
	assert.True(t, decoded.LineItemsTruncated)
	assert.Equal(t, totalSeed, decoded.TotalLineItems)
	assert.LessOrEqual(t, len(decoded.LineItems), statementLineItemPreviewCap)

	// 2. Monotonic watermark: retrograde CutoffWatermarkAt < v1.CutoffWatermarkAt must fail with ErrConflict.
	_, err = stmtSvc.SealMonthlyStatement(ctx, SealMonthlyStatementInput{
		OrganizationID:    org.ID,
		PeriodKey:         "2026-11",
		CutoffWatermarkAt: v1.CutoffWatermarkAt - 60,
		ActorUserID:       910,
	})
	require.ErrorIs(t, err, ErrConflict)
}
