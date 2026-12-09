package maas

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestVendorReconciliation_ImportMatchApproveAndZeroCustomerMutation(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Set up an organization with an active billing account, a settled customer sale, and two attempts with cost charges.
	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Customer Org",
		OwnerUserID: 300,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	ledgerSvc := NewLedgerService(db, clock)
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "dep:vrec:1",
		OrganizationID: org.ID,
		AmountQuota:    50000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	opPubID, err := NewPublicID(opPublicIDPrefix)
	require.NoError(t, err)
	op := Operation{
		PublicID:       opPubID,
		RootRequestID:  "req_root_vrec",
		RequestID:      "req_vrec",
		OrganizationID: org.ID,
		ProjectID:      77,
		OperationType:  OperationChat,
		Scenario:       DefaultScenario,
		RequestedModel: "gpt-4o",
		PayloadHash:    SHA256Hex("payload"),
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&op).Error)

	_, _, err = ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "res:vrec:op1",
		OrganizationID: org.ID,
		OperationID:    op.ID,
		AmountQuota:    3000,
	})
	require.NoError(t, err)
	_, _, saleCharge, err := ledgerSvc.SettleReservation(ctx, SettleReservationInput{
		BusinessKey:    "settle:vrec:op1",
		OrganizationID: org.ID,
		ProjectID:      77,
		OperationID:    op.ID,
		CaptureQuota:   2500,
	})
	require.NoError(t, err)

	att1 := OperationAttempt{
		OperationID:       op.ID,
		AttemptNo:         1,
		BindingID:         1,
		ChannelID:         1,
		ProviderRequestID: "prov_req_exact_001",
		SubmitState:       AttemptSubmitSucceeded,
		ActualCostQuota:   1000,
		CreatedAt:         now.Unix(),
		UpdatedAt:         now.Unix(),
	}
	require.NoError(t, db.Create(&att1).Error)

	att2 := OperationAttempt{
		OperationID:     op.ID,
		AttemptNo:       2,
		BindingID:       1,
		ChannelID:       1,
		ProviderTaskID:  "prov_task_var_002",
		SubmitState:     AttemptSubmitSucceeded,
		ActualCostQuota: 1200,
		CreatedAt:       now.Unix(),
		UpdatedAt:       now.Unix(),
	}
	require.NoError(t, db.Create(&att2).Error)

	cost1PubID, err := NewPublicID(ledgerPrefixCharge)
	require.NoError(t, err)
	cost1 := ChargeRecord{
		PublicID:       cost1PubID,
		BusinessKey:    "cost:vrec:att1",
		RecordType:     ChargeTypeCost,
		OrganizationID: org.ID,
		ProjectID:      77,
		OperationID:    op.ID,
		AttemptID:      att1.ID,
		AmountQuota:    1000,
		Currency:       "USD",
		CreatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&cost1).Error)

	cost2PubID, err := NewPublicID(ledgerPrefixCharge)
	require.NoError(t, err)
	cost2 := ChargeRecord{
		PublicID:       cost2PubID,
		BusinessKey:    "cost:vrec:att2",
		RecordType:     ChargeTypeCost,
		OrganizationID: org.ID,
		ProjectID:      77,
		OperationID:    op.ID,
		AttemptID:      att2.ID,
		AmountQuota:    1200,
		Currency:       "USD",
		CreatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&cost2).Error)

	// Snapshot customer financial state before any vendor reconciliation actions.
	var acctBefore BillingAccount
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acctBefore).Error)
	var ledgerCountBefore int64
	require.NoError(t, db.Model(&LedgerEntry{}).Where("organization_id = ?", org.ID).Count(&ledgerCountBefore).Error)
	var billingOpCountBefore int64
	require.NoError(t, db.Model(&BillingOperation{}).Where("organization_id = ?", org.ID).Count(&billingOpCountBefore).Error)
	var saleCountBefore int64
	require.NoError(t, db.Model(&ChargeRecord{}).Where("record_type = ?", ChargeTypeSale).Count(&saleCountBefore).Error)

	vrecSvc := NewVendorReconciliationService(db, clock)

	importInput := ImportVendorBillInput{
		VendorAccount:    "openai-enterprise-1",
		PeriodKey:        "2026-11",
		ImportBatchKey:   "inv-2026-11-001",
		Currency:         "USD",
		SourceCurrency:   "USD",
		EvidenceRef:      "oss://finance/bills/2026-11/openai.csv",
		ImportedByUserID: 8001,
		Items: []VendorBillLineInput{
			{
				LineKey:           "line-exact",
				MatchMode:         VendorMatchModeAttempt,
				ProviderRequestID: "prov_req_exact_001",
				ModelName:         "gpt-4o",
				VendorCurrency:    "USD",
				VendorAmountStr:   "0.0020",
				VendorCostQuota:   1000,
			},
			{
				LineKey:         "line-variance",
				MatchMode:       VendorMatchModeAttempt,
				ProviderTaskID:  "prov_task_var_002",
				ModelName:       "gpt-4o",
				VendorCurrency:  "USD",
				VendorAmountStr: "0.0031",
				VendorCostQuota: 1550, // variance = +350
			},
			{
				LineKey:           "line-unmatched",
				MatchMode:         VendorMatchModeAttempt,
				ProviderRequestID: "prov_req_unknown_999",
				ModelName:         "gpt-4o",
				VendorCurrency:    "USD",
				VendorAmountStr:   "0.0010",
				VendorCostQuota:   500, // variance = +500
			},
			{
				LineKey:         "line-summary",
				MatchMode:       VendorMatchModeSummary,
				ModelName:       "gpt-4o",
				VendorCurrency:  "USD",
				VendorAmountStr: "0.0044",
				VendorCostQuota: 2200, // matches cost1 (1000) + cost2 (1200) = 2200
			},
		},
	}

	batch1, err := vrecSvc.ImportVendorBillBatch(ctx, importInput)
	require.NoError(t, err)
	assert.False(t, batch1.Replayed)
	assert.Equal(t, 4, batch1.TotalItems)
	assert.Equal(t, 2, batch1.MatchedItems)     // line-exact + line-summary
	assert.Equal(t, 1, batch1.UnmatchedItems)   // line-unmatched
	assert.Equal(t, 1, batch1.DiscrepancyItems) // line-variance
	assert.Equal(t, int64(5250), batch1.TotalVendorAmount)
	assert.Equal(t, int64(4400), batch1.TotalInternalCostQuota)
	assert.Equal(t, int64(850), batch1.TotalVarianceQuota)

	// Section 3.7 Idempotent Re-Import: same (vendor_account, period_key, import_batch_key) returns Replayed=true, zero duplicate items.
	batchReplay, err := vrecSvc.ImportVendorBillBatch(ctx, importInput)
	require.NoError(t, err)
	assert.True(t, batchReplay.Replayed)
	assert.Equal(t, batch1.PublicID, batchReplay.PublicID)

	var totalItemsInDB int64
	require.NoError(t, db.Model(&VendorReconciliationItem{}).Where("batch_id = ?", batch1.ID).Count(&totalItemsInDB).Error)
	assert.Equal(t, int64(4), totalItemsInDB, "re-import must not create duplicate items")

	// List batches, get batch, and list items.
	batchList, err := vrecSvc.ListVendorBatches(ctx, ListVendorBatchesInput{
		VendorAccount: "openai-enterprise-1",
		PeriodKey:     "2026-11",
		Page:          PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), batchList.Total)

	gotBatch, err := vrecSvc.GetVendorBatch(ctx, batch1.PublicID)
	require.NoError(t, err)
	assert.Equal(t, batch1.PublicID, gotBatch.PublicID)

	itemPage, err := vrecSvc.ListVendorBatchItems(ctx, ListVendorBatchItemsInput{
		BatchPublicID: batch1.PublicID,
		Page:          PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	require.Len(t, itemPage.Items, 4)

	var varianceItem, unmatchedItem VendorReconciliationItemView
	for _, it := range itemPage.Items {
		switch it.LineKey {
		case "line-variance":
			varianceItem = it
		case "line-unmatched":
			unmatchedItem = it
		}
	}
	require.NotEmpty(t, varianceItem.PublicID)
	assert.Equal(t, VendorMatchStatusVariance, varianceItem.MatchStatus)
	assert.Equal(t, int64(350), varianceItem.VarianceQuota)
	assert.Equal(t, op.ID, varianceItem.OperationID)
	assert.Equal(t, att2.ID, varianceItem.AttemptID)

	// Stale ExpectedVersion must fail with ErrVersionConflict.
	_, err = vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    varianceItem.PublicID,
		Decision:        VendorApprovalDecisionApprove,
		ExpectedVersion: 99,
		ActorUserID:     8002,
	})
	assert.ErrorIs(t, err, ErrVersionConflict)

	// Approve variance item -> appends ONLY ONE procurement adjustment ChargeRecord.
	approved1, err := vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    varianceItem.PublicID,
		Decision:        VendorApprovalDecisionApprove,
		EvidenceNote:    "Vendor tier surcharge verified against invoice PDF",
		ExpectedVersion: varianceItem.Version,
		ActorUserID:     8002,
	})
	require.NoError(t, err)
	assert.False(t, approved1.Replayed)
	assert.Equal(t, VendorApprovalStatusApproved, approved1.ApprovalStatus)
	assert.Greater(t, approved1.AdjustmentChargeRecordID, int64(0))
	assert.Equal(t, varianceItem.Version+1, approved1.Version)

	// Re-approve the same item -> strictly idempotent (Replayed=true, same AdjustmentChargeRecordID, zero duplicate ChargeRecords).
	approvedReplay, err := vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    varianceItem.PublicID,
		Decision:        VendorApprovalDecisionApprove,
		EvidenceNote:    "duplicate click",
		ExpectedVersion: varianceItem.Version,
		ActorUserID:     8002,
	})
	require.NoError(t, err)
	assert.True(t, approvedReplay.Replayed)
	assert.Equal(t, approved1.AdjustmentChargeRecordID, approvedReplay.AdjustmentChargeRecordID)

	// Rejecting an already approved item returns ErrConflict.
	_, err = vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID: varianceItem.PublicID,
		Decision:     VendorApprovalDecisionReject,
		ActorUserID:  8002,
	})
	assert.ErrorIs(t, err, ErrConflict)

	// Verify the procurement adjustment ChargeRecord details.
	var adjRecords []ChargeRecord
	require.NoError(t, db.Where("record_type = ?", ChargeRecordTypeAdjustment).Find(&adjRecords).Error)
	require.Len(t, adjRecords, 1, "repeated approval must produce exactly one procurement adjustment ChargeRecord")
	adj := adjRecords[0]
	assert.Equal(t, approved1.AdjustmentChargeRecordID, adj.ID)
	assert.Equal(t, "vrec:adj:"+varianceItem.PublicID, adj.BusinessKey)
	assert.Equal(t, int64(350), adj.AmountQuota)
	assert.Equal(t, cost2.ID, adj.CorrectionOfID)

	var usageMeta map[string]any
	require.NoError(t, common.UnmarshalJsonStr(adj.UsageSnapshot, &usageMeta))
	assert.Equal(t, "procurement_adjustment", usageMeta["direction"])
	assert.Equal(t, "vendor_reconciliation", usageMeta["scope"])

	// Reject unmatched item -> no adjustment ChargeRecord created, and re-reject is idempotent.
	rejected1, err := vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    unmatchedItem.PublicID,
		Decision:        VendorApprovalDecisionReject,
		EvidenceNote:    "Duplicate vendor line disputed with supplier",
		ExpectedVersion: unmatchedItem.Version,
		ActorUserID:     8002,
	})
	require.NoError(t, err)
	assert.False(t, rejected1.Replayed)
	assert.Equal(t, VendorApprovalStatusRejected, rejected1.ApprovalStatus)
	assert.Equal(t, int64(0), rejected1.AdjustmentChargeRecordID)

	rejectedReplay, err := vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID: unmatchedItem.PublicID,
		Decision:     VendorApprovalDecisionReject,
		ActorUserID:  8002,
	})
	require.NoError(t, err)
	assert.True(t, rejectedReplay.Replayed)

	// CRITICAL SECTION 3.7 INVARIANT: ZERO mutation to customer BillingAccount, LedgerEntry, BillingOperation, or sale ChargeRecord!
	var acctAfter BillingAccount
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&acctAfter).Error)
	assert.Equal(t, acctBefore.AvailableQuota, acctAfter.AvailableQuota)
	assert.Equal(t, acctBefore.ReservedQuota, acctAfter.ReservedQuota)
	assert.Equal(t, acctBefore.Version, acctAfter.Version)
	assert.Equal(t, acctBefore.NextEntrySeq, acctAfter.NextEntrySeq)

	var ledgerCountAfter int64
	require.NoError(t, db.Model(&LedgerEntry{}).Where("organization_id = ?", org.ID).Count(&ledgerCountAfter).Error)
	assert.Equal(t, ledgerCountBefore, ledgerCountAfter)

	var billingOpCountAfter int64
	require.NoError(t, db.Model(&BillingOperation{}).Where("organization_id = ?", org.ID).Count(&billingOpCountAfter).Error)
	assert.Equal(t, billingOpCountBefore, billingOpCountAfter)

	var saleCountAfter int64
	require.NoError(t, db.Model(&ChargeRecord{}).Where("record_type = ?", ChargeTypeSale).Count(&saleCountAfter).Error)
	assert.Equal(t, saleCountBefore, saleCountAfter)

	var reloadedSale ChargeRecord
	require.NoError(t, db.First(&reloadedSale, saleCharge.ID).Error)
	assert.Equal(t, saleCharge.AmountQuota, reloadedSale.AmountQuota)
}

func TestVendorReconciliation_MigrateLegacyBalanceIdempotency(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Migrating Legacy Tenant",
		OwnerUserID: 400,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	vrecSvc := NewVendorReconciliationService(db, clock)
	ledgerSvc := NewLedgerService(db, clock)

	// Validation checks.
	_, err = vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     42,
		AmountQuota:      0,
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-ops",
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	_, err = vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     42,
		AmountQuota:      1000,
		FundingSource:    "invalid_source",
		ResponsibleParty: "finance-ops",
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	_, err = vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     42,
		AmountQuota:      1000,
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "   ",
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// 1. Migrate legacy_paid balance.
	paidInput := MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     42,
		AmountQuota:      125000,
		Currency:         "USD",
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-migration-owner",
		ReferenceNote:    "Cutover batch #1 from legacy user 42",
		ActorUserID:      9001,
	}
	res1, err := vrecSvc.MigrateLegacyBalance(ctx, paidInput)
	require.NoError(t, err)
	assert.False(t, res1.Replayed)
	assert.Equal(t, "migrate:legacy:user:42:legacy_paid", res1.BusinessKey)
	assert.Equal(t, int64(125000), res1.AmountQuota)
	assert.Equal(t, int64(125000), res1.AvailableAfter)

	// 2. Repeat exact same migration -> strictly idempotent, zero double credit.
	resReplay, err := vrecSvc.MigrateLegacyBalance(ctx, paidInput)
	require.NoError(t, err)
	assert.True(t, resReplay.Replayed)
	assert.Equal(t, res1.BillingOperationID, resReplay.BillingOperationID)
	assert.Equal(t, res1.BillingOpPublicID, resReplay.BillingOpPublicID)
	assert.Equal(t, int64(125000), resReplay.AvailableAfter)

	// 3. Repeat same (legacy_user, funding_source) with DIFFERENT amount -> ErrBillingIntentMismatch.
	badInput := paidInput
	badInput.AmountQuota = 999999
	_, err = vrecSvc.MigrateLegacyBalance(ctx, badInput)
	assert.ErrorIs(t, err, ErrBillingIntentMismatch)

	// 3b. Attempting to migrate the same (legacy_user, funding_source) into a SECOND org must fail with ErrBillingIntentMismatch.
	org2PubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org2 := Organization{
		PublicID:    org2PubID,
		Name:        "Second Tenant Org",
		OwnerUserID: 401,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org2).Error)
	crossOrgInput := paidInput
	crossOrgInput.OrganizationID = org2.ID
	_, err = vrecSvc.MigrateLegacyBalance(ctx, crossOrgInput)
	assert.ErrorIs(t, err, ErrBillingIntentMismatch)

	// 4. Separate legacy_grant migration for the same legacy user succeeds with distinct BusinessKey.
	grantRes, err := vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     42,
		AmountQuota:      25000,
		Currency:         "USD",
		FundingSource:    LegacyFundingSourceGrant,
		ResponsibleParty: "growth-ops",
		ReferenceNote:    "Promo grant carryover",
		ActorUserID:      9001,
	})
	require.NoError(t, err)
	assert.False(t, grantRes.Replayed)
	assert.Equal(t, "migrate:legacy:user:42:legacy_grant", grantRes.BusinessKey)
	assert.Equal(t, int64(150000), grantRes.AvailableAfter)

	// 5. LegacyUserQuotaDebiter hook is invoked once on new migration, skipped on replay, and blocks insufficient balance.
	debited := make(map[int64]int64)
	legacyBalances := map[int64]int64{99: 10000}
	SetDefaultLegacyUserQuotaDebiter(func(_ context.Context, legacyUserID, amountQuota int64) error {
		if legacyBalances[legacyUserID] < amountQuota {
			return ErrInsufficientFunds
		}
		legacyBalances[legacyUserID] -= amountQuota
		debited[legacyUserID] += amountQuota
		return nil
	})
	defer SetDefaultLegacyUserQuotaDebiter(nil)

	// Over-migrating beyond legacy balance fails with ErrInsufficientFunds and does not credit org.
	_, err = vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   org2.ID,
		LegacyUserID:     99,
		AmountQuota:      50000,
		Currency:         "USD",
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-ops",
		ActorUserID:      9001,
	})
	assert.ErrorIs(t, err, ErrInsufficientFunds)
	assert.Equal(t, int64(10000), legacyBalances[99])

	// Valid migration debits legacy user once; replay does NOT debit again.
	migIn := MigrateLegacyBalanceInput{
		OrganizationID:   org2.ID,
		LegacyUserID:     99,
		AmountQuota:      6000,
		Currency:         "USD",
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-ops",
		ActorUserID:      9001,
	}
	migRes, err := vrecSvc.MigrateLegacyBalance(ctx, migIn)
	require.NoError(t, err)
	assert.False(t, migRes.Replayed)
	assert.Equal(t, int64(4000), legacyBalances[99])
	assert.Equal(t, int64(6000), debited[99])

	migReplay, err := vrecSvc.MigrateLegacyBalance(ctx, migIn)
	require.NoError(t, err)
	assert.True(t, migReplay.Replayed)
	assert.Equal(t, int64(4000), legacyBalances[99], "replay must not re-debit legacy user quota")
	assert.Equal(t, int64(6000), debited[99])

	// Verify account balance and ledger reconciliation.
	summary, err := ledgerSvc.GetAccountSummary(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(150000), summary.Account.AvailableQuota)
	recon, err := ledgerSvc.ReconcileAccount(ctx, summary.Account.ID)
	require.NoError(t, err)
	assert.False(t, recon.Drifted)
	assert.Equal(t, int64(150000), recon.ActualAvailable)
}

func TestVendorReconciliation_BoundsSummaryCurrencyAndAutoClose(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	vrecSvc := NewVendorReconciliationService(db, clock)

	// 1. 500-item batch cap: 501 items must be rejected with ErrInvalidInput.
	tooManyItems := make([]VendorBillLineInput, maxVendorBatchItems+1)
	for i := range tooManyItems {
		tooManyItems[i] = VendorBillLineInput{
			LineKey:         "line-" + string(rune('a'+i%26)) + "-" + time.Duration(i).String(),
			VendorCostQuota: 10,
		}
	}
	_, err := vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:  "vendor-cap",
		PeriodKey:      "2026-11",
		ImportBatchKey: "batch-too-many",
		Items:          tooManyItems,
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// 2. Single-item VendorCostQuota > MaxWalletQuota rejected.
	_, err = vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:  "vendor-cap",
		PeriodKey:      "2026-11",
		ImportBatchKey: "batch-single-overflow",
		Items: []VendorBillLineInput{
			{LineKey: "line-1", VendorCostQuota: int64(common.MaxWalletQuota) + 1},
		},
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// 3. Cumulative VendorCostQuota overflow across items rejected.
	_, err = vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:  "vendor-cap",
		PeriodKey:      "2026-11",
		ImportBatchKey: "batch-sum-overflow",
		Items: []VendorBillLineInput{
			{LineKey: "line-1", VendorCostQuota: int64(common.MaxWalletQuota)},
			{LineKey: "line-2", VendorCostQuota: 1},
		},
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// 4. Summary mode currency filter: only cost charges matching batch.Currency are summed.
	opPubID, err := NewPublicID(opPublicIDPrefix)
	require.NoError(t, err)
	op := Operation{
		PublicID:       opPubID,
		RootRequestID:  "req_curr_root",
		RequestID:      "req_curr",
		OrganizationID: 1,
		ProjectID:      1,
		OperationType:  OperationChat,
		Scenario:       DefaultScenario,
		RequestedModel: "gpt-curr-test",
		PayloadHash:    SHA256Hex("curr"),
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&op).Error)

	usdPub, err := NewPublicID(ledgerPrefixCharge)
	require.NoError(t, err)
	require.NoError(t, db.Create(&ChargeRecord{
		PublicID:       usdPub,
		BusinessKey:    "cost:curr:usd",
		RecordType:     ChargeTypeCost,
		OrganizationID: 1,
		ProjectID:      1,
		OperationID:    op.ID,
		AmountQuota:    1000,
		Currency:       "USD",
		CreatedAt:      now.Unix(),
	}).Error)

	eurPub, err := NewPublicID(ledgerPrefixCharge)
	require.NoError(t, err)
	require.NoError(t, db.Create(&ChargeRecord{
		PublicID:       eurPub,
		BusinessKey:    "cost:curr:eur",
		RecordType:     ChargeTypeCost,
		OrganizationID: 1,
		ProjectID:      1,
		OperationID:    op.ID,
		AmountQuota:    5000,
		Currency:       "EUR",
		CreatedAt:      now.Unix(),
	}).Error)

	batch, err := vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:    "vendor-close",
		PeriodKey:        "2026-11",
		ImportBatchKey:   "batch-curr-close",
		Currency:         "USD",
		ImportedByUserID: 9001,
		Items: []VendorBillLineInput{
			{
				LineKey:         "line-summary-usd",
				MatchMode:       VendorMatchModeSummary,
				ModelName:       "gpt-curr-test",
				VendorCostQuota: 1000,
			},
			{
				LineKey:           "line-unmatched-2",
				MatchMode:         VendorMatchModeAttempt,
				ProviderRequestID: "req_does_not_exist",
				VendorCostQuota:   250,
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, VendorBatchStatusImported, batch.Status)
	assert.Equal(t, 1, batch.Version)
	assert.Equal(t, 1, batch.MatchedItems, "USD summary line must exclude EUR cost record and match exactly 1000")
	assert.Equal(t, int64(1000), batch.TotalInternalCostQuota)

	itemsPage, err := vrecSvc.ListVendorBatchItems(ctx, ListVendorBatchItemsInput{
		BatchPublicID: batch.PublicID,
		Page:          PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	require.Len(t, itemsPage.Items, 2)

	// 5. Auto-close batch when last pending item is resolved.
	now = now.Add(5 * time.Minute)
	_, err = vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    itemsPage.Items[0].PublicID,
		Decision:        VendorApprovalDecisionApprove,
		ExpectedVersion: itemsPage.Items[0].Version,
		ActorUserID:     9002,
	})
	require.NoError(t, err)

	midBatch, err := vrecSvc.GetVendorBatch(ctx, batch.PublicID)
	require.NoError(t, err)
	assert.Equal(t, VendorBatchStatusImported, midBatch.Status, "batch must remain open while pending items remain")
	assert.Equal(t, 1, midBatch.Version)

	now = now.Add(5 * time.Minute)
	_, err = vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    itemsPage.Items[1].PublicID,
		Decision:        VendorApprovalDecisionReject,
		ExpectedVersion: itemsPage.Items[1].Version,
		ActorUserID:     9002,
	})
	require.NoError(t, err)

	closedBatch, err := vrecSvc.GetVendorBatch(ctx, batch.PublicID)
	require.NoError(t, err)
	assert.Equal(t, VendorBatchStatusClosed, closedBatch.Status, "batch must auto-close when 0 pending items remain")
	assert.Equal(t, 2, closedBatch.Version)
	assert.Equal(t, now.Unix(), closedBatch.UpdatedAt)
}

func TestVendorReconciliation_MigrateLegacyBalanceAtomicTxAndPostCommit(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	type legacyTestUser struct {
		ID    int64 `gorm:"primaryKey"`
		Quota int64 `gorm:"not null"`
	}
	require.NoError(t, db.AutoMigrate(&legacyTestUser{}))
	require.NoError(t, db.Create(&legacyTestUser{ID: 501, Quota: 10000}).Error)
	require.NoError(t, db.Create(&legacyTestUser{ID: 502, Quota: 10000}).Error)

	ctx := context.Background()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	vrecSvc := NewVendorReconciliationService(db, func() time.Time { return now })

	orgPubID, err := NewPublicID(PrefixOrganization)
	require.NoError(t, err)
	org := Organization{
		PublicID:    orgPubID,
		Name:        "Atomic Migration Org",
		OwnerUserID: 501,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	txDebitCalls := 0
	postCommitCalls := 0
	SetDefaultLegacyUserQuotaTxDebiter(func(ctx context.Context, tx *gorm.DB, legacyUserID, amountQuota int64) error {
		txDebitCalls++
		res := tx.WithContext(ctx).Model(&legacyTestUser{}).
			Where("id = ? AND quota >= ?", legacyUserID, amountQuota).
			Update("quota", gorm.Expr("quota - ?", amountQuota))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrInsufficientFunds
		}
		return nil
	})
	SetDefaultLegacyUserQuotaPostCommit(func(_ context.Context, _, _ int64) {
		postCommitCalls++
	})
	t.Cleanup(func() {
		SetDefaultLegacyUserQuotaTxDebiter(nil)
		SetDefaultLegacyUserQuotaPostCommit(nil)
	})

	// 1. Atomic rollback: inject failure on BillingOperation create after txDebiter ran.
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail-bop-create", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == (BillingOperation{}).TableName() {
			tx.AddError(errors.New("injected deposit failure"))
		}
	}))
	_, err = vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     501,
		AmountQuota:      4000,
		Currency:         "USD",
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-ops",
		ActorUserID:      9001,
	})
	require.Error(t, err)
	require.NoError(t, db.Callback().Create().Remove("test:fail-bop-create"))

	var u501 legacyTestUser
	require.NoError(t, db.First(&u501, 501).Error)
	assert.Equal(t, int64(10000), u501.Quota, "legacy user quota debit must roll back atomically on Deposit failure")
	assert.Equal(t, 0, postCommitCalls, "postCommit must not run when transaction rolls back")

	// 2. Successful migration debits inside tx and invokes postCommit once; replay invokes neither.
	txDebitCalls = 0
	in := MigrateLegacyBalanceInput{
		OrganizationID:   org.ID,
		LegacyUserID:     502,
		AmountQuota:      6000,
		Currency:         "USD",
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-ops",
		ActorUserID:      9001,
	}
	res1, err := vrecSvc.MigrateLegacyBalance(ctx, in)
	require.NoError(t, err)
	assert.False(t, res1.Replayed)
	assert.Equal(t, 1, txDebitCalls)
	assert.Equal(t, 1, postCommitCalls)

	var u502 legacyTestUser
	require.NoError(t, db.First(&u502, 502).Error)
	assert.Equal(t, int64(4000), u502.Quota)

	res2, err := vrecSvc.MigrateLegacyBalance(ctx, in)
	require.NoError(t, err)
	assert.True(t, res2.Replayed)
	assert.Equal(t, 1, txDebitCalls, "replay must not re-run txDebiter")
	assert.Equal(t, 1, postCommitCalls, "replay must not re-run postCommit")
}

func TestVendorReconciliation_SummarySQLAggregateLargeSetColumnBoundsAndNonUSDMigration(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	vrecSvc := NewVendorReconciliationService(db, func() time.Time { return now })

	// 1. Validate MySQL 5.7.8 767B composite index column width limits (vendor_account<=96, import_batch_key<=76).
	_, err := vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:  strings.Repeat("v", 97),
		PeriodKey:      "2026-11",
		ImportBatchKey: "batch-ok",
		Items:          []VendorBillLineInput{{LineKey: "l1", VendorCostQuota: 10}},
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	_, err = vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:  "vendor-ok",
		PeriodKey:      "2026-11",
		ImportBatchKey: strings.Repeat("b", 77),
		Items:          []VendorBillLineInput{{LineKey: "l1", VendorCostQuota: 10}},
	})
	assert.ErrorIs(t, err, ErrInvalidInput)

	// 2. Summary SQL aggregate across 600 operations (exceeding old 500 chunk size) with populated TEXT blobs.
	const opCount = 600
	ops := make([]Operation, 0, opCount)
	for i := range opCount {
		ops = append(ops, Operation{
			PublicID:          fmt.Sprintf("op_vrec_sum_%04d", i),
			RootRequestID:     fmt.Sprintf("req_vrec_sum_%04d", i),
			RequestID:         fmt.Sprintf("req_vrec_sum_%04d", i),
			OrganizationID:    1,
			ProjectID:         1,
			OperationType:     OperationChat,
			Scenario:          DefaultScenario,
			RequestedModel:    "gpt-summary-bulk",
			PayloadHash:       SHA256Hex(fmt.Sprintf("bulk-%d", i)),
			AdmissionSnapshot: strings.Repeat("x", 1024),
			CreatedAt:         now.Unix() + int64(i),
			UpdatedAt:         now.Unix() + int64(i),
		})
	}
	require.NoError(t, db.CreateInBatches(&ops, 200).Error)

	charges := make([]ChargeRecord, 0, opCount)
	for i, op := range ops {
		charges = append(charges, ChargeRecord{
			PublicID:       fmt.Sprintf("chg_vrec_sum_%04d", i),
			BusinessKey:    fmt.Sprintf("cost:vrec:bulk:%d", i),
			RecordType:     ChargeTypeCost,
			OrganizationID: 1,
			ProjectID:      1,
			OperationID:    op.ID,
			AmountQuota:    100,
			Currency:       "USD",
			UsageSnapshot:  strings.Repeat("u", 1024),
			PriceSnapshot:  strings.Repeat("p", 1024),
			CreatedAt:      now.Unix() + int64(i),
		})
	}
	require.NoError(t, db.CreateInBatches(&charges, 200).Error)

	batch, err := vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:    strings.Repeat("a", 96),
		PeriodKey:        "2026-11",
		ImportBatchKey:   strings.Repeat("k", 76),
		Currency:         "USD",
		ImportedByUserID: 9001,
		Items: []VendorBillLineInput{
			{
				LineKey:         "line-bulk-summary",
				MatchMode:       VendorMatchModeSummary,
				ModelName:       "gpt-summary-bulk",
				VendorCostQuota: opCount * 100,
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, VendorBatchStatusMatched, batch.Status)
	assert.Equal(t, 1, batch.MatchedItems)
	assert.Equal(t, int64(opCount*100), batch.TotalInternalCostQuota)
	assert.Equal(t, int64(0), batch.TotalVarianceQuota)

	// 3. MigrateLegacyBalance with omitted currency inherits non-USD billing account currency.
	eurOrg := Organization{
		PublicID:    "org_eur_legacy_mig",
		Name:        "EUR Legacy Org",
		OwnerUserID: 950,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&eurOrg).Error)
	eurAcct := BillingAccount{
		PublicID:       "acct_eur_legacy_mig",
		OrganizationID: eurOrg.ID,
		Currency:       "EUR",
		Status:         BillingAccountStatusActive,
		NextEntrySeq:   1,
		Version:        1,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&eurAcct).Error)
	require.NoError(t, db.Model(&Organization{}).Where("id = ?", eurOrg.ID).Update("billing_account_id", eurAcct.ID).Error)

	migRes, err := vrecSvc.MigrateLegacyBalance(ctx, MigrateLegacyBalanceInput{
		OrganizationID:   eurOrg.ID,
		LegacyUserID:     951,
		AmountQuota:      4200,
		FundingSource:    LegacyFundingSourcePaid,
		ResponsibleParty: "finance-ops",
		ActorUserID:      9001,
	})
	require.NoError(t, err)
	assert.Equal(t, "EUR", migRes.Currency)
	assert.Equal(t, int64(4200), migRes.AvailableAfter)
}

func TestVendorReconciliation_GA11ScopingUpstreamModelCurrencyFallbackAndZeroVariance(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	novMid := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	decApprove := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	now := novMid
	vrecSvc := NewVendorReconciliationService(db, func() time.Time { return now })

	// 1. Summary mode must reject empty model_name with ErrInvalidInput.
	_, err := vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:  "openai-prod",
		PeriodKey:      "2026-11",
		ImportBatchKey: "batch-empty-model",
		Items: []VendorBillLineInput{{
			LineKey:         "sum-no-model",
			MatchMode:       VendorMatchModeSummary,
			ModelName:       "   ",
			VendorCostQuota: 100,
		}},
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// 2. Summary mode matches by EndpointBinding.UpstreamModel AND filters by ChargeRecord.CreatedAt.
	eurRev := PriceRevision{
		PublicID:          "pr_vrec_eur_cost",
		Kind:              PriceKindCost,
		TargetType:        PriceTargetEndpointBinding,
		TargetID:          99,
		Revision:          "v1",
		Expression:        "1",
		ExpressionVersion: "v1",
		Unit:              "tokens",
		Currency:          "EUR",
		QuotaPerUnit:      500_000,
		RoundingMode:      RoundingModeHalfUp,
		Status:            PriceStatusPublished,
		CreatedAt:         novMid.Unix(),
		UpdatedAt:         novMid.Unix(),
	}
	require.NoError(t, db.Create(&eurRev).Error)

	binding := EndpointBinding{
		PublicID:              "bnd_vrec_upstream",
		RevisionID:            1,
		ChannelID:             1,
		UpstreamModel:         "gpt-4o-2026-11-upstream",
		Protocol:              "openai",
		ProviderNamespaceHash: SHA256Hex("openai"),
		ConfigFingerprint:     SHA256Hex("cfg"),
		CostPriceRevisionID:   eurRev.ID,
		Status:                BindingStatusActive,
		CreatedAt:             novMid.Unix(),
		UpdatedAt:             novMid.Unix(),
	}
	require.NoError(t, db.Create(&binding).Error)

	op := Operation{
		PublicID:       "op_vrec_upstream",
		RootRequestID:  "req_vrec_up",
		RequestID:      "req_vrec_up",
		OrganizationID: 1,
		ProjectID:      1,
		OperationType:  OperationChat,
		Scenario:       DefaultScenario,
		RequestedModel: "acme/gpt-4o-alias",
		PayloadHash:    SHA256Hex("up"),
		CreatedAt:      novMid.Unix(),
		UpdatedAt:      novMid.Unix(),
	}
	require.NoError(t, db.Create(&op).Error)

	att := OperationAttempt{
		OperationID:       op.ID,
		AttemptNo:         1,
		BindingID:         binding.ID,
		ChannelID:         1,
		CostPriceRevID:    eurRev.ID,
		ProviderRequestID: "prov_req_eur_fallback",
		SubmitState:       AttemptSubmitSucceeded,
		ActualCostQuota:   777,
		CreatedAt:         novMid.Unix(),
		UpdatedAt:         novMid.Unix(),
	}
	require.NoError(t, db.Create(&att).Error)

	// In-period USD cost charge (1000) vs out-of-period USD cost charge (9999 in Dec) on the same Nov operation.
	require.NoError(t, db.Create(&ChargeRecord{
		PublicID:       "chg_vrec_up_nov",
		BusinessKey:    "cost:up:nov",
		RecordType:     ChargeTypeCost,
		OrganizationID: 1,
		ProjectID:      1,
		OperationID:    op.ID,
		AttemptID:      att.ID,
		AmountQuota:    1000,
		Currency:       "USD",
		CreatedAt:      novMid.Unix(),
	}).Error)
	require.NoError(t, db.Create(&ChargeRecord{
		PublicID:       "chg_vrec_up_dec",
		BusinessKey:    "cost:up:dec",
		RecordType:     ChargeTypeCost,
		OrganizationID: 1,
		ProjectID:      1,
		OperationID:    op.ID,
		AttemptID:      att.ID,
		AmountQuota:    9999,
		Currency:       "USD",
		CreatedAt:      decApprove.Unix(),
	}).Error)

	// Attempt with NO ChargeRecord, only ActualCostQuota in EUR via CostPriceRevID.
	attFallbackOnly := OperationAttempt{
		OperationID:       op.ID,
		AttemptNo:         2,
		BindingID:         binding.ID,
		ChannelID:         1,
		CostPriceRevID:    eurRev.ID,
		ProviderRequestID: "prov_req_eur_only",
		SubmitState:       AttemptSubmitSucceeded,
		ActualCostQuota:   555,
		CreatedAt:         novMid.Unix(),
		UpdatedAt:         novMid.Unix(),
	}
	require.NoError(t, db.Create(&attFallbackOnly).Error)

	batch, err := vrecSvc.ImportVendorBillBatch(ctx, ImportVendorBillInput{
		VendorAccount:    "openai-prod",
		PeriodKey:        "2026-11",
		ImportBatchKey:   "batch-ga11-scoping",
		Currency:         "USD",
		ImportedByUserID: 9001,
		Items: []VendorBillLineInput{
			{
				LineKey:         "line-upstream-zero-var",
				MatchMode:       VendorMatchModeSummary,
				ModelName:       "gpt-4o-2026-11-upstream",
				VendorCostQuota: 1000, // matches only Nov ChargeRecord (1000), excluding Dec (9999)
			},
			{
				LineKey:         "line-upstream-pos-var",
				MatchMode:       VendorMatchModeSummary,
				ModelName:       "gpt-4o-2026-11-upstream",
				VendorCostQuota: 1250, // variance = +250
			},
			{
				LineKey:           "line-eur-attempt-in-usd-batch",
				MatchMode:         VendorMatchModeAttempt,
				ProviderRequestID: "prov_req_eur_only",
				VendorCostQuota:   555, // must NOT match EUR ActualCostQuota in USD batch
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, batch.MatchedItems)
	assert.Equal(t, 1, batch.DiscrepancyItems)
	assert.Equal(t, 1, batch.UnmatchedItems, "EUR attempt fallback must not match USD batch")

	itemsPage, err := vrecSvc.ListVendorBatchItems(ctx, ListVendorBatchItemsInput{
		BatchPublicID: batch.PublicID,
		Page:          PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)

	var zeroItem, varItem VendorReconciliationItemView
	for _, it := range itemsPage.Items {
		switch it.LineKey {
		case "line-upstream-zero-var":
			zeroItem = it
		case "line-upstream-pos-var":
			varItem = it
		}
	}

	// 3. Approve in Dec: zero-variance item must NOT insert a ChargeRecord; non-zero stamps CreatedAt = periodEnd - 1.
	now = decApprove
	approvedZero, err := vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    zeroItem.PublicID,
		Decision:        VendorApprovalDecisionApprove,
		ExpectedVersion: zeroItem.Version,
		ActorUserID:     9002,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), approvedZero.AdjustmentChargeRecordID, "zero-variance approval must not insert adjustment ChargeRecord")

	approvedVar, err := vrecSvc.ApproveVendorReconciliationItem(ctx, ApproveVendorItemInput{
		ItemPublicID:    varItem.PublicID,
		Decision:        VendorApprovalDecisionApprove,
		ExpectedVersion: varItem.Version,
		ActorUserID:     9002,
	})
	require.NoError(t, err)
	require.Greater(t, approvedVar.AdjustmentChargeRecordID, int64(0))

	var adjCount int64
	require.NoError(t, db.Model(&ChargeRecord{}).Where("record_type = ?", ChargeRecordTypeAdjustment).Count(&adjCount).Error)
	assert.Equal(t, int64(1), adjCount)

	var adj ChargeRecord
	require.NoError(t, db.First(&adj, approvedVar.AdjustmentChargeRecordID).Error)
	_, novEnd, _, err := parsePeriodKeyBounds("2026-11", "UTC")
	require.NoError(t, err)
	assert.Equal(t, novEnd-1, adj.CreatedAt, "procurement adjustment must be stamped to periodEnd - 1")
}
