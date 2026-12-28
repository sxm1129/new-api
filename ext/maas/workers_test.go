package maas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRunOutboxTick(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Now().Unix()

	settledEvt := OutboxEvent{
		EventKey:      "maas.billing.settled:op-1",
		AggregateType: "billing_operation",
		AggregateID:   101,
		EventType:     "maas.billing.settled",
		Destination:   "internal",
		Payload:       `{"organization_id":1,"captured_quota":100}`,
		State:         OutboxStatePending,
		MaxAttempts:   5,
		NextRunAt:     now - 10,
		LeaseVersion:  1,
		CreatedAt:     now - 10,
		UpdatedAt:     now - 10,
	}
	unknownEvt := OutboxEvent{
		EventKey:      "maas.unknown:op-2",
		AggregateType: "billing_operation",
		AggregateID:   102,
		EventType:     "maas.unknown.event",
		Destination:   "internal",
		Payload:       `{}`,
		State:         OutboxStatePending,
		MaxAttempts:   5,
		NextRunAt:     now - 5,
		LeaseVersion:  1,
		CreatedAt:     now - 5,
		UpdatedAt:     now - 5,
	}
	futureEvt := OutboxEvent{
		EventKey:      "maas.billing.settled:op-future",
		AggregateType: "billing_operation",
		AggregateID:   103,
		EventType:     "maas.billing.settled",
		Destination:   "internal",
		Payload:       `{}`,
		State:         OutboxStatePending,
		MaxAttempts:   5,
		NextRunAt:     now + 3600,
		LeaseVersion:  1,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	require.NoError(t, db.Create(&settledEvt).Error)
	require.NoError(t, db.Create(&unknownEvt).Error)
	require.NoError(t, db.Create(&futureEvt).Error)

	processed, err := RunOutboxTick(ctx, db, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, processed)

	var reloadedSettled OutboxEvent
	require.NoError(t, db.First(&reloadedSettled, settledEvt.ID).Error)
	assert.Equal(t, OutboxStateCompleted, reloadedSettled.State)
	assert.Empty(t, reloadedSettled.LastError)

	var reloadedUnknown OutboxEvent
	require.NoError(t, db.First(&reloadedUnknown, unknownEvt.ID).Error)
	assert.Equal(t, OutboxStatePending, reloadedUnknown.State)
	assert.Equal(t, 1, reloadedUnknown.Attempts)
	assert.Contains(t, reloadedUnknown.LastError, "unsupported outbox event")
	assert.Greater(t, reloadedUnknown.NextRunAt, now)

	var reloadedFuture OutboxEvent
	require.NoError(t, db.First(&reloadedFuture, futureEvt.ID).Error)
	assert.Equal(t, OutboxStatePending, reloadedFuture.State)
	assert.Equal(t, 0, reloadedFuture.Attempts)
}

func TestRunWatchdogTick(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Now().Unix()
	ledgerSvc := NewLedgerService(db, nil)

	// Org A: deposit + expired reservation.
	orgA := createLedgerTestOrg(t, db, "Watchdog Org A", 201)
	_, err := ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "wd:dep:a",
		OrganizationID: orgA.ID,
		AmountQuota:    1000,
	})
	require.NoError(t, err)

	res, _, err := ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    "wd:res:a",
		OrganizationID: orgA.ID,
		OperationID:    9001,
		AmountQuota:    400,
		ExpiresAt:      now - 60,
	})
	require.NoError(t, err)
	require.Equal(t, ReservationStateReserved, res.State)

	// Org B: deposit + artificial balance drift.
	orgB := createLedgerTestOrg(t, db, "Watchdog Org B", 202)
	_, err = ledgerSvc.Deposit(ctx, DepositInput{
		BusinessKey:    "wd:dep:b",
		OrganizationID: orgB.ID,
		AmountQuota:    500,
	})
	require.NoError(t, err)
	require.NoError(t, db.Model(&BillingAccount{}).
		Where("organization_id = ?", orgB.ID).
		Update("available_quota", 999).Error)

	// Stuck payment event (> 5m old) and a fresh payment event (< 5m old).
	stuckPay := PaymentEvent{
		Provider:        "stripe",
		ProviderEventID: "evt_stuck_001",
		ProviderOrderID: "ref_stuck_001",
		OrganizationID:  orgA.ID,
		EventType:       "checkout.session.completed",
		AmountQuota:     500000,
		Currency:        "USD",
		SourceAmount:    "1.00",
		State:           PaymentEventStateReceived,
		CreatedAt:       now - 600,
		UpdatedAt:       now - 600,
	}
	freshPay := PaymentEvent{
		Provider:        "stripe",
		ProviderEventID: "evt_fresh_001",
		ProviderOrderID: "ref_fresh_001",
		OrganizationID:  orgA.ID,
		EventType:       "checkout.session.completed",
		AmountQuota:     500000,
		Currency:        "USD",
		SourceAmount:    "1.00",
		State:           PaymentEventStateReceived,
		CreatedAt:       now - 30,
		UpdatedAt:       now - 30,
	}
	require.NoError(t, db.Create(&stuckPay).Error)
	require.NoError(t, db.Create(&freshPay).Error)

	report, err := RunWatchdogTick(ctx, db, 5*time.Minute, 50)
	require.NoError(t, err)
	require.NotNil(t, report)

	// 1. Watchdog tick no longer runs redundant reservation expiry (dedicated reservation_expiry worker owns it).
	assert.Equal(t, 0, report.ExpiredReservations)
	var reloadedRes FundReservation
	require.NoError(t, db.First(&reloadedRes, res.ID).Error)
	assert.Equal(t, ReservationStateReserved, reloadedRes.State)

	// Dedicated ExpireStaleReservations still releases the expired reservation and restores funds.
	expiredCount, err := ledgerSvc.ExpireStaleReservations(ctx, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, expiredCount)
	require.NoError(t, db.First(&reloadedRes, res.ID).Error)
	assert.Equal(t, ReservationStateExpired, reloadedRes.State)

	acctA, err := ledgerSvc.GetAccountSummary(ctx, orgA.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), acctA.Account.AvailableQuota)
	assert.Equal(t, int64(0), acctA.Account.ReservedQuota)
	assert.Equal(t, BillingAccountStatusActive, acctA.Account.Status)

	// 2. Drifted account detected and frozen.
	assert.Equal(t, 2, report.ReconciledAccounts)
	require.Len(t, report.DriftedAccounts, 1)
	assert.Equal(t, orgB.ID, report.DriftedAccounts[0].OrganizationID)
	assert.True(t, report.DriftedAccounts[0].Drifted)
	assert.True(t, report.DriftedAccounts[0].AccountFrozen)

	acctB, err := ledgerSvc.GetAccountSummary(ctx, orgB.ID)
	require.NoError(t, err)
	assert.Equal(t, BillingAccountStatusFrozen, acctB.Account.Status)
	assert.Equal(t, ledgerFreezeReasonDrift, acctB.Account.FreezeReason)

	// 3. Only > 5m stuck payment event reported.
	require.Len(t, report.StuckPaymentEvents, 1)
	assert.Equal(t, stuckPay.ProviderEventID, report.StuckPaymentEvents[0].ProviderEventID)
}

func TestStartBackgroundWorkersProcessesAndExitsOnCancel(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	now := time.Now().Unix()
	evt := OutboxEvent{
		EventKey:      "maas.billing.settled:bg-worker-1",
		AggregateType: "billing_operation",
		AggregateID:   201,
		EventType:     "maas.billing.settled",
		Destination:   "internal",
		Payload:       `{"organization_id":1}`,
		State:         OutboxStatePending,
		MaxAttempts:   5,
		NextRunAt:     now - 1,
		LeaseVersion:  1,
		CreatedAt:     now - 1,
		UpdatedAt:     now - 1,
	}
	require.NoError(t, db.Create(&evt).Error)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	waitWorkers := StartBackgroundWorkersWithWait(ctx, db, BackgroundWorkerConfig{
		OutboxInterval:            15 * time.Millisecond,
		VideoPollInterval:         time.Hour,
		ReservationExpiryInterval: time.Hour,
		WatchdogInterval:          time.Hour,
		StuckPaymentThreshold:     5 * time.Minute,
		BatchLimit:                10,
	})

	require.Eventually(t, func() bool {
		var reloaded OutboxEvent
		if err := db.First(&reloaded, evt.ID).Error; err != nil {
			return false
		}
		return reloaded.State == OutboxStateCompleted
	}, 2*time.Second, 15*time.Millisecond)

	cancel()
	done := make(chan struct{})
	go func() {
		waitWorkers()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StartBackgroundWorkersWithWait did not exit after cancel")
	}
}

func TestRunOutboxTick_AssetTransferDisabledTransitionsDeterministically(t *testing.T) {
	t.Setenv("MAAS_ALLOW_EXTERNAL_ASSET_FETCH", "false")

	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Now().UTC().Unix()

	opPubID, err := NewPublicID(opPublicIDPrefix)
	require.NoError(t, err)
	op := Operation{
		PublicID:       opPubID,
		RootRequestID:  "req_asset_transfer_1",
		RequestID:      "req_asset_transfer_1",
		OrganizationID: 1,
		ProjectID:      2,
		OperationType:  OperationImageGenerate,
		Scenario:       DefaultScenario,
		RequestedModel: "acme/image-gen",
		CatalogModelID: 10,
		PayloadHash:    SHA256Hex("payload-1"),
		ExecutionState: ExecStateSucceeded,
		DeliveryState:  DeliveryStateTransferring,
		FundingState:   FundingStateSettled,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, db.Create(&op).Error)

	astPubID, err := NewPublicID(PrefixAsset)
	require.NoError(t, err)
	asset := Asset{
		PublicID:        astPubID,
		OrganizationID:  1,
		ProjectID:       2,
		Kind:            AssetKindOutput,
		Source:          AssetSourceUpstreamTransfer,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      "org_1/prj_2/" + astPubID,
		OriginalURL:     "https://cdn.example.com/generated.png",
		MimeType:        "image/png",
		ValidationState: AssetValidationPending,
		DeliveryState:   DeliveryStateTransferring,
		ExpiresAt:       now + 3600,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, db.Create(&asset).Error)
	require.NoError(t, db.Create(&OperationAsset{
		OperationID: op.ID,
		AssetID:     asset.ID,
		Role:        OperationAssetRoleOutput,
		Position:    0,
		AttemptID:   1,
		CreatedAt:   now,
	}).Error)

	evt := OutboxEvent{
		EventKey:      "maas.asset.transfer:op:test-disabled",
		AggregateType: "asset",
		AggregateID:   asset.ID,
		EventType:     OutboxEventTypeAssetTransfer,
		Destination:   outboxDestinationInternal,
		Payload:       `{"organization_id":1,"project_id":2,"operation_id":` + formatInt64ForTest(op.ID) + `,"asset_id":` + formatInt64ForTest(asset.ID) + `,"asset_public_id":"` + asset.PublicID + `","original_url":"https://cdn.example.com/generated.png"}`,
		State:         OutboxStatePending,
		MaxAttempts:   5,
		NextRunAt:     now - 5,
		LeaseVersion:  1,
		CreatedAt:     now - 5,
		UpdatedAt:     now - 5,
	}
	require.NoError(t, db.Create(&evt).Error)

	// Tick 1: external fetch disabled -> transitions deterministically to transfer_failed and completes outbox event.
	processed, err := RunOutboxTick(ctx, db, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, processed)

	var reloadedEvt OutboxEvent
	require.NoError(t, db.First(&reloadedEvt, evt.ID).Error)
	assert.Equal(t, OutboxStateCompleted, reloadedEvt.State)

	var reloadedAsset Asset
	require.NoError(t, db.First(&reloadedAsset, asset.ID).Error)
	assert.Equal(t, DeliveryStateTransferFailed, reloadedAsset.DeliveryState)

	var reloadedOp Operation
	require.NoError(t, db.First(&reloadedOp, op.ID).Error)
	assert.Equal(t, DeliveryStateTransferFailed, reloadedOp.DeliveryState)

	// Tick 2: no infinite retry loop.
	processed2, err := RunOutboxTick(ctx, db, 50)
	require.NoError(t, err)
	assert.Equal(t, 0, processed2)
}

func TestRunOutboxTick_AssetTransferAlreadyReadyCompletesOperation(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	ctx := context.Background()
	now := time.Now().UTC().Unix()

	opPubID, err := NewPublicID(opPublicIDPrefix)
	require.NoError(t, err)
	op := Operation{
		PublicID:       opPubID,
		RootRequestID:  "req_asset_transfer_ready",
		RequestID:      "req_asset_transfer_ready",
		OrganizationID: 1,
		ProjectID:      2,
		OperationType:  OperationImageGenerate,
		Scenario:       DefaultScenario,
		RequestedModel: "acme/image-gen",
		CatalogModelID: 10,
		PayloadHash:    SHA256Hex("payload-ready"),
		ExecutionState: ExecStateSucceeded,
		DeliveryState:  DeliveryStateTransferring,
		FundingState:   FundingStateSettled,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, db.Create(&op).Error)

	astPubID, err := NewPublicID(PrefixAsset)
	require.NoError(t, err)
	asset := Asset{
		PublicID:        astPubID,
		OrganizationID:  1,
		ProjectID:       2,
		Kind:            AssetKindOutput,
		Source:          AssetSourceUpstreamTransfer,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      "org_1/prj_2/" + astPubID,
		OriginalURL:     "https://cdn.example.com/already-ready.png",
		MimeType:        "image/png",
		ValidationState: AssetValidationValidated,
		DeliveryState:   DeliveryStateReady,
		ExpiresAt:       now + 3600,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, db.Create(&asset).Error)
	require.NoError(t, db.Create(&OperationAsset{
		OperationID: op.ID,
		AssetID:     asset.ID,
		Role:        OperationAssetRoleOutput,
		Position:    0,
		AttemptID:   1,
		CreatedAt:   now,
	}).Error)

	evt := OutboxEvent{
		EventKey:      "maas.asset.transfer:op:test-ready",
		AggregateType: "asset",
		AggregateID:   asset.ID,
		EventType:     OutboxEventTypeAssetTransfer,
		Destination:   outboxDestinationInternal,
		Payload:       `{"organization_id":1,"project_id":2,"operation_id":` + formatInt64ForTest(op.ID) + `,"asset_id":` + formatInt64ForTest(asset.ID) + `,"asset_public_id":"` + asset.PublicID + `"}`,
		State:         OutboxStatePending,
		MaxAttempts:   5,
		NextRunAt:     now - 5,
		LeaseVersion:  1,
		CreatedAt:     now - 5,
		UpdatedAt:     now - 5,
	}
	require.NoError(t, db.Create(&evt).Error)

	processed, err := RunOutboxTick(ctx, db, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, processed)

	var reloadedEvt OutboxEvent
	require.NoError(t, db.First(&reloadedEvt, evt.ID).Error)
	assert.Equal(t, OutboxStateCompleted, reloadedEvt.State)

	var reloadedOp Operation
	require.NoError(t, db.First(&reloadedOp, op.ID).Error)
	assert.Equal(t, DeliveryStateReady, reloadedOp.DeliveryState)
}

func formatInt64ForTest(v int64) string {
	return strconv.FormatInt(v, 10)
}

func TestRunOutboxTick_AsyncImageJobExecutionLifecycle(t *testing.T) {
	t.Cleanup(func() { SetDefaultImageJobExecutor(nil) })

	t.Run("success_settles_forwards_output_assets_and_invalidates_cache", func(t *testing.T) {
		SetDefaultJobStatusCacheStore(NewMemoryStatusCacheStore(64))
		t.Cleanup(func() { SetDefaultJobStatusCacheStore(nil) })

		fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
		ctx := context.Background()

		var capturedReq ImageJobExecutionRequest
		var hasDeadline bool
		SetDefaultImageJobExecutor(func(execCtx context.Context, req ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			capturedReq = req
			_, hasDeadline = execCtx.Deadline()
			return &ImageJobExecutionResult{
				ProviderRequestID: "req_upstream_ok",
				HTTPStatus:        200,
				LatencyMs:         320,
				ActualImageCount:  1, // upstream returned 1 of 2 requested -> partial refund
				OutputBase64Count: 1,
				OutputAssets: []GeneratedOutputAsset{
					{
						StorageKey: fmt.Sprintf("org_%d/prj_%d/op_%d_img_0.png", req.OrganizationID, req.ProjectID, req.OperationID),
						MimeType:   "image/png",
						SHA256:     SHA256Hex("png-bytes"),
						Kind:       AssetKindOutput,
						SizeBytes:  1024,
					},
				},
			}, nil
		})

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			IdempotencyKey: "async-exec-ok",
			ImageCount:     2,
			Body:           []byte(`{"prompt":"mountain lake"}`),
		})
		require.NoError(t, err)

		// Prime status cache with dispatching view.
		_, err = DefaultJobStatusCache().GetOrLoad(ctx, fx.org.ID, fx.project.ID, job.ID, func(_ context.Context) (*JobView, error) {
			return job, nil
		})
		require.NoError(t, err)

		// Initially reserved 40_000 (2 * $0.04 * 500_000).
		acctBefore, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(40_000), acctBefore.ReservedQuota)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)
		assert.True(t, hasDeadline, "image executor must be invoked with bounded RPC timeout")
		assert.Equal(t, job.OperationID, capturedReq.OperationID)
		assert.Equal(t, "gpt-image-1", capturedReq.UpstreamModel)
		assert.Equal(t, 2, capturedReq.ImageCount)

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateSucceeded, op.ExecutionState)
		assert.Equal(t, FundingStateSettled, op.FundingState)
		assert.Equal(t, DeliveryStateReady, op.DeliveryState)

		var outLinks []OperationAsset
		require.NoError(t, fx.db.Where("operation_id = ? AND role = ?", job.OperationID, OperationAssetRoleOutput).Find(&outLinks).Error)
		require.Len(t, outLinks, 1)
		var outAsset Asset
		require.NoError(t, fx.db.First(&outAsset, outLinks[0].AssetID).Error)
		assert.Equal(t, DeliveryStateReady, outAsset.DeliveryState)
		assert.Equal(t, "image/png", outAsset.MimeType)
		assert.Equal(t, int64(1024), outAsset.SizeBytes)

		// Cache must have been invalidated after settlement.
		reloadedView, err := DefaultJobStatusCache().GetOrLoad(ctx, fx.org.ID, fx.project.ID, job.ID, func(_ context.Context) (*JobView, error) {
			return &JobView{ID: job.ID, ExecutionState: op.ExecutionState, Version: op.Version}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, reloadedView.ExecutionState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeImageJobExecute, job.OperationID).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)

		// Settled for 1 image = 20_000; 20_000 released back to available.
		acctAfter, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acctAfter.ReservedQuota)
		assert.Equal(t, int64(980_000), acctAfter.AvailableQuota)
	})

	t.Run("nil_executor_fails_and_releases_without_stranding_funds", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
		ctx := context.Background()
		SetDefaultImageJobExecutor(nil)

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			IdempotencyKey: "async-exec-nil",
			ImageCount:     1,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateFailed, op.ExecutionState)
		assert.Equal(t, FundingStateReleased, op.FundingState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeImageJobExecute, job.OperationID).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.ReservedQuota)
		assert.Equal(t, int64(1_000_000), acct.AvailableQuota)
	})

	t.Run("submit_fence_prevents_duplicate_call_and_uncertain_error_marks_outcome_unknown", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
		ctx := context.Background()

		execCalls := 0
		SetDefaultImageJobExecutor(func(_ context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			execCalls++
			return nil, fmt.Errorf("%w: upstream 503", ErrMaaSUnavailable)
		})

		// Case 1: Uncertain ErrMaaSUnavailable after fence claim escalates to outcome_unknown with 0 blind retries.
		job1, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			IdempotencyKey: "async-exec-uncertain",
			ImageCount:     1,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)
		assert.Equal(t, 1, execCalls)

		var op1 Operation
		require.NoError(t, fx.db.First(&op1, job1.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op1.ExecutionState)
		assert.Equal(t, FundingStateReserved, op1.FundingState)

		// Second tick must NOT re-invoke executor.
		processed2, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 0, processed2)
		assert.Equal(t, 1, execCalls)

		// Case 2: Attempt already in submitting state (prior worker crash/lease expiry) -> 0 executor calls.
		job2, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			IdempotencyKey: "async-exec-fence-guard",
			ImageCount:     1,
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", job2.OperationID).
			Update("submit_state", AttemptSubmitSubmitting).Error)

		processed3, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed3)
		assert.Equal(t, 1, execCalls, "fenced image attempt must NEVER invoke executor a second time")

		var op2 Operation
		require.NoError(t, fx.db.First(&op2, job2.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op2.ExecutionState)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(40_000), acct.ReservedQuota)
		assert.Equal(t, int64(960_000), acct.AvailableQuota)
	})

	t.Run("permanent_error_fails_and_releases_immediately", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
		ctx := context.Background()

		SetDefaultImageJobExecutor(func(_ context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			return nil, fmt.Errorf("%w: prompt rejected by policy", ErrInvalidInput)
		})

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			IdempotencyKey: "async-exec-perm-err",
			ImageCount:     1,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateFailed, op.ExecutionState)
		assert.Equal(t, FundingStateReleased, op.FundingState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeImageJobExecute, job.OperationID).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.ReservedQuota)
		assert.Equal(t, int64(1_000_000), acct.AvailableQuota)
	})
}

func TestRunOutboxTick_AsyncAudioJobExecution(t *testing.T) {
	t.Cleanup(func() { SetDefaultAudioJobExecutor(nil) })

	t.Run("success_executes_tts_forwards_output_assets_and_invalidates_cache", func(t *testing.T) {
		SetDefaultJobStatusCacheStore(NewMemoryStatusCacheStore(64))
		t.Cleanup(func() { SetDefaultJobStatusCacheStore(nil) })

		// Sale: $0.00002/char (10 quota/char); Cost: $0.00001/char (5 quota/char).
		fx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 1_000_000)
		ctx := context.Background()

		var capturedReq AudioJobExecutionRequest
		var hasDeadline bool
		SetDefaultAudioJobExecutor(func(execCtx context.Context, req AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			capturedReq = req
			_, hasDeadline = execCtx.Deadline()
			return &AudioJobExecutionResult{
				ProviderRequestID: "prov-audio-async-1",
				HTTPStatus:        200,
				LatencyMs:         210,
				ActualCharacters:  600,
				OutputAudioBytes:  48_000,
				OutputAssets: []GeneratedOutputAsset{
					{
						StorageKey: fmt.Sprintf("org_%d/prj_%d/op_%d_tts.mp3", req.OrganizationID, req.ProjectID, req.OperationID),
						MimeType:   "audio/mpeg",
						SHA256:     SHA256Hex("mp3-bytes"),
						Kind:       AssetKindOutput,
						SizeBytes:  48_000,
					},
				},
			}, nil
		})

		admitted, err := fx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("async-audio-ok"),
			IdempotencyKey:  "async-audio-exec-ok",
			InputCharacters: 1_000,
			Voice:           "alloy",
			Format:          "mp3",
			Body:            []byte(fmt.Sprintf(`{"input":%q}`, strings.Repeat("a", 1_000))),
			Async:           true,
		})
		require.NoError(t, err)

		// Prime status cache with dispatching view.
		_, err = DefaultJobStatusCache().GetOrLoad(ctx, fx.org.ID, fx.project.ID, admitted.Operation.PublicID, func(_ context.Context) (*JobView, error) {
			return &JobView{ID: admitted.Operation.PublicID, ExecutionState: ExecStateDispatching, Version: admitted.Operation.Version}, nil
		})
		require.NoError(t, err)

		// Initially reserved 10,000 quota (1,000 chars * 10 quota/char).
		acctBefore, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(10_000), acctBefore.ReservedQuota)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)
		assert.True(t, hasDeadline, "audio executor must be invoked with bounded RPC timeout")
		assert.Equal(t, admitted.Operation.ID, capturedReq.OperationID)
		assert.Equal(t, admitted.Attempt.ID, capturedReq.AttemptID)
		assert.Equal(t, "gpt-audio-v1", capturedReq.UpstreamModel)
		assert.Equal(t, int64(1_000), capturedReq.InputCharacters)
		assert.Equal(t, "alloy", capturedReq.Voice)
		assert.Equal(t, "mp3", capturedReq.Format)

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateSucceeded, op.ExecutionState)
		assert.Equal(t, FundingStateSettled, op.FundingState)
		assert.Equal(t, DeliveryStateReady, op.DeliveryState)

		var outLinks []OperationAsset
		require.NoError(t, fx.db.Where("operation_id = ? AND role = ?", admitted.Operation.ID, OperationAssetRoleOutput).Find(&outLinks).Error)
		require.Len(t, outLinks, 1)
		var outAsset Asset
		require.NoError(t, fx.db.First(&outAsset, outLinks[0].AssetID).Error)
		assert.Equal(t, DeliveryStateReady, outAsset.DeliveryState)
		assert.Equal(t, "audio/mpeg", outAsset.MimeType)
		assert.Equal(t, int64(48_000), outAsset.SizeBytes)

		// Cache must have been invalidated after settlement.
		reloadedView, err := DefaultJobStatusCache().GetOrLoad(ctx, fx.org.ID, fx.project.ID, admitted.Operation.PublicID, func(_ context.Context) (*JobView, error) {
			return &JobView{ID: admitted.Operation.PublicID, ExecutionState: op.ExecutionState, Version: op.Version}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, reloadedView.ExecutionState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeAudioJobExecute, admitted.Operation.ID).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)

		// Settled for 600 chars = 6,000 quota; 4,000 released back to available.
		acctAfter, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acctAfter.ReservedQuota)
		assert.Equal(t, int64(994_000), acctAfter.AvailableQuota)
	})

	t.Run("nil_executor_fails_and_releases_without_stranding_funds", func(t *testing.T) {
		fx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 1_000_000)
		ctx := context.Background()
		SetDefaultAudioJobExecutor(nil)

		admitted, err := fx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("async-audio-nil"),
			IdempotencyKey:  "async-audio-exec-nil",
			InputCharacters: 500,
			Async:           true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateFailed, op.ExecutionState)
		assert.Equal(t, FundingStateReleased, op.FundingState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeAudioJobExecute, admitted.Operation.ID).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.ReservedQuota)
		assert.Equal(t, int64(1_000_000), acct.AvailableQuota)
	})

	t.Run("submit_fence_prevents_duplicate_call_and_uncertain_error_marks_outcome_unknown", func(t *testing.T) {
		fx := setupAudioJobTestFixture(t, OperationAudioTranscribe, `u("audio_seconds") * 0.0002`, `u("audio_seconds") * 0.0001`, 1_000_000)
		ctx := context.Background()

		execCalls := 0
		SetDefaultAudioJobExecutor(func(_ context.Context, _ AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			execCalls++
			return nil, fmt.Errorf("%w: upstream 503", ErrMaaSUnavailable)
		})

		// Case 1: Uncertain ErrMaaSUnavailable after fence claim escalates to outcome_unknown with 0 blind retries.
		admitted1, err := fx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:            fx.principal,
			ModelID:              fx.model.PublicModelID,
			Operation:            OperationAudioTranscribe,
			PayloadHash:          SHA256Hex("async-audio-uncertain"),
			IdempotencyKey:       "async-audio-exec-uncertain",
			AudioDurationSeconds: 30,
			Async:                true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)
		assert.Equal(t, 1, execCalls)

		var op1 Operation
		require.NoError(t, fx.db.First(&op1, admitted1.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op1.ExecutionState)
		assert.Equal(t, FundingStateReserved, op1.FundingState)

		processed2, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 0, processed2)
		assert.Equal(t, 1, execCalls)

		// Case 2: Attempt already in submitting state (prior worker crash/lease expiry) -> 0 executor calls.
		admitted2, err := fx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:            fx.principal,
			ModelID:              fx.model.PublicModelID,
			Operation:            OperationAudioTranscribe,
			PayloadHash:          SHA256Hex("async-audio-fence"),
			IdempotencyKey:       "async-audio-exec-fence",
			AudioDurationSeconds: 30,
			Async:                true,
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", admitted2.Operation.ID).
			Update("submit_state", AttemptSubmitSubmitting).Error)

		processed3, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed3)
		assert.Equal(t, 1, execCalls, "fenced audio attempt must NEVER invoke executor a second time")

		var op2 Operation
		require.NoError(t, fx.db.First(&op2, admitted2.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op2.ExecutionState)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(6_000), acct.ReservedQuota)
		assert.Equal(t, int64(994_000), acct.AvailableQuota)
	})

	t.Run("permanent_error_fails_and_releases_immediately", func(t *testing.T) {
		fx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 1_000_000)
		ctx := context.Background()

		SetDefaultAudioJobExecutor(func(_ context.Context, _ AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			return nil, fmt.Errorf("%w: invalid voice parameter", ErrInvalidInput)
		})

		admitted, err := fx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("async-audio-perm-err"),
			IdempotencyKey:  "async-audio-exec-perm-err",
			InputCharacters: 500,
			Async:           true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateFailed, op.ExecutionState)
		assert.Equal(t, FundingStateReleased, op.FundingState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeAudioJobExecute, admitted.Operation.ID).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.ReservedQuota)
		assert.Equal(t, int64(1_000_000), acct.AvailableQuota)
	})
}

const videoGenWorkerSchema = `{
  "modalities": ["text", "video"],
  "operations": [
    {
      "operation": "video.generate",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["video"]
    }
  ]
}`

func setupVideoWorkerTestFixture(t *testing.T, saleExpr, costExpr string, initialQuota int64) imageJobTestFixture {
	t.Helper()
	ctx := context.Background()
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	now := time.Now().UTC()
	clock := func() time.Time { return now }

	catalogSvc := NewCatalogService(db)
	catalogSvc.now = func() int64 { return now.Unix() }
	pricingSvc := NewPricingService(db, clock)
	ledgerSvc := NewLedgerService(db, clock)
	jobSvc := NewJobService(db, clock)

	org := createLedgerTestOrg(t, db, "Video Worker Test Org", 501)
	projPubID, err := NewPublicID(PrefixProject)
	require.NoError(t, err)
	proj := Project{
		PublicID:       projPubID,
		OrganizationID: org.ID,
		Name:           "Video Worker Project",
		Status:         StatusActive,
		Version:        1,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&proj).Error)

	_, err = ledgerSvc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	if initialQuota > 0 {
		_, err = ledgerSvc.Deposit(ctx, DepositInput{
			BusinessKey:    "dep:vid-worker:init",
			OrganizationID: org.ID,
			AmountQuota:    initialQuota,
			Currency:       "USD",
		})
		require.NoError(t, err)
	}

	prod, err := catalogSvc.CreateProduct(ctx, CreateProductInput{
		ProductKey:   "acme-video",
		Name:         "Acme Video",
		DeveloperKey: "acme",
	})
	require.NoError(t, err)
	mdl, err := catalogSvc.CreateCatalogModel(ctx, CreateCatalogModelInput{
		PublicModelID: "acme/video-v1",
		ProductID:     prod.ID,
		Visibility:    VisibilityPublic,
	})
	require.NoError(t, err)
	rev, err := catalogSvc.CreateRevision(ctx, mdl.PublicID, CreateRevisionInput{
		Revision:         "2026-12",
		CapabilitySchema: videoGenWorkerSchema,
		SchemaVersion:    1,
	})
	require.NoError(t, err)
	rev, err = catalogSvc.UpdateOrValidateRevision(ctx, rev.PublicID, UpdateRevisionInput{
		Validate:        true,
		ExpectedVersion: rev.Version,
	})
	require.NoError(t, err)

	binding, err := catalogSvc.CreateBinding(ctx, rev.PublicID, CreateBindingInput{
		OperationScenarios: []OperationScenario{
			{Operation: OperationVideoGenerate, Scenario: DefaultScenario},
		},
		ChannelID:     88,
		UpstreamModel: "sora-2",
		Protocol:      "openai-video",
	})
	require.NoError(t, err)
	insertTrustedContractVerification(t, db, *binding, *rev, OperationVideoGenerate, DefaultScenario, now.Unix())

	saleRev, err := pricingSvc.CreatePriceRevision(ctx, CreatePriceRevisionInput{
		Kind:         PriceKindSale,
		TargetType:   PriceTargetModelRevision,
		TargetID:     rev.ID,
		Revision:     "sale-v1",
		Expression:   saleExpr,
		Unit:         PriceUnitTask,
		Currency:     "USD",
		QuotaPerUnit: 500_000,
	})
	require.NoError(t, err)
	costRev, err := pricingSvc.CreatePriceRevision(ctx, CreatePriceRevisionInput{
		Kind:         PriceKindCost,
		TargetType:   PriceTargetEndpointBinding,
		TargetID:     binding.ID,
		Revision:     "cost-v1",
		Expression:   costExpr,
		Unit:         PriceUnitTask,
		Currency:     "USD",
		QuotaPerUnit: 500_000,
	})
	require.NoError(t, err)

	require.NoError(t, db.Model(&ModelRevision{}).Where("id = ?", rev.ID).Updates(map[string]any{
		"lifecycle":              RevisionLifecyclePublished,
		"sale_price_revision_id": saleRev.ID,
	}).Error)
	require.NoError(t, db.Model(&CatalogModel{}).Where("id = ?", mdl.ID).Update("active_revision_id", rev.ID).Error)
	require.NoError(t, db.Model(&EndpointBinding{}).Where("id = ?", binding.ID).Update("cost_price_revision_id", costRev.ID).Error)
	require.NoError(t, db.Model(&PriceRevision{}).Where("id IN ?", []int64{saleRev.ID, costRev.ID}).Update("status", PriceStatusPublished).Error)

	encodedScenarios, err := MarshalOperationScenarios([]OperationScenario{
		{Operation: OperationVideoGenerate, Scenario: DefaultScenario},
	})
	require.NoError(t, err)
	require.NoError(t, db.Create(&ProjectModelPolicy{
		OrganizationID:     org.ID,
		ProjectID:          proj.ID,
		CatalogModelID:     mdl.ID,
		OperationScenarios: encodedScenarios,
		Status:             PolicyStatusActive,
		Version:            1,
		CreatedAt:          now.Unix(),
		UpdatedAt:          now.Unix(),
	}).Error)

	principal := MaaSPrincipal{
		Kind:           PrincipalKindProjectKey,
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		ProjectKeyID:   901,
		Scopes: []KeyModelScope{
			{
				ModelID: mdl.PublicID,
				OperationScenarios: []OperationScenario{
					{Operation: OperationVideoGenerate, Scenario: DefaultScenario},
				},
			},
		},
	}

	return imageJobTestFixture{
		db:         db,
		now:        now,
		jobSvc:     jobSvc,
		ledgerSvc:  ledgerSvc,
		catalogSvc: catalogSvc,
		org:        org,
		project:    proj,
		model:      mdl,
		revision:   rev,
		principal:  principal,
	}
}

func TestVideoJobWorkers_SubmitPollSettleUnknownAndCancel(t *testing.T) {
	t.Cleanup(func() {
		SetDefaultVideoJobExecutors(nil, nil, nil)
		SetDefaultJobStatusCacheStore(nil)
	})

	const (
		saleExpr = `u("seconds") * 0.10`
		costExpr = `u("seconds") * 0.05`
	)

	t.Run("submit_poll_settle_and_invalidates_status_cache", func(t *testing.T) {
		SetDefaultJobStatusCacheStore(NewMemoryStatusCacheStore(128))
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 1_000_000)
		ctx := context.Background()

		pollStep := 0
		SetDefaultVideoJobExecutors(
			func(_ context.Context, req VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				assert.Equal(t, "sora-2", req.UpstreamModel)
				assert.Equal(t, 10, req.DurationSeconds)
				return &VideoJobSubmitResult{
					ProviderRequestID: "req_vid_1",
					ProviderTaskID:    "vid_task_001",
					Status:            "queued",
					HTTPStatus:        202,
					LatencyMs:         120,
				}, nil
			},
			func(_ context.Context, req VideoJobPollRequest) (*VideoJobPollResult, error) {
				assert.Equal(t, "vid_task_001", req.ProviderTaskID)
				pollStep++
				if pollStep == 1 {
					return &VideoJobPollResult{Status: "running", HTTPStatus: 200, LatencyMs: 40}, nil
				}
				return &VideoJobPollResult{
					Status:                "succeeded",
					HTTPStatus:            200,
					LatencyMs:             55,
					ActualDurationSeconds: 6, // 6s of 10s reserved -> partial refund
				}, nil
			},
			nil,
		)

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-submit-poll-ok",
			DurationSeconds: 10,
			Body:            []byte(`{"prompt":"sunrise over ocean"}`),
		})
		require.NoError(t, err)

		// Prime status cache with dispatching view.
		cachedBefore, err := DefaultJobStatusCache().GetOrLoad(ctx, fx.org.ID, fx.project.ID, job.ID, func(_ context.Context) (*JobView, error) {
			return job, nil
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateDispatching, cachedBefore.ExecutionState)

		// 1. Outbox submit tick transitions to queued and stores ProviderTaskID + NextRunAt.
		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateQueued, op.ExecutionState)

		var attempt OperationAttempt
		require.NoError(t, fx.db.Where("operation_id = ?", job.OperationID).First(&attempt).Error)
		assert.Equal(t, "vid_task_001", attempt.ProviderTaskID)
		assert.Equal(t, AttemptSubmitSubmitted, attempt.SubmitState)
		assert.Greater(t, attempt.NextRunAt, int64(0))

		// Cache must have been invalidated so GetOrLoad reloads queued state.
		reloadedQueued, err := DefaultJobStatusCache().GetOrLoad(ctx, fx.org.ID, fx.project.ID, job.ID, func(_ context.Context) (*JobView, error) {
			return &JobView{ID: job.ID, ExecutionState: op.ExecutionState, Version: op.Version}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateQueued, reloadedQueued.ExecutionState)

		// 2. Poll tick 1: make due -> transitions queued -> running.
		require.NoError(t, fx.db.Model(&OperationAttempt{}).Where("id = ?", attempt.ID).Update("next_run_at", time.Now().Unix()-1).Error)
		polled, err := RunVideoPollTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, polled)

		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateRunning, op.ExecutionState)

		// 3. Poll tick 2: make due -> transitions running -> succeeded and settles 6s (300_000 quota).
		require.NoError(t, fx.db.Model(&OperationAttempt{}).Where("id = ?", attempt.ID).Update("next_run_at", time.Now().Unix()-1).Error)
		polled, err = RunVideoPollTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, polled)

		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateSucceeded, op.ExecutionState)
		assert.Equal(t, FundingStateSettled, op.FundingState)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.ReservedQuota)
		assert.Equal(t, int64(700_000), acct.AvailableQuota)
	})

	t.Run("submit_uncertain_error_marks_outcome_unknown_without_blind_retry", func(t *testing.T) {
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 1_000_000)
		ctx := context.Background()

		submitCalls := 0
		SetDefaultVideoJobExecutors(
			func(_ context.Context, _ VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				submitCalls++
				return nil, fmt.Errorf("%w: upstream read timeout", ErrMaaSUnavailable)
			},
			nil,
			nil,
		)

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-submit-timeout",
			DurationSeconds: 10,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)
		assert.Equal(t, 1, submitCalls)

		// Second tick must NOT blind-retry the submit!
		processed2, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 0, processed2)
		assert.Equal(t, 1, submitCalls)

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)

		// Fund reservation MUST be preserved (500_000 reserved).
		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000), acct.ReservedQuota)
		assert.Equal(t, int64(500_000), acct.AvailableQuota)
	})

	t.Run("cancel_confirmed_releases_reservation_and_late_completion_settles", func(t *testing.T) {
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 2_000_000)
		ctx := context.Background()

		cancelMode := "confirmed"
		SetDefaultVideoJobExecutors(
			func(_ context.Context, req VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				return &VideoJobSubmitResult{
					ProviderTaskID: fmt.Sprintf("vid_task_%d", req.OperationID),
					Status:         "running",
					HTTPStatus:     202,
				}, nil
			},
			nil,
			func(_ context.Context, _ VideoJobCancelRequest) (*VideoJobCancelResult, error) {
				if cancelMode == "confirmed" {
					return &VideoJobCancelResult{ConfirmedCancelled: true, HTTPStatus: 200}, nil
				}
				return &VideoJobCancelResult{
					AlreadySucceeded:      true,
					HTTPStatus:            409,
					ActualDurationSeconds: 8,
				}, nil
			},
		)

		// Case A: Confirmed cancellation releases reservation cleanly.
		jobCancel, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-cancel-confirmed",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		_, err = RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)

		_, err = fx.jobSvc.CancelJob(ctx, CancelJobInput{
			OrganizationID: fx.org.ID,
			ProjectID:      fx.project.ID,
			ProjectKeyID:   fx.principal.ProjectKeyID,
			JobPublicID:    jobCancel.ID,
			Reason:         "user_requested",
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var opCancel Operation
		require.NoError(t, fx.db.First(&opCancel, jobCancel.OperationID).Error)
		assert.Equal(t, ExecStateCancelled, opCancel.ExecutionState)
		assert.Equal(t, FundingStateReleased, opCancel.FundingState)

		acctAfterCancel, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acctAfterCancel.ReservedQuota)
		assert.Equal(t, int64(2_000_000), acctAfterCancel.AvailableQuota)

		// Case B: Late-completion race settles actual 8s (400_000 quota) instead of releasing.
		cancelMode = "already_succeeded"
		jobLate, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-cancel-late-complete",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		_, err = RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)

		_, err = fx.jobSvc.CancelJob(ctx, CancelJobInput{
			OrganizationID: fx.org.ID,
			ProjectID:      fx.project.ID,
			ProjectKeyID:   fx.principal.ProjectKeyID,
			JobPublicID:    jobLate.ID,
			Reason:         "too_late",
		})
		require.NoError(t, err)

		processed, err = RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var opLate Operation
		require.NoError(t, fx.db.First(&opLate, jobLate.OperationID).Error)
		assert.Equal(t, ExecStateSucceeded, opLate.ExecutionState)
		assert.Equal(t, FundingStateSettled, opLate.FundingState)

		acctAfterLate, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acctAfterLate.ReservedQuota)
		assert.Equal(t, int64(1_600_000), acctAfterLate.AvailableQuota)
	})

	t.Run("duplicate_submit_prevented_on_crash_retry_and_cancel_defers_while_submitting", func(t *testing.T) {
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 1_000_000)
		ctx := context.Background()

		submitCalls := 0
		SetDefaultVideoJobExecutors(
			func(_ context.Context, _ VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				submitCalls++
				return &VideoJobSubmitResult{
					ProviderTaskID: "vid_should_not_run",
					Status:         "queued",
					HTTPStatus:     202,
				}, nil
			},
			nil,
			nil,
		)

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-crash-retry-guard",
			DurationSeconds: 10,
		})
		require.NoError(t, err)

		// Simulate a prior worker having claimed pending -> submitting right before crashing/losing lease.
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", job.OperationID).
			Update("submit_state", AttemptSubmitSubmitting).Error)

		// While submitting is in flight, a cancel request must NOT prematurely refund; it must defer with backoff.
		_, err = fx.jobSvc.CancelJob(ctx, CancelJobInput{
			OrganizationID: fx.org.ID,
			ProjectID:      fx.project.ID,
			ProjectKeyID:   fx.principal.ProjectKeyID,
			JobPublicID:    job.ID,
			Reason:         "user_cancel_during_submit",
		})
		require.NoError(t, err)

		// Reset submit outbox event so only cancel event runs first, verifying cancel defers while submitting.
		var submitEvt OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeVideoJobSubmit, job.OperationID).First(&submitEvt).Error)
		require.NoError(t, fx.db.Model(&OutboxEvent{}).Where("id = ?", submitEvt.ID).Update("next_run_at", time.Now().Unix()+3600).Error)

		processedCancel, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 0, processedCancel)

		// Funds must still be reserved (500_000), NOT refunded.
		acctDuring, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000), acctDuring.ReservedQuota)

		// Now restore op to dispatching and make submit outbox due again (simulating lease expiry retry).
		require.NoError(t, fx.db.Model(&Operation{}).Where("id = ?", job.OperationID).Update("execution_state", ExecStateDispatching).Error)
		require.NoError(t, fx.db.Model(&OutboxEvent{}).Where("id = ?", submitEvt.ID).Update("next_run_at", time.Now().Unix()-1).Error)

		processedSubmit, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processedSubmit)
		assert.Equal(t, 0, submitCalls, "submitter must NEVER be called again when attempt is already submitting")

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)

		acctAfter, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000), acctAfter.ReservedQuota)
	})

	t.Run("empty_provider_task_id_escalates_to_outcome_unknown", func(t *testing.T) {
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 1_000_000)
		ctx := context.Background()

		SetDefaultVideoJobExecutors(
			func(_ context.Context, _ VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				return &VideoJobSubmitResult{
					ProviderRequestID: "req_empty_task",
					ProviderTaskID:    "",
					Status:            "queued",
					HTTPStatus:        202,
				}, nil
			},
			nil,
			nil,
		)

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-empty-task-id",
			DurationSeconds: 10,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, job.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)

		acct, err := fx.ledgerSvc.EnsureAccount(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000), acct.ReservedQuota)
	})

	t.Run("max_poll_age_and_permanent_poll_error_escalate_to_outcome_unknown", func(t *testing.T) {
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 2_000_000)
		ctx := context.Background()

		pollCalls := 0
		SetDefaultVideoJobExecutors(
			func(_ context.Context, req VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				return &VideoJobSubmitResult{
					ProviderTaskID: fmt.Sprintf("vid_poll_%d", req.OperationID),
					Status:         "running",
					HTTPStatus:     202,
				}, nil
			},
			func(_ context.Context, _ VideoJobPollRequest) (*VideoJobPollResult, error) {
				pollCalls++
				return nil, fmt.Errorf("%w: task not found at upstream", ErrNotFound)
			},
			nil,
		)

		// Case 1: Operation older than maxVideoPollAge (2h) escalates without calling poller.
		agedJob, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-aged-poll",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		_, err = RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)

		require.NoError(t, fx.db.Model(&Operation{}).
			Where("id = ?", agedJob.OperationID).
			Update("created_at", time.Now().UTC().Add(-3*time.Hour).Unix()).Error)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", agedJob.OperationID).
			Update("next_run_at", time.Now().UTC().Unix()-1).Error)

		polled, err := RunVideoPollTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, polled)
		assert.Equal(t, 0, pollCalls, "aged job must escalate before invoking upstream poller")

		var agedOp Operation
		require.NoError(t, fx.db.First(&agedOp, agedJob.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, agedOp.ExecutionState)

		var agedAttempt OperationAttempt
		require.NoError(t, fx.db.Where("operation_id = ?", agedJob.OperationID).First(&agedAttempt).Error)
		assert.Equal(t, int64(0), agedAttempt.NextRunAt)

		// Case 2: Permanent ErrNotFound from poller escalates immediately to outcome_unknown.
		permJob, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-perm-poll-err",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		_, err = RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", permJob.OperationID).
			Update("next_run_at", time.Now().UTC().Unix()-1).Error)

		polled2, err := RunVideoPollTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, polled2)
		assert.Equal(t, 1, pollCalls)

		var permOp Operation
		require.NoError(t, fx.db.First(&permOp, permJob.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, permOp.ExecutionState)
	})
}

func TestRunOutboxTick_GA3PostRPCShutdownAndOrphanCleanup(t *testing.T) {
	t.Run("post_rpc_settlement_survives_shutdown_cancel", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		prevExec := getDefaultImageJobExecutor()
		t.Cleanup(func() { SetDefaultImageJobExecutor(prevExec) })

		SetDefaultImageJobExecutor(func(_ context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			// Simulate SIGTERM cancelling worker context right as upstream returns 200 OK.
			cancel()
			return &ImageJobExecutionResult{
				ProviderRequestID: "req_shutdown_200",
				HTTPStatus:        200,
				LatencyMs:         55,
				ActualImageCount:  1,
				OutputBase64Count: 1,
			}, nil
		})

		admitted, err := fx.jobSvc.AdmitImageOperation(context.Background(), AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("shutdown-200"),
			IdempotencyKey: "img-shutdown-200",
			ImageCount:     1,
			Async:          true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateSucceeded, op.ExecutionState)
		assert.Equal(t, FundingStateSettled, op.FundingState)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", admitted.Operation.ID, OutboxEventTypeImageJobExecute).First(&evt).Error)
		assert.Equal(t, OutboxStateCompleted, evt.State)
	})

	t.Run("conflict_settle_preserves_output_assets_for_image_and_audio", func(t *testing.T) {
		ctx := context.Background()
		t.Setenv("MAAS_ASSET_STORAGE_DIR", t.TempDir())
		store := DefaultAssetStorage()
		require.NotNil(t, store)

		// Image ErrConflict must preserve generated output asset and complete outbox cleanly.
		imgFx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		prevImgExec := getDefaultImageJobExecutor()
		t.Cleanup(func() { SetDefaultImageJobExecutor(prevImgExec) })

		imgKey := fmt.Sprintf("org_1/prj_1/conflict_img_%d.png", time.Now().UnixNano())
		t.Cleanup(func() { _ = store.Delete(context.Background(), imgKey) })
		SetDefaultImageJobExecutor(func(callCtx context.Context, req ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			size, sha, putErr := store.Put(callCtx, imgKey, bytes.NewReader([]byte("png-bytes")), 1024)
			require.NoError(t, putErr)
			require.NoError(t, imgFx.db.Model(&Operation{}).
				Where("id = ?", req.OperationID).
				Update("execution_state", ExecStateFailed).Error)
			return &ImageJobExecutionResult{
				HTTPStatus:        200,
				ActualImageCount:  1,
				OutputBase64Count: 1,
				OutputAssets: []GeneratedOutputAsset{{
					StorageKey: imgKey,
					MimeType:   "image/png",
					SHA256:     sha,
					Kind:       AssetKindOutput,
					SizeBytes:  size,
				}},
			}, nil
		})

		imgAdmitted, err := imgFx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      imgFx.principal,
			ModelID:        imgFx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-conflict-preserve"),
			IdempotencyKey: "img-conflict-preserve",
			ImageCount:     1,
			Async:          true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, imgFx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		rc, openErr := store.Open(ctx, imgKey)
		require.NoError(t, openErr, "image output asset must NOT be deleted on ErrConflict")
		_ = rc.Close()

		var imgEvt OutboxEvent
		require.NoError(t, imgFx.db.Where("aggregate_id = ? AND event_type = ?", imgAdmitted.Operation.ID, OutboxEventTypeImageJobExecute).First(&imgEvt).Error)
		assert.Equal(t, OutboxStateCompleted, imgEvt.State)

		// Audio ErrConflict must preserve generated output asset and complete outbox cleanly.
		audFx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 500_000)
		prevAudExec := getDefaultAudioJobExecutor()
		t.Cleanup(func() { SetDefaultAudioJobExecutor(prevAudExec) })

		audKey := fmt.Sprintf("org_1/prj_1/conflict_aud_%d.mp3", time.Now().UnixNano())
		t.Cleanup(func() { _ = store.Delete(context.Background(), audKey) })
		SetDefaultAudioJobExecutor(func(callCtx context.Context, req AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			size, sha, putErr := store.Put(callCtx, audKey, bytes.NewReader([]byte("mp3-bytes")), 1024)
			require.NoError(t, putErr)
			require.NoError(t, audFx.db.Model(&Operation{}).
				Where("id = ?", req.OperationID).
				Update("execution_state", ExecStateFailed).Error)
			return &AudioJobExecutionResult{
				HTTPStatus:       200,
				ActualCharacters: 100,
				OutputAudioBytes: size,
				OutputAssets: []GeneratedOutputAsset{{
					StorageKey: audKey,
					MimeType:   "audio/mpeg",
					SHA256:     sha,
					Kind:       AssetKindOutput,
					SizeBytes:  size,
				}},
			}, nil
		})

		audAdmitted, err := audFx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       audFx.principal,
			ModelID:         audFx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("aud-conflict-preserve"),
			IdempotencyKey:  "aud-conflict-preserve",
			InputCharacters: 100,
			Async:           true,
		})
		require.NoError(t, err)

		audProcessed, err := RunOutboxTick(ctx, audFx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, audProcessed)

		audRC, audOpenErr := store.Open(ctx, audKey)
		require.NoError(t, audOpenErr, "audio output asset must NOT be deleted on ErrConflict")
		_ = audRC.Close()

		var audEvt OutboxEvent
		require.NoError(t, audFx.db.Where("aggregate_id = ? AND event_type = ?", audAdmitted.Operation.ID, OutboxEventTypeAudioJobExecute).First(&audEvt).Error)
		assert.Equal(t, OutboxStateCompleted, audEvt.State)
	})

	t.Run("post_rpc_settle_failure_preserves_assets_and_escalates_for_reconciliation", func(t *testing.T) {
		ctx := context.Background()
		t.Setenv("MAAS_ASSET_STORAGE_DIR", t.TempDir())
		prevDelay := workerPostRPCSettleRetryDelay
		workerPostRPCSettleRetryDelay = 0
		t.Cleanup(func() { workerPostRPCSettleRetryDelay = prevDelay })

		store := DefaultAssetStorage()
		require.NotNil(t, store)

		// 1. Image post-RPC settlement failure preserves output assets, escalates to outcome_unknown/reconciliation_required,
		// marks execute outbox completed, alerts cleanly on reconciliation_required outbox, and recovers via ReconcileOutcomeUnknownJob.
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		prevExec := getDefaultImageJobExecutor()
		t.Cleanup(func() { SetDefaultImageJobExecutor(prevExec) })

		imgKey := fmt.Sprintf("org_1/prj_1/preserved_img_%d.png", time.Now().UnixNano())
		t.Cleanup(func() { _ = store.Delete(context.Background(), imgKey) })
		SetDefaultImageJobExecutor(func(callCtx context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			size, sha, putErr := store.Put(callCtx, imgKey, bytes.NewReader([]byte("png-bytes")), 1024)
			require.NoError(t, putErr)
			return &ImageJobExecutionResult{
				ProviderRequestID: "req_img_preserve",
				HTTPStatus:        200,
				LatencyMs:         -1, // triggers non-conflict failure during SettleImageOperation
				ActualImageCount:  2,
				OutputBase64Count: 1,
				OutputAssets: []GeneratedOutputAsset{{
					StorageKey: imgKey,
					MimeType:   "image/png",
					SHA256:     sha,
					Kind:       AssetKindOutput,
					SizeBytes:  size,
				}},
			}, nil
		})

		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("preserve-img-on-settle-fail"),
			IdempotencyKey: "img-preserve-on-settle-fail",
			ImageCount:     3,
			Async:          true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		// Storage object must STILL exist on disk (never destroyed!).
		rc, openErr := store.Open(ctx, imgKey)
		require.NoError(t, openErr, "generated image output asset must be preserved on post-RPC settlement failure")
		_ = rc.Close()

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)
		assert.Equal(t, FundingStateReconciliationRequired, op.FundingState)
		assert.Equal(t, "settlement_failed", op.ErrorCode)

		var execEvt OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", admitted.Operation.ID, OutboxEventTypeImageJobExecute).First(&execEvt).Error)
		assert.Equal(t, OutboxStateCompleted, execEvt.State)

		// Second outbox tick handles operation.reconciliation_required cleanly (marks completed, NOT dead_letter).
		processed2, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed2)
		var reconEvt OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", admitted.Operation.ID, OutboxEventTypeReconciliationRequired).First(&reconEvt).Error)
		assert.Equal(t, OutboxStateCompleted, reconEvt.State)

		// ReconcileOutcomeUnknownJob with ActualImageCount=0 recovers captured_usage (2 images = 40,000 quota) + preserved output asset!
		reconciled, err := fx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: admitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:      "recover preserved image output",
			ActualImageCount:  0,
			ActorUserID:       9,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, reconciled.ExecutionState)
		assert.Equal(t, FundingStateSettled, reconciled.FundingState)
		require.Len(t, reconciled.Assets, 1)
		assert.Equal(t, DeliveryStateReady, reconciled.Assets[0].DeliveryState)

		acct, err := fx.ledgerSvc.GetAccountSummary(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000-40_000), acct.Account.AvailableQuota)
		assert.Equal(t, int64(0), acct.Account.ReservedQuota)

		// 2. Audio post-RPC settlement failure also preserves output assets and recovers via ReconcileOutcomeUnknownJob.
		audFx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 500_000)
		prevAudExec := getDefaultAudioJobExecutor()
		t.Cleanup(func() { SetDefaultAudioJobExecutor(prevAudExec) })

		audKey := fmt.Sprintf("org_1/prj_1/preserved_aud_%d.mp3", time.Now().UnixNano())
		t.Cleanup(func() { _ = store.Delete(context.Background(), audKey) })
		SetDefaultAudioJobExecutor(func(callCtx context.Context, _ AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			size, sha, putErr := store.Put(callCtx, audKey, bytes.NewReader([]byte("mp3-bytes")), 1024)
			require.NoError(t, putErr)
			return &AudioJobExecutionResult{
				ProviderRequestID: "req_aud_preserve",
				HTTPStatus:        200,
				LatencyMs:         -1, // triggers non-conflict failure during SettleAudioOperation
				ActualCharacters:  400,
				OutputAudioBytes:  size,
				OutputAssets: []GeneratedOutputAsset{{
					StorageKey: audKey,
					MimeType:   "audio/mpeg",
					SHA256:     sha,
					Kind:       AssetKindOutput,
					SizeBytes:  size,
				}},
			}, nil
		})

		audAdmitted, err := audFx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       audFx.principal,
			ModelID:         audFx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("preserve-aud-on-settle-fail"),
			IdempotencyKey:  "aud-preserve-on-settle-fail",
			InputCharacters: 1000,
			Async:           true,
		})
		require.NoError(t, err)

		audProcessed, err := RunOutboxTick(ctx, audFx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, audProcessed)

		audRC, audOpenErr := store.Open(ctx, audKey)
		require.NoError(t, audOpenErr, "generated audio output asset must be preserved on post-RPC settlement failure")
		_ = audRC.Close()

		audReconciled, err := audFx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: audAdmitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:      "recover preserved audio output",
			ActualCharacters:  0,
			ActorUserID:       9,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, audReconciled.ExecutionState)
		assert.Equal(t, FundingStateSettled, audReconciled.FundingState)
		require.Len(t, audReconciled.Assets, 1)

		audAcct, err := audFx.ledgerSvc.GetAccountSummary(ctx, audFx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000-4_000), audAcct.Account.AvailableQuota) // 400 chars * 10 quota/char
	})

	t.Run("lease_constants_and_sqlite_batch_cap", func(t *testing.T) {
		assert.Equal(t, 180*time.Second, workerOutboxLease)
		assert.Equal(t, 180*time.Second, videoPollLease)

		db := openTestDB(t)
		require.NoError(t, MigrateMaaS(db))
		ctx := context.Background()
		now := time.Now().UTC().Unix()

		assert.Equal(t, 1, workerRPCConcurrency(db))
		expectedMaxBatch := 2 * workerRPCConcurrency(db)
		assert.Equal(t, 2, expectedMaxBatch)

		for i := range 10 {
			evt := OutboxEvent{
				EventKey:      fmt.Sprintf("maas.billing.settled:batch-cap-%d", i),
				AggregateType: "billing_operation",
				AggregateID:   int64(200 + i),
				EventType:     outboxEventTypeBillingSettled,
				Destination:   outboxDestinationInternal,
				Payload:       `{}`,
				State:         OutboxStatePending,
				MaxAttempts:   3,
				NextRunAt:     now - 5,
				LeaseVersion:  1,
				CreatedAt:     now - 5,
				UpdatedAt:     now - 5,
			}
			require.NoError(t, db.Create(&evt).Error)
		}

		processed, err := RunOutboxTick(ctx, db, 50)
		require.NoError(t, err)
		assert.Equal(t, expectedMaxBatch, processed)
	})

	t.Run("concurrent_worker_batch_recovers_executor_panic", func(t *testing.T) {
		items := []int{1, 2, 3, 4, 5, 6}
		processed, errs := runWorkerBatch(items, 4, "outbox_test", func(v int) (bool, error) {
			if v == 2 || v == 5 {
				panic(fmt.Sprintf("boom-%d", v))
			}
			return true, nil
		})
		assert.Equal(t, 4, processed)
		require.Len(t, errs, 2)
		for _, err := range errs {
			assert.Contains(t, err.Error(), "worker panic: boom-")
		}
	})
}

func TestRunOutboxTick_GA3ReconcileImageAndAudioOutcomeUnknown(t *testing.T) {
	t.Run("image_outcome_unknown_confirm_succeeded_settle", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		ctx := context.Background()

		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-reconcile"),
			IdempotencyKey: "img-reconcile-1",
			ImageCount:     3,
			Async:          true,
		})
		require.NoError(t, err)
		require.Equal(t, int64(60_000), admitted.Operation.MaxChargeQuota) // 3 * $0.04 * 500,000

		require.NoError(t, fx.jobSvc.MarkJobOutcomeUnknown(ctx, fx.org.ID, admitted.Operation.ID, admitted.Attempt.ID, "timeout"))

		// Out-of-range actual_image_count rejected with ErrInvalidInput.
		_, err = fx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: admitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			ActualImageCount:  MaxImageCount + 1,
			ActorUserID:       9,
		})
		require.ErrorIs(t, err, ErrInvalidInput)

		reconciled, err := fx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: admitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:      "upstream billed 2 images",
			ActualImageCount:  2,
			ActorUserID:       9,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, reconciled.ExecutionState)
		assert.Equal(t, FundingStateSettled, reconciled.FundingState)

		acct, err := fx.ledgerSvc.GetAccountSummary(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.Account.ReservedQuota)
		assert.Equal(t, int64(460_000), acct.Account.AvailableQuota) // 500,000 - 40,000 (2 images)

		var usageEvt UsageEvent
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&usageEvt).Error)
		assert.Equal(t, UsageSourceReconciled, usageEvt.Source)
	})

	t.Run("audio_tts_and_asr_outcome_unknown_confirm_succeeded_settle", func(t *testing.T) {
		ctx := context.Background()

		// TTS reconcile with ActualCharacters.
		ttsFx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") / 1000 * 0.02`, `u("characters") / 1000 * 0.01`, 500_000)
		ttsAdmitted, err := ttsFx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       ttsFx.principal,
			ModelID:         ttsFx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("tts-reconcile"),
			IdempotencyKey:  "tts-reconcile-1",
			InputCharacters: 2000,
			Async:           true,
		})
		require.NoError(t, err)
		require.NoError(t, ttsFx.jobSvc.MarkJobOutcomeUnknown(ctx, ttsFx.org.ID, ttsAdmitted.Operation.ID, ttsAdmitted.Attempt.ID, "timeout"))

		ttsReconciled, err := ttsFx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: ttsAdmitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:      "provider billed 1000 chars",
			ActualCharacters:  1000,
			ActorUserID:       10,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, ttsReconciled.ExecutionState)
		assert.Equal(t, FundingStateSettled, ttsReconciled.FundingState)

		ttsAcct, err := ttsFx.ledgerSvc.GetAccountSummary(ctx, ttsFx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(490_000), ttsAcct.Account.AvailableQuota) // 500,000 - 10,000 (1k chars * $0.02)

		// ASR reconcile with u("audio_duration_seconds") pricing key parity (P1 #2) + ActualDurationSeconds (P0 #5).
		asrFx := setupAudioJobTestFixture(t, OperationAudioTranscribe, `u("audio_duration_seconds") * 0.01`, `u("audio_duration_seconds") * 0.005`, 1_000_000)
		asrAdmitted, err := asrFx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:            asrFx.principal,
			ModelID:              asrFx.model.PublicModelID,
			Operation:            OperationAudioTranscribe,
			PayloadHash:          SHA256Hex("asr-reconcile"),
			IdempotencyKey:       "asr-reconcile-1",
			AudioDurationSeconds: 120,
			Async:                true,
		})
		require.NoError(t, err)
		require.Equal(t, int64(600_000), asrAdmitted.Operation.MaxChargeQuota) // 120 * $0.01 * 500,000
		require.NoError(t, asrFx.jobSvc.MarkJobOutcomeUnknown(ctx, asrFx.org.ID, asrAdmitted.Operation.ID, asrAdmitted.Attempt.ID, "timeout"))

		asrReconciled, err := asrFx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID:     asrAdmitted.Operation.PublicID,
			Decision:              ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:          "provider billed 60s",
			ActualDurationSeconds: 60,
			ActorUserID:           10,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, asrReconciled.ExecutionState)
		assert.Equal(t, FundingStateSettled, asrReconciled.FundingState)

		asrAcct, err := asrFx.ledgerSvc.GetAccountSummary(ctx, asrFx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(700_000), asrAcct.Account.AvailableQuota) // 1,000,000 - 300,000 (60s * $0.01)
	})
}

func TestRunOutboxTick_GA3MediaProjectBudgetAndAssetURLs(t *testing.T) {
	t.Run("media_admission_enforces_project_budget_config", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		ctx := context.Background()

		require.NoError(t, fx.db.Model(&Project{}).
			Where("id = ?", fx.project.ID).
			Update("budget_config", `{"hard_cap_quota":30000}`).Error)

		// 2 images = 40,000 quota > 30,000 project hard cap -> ErrBudgetExceeded even with empty BudgetScopes.
		_, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:   fx.principal,
			ModelID:     fx.model.PublicModelID,
			Operation:   OperationImageGenerate,
			PayloadHash: SHA256Hex("over-budget-image"),
			ImageCount:  2,
		})
		require.ErrorIs(t, err, ErrBudgetExceeded)

		// 1 image = 20,000 quota <= 30,000 -> admitted cleanly.
		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:   fx.principal,
			ModelID:     fx.model.PublicModelID,
			Operation:   OperationImageGenerate,
			PayloadHash: SHA256Hex("within-budget-image"),
			ImageCount:  1,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(20_000), admitted.Operation.MaxChargeQuota)
	})

	t.Run("asset_service_uses_upload_and_download_url_templates", func(t *testing.T) {
		db := openTestDB(t)
		require.NoError(t, MigrateMaaS(db))
		store, err := NewLocalPrivateAssetStorage(t.TempDir())
		require.NoError(t, err)
		svc := NewAssetService(db, store, nil)
		ctx := context.Background()

		intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
			OrganizationID: 1,
			ProjectID:      2,
			OwnerUserID:    3,
			Kind:           AssetKindInput,
			MimeType:       "image/png",
		})
		require.NoError(t, err)
		assert.Contains(t, intent.UploadURL, "/upload?token=")
		assert.NotContains(t, intent.UploadURL, "/content?token=")

		_, err = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, bytes.NewReader([]byte("\x89PNG\r\n\x1a\n1234")), "image/png")
		require.NoError(t, err)

		dl, err := svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
			OrganizationID: 1,
			ProjectID:      2,
			AssetPublicID:  intent.Asset.PublicID,
			Audience:       AssetDownloadAudienceUser,
		})
		require.NoError(t, err)
		assert.Contains(t, dl.URL, "/download?token=")
		assert.NotContains(t, dl.URL, "/content?token=")
	})
}

func TestRunExpiredAssetGCTick_AndDetachedCleanup(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	storageDir := t.TempDir()
	t.Setenv("MAAS_ASSET_STORAGE_DIR", storageDir)
	store, err := NewLocalPrivateAssetStorage(storageDir)
	require.NoError(t, err)

	ctx := context.Background()
	now := time.Now().UTC().Unix()

	// Helper to seed an Asset row + optional file on disk.
	seedAsset := func(pubID string, expiresAt int64, writeFile bool) Asset {
		t.Helper()
		key := "org_1/proj_1/" + pubID
		if writeFile {
			_, _, putErr := store.Put(ctx, key, bytes.NewReader([]byte("asset-bytes-"+pubID)), DefaultMaxAssetBytes)
			require.NoError(t, putErr)
		}
		a := Asset{
			PublicID:        pubID,
			OrganizationID:  1,
			ProjectID:       1,
			Kind:            AssetKindOutput,
			Source:          AssetSourceUpload,
			StorageBackend:  AssetStorageBackendLocal,
			StorageKey:      key,
			MimeType:        "image/png",
			SizeBytes:       16,
			ValidationState: AssetValidationValidated,
			DeliveryState:   DeliveryStateReady,
			ExpiresAt:       expiresAt,
			Version:         1,
			CreatedAt:       now - 7200,
			UpdatedAt:       now - 7200,
		}
		require.NoError(t, db.Create(&a).Error)
		return a
	}

	seedOp := func(pubID, execState string) Operation {
		t.Helper()
		op := Operation{
			PublicID:       pubID,
			RootRequestID:  "req_" + pubID,
			RequestID:      "req_" + pubID,
			OrganizationID: 1,
			ProjectID:      1,
			OperationType:  OperationImageGenerate,
			RequestedModel: "img-model",
			PayloadHash:    SHA256Hex(pubID),
			ExecutionState: execState,
			DeliveryState:  DeliveryStateReady,
			FundingState:   FundingStateReserved,
			Version:        1,
			CreatedAt:      now - 3600,
			UpdatedAt:      now - 3600,
		}
		require.NoError(t, db.Create(&op).Error)
		return op
	}

	// 1. Expired unreferenced asset with file on disk -> reclaimed.
	aExpired := seedAsset("ast_gc_expired", now-120, true)
	// 2. Expired asset whose file is already missing on disk -> marked expired cleanly.
	aMissingFile := seedAsset("ast_gc_missing", now-90, false)
	// 3. Expired asset referenced by non-terminal running op -> skipped.
	aRunningRef := seedAsset("ast_gc_running", now-80, true)
	opRunning := seedOp("op_gc_running", ExecStateRunning)
	require.NoError(t, db.Create(&OperationAsset{
		OperationID: opRunning.ID,
		AssetID:     aRunningRef.ID,
		Role:        OperationAssetRoleOutput,
		CreatedAt:   now - 3600,
	}).Error)
	// 4. Expired asset referenced by outcome_unknown op -> skipped.
	aUnknownRef := seedAsset("ast_gc_unknown", now-70, true)
	opUnknown := seedOp("op_gc_unknown", ExecStateOutcomeUnknown)
	require.NoError(t, db.Create(&OperationAsset{
		OperationID: opUnknown.ID,
		AssetID:     aUnknownRef.ID,
		Role:        OperationAssetRoleOutput,
		CreatedAt:   now - 3600,
	}).Error)
	// 5. Expired asset referenced only by terminal succeeded op -> reclaimed.
	aSucceededRef := seedAsset("ast_gc_succeeded", now-60, true)
	opSucceeded := seedOp("op_gc_succeeded", ExecStateSucceeded)
	require.NoError(t, db.Create(&OperationAsset{
		OperationID: opSucceeded.ID,
		AssetID:     aSucceededRef.ID,
		Role:        OperationAssetRoleOutput,
		CreatedAt:   now - 3600,
	}).Error)
	// 6. Active non-expired asset -> untouched.
	aActive := seedAsset("ast_gc_active", now+3600, true)

	reclaimed, err := RunExpiredAssetGCTick(ctx, db, 100)
	require.NoError(t, err)
	assert.Equal(t, 3, reclaimed)

	// Verify DB states and disk presence.
	for _, id := range []int64{aExpired.ID, aMissingFile.ID, aSucceededRef.ID} {
		var reloaded Asset
		require.NoError(t, db.First(&reloaded, id).Error)
		assert.Equal(t, DeliveryStateExpired, reloaded.DeliveryState)
		_, openErr := store.Open(ctx, reloaded.StorageKey)
		assert.ErrorIs(t, openErr, ErrNotFound)
	}
	for _, id := range []int64{aRunningRef.ID, aUnknownRef.ID, aActive.ID} {
		var reloaded Asset
		require.NoError(t, db.First(&reloaded, id).Error)
		assert.Equal(t, DeliveryStateReady, reloaded.DeliveryState)
		rc, openErr := store.Open(ctx, reloaded.StorageKey)
		require.NoError(t, openErr)
		_ = rc.Close()
	}

	// Verify default worker config includes 15-minute AssetGCInterval.
	assert.Equal(t, 15*time.Minute, DefaultBackgroundWorkerConfig().AssetGCInterval)
}

type flakyDeleteAssetStorage struct {
	AssetStorage
	failDelete bool
}

func (s *flakyDeleteAssetStorage) Delete(ctx context.Context, key string) error {
	if s.failDelete {
		return errors.New("simulated object store delete outage")
	}
	return s.AssetStorage.Delete(ctx, key)
}

func TestRunExpiredAssetGCTick_RetryableDeleteAndScanCap(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	baseStore, err := NewLocalPrivateAssetStorage(t.TempDir())
	require.NoError(t, err)
	flakyStore := &flakyDeleteAssetStorage{AssetStorage: baseStore, failDelete: true}

	ctx := context.Background()
	now := time.Now().UTC().Unix()

	// 1. Expired asset whose storage.Delete fails on Tick 1 stays in "expiring" and is retried to "expired" on Tick 2.
	expKey := "org_1/proj_1/ast_gc_retry_exp"
	_, _, err = baseStore.Put(ctx, expKey, bytes.NewReader([]byte("retry-exp-bytes")), DefaultMaxAssetBytes)
	require.NoError(t, err)
	expAsset := Asset{
		PublicID:        "ast_gc_retry_exp",
		OrganizationID:  1,
		ProjectID:       1,
		Kind:            AssetKindOutput,
		Source:          AssetSourceUpload,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      expKey,
		MimeType:        "image/png",
		SizeBytes:       15,
		ValidationState: AssetValidationValidated,
		DeliveryState:   DeliveryStateReady,
		ExpiresAt:       now - 60,
		Version:         1,
		CreatedAt:       now - 3600,
		UpdatedAt:       now - 3600,
	}
	require.NoError(t, db.Create(&expAsset).Error)

	// 2. Non-expired asset stuck in "deleting" (e.g. DeleteAsset failed storage.Delete) must also be retried by GC.
	delKey := "org_1/proj_1/ast_gc_retry_del"
	_, _, err = baseStore.Put(ctx, delKey, bytes.NewReader([]byte("retry-del-bytes")), DefaultMaxAssetBytes)
	require.NoError(t, err)
	delAsset := Asset{
		PublicID:        "ast_gc_retry_del",
		OrganizationID:  1,
		ProjectID:       1,
		Kind:            AssetKindOutput,
		Source:          AssetSourceUpload,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      delKey,
		MimeType:        "image/png",
		SizeBytes:       15,
		ValidationState: AssetValidationValidated,
		DeliveryState:   assetDeliveryStateDeleting,
		ExpiresAt:       now + 86400,
		DeletedAt:       now - 10,
		Version:         2,
		CreatedAt:       now - 3600,
		UpdatedAt:       now - 10,
	}
	require.NoError(t, db.Create(&delAsset).Error)

	// Tick 1 with storage outage: neither asset transitions to final expired/deleted; files remain on disk.
	reclaimed1, err1 := runExpiredAssetGCTickWithStorage(ctx, db, flakyStore, 10)
	require.Error(t, err1)
	assert.Equal(t, 0, reclaimed1)

	var reloadedExp, reloadedDel Asset
	require.NoError(t, db.First(&reloadedExp, expAsset.ID).Error)
	require.NoError(t, db.First(&reloadedDel, delAsset.ID).Error)
	assert.Equal(t, assetDeliveryStateExpiring, reloadedExp.DeliveryState)
	assert.Equal(t, assetDeliveryStateDeleting, reloadedDel.DeliveryState)

	// Tick 2 after storage recovers: both assets are physically deleted and finalized to expired/deleted.
	flakyStore.failDelete = false
	reclaimed2, err2 := runExpiredAssetGCTickWithStorage(ctx, db, flakyStore, 10)
	require.NoError(t, err2)
	assert.Equal(t, 2, reclaimed2)

	require.NoError(t, db.First(&reloadedExp, expAsset.ID).Error)
	require.NoError(t, db.First(&reloadedDel, delAsset.ID).Error)
	assert.Equal(t, DeliveryStateExpired, reloadedExp.DeliveryState)
	assert.Equal(t, DeliveryStateDeleted, reloadedDel.DeliveryState)
	_, openErr := baseStore.Open(ctx, expKey)
	assert.ErrorIs(t, openErr, ErrNotFound)
	_, openErr = baseStore.Open(ctx, delKey)
	assert.ErrorIs(t, openErr, ErrNotFound)

	// 3. Scan cap: 105 pinned expired assets ahead of 1 reclaimable expired asset stop at maxScanned=100 for limit=2.
	pinOp := Operation{
		PublicID:       "op_gc_pin_cap",
		RootRequestID:  "req_gc_pin_cap",
		RequestID:      "req_gc_pin_cap",
		OrganizationID: 1,
		ProjectID:      1,
		OperationType:  OperationImageGenerate,
		RequestedModel: "img-model",
		PayloadHash:    SHA256Hex("gc-pin-cap"),
		ExecutionState: ExecStateOutcomeUnknown,
		DeliveryState:  DeliveryStatePending,
		FundingState:   FundingStateReconciliationRequired,
		Version:        1,
		CreatedAt:      now - 3600,
		UpdatedAt:      now - 3600,
	}
	require.NoError(t, db.Create(&pinOp).Error)

	for i := range 105 {
		pub := fmt.Sprintf("ast_gc_pinned_%03d", i)
		a := Asset{
			PublicID:        pub,
			OrganizationID:  1,
			ProjectID:       1,
			Kind:            AssetKindOutput,
			Source:          AssetSourceUpload,
			StorageBackend:  AssetStorageBackendLocal,
			StorageKey:      "org_1/proj_1/" + pub,
			MimeType:        "image/png",
			SizeBytes:       8,
			ValidationState: AssetValidationValidated,
			DeliveryState:   DeliveryStateReady,
			ExpiresAt:       now - 60,
			Version:         1,
			CreatedAt:       now - 3600,
			UpdatedAt:       now - 3600,
		}
		require.NoError(t, db.Create(&a).Error)
		require.NoError(t, db.Create(&OperationAsset{
			OperationID: pinOp.ID,
			AssetID:     a.ID,
			Role:        OperationAssetRoleOutput,
			Position:    i,
			CreatedAt:   now - 3600,
		}).Error)
	}
	tailAsset := Asset{
		PublicID:        "ast_gc_after_cap",
		OrganizationID:  1,
		ProjectID:       1,
		Kind:            AssetKindOutput,
		Source:          AssetSourceUpload,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      "org_1/proj_1/ast_gc_after_cap",
		MimeType:        "image/png",
		SizeBytes:       8,
		ValidationState: AssetValidationValidated,
		DeliveryState:   DeliveryStateReady,
		ExpiresAt:       now - 60,
		Version:         1,
		CreatedAt:       now - 3600,
		UpdatedAt:       now - 3600,
	}
	require.NoError(t, db.Create(&tailAsset).Error)

	reclaimedCap, errCap := runExpiredAssetGCTickWithStorage(ctx, db, baseStore, 2)
	require.NoError(t, errCap)
	assert.Equal(t, 1, reclaimedCap, "pinned assets must be excluded in SQL so expired tailAsset is not starved")
	var reloadedTail Asset
	require.NoError(t, db.First(&reloadedTail, tailAsset.ID).Error)
	assert.Equal(t, DeliveryStateExpired, reloadedTail.DeliveryState)
	var pinnedStillReady int64
	require.NoError(t, db.Model(&Asset{}).Where("public_id LIKE ? AND delivery_state = ?", "ast_gc_pinned_%", DeliveryStateReady).Count(&pinnedStillReady).Error)
	assert.Equal(t, int64(105), pinnedStillReady)
}

func TestMaaSWorkersRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("outbox_tick_completes_reconciliation_required_without_dead_letter", func(t *testing.T) {
		db := openTestDB(t)
		require.NoError(t, MigrateMaaS(db))
		now := time.Now().UTC().Unix()

		evt := OutboxEvent{
			EventKey:      "op:999:finalize:reconciliation_required",
			AggregateType: "operation",
			AggregateID:   999,
			EventType:     OutboxEventTypeReconciliationRequired,
			Destination:   outboxDestinationInternal,
			Payload:       `{"operation_id":999,"error_code":"settlement_failed"}`,
			State:         OutboxStatePending,
			MaxAttempts:   10,
			NextRunAt:     now - 1,
			LeaseVersion:  1,
			CreatedAt:     now - 1,
			UpdatedAt:     now - 1,
		}
		require.NoError(t, db.Create(&evt).Error)

		processed, err := RunOutboxTick(ctx, db, 10)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var reloaded OutboxEvent
		require.NoError(t, db.First(&reloaded, evt.ID).Error)
		assert.Equal(t, OutboxStateCompleted, reloaded.State)
		assert.Empty(t, reloaded.LastError)
	})

	t.Run("video_cancel_escalates_stale_submitting_and_exhausted_retries_to_outcome_unknown", func(t *testing.T) {
		const (
			saleExpr = `u("seconds") * 0.10`
			costExpr = `u("seconds") * 0.05`
		)
		fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 2_000_000)
		t.Cleanup(func() { SetDefaultVideoJobExecutors(nil, nil, nil) })

		// Case 1: Stale submitting attempt (> 180s) with empty provider_task_id escalates immediately to outcome_unknown.
		job1, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-cancel-stale-submitting",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", job1.OperationID).
			Updates(map[string]any{
				"submit_state": AttemptSubmitSubmitting,
				"updated_at":   time.Now().UTC().Unix() - int64(workerOutboxLease.Seconds()) - 10,
			}).Error)
		_, err = fx.jobSvc.CancelJob(ctx, CancelJobInput{
			OrganizationID: fx.org.ID,
			ProjectID:      fx.project.ID,
			ProjectKeyID:   fx.principal.ProjectKeyID,
			JobPublicID:    job1.ID,
			Reason:         "cancel_stale_submitting",
		})
		require.NoError(t, err)
		// Defer submit event so cancel event runs directly.
		require.NoError(t, fx.db.Model(&OutboxEvent{}).
			Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeVideoJobSubmit, job1.OperationID).
			Update("next_run_at", time.Now().UTC().Unix()+3600).Error)

		processed1, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed1)

		var op1 Operation
		require.NoError(t, fx.db.First(&op1, job1.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op1.ExecutionState)
		var cancelEvt1 OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeVideoJobCancel, job1.OperationID).First(&cancelEvt1).Error)
		assert.Equal(t, OutboxStateCompleted, cancelEvt1.State)

		// Case 2: Cancel retries exhausted on fresh submitting attempt escalates to outcome_unknown instead of stranding in cancel_requested.
		job2, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "vid-cancel-exhausted-retries",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id = ?", job2.OperationID).
			Update("submit_state", AttemptSubmitSubmitting).Error)
		_, err = fx.jobSvc.CancelJob(ctx, CancelJobInput{
			OrganizationID: fx.org.ID,
			ProjectID:      fx.project.ID,
			ProjectKeyID:   fx.principal.ProjectKeyID,
			JobPublicID:    job2.ID,
			Reason:         "cancel_exhausted_retries",
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OutboxEvent{}).
			Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeVideoJobSubmit, job2.OperationID).
			Update("next_run_at", time.Now().UTC().Unix()+3600).Error)
		// Fast-forward cancel outbox attempts to MaxAttempts-1 so next claim hits MaxAttempts.
		require.NoError(t, fx.db.Model(&OutboxEvent{}).
			Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeVideoJobCancel, job2.OperationID).
			Update("attempts", defaultVideoJobMaxTries-1).Error)

		processed2, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed2)

		var op2 Operation
		require.NoError(t, fx.db.First(&op2, job2.OperationID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op2.ExecutionState)
		var cancelEvt2 OutboxEvent
		require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeVideoJobCancel, job2.OperationID).First(&cancelEvt2).Error)
		assert.Equal(t, OutboxStateCompleted, cancelEvt2.State)
	})
}

func TestVideoWorkersWave2CancelPendingGuardAndUnknownSubmitStatus(t *testing.T) {
	t.Cleanup(func() { SetDefaultVideoJobExecutors(nil, nil, nil) })
	const (
		saleExpr = `u("seconds") * 0.10`
		costExpr = `u("seconds") * 0.05`
	)
	ctx := context.Background()
	fx := setupVideoWorkerTestFixture(t, saleExpr, costExpr, 1_000_000)

	// W2-P1-5: requirePending rejects cancel-and-release inside tx when attempt is no longer pending,
	// rolling back reservation release so reserved funds stay protected.
	job1, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "idem_w2_guard_1",
		DurationSeconds: 5,
		Body:            []byte(`{"prompt":"sunset"}`),
	})
	require.NoError(t, err)
	var op1 Operation
	require.NoError(t, fx.db.First(&op1, job1.OperationID).Error)
	var att1 OperationAttempt
	require.NoError(t, fx.db.Where("operation_id = ?", op1.ID).First(&att1).Error)
	require.NoError(t, fx.db.Model(&OperationAttempt{}).Where("id = ?", att1.ID).Updates(map[string]any{
		"submit_state":     AttemptSubmitSubmitting,
		"provider_task_id": "prov_inflight_1",
	}).Error)

	cancelErr := cancelAndReleaseVideoOperation(ctx, fx.db, op1, att1.ID, "cancelled_before_submit", true)
	require.ErrorIs(t, cancelErr, ErrConflict)
	require.NoError(t, fx.db.First(&op1, job1.OperationID).Error)
	assert.Equal(t, FundingStateReserved, op1.FundingState)
	assert.NotEqual(t, ExecStateCancelled, op1.ExecutionState)

	// W2-P1-6: unrecognized submit status escalates to outcome_unknown (keeping funds reserved),
	// whereas explicit "failed" releases funds via FailAndReleaseLanguageOperation.
	jobUnknown, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "idem_w2_unknown_status",
		DurationSeconds: 5,
		Body:            []byte(`{"prompt":"storm"}`),
	})
	require.NoError(t, err)
	SetDefaultVideoJobExecutors(func(_ context.Context, req VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
		if req.OperationID == jobUnknown.OperationID {
			return &VideoJobSubmitResult{Status: "vendor_weird_pending_state", ProviderTaskID: "prov_weird_1", HTTPStatus: 200}, nil
		}
		return &VideoJobSubmitResult{Status: "failed", HTTPStatus: 400}, nil
	}, nil, nil)
	_, err = RunOutboxTick(ctx, fx.db, 20)
	require.NoError(t, err)
	var opUnknown Operation
	require.NoError(t, fx.db.First(&opUnknown, jobUnknown.OperationID).Error)
	assert.Equal(t, ExecStateOutcomeUnknown, opUnknown.ExecutionState)
	assert.Equal(t, FundingStateReserved, opUnknown.FundingState)

	jobFailed, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "idem_w2_failed_status",
		DurationSeconds: 5,
		Body:            []byte(`{"prompt":"rain"}`),
	})
	require.NoError(t, err)
	_, err = RunOutboxTick(ctx, fx.db, 20)
	require.NoError(t, err)
	var opFailed Operation
	require.NoError(t, fx.db.First(&opFailed, jobFailed.OperationID).Error)
	assert.Equal(t, ExecStateFailed, opFailed.ExecutionState)
	assert.Equal(t, FundingStateReleased, opFailed.FundingState)
}

func TestBatch5A_OutcomeUnknownConflictAndVideoPollEscalation(t *testing.T) {
	ctx := context.Background()
	t.Setenv("MAAS_ASSET_STORAGE_DIR", t.TempDir())
	prevDelay := workerPostRPCSettleRetryDelay
	workerPostRPCSettleRetryDelay = 0
	t.Cleanup(func() {
		workerPostRPCSettleRetryDelay = prevDelay
		SetDefaultImageJobExecutor(nil)
		SetDefaultAudioJobExecutor(nil)
		SetDefaultVideoJobExecutors(nil, nil, nil)
	})
	store := DefaultAssetStorage()
	require.NotNil(t, store)

	t.Run("image_conflict_on_outcome_unknown_escalates_and_preserves_outputs", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		imgKey := fmt.Sprintf("org_1/prj_1/b5a_img_unknown_%d.png", time.Now().UnixNano())
		t.Cleanup(func() { _ = store.Delete(context.Background(), imgKey) })

		SetDefaultImageJobExecutor(func(callCtx context.Context, req ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			size, sha, putErr := store.Put(callCtx, imgKey, bytes.NewReader([]byte("png-unknown")), 1024)
			require.NoError(t, putErr)
			require.NoError(t, fx.db.Model(&Operation{}).
				Where("id = ?", req.OperationID).
				Update("execution_state", ExecStateOutcomeUnknown).Error)
			return &ImageJobExecutionResult{
				ProviderRequestID: "req_img_unknown_conflict",
				HTTPStatus:        200,
				ActualImageCount:  2,
				OutputBase64Count: 1,
				OutputAssets: []GeneratedOutputAsset{{
					StorageKey: imgKey,
					MimeType:   "image/png",
					SHA256:     sha,
					Kind:       AssetKindOutput,
					SizeBytes:  size,
				}},
			}, nil
		})

		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("b5a-img-unknown-conflict"),
			IdempotencyKey: "b5a-img-unknown-conflict",
			ImageCount:     2,
			Async:          true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		rc, openErr := store.Open(ctx, imgKey)
		require.NoError(t, openErr)
		_ = rc.Close()

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)
		assert.Equal(t, FundingStateReconciliationRequired, op.FundingState)
		assert.Equal(t, "settlement_failed", op.ErrorCode)

		var reconEvt OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", admitted.Operation.ID, OutboxEventTypeReconciliationRequired).First(&reconEvt).Error)
		var payload map[string]any
		require.NoError(t, common.UnmarshalJsonStr(reconEvt.Payload, &payload))
		captured, ok := payload["captured_usage"].(map[string]any)
		require.True(t, ok, "captured_usage must be preserved on outcome_unknown conflict")
		assert.Equal(t, float64(2), captured["actual_image_count"])
		assert.Equal(t, []any{imgKey}, captured["storage_keys"])

		reconciled, err := fx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: admitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:      "recover image output from conflict",
			ActorUserID:       9,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, reconciled.ExecutionState)
		require.Len(t, reconciled.Assets, 1)
		assert.Equal(t, DeliveryStateReady, reconciled.Assets[0].DeliveryState)
	})

	t.Run("audio_conflict_on_outcome_unknown_escalates_and_preserves_outputs", func(t *testing.T) {
		fx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 500_000)
		audKey := fmt.Sprintf("org_1/prj_1/b5a_aud_unknown_%d.mp3", time.Now().UnixNano())
		t.Cleanup(func() { _ = store.Delete(context.Background(), audKey) })

		SetDefaultAudioJobExecutor(func(callCtx context.Context, req AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			size, sha, putErr := store.Put(callCtx, audKey, bytes.NewReader([]byte("mp3-unknown")), 1024)
			require.NoError(t, putErr)
			require.NoError(t, fx.db.Model(&Operation{}).
				Where("id = ?", req.OperationID).
				Update("execution_state", ExecStateOutcomeUnknown).Error)
			return &AudioJobExecutionResult{
				ProviderRequestID: "req_aud_unknown_conflict",
				HTTPStatus:        200,
				ActualCharacters:  120,
				OutputAudioBytes:  size,
				OutputAssets: []GeneratedOutputAsset{{
					StorageKey: audKey,
					MimeType:   "audio/mpeg",
					SHA256:     sha,
					Kind:       AssetKindOutput,
					SizeBytes:  size,
				}},
			}, nil
		})

		admitted, err := fx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("b5a-aud-unknown-conflict"),
			IdempotencyKey:  "b5a-aud-unknown-conflict",
			InputCharacters: 120,
			Async:           true,
		})
		require.NoError(t, err)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		rc, openErr := store.Open(ctx, audKey)
		require.NoError(t, openErr)
		_ = rc.Close()

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)
		assert.Equal(t, FundingStateReconciliationRequired, op.FundingState)
		assert.Equal(t, "settlement_failed", op.ErrorCode)

		var reconEvt OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", admitted.Operation.ID, OutboxEventTypeReconciliationRequired).First(&reconEvt).Error)
		var payload map[string]any
		require.NoError(t, common.UnmarshalJsonStr(reconEvt.Payload, &payload))
		captured, ok := payload["captured_usage"].(map[string]any)
		require.True(t, ok, "captured_usage must be preserved on audio outcome_unknown conflict")
		assert.Equal(t, float64(120), captured["actual_characters"])
		assert.Equal(t, []any{audKey}, captured["storage_keys"])

		reconciled, err := fx.jobSvc.ReconcileOutcomeUnknownJob(ctx, ReconcileOutcomeUnknownInput{
			OperationPublicID: admitted.Operation.PublicID,
			Decision:          ReconcileDecisionConfirmSucceededSettle,
			EvidenceNote:      "recover audio output from conflict",
			ActorUserID:       9,
		})
		require.NoError(t, err)
		assert.Equal(t, ExecStateSucceeded, reconciled.ExecutionState)
		require.Len(t, reconciled.Assets, 1)
		assert.Equal(t, DeliveryStateReady, reconciled.Assets[0].DeliveryState)
	})

	t.Run("video_poll_outcome_unknown_conflict_and_non_conflict_failure_preserve_outputs", func(t *testing.T) {
		fx := setupVideoWorkerTestFixture(t, `u("seconds") * 0.10`, `u("seconds") * 0.05`, 2_000_000)

		pollMode := make(map[int64]string)
		SetDefaultVideoJobExecutors(
			func(_ context.Context, req VideoJobSubmitRequest) (*VideoJobSubmitResult, error) {
				return &VideoJobSubmitResult{
					ProviderTaskID: fmt.Sprintf("vid_b5a_%d", req.OperationID),
					Status:         "running",
					HTTPStatus:     202,
				}, nil
			},
			func(_ context.Context, req VideoJobPollRequest) (*VideoJobPollResult, error) {
				if pollMode[req.OperationID] == "conflict" {
					require.NoError(t, fx.db.Model(&Operation{}).
						Where("id = ?", req.OperationID).
						Update("execution_state", ExecStateOutcomeUnknown).Error)
					return &VideoJobPollResult{
						Status:                "succeeded",
						HTTPStatus:            200,
						LatencyMs:             42,
						ActualDurationSeconds: 8,
						OutputURLs:            []string{"https://cdn.example.com/conflict-video.mp4"},
					}, nil
				}
				return &VideoJobPollResult{
					Status:                "succeeded",
					HTTPStatus:            200,
					LatencyMs:             -1, // triggers non-conflict validation failure in SettleVideoOperation
					ActualDurationSeconds: 7,
					OutputURLs:            []string{"https://cdn.example.com/retry-fail-video.mp4"},
				}, nil
			},
			nil,
		)

		jobConflict, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "b5a-vid-poll-conflict",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		pollMode[jobConflict.OperationID] = "conflict"

		jobFail, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "b5a-vid-poll-fail",
			DurationSeconds: 10,
		})
		require.NoError(t, err)
		pollMode[jobFail.OperationID] = "fail"

		_, err = RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OperationAttempt{}).
			Where("operation_id IN ?", []int64{jobConflict.OperationID, jobFail.OperationID}).
			Update("next_run_at", time.Now().UTC().Unix()-1).Error)

		polled, err := RunVideoPollTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 2, polled)

		for _, tc := range []struct {
			opID     int64
			duration float64
			url      string
		}{
			{opID: jobConflict.OperationID, duration: 8, url: "https://cdn.example.com/conflict-video.mp4"},
			{opID: jobFail.OperationID, duration: 7, url: "https://cdn.example.com/retry-fail-video.mp4"},
		} {
			var op Operation
			require.NoError(t, fx.db.First(&op, tc.opID).Error)
			assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)
			assert.Equal(t, FundingStateReconciliationRequired, op.FundingState)
			assert.Equal(t, "settlement_failed", op.ErrorCode)

			var att OperationAttempt
			require.NoError(t, fx.db.Where("operation_id = ?", tc.opID).First(&att).Error)
			assert.Equal(t, int64(0), att.NextRunAt)
			assert.Equal(t, AttemptSubmitUnknown, att.SubmitState)

			var reconEvt OutboxEvent
			require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", tc.opID, OutboxEventTypeReconciliationRequired).First(&reconEvt).Error)
			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(reconEvt.Payload, &payload))
			captured, ok := payload["captured_usage"].(map[string]any)
			require.True(t, ok, "captured_usage must be preserved for op %d", tc.opID)
			assert.Equal(t, tc.duration, captured["actual_duration_seconds"])
			assert.Equal(t, []any{tc.url}, captured["output_urls"])
		}
	})
}

func TestBatch5A_LeaseExpiredOutboxDeadLetterConvergence(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Unix()
	fx := setupVideoWorkerTestFixture(t, `u("seconds") * 0.10`, `u("seconds") * 0.05`, 3_000_000)

	// 1. Lease-expired asset transfer dead-letter converges asset & operation delivery_state to transfer_failed.
	assetJob, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "b5a-dlq-asset",
		DurationSeconds: 5,
	})
	require.NoError(t, err)
	require.NoError(t, fx.db.Model(&Operation{}).
		Where("id = ?", assetJob.OperationID).
		Updates(map[string]any{
			"execution_state": ExecStateSucceeded,
			"delivery_state":  DeliveryStateTransferring,
		}).Error)
	assetPubID, err := NewPublicID(PrefixAsset)
	require.NoError(t, err)
	asset := Asset{
		PublicID:        assetPubID,
		OrganizationID:  fx.org.ID,
		ProjectID:       fx.project.ID,
		Kind:            AssetKindOutput,
		MimeType:        "video/mp4",
		OriginalURL:     "https://cdn.example.com/dlq.mp4",
		ValidationState: AssetValidationPending,
		DeliveryState:   DeliveryStateTransferring,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, fx.db.Create(&asset).Error)
	require.NoError(t, NewAssetService(fx.db, nil, nil).AttachOperationAssetTx(fx.db, assetJob.OperationID, asset.ID, OperationAssetRoleOutput, 0, 0))
	assetPayload, err := common.Marshal(assetTransferOutboxPayload{
		AssetID:     asset.ID,
		OperationID: assetJob.OperationID,
		OriginalURL: asset.OriginalURL,
	})
	require.NoError(t, err)
	assetEvt := OutboxEvent{
		EventKey:      "b5a.dlq.asset",
		AggregateType: "asset",
		AggregateID:   asset.ID,
		EventType:     OutboxEventTypeAssetTransfer,
		Destination:   outboxDestinationInternal,
		Payload:       string(assetPayload),
		State:         OutboxStateProcessing,
		Attempts:      5,
		MaxAttempts:   5,
		NextRunAt:     now - 10,
		LeaseVersion:  6,
		CreatedAt:     now - 600,
		UpdatedAt:     now - 200,
	}
	require.NoError(t, fx.db.Create(&assetEvt).Error)

	// 2. Lease-expired video cancel dead-letter escalates operation to outcome_unknown.
	cancelJob, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "b5a-dlq-cancel",
		DurationSeconds: 5,
	})
	require.NoError(t, err)
	var cancelAtt OperationAttempt
	require.NoError(t, fx.db.Where("operation_id = ?", cancelJob.OperationID).First(&cancelAtt).Error)
	require.NoError(t, fx.db.Model(&Operation{}).
		Where("id = ?", cancelJob.OperationID).
		Update("execution_state", ExecStateCancelRequested).Error)
	cancelPayload, err := common.Marshal(VideoJobCancelRequest{
		OperationID:    cancelJob.OperationID,
		AttemptID:      cancelAtt.ID,
		OrganizationID: fx.org.ID,
		ProjectID:      fx.project.ID,
		ProviderTaskID: "prov_cancel_dlq",
	})
	require.NoError(t, err)
	cancelEvt := OutboxEvent{
		EventKey:      "b5a.dlq.cancel",
		AggregateType: "operation",
		AggregateID:   cancelJob.OperationID,
		EventType:     OutboxEventTypeVideoJobCancel,
		Destination:   outboxDestinationInternal,
		Payload:       string(cancelPayload),
		State:         OutboxStateProcessing,
		Attempts:      5,
		MaxAttempts:   5,
		NextRunAt:     now - 10,
		LeaseVersion:  6,
		CreatedAt:     now - 600,
		UpdatedAt:     now - 200,
	}
	require.NoError(t, fx.db.Create(&cancelEvt).Error)

	// 3. Lease-expired fenced submitting video submit dead-letter escalates to outcome_unknown.
	subJob, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "b5a-dlq-submitting",
		DurationSeconds: 5,
	})
	require.NoError(t, err)
	require.NoError(t, fx.db.Model(&OperationAttempt{}).
		Where("operation_id = ?", subJob.OperationID).
		Update("submit_state", AttemptSubmitSubmitting).Error)
	require.NoError(t, fx.db.Model(&OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = ?", subJob.OperationID, OutboxEventTypeVideoJobSubmit).
		Updates(map[string]any{
			"state":         OutboxStateProcessing,
			"attempts":      5,
			"max_attempts":  5,
			"next_run_at":   now - 10,
			"lease_version": 6,
		}).Error)

	// 4. Lease-expired already-submitted video submit dead-letter must NOT clobber active polling op.
	submittedJob, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:       fx.principal,
		ModelID:         fx.model.PublicModelID,
		Operation:       OperationVideoGenerate,
		IdempotencyKey:  "b5a-dlq-submitted",
		DurationSeconds: 5,
	})
	require.NoError(t, err)
	require.NoError(t, fx.db.Model(&Operation{}).
		Where("id = ?", submittedJob.OperationID).
		Update("execution_state", ExecStateRunning).Error)
	require.NoError(t, fx.db.Model(&OperationAttempt{}).
		Where("operation_id = ?", submittedJob.OperationID).
		Updates(map[string]any{
			"submit_state":     AttemptSubmitSubmitted,
			"provider_task_id": "prov_active_poll",
		}).Error)
	require.NoError(t, fx.db.Model(&OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = ?", submittedJob.OperationID, OutboxEventTypeVideoJobSubmit).
		Updates(map[string]any{
			"state":         OutboxStateProcessing,
			"attempts":      5,
			"max_attempts":  5,
			"next_run_at":   now - 10,
			"lease_version": 6,
		}).Error)

	// Cancel original video submit events on assetJob and cancelJob so tick only exercises our DLQ rows.
	require.NoError(t, fx.db.Model(&OutboxEvent{}).
		Where("aggregate_id IN ? AND event_type = ?", []int64{assetJob.OperationID, cancelJob.OperationID}, OutboxEventTypeVideoJobSubmit).
		Update("state", OutboxStateCompleted).Error)

	// SQLite clamps workerRPCConcurrency to 1 (maxBatch=2), so two ticks drain all 4 DLQ events.
	processed1, err := RunOutboxTick(ctx, fx.db, 20)
	require.NoError(t, err)
	processed2, err := RunOutboxTick(ctx, fx.db, 20)
	require.NoError(t, err)
	assert.Equal(t, 3, processed1+processed2)

	var assetAfter Asset
	require.NoError(t, fx.db.First(&assetAfter, asset.ID).Error)
	assert.Equal(t, DeliveryStateTransferFailed, assetAfter.DeliveryState)
	var assetOpAfter Operation
	require.NoError(t, fx.db.First(&assetOpAfter, assetJob.OperationID).Error)
	assert.Equal(t, DeliveryStateTransferFailed, assetOpAfter.DeliveryState)
	var assetEvtAfter OutboxEvent
	require.NoError(t, fx.db.First(&assetEvtAfter, assetEvt.ID).Error)
	assert.Equal(t, OutboxStateDeadLetter, assetEvtAfter.State)

	var cancelOpAfter Operation
	require.NoError(t, fx.db.First(&cancelOpAfter, cancelJob.OperationID).Error)
	assert.Equal(t, ExecStateOutcomeUnknown, cancelOpAfter.ExecutionState)
	assert.Equal(t, FundingStateReserved, cancelOpAfter.FundingState)
	var cancelEvtAfter OutboxEvent
	require.NoError(t, fx.db.First(&cancelEvtAfter, cancelEvt.ID).Error)
	assert.Equal(t, OutboxStateDeadLetter, cancelEvtAfter.State)

	var subOpAfter Operation
	require.NoError(t, fx.db.First(&subOpAfter, subJob.OperationID).Error)
	assert.Equal(t, ExecStateOutcomeUnknown, subOpAfter.ExecutionState)
	assert.Equal(t, FundingStateReserved, subOpAfter.FundingState)

	var submittedOpAfter Operation
	require.NoError(t, fx.db.First(&submittedOpAfter, submittedJob.OperationID).Error)
	assert.Equal(t, ExecStateRunning, submittedOpAfter.ExecutionState)
}

func TestBatch5A_R2PostRPCRetryAndDurableDLQConvergence(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() {
		SetDefaultImageJobExecutor(nil)
		SetDefaultAudioJobExecutor(nil)
	})

	t.Run("expired_settle_ctx_refresh_on_image_and_audio_retry_failure", func(t *testing.T) {
		prevTimeout := workerPostRPCSettleTimeout
		prevDelay := workerPostRPCSettleRetryDelay
		workerPostRPCSettleTimeout = 200 * time.Millisecond
		workerPostRPCSettleRetryDelay = 250 * time.Millisecond
		t.Cleanup(func() {
			workerPostRPCSettleTimeout = prevTimeout
			workerPostRPCSettleRetryDelay = prevDelay
		})

		imgFx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		SetDefaultImageJobExecutor(func(_ context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			return &ImageJobExecutionResult{HTTPStatus: 200, LatencyMs: -1, ActualImageCount: 1}, nil
		})
		imgAdm, err := imgFx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      imgFx.principal,
			ModelID:        imgFx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("r2-img-ctx-refresh"),
			IdempotencyKey: "r2-img-ctx-refresh",
			ImageCount:     1,
			Async:          true,
		})
		require.NoError(t, err)
		processed, err := RunOutboxTick(ctx, imgFx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)

		var imgOp Operation
		require.NoError(t, imgFx.db.First(&imgOp, imgAdm.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, imgOp.ExecutionState)
		assert.Equal(t, FundingStateReconciliationRequired, imgOp.FundingState)
		var imgEvt OutboxEvent
		require.NoError(t, imgFx.db.Where("aggregate_id = ? AND event_type = ?", imgAdm.Operation.ID, OutboxEventTypeImageJobExecute).First(&imgEvt).Error)
		assert.Equal(t, OutboxStateCompleted, imgEvt.State)

		audFx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 500_000)
		SetDefaultAudioJobExecutor(func(_ context.Context, _ AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			return &AudioJobExecutionResult{HTTPStatus: 200, LatencyMs: -1, ActualCharacters: 50}, nil
		})
		audAdm, err := audFx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       audFx.principal,
			ModelID:         audFx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("r2-aud-ctx-refresh"),
			IdempotencyKey:  "r2-aud-ctx-refresh",
			InputCharacters: 50,
			Async:           true,
		})
		require.NoError(t, err)
		audProcessed, err := RunOutboxTick(ctx, audFx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, audProcessed)

		var audOp Operation
		require.NoError(t, audFx.db.First(&audOp, audAdm.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, audOp.ExecutionState)
		assert.Equal(t, FundingStateReconciliationRequired, audOp.FundingState)
		var audEvt OutboxEvent
		require.NoError(t, audFx.db.Where("aggregate_id = ? AND event_type = ?", audAdm.Operation.ID, OutboxEventTypeAudioJobExecute).First(&audEvt).Error)
		assert.Equal(t, OutboxStateCompleted, audEvt.State)
	})

	t.Run("finalize_retry_and_diagnostic_persistence_on_image_and_audio", func(t *testing.T) {
		prevDelay := workerPostRPCSettleRetryDelay
		workerPostRPCSettleRetryDelay = 0
		t.Cleanup(func() { workerPostRPCSettleRetryDelay = prevDelay })

		injectReconFail := func(db *gorm.DB, name string, count *int) {
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register(name, func(tx *gorm.DB) {
				if evt, ok := tx.Statement.Dest.(*OutboxEvent); ok && evt.EventType == OutboxEventTypeReconciliationRequired {
					*count++
					tx.AddError(errors.New("injected recon outbox write failure"))
				}
			}))
			t.Cleanup(func() { _ = db.Callback().Create().Remove(name) })
		}

		// Image: finalizePostRPCSettlementFailure retried once (2 attempts), combinedErr persisted, outbox failed.
		imgFx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		imgAttempts := 0
		injectReconFail(imgFx.db, "test:r2_img_recon_fail", &imgAttempts)
		SetDefaultImageJobExecutor(func(_ context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			return &ImageJobExecutionResult{HTTPStatus: 200, LatencyMs: -1, ActualImageCount: 1}, nil
		})
		imgAdm, err := imgFx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      imgFx.principal,
			ModelID:        imgFx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("r2-img-fin-retry"),
			IdempotencyKey: "r2-img-fin-retry",
			ImageCount:     1,
			Async:          true,
		})
		require.NoError(t, err)
		_, err = RunOutboxTick(ctx, imgFx.db, 20)
		require.Error(t, err)
		assert.Equal(t, 2, imgAttempts, "image finalize must retry once before persisting error")

		var imgOp Operation
		require.NoError(t, imgFx.db.First(&imgOp, imgAdm.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, imgOp.ExecutionState)
		var imgAtt OperationAttempt
		require.NoError(t, imgFx.db.Where("operation_id = ?", imgAdm.Operation.ID).First(&imgAtt).Error)
		assert.Equal(t, AttemptSubmitUnknown, imgAtt.SubmitState)
		assert.Contains(t, imgAtt.ErrorMessage, "finalize:")
		assert.Contains(t, imgAtt.ErrorMessage, "injected recon outbox write failure")
		var imgEvt OutboxEvent
		require.NoError(t, imgFx.db.Where("aggregate_id = ? AND event_type = ?", imgAdm.Operation.ID, OutboxEventTypeImageJobExecute).First(&imgEvt).Error)
		assert.Equal(t, OutboxStatePending, imgEvt.State)
		assert.Contains(t, imgEvt.LastError, "finalize:")

		// Audio: finalizePostRPCSettlementFailure retried once (2 attempts), combinedErr persisted, outbox failed.
		audFx := setupAudioJobTestFixture(t, OperationAudioSynthesize, `u("characters") * 0.00002`, `u("characters") * 0.00001`, 500_000)
		audAttempts := 0
		injectReconFail(audFx.db, "test:r2_aud_recon_fail", &audAttempts)
		SetDefaultAudioJobExecutor(func(_ context.Context, _ AudioJobExecutionRequest) (*AudioJobExecutionResult, error) {
			return &AudioJobExecutionResult{HTTPStatus: 200, LatencyMs: -1, ActualCharacters: 60}, nil
		})
		audAdm, err := audFx.jobSvc.AdmitAudioOperation(ctx, AdmitAudioInput{
			Principal:       audFx.principal,
			ModelID:         audFx.model.PublicModelID,
			Operation:       OperationAudioSynthesize,
			PayloadHash:     SHA256Hex("r2-aud-fin-retry"),
			IdempotencyKey:  "r2-aud-fin-retry",
			InputCharacters: 60,
			Async:           true,
		})
		require.NoError(t, err)
		_, err = RunOutboxTick(ctx, audFx.db, 20)
		require.Error(t, err)
		assert.Equal(t, 2, audAttempts, "audio finalize must retry once before persisting error")

		var audOp Operation
		require.NoError(t, audFx.db.First(&audOp, audAdm.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, audOp.ExecutionState)
		var audAtt OperationAttempt
		require.NoError(t, audFx.db.Where("operation_id = ?", audAdm.Operation.ID).First(&audAtt).Error)
		assert.Equal(t, AttemptSubmitUnknown, audAtt.SubmitState)
		assert.Contains(t, audAtt.ErrorMessage, "finalize:")
		assert.Contains(t, audAtt.ErrorMessage, "injected recon outbox write failure")
		var audEvt OutboxEvent
		require.NoError(t, audFx.db.Where("aggregate_id = ? AND event_type = ?", audAdm.Operation.ID, OutboxEventTypeAudioJobExecute).First(&audEvt).Error)
		assert.Equal(t, OutboxStatePending, audEvt.State)
		assert.Contains(t, audEvt.LastError, "finalize:")
	})

	t.Run("dead_letter_convergence_retries_on_transient_error_then_dead_letters", func(t *testing.T) {
		now := time.Now().UTC().Unix()
		fx := setupVideoWorkerTestFixture(t, `u("seconds") * 0.10`, `u("seconds") * 0.05`, 1_000_000)

		job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
			Principal:       fx.principal,
			ModelID:         fx.model.PublicModelID,
			Operation:       OperationVideoGenerate,
			IdempotencyKey:  "r2-dlq-retry-asset",
			DurationSeconds: 5,
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OutboxEvent{}).
			Where("aggregate_id = ? AND event_type = ?", job.OperationID, OutboxEventTypeVideoJobSubmit).
			Update("state", OutboxStateCompleted).Error)
		require.NoError(t, fx.db.Model(&Operation{}).
			Where("id = ?", job.OperationID).
			Updates(map[string]any{
				"execution_state": ExecStateSucceeded,
				"delivery_state":  DeliveryStateTransferring,
			}).Error)

		assetPubID, err := NewPublicID(PrefixAsset)
		require.NoError(t, err)
		asset := Asset{
			PublicID:        assetPubID,
			OrganizationID:  fx.org.ID,
			ProjectID:       fx.project.ID,
			Kind:            AssetKindOutput,
			MimeType:        "video/mp4",
			OriginalURL:     "https://cdn.example.com/r2-retry.mp4",
			ValidationState: AssetValidationPending,
			DeliveryState:   DeliveryStateTransferring,
			Version:         1,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		require.NoError(t, fx.db.Create(&asset).Error)
		require.NoError(t, NewAssetService(fx.db, nil, nil).AttachOperationAssetTx(fx.db, job.OperationID, asset.ID, OperationAssetRoleOutput, 0, 0))

		payload, err := common.Marshal(assetTransferOutboxPayload{
			AssetID:     asset.ID,
			OperationID: job.OperationID,
			OriginalURL: asset.OriginalURL,
		})
		require.NoError(t, err)
		evt := OutboxEvent{
			EventKey:      "r2.dlq.retry.asset",
			AggregateType: "asset",
			AggregateID:   asset.ID,
			EventType:     OutboxEventTypeAssetTransfer,
			Destination:   outboxDestinationInternal,
			Payload:       string(payload),
			State:         OutboxStateProcessing,
			Attempts:      5,
			MaxAttempts:   5,
			NextRunAt:     now - 10,
			LeaseVersion:  6,
			CreatedAt:     now - 600,
			UpdatedAt:     now - 200,
		}
		require.NoError(t, fx.db.Create(&evt).Error)

		failAssetUpdate := true
		const cbName = "test:r2_asset_update_fail"
		require.NoError(t, fx.db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if failAssetUpdate && tx.Statement.Table == (Asset{}).TableName() {
				tx.AddError(errors.New("transient asset db failure"))
			}
		}))
		t.Cleanup(func() { _ = fx.db.Callback().Update().Remove(cbName) })

		// Tick 1: convergence fails transiently -> event stays processing with attempts==max_attempts (NOT dead_letter).
		processed1, err := RunOutboxTick(ctx, fx.db, 20)
		require.Error(t, err)
		assert.Equal(t, 0, processed1)

		var evtAfter1 OutboxEvent
		require.NoError(t, fx.db.First(&evtAfter1, evt.ID).Error)
		assert.Equal(t, OutboxStateProcessing, evtAfter1.State)
		assert.Equal(t, 5, evtAfter1.Attempts)
		assert.Contains(t, evtAfter1.LastError, "transient asset db failure")
		var assetAfter1 Asset
		require.NoError(t, fx.db.First(&assetAfter1, asset.ID).Error)
		assert.Equal(t, DeliveryStateTransferring, assetAfter1.DeliveryState)

		// Tick 2: transient error cleared and retry backoff elapsed -> converges cleanly and transitions to dead_letter.
		failAssetUpdate = false
		require.NoError(t, fx.db.Model(&OutboxEvent{}).Where("id = ?", evt.ID).Update("next_run_at", time.Now().UTC().Unix()-1).Error)

		processed2, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed2)

		var evtAfter2 OutboxEvent
		require.NoError(t, fx.db.First(&evtAfter2, evt.ID).Error)
		assert.Equal(t, OutboxStateDeadLetter, evtAfter2.State)
		var assetAfter2 Asset
		require.NoError(t, fx.db.First(&assetAfter2, asset.ID).Error)
		assert.Equal(t, DeliveryStateTransferFailed, assetAfter2.DeliveryState)
		var opAfter2 Operation
		require.NoError(t, fx.db.First(&opAfter2, job.OperationID).Error)
		assert.Equal(t, DeliveryStateTransferFailed, opAfter2.DeliveryState)
	})

	t.Run("dead_letter_pending_attempt_converges_and_blocks_submit_fence", func(t *testing.T) {
		now := time.Now().UTC().Unix()
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)
		execCalls := 0
		SetDefaultImageJobExecutor(func(_ context.Context, _ ImageJobExecutionRequest) (*ImageJobExecutionResult, error) {
			execCalls++
			return &ImageJobExecutionResult{HTTPStatus: 200, ActualImageCount: 1}, nil
		})

		adm, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("r2-dlq-pending-fence"),
			IdempotencyKey: "r2-dlq-pending-fence",
			ImageCount:     1,
			Async:          true,
		})
		require.NoError(t, err)
		require.NoError(t, fx.db.Model(&OutboxEvent{}).
			Where("aggregate_id = ? AND event_type = ?", adm.Operation.ID, OutboxEventTypeImageJobExecute).
			Updates(map[string]any{
				"state":         OutboxStateProcessing,
				"attempts":      5,
				"max_attempts":  5,
				"next_run_at":   now - 10,
				"lease_version": 6,
			}).Error)

		processed, err := RunOutboxTick(ctx, fx.db, 20)
		require.NoError(t, err)
		assert.Equal(t, 1, processed)
		assert.Equal(t, 0, execCalls)

		var op Operation
		require.NoError(t, fx.db.First(&op, adm.Operation.ID).Error)
		assert.Equal(t, ExecStateOutcomeUnknown, op.ExecutionState)
		assert.Equal(t, FundingStateReserved, op.FundingState)

		var att OperationAttempt
		require.NoError(t, fx.db.First(&att, adm.Attempt.ID).Error)
		assert.Equal(t, AttemptSubmitUnknown, att.SubmitState)
		assert.Equal(t, int64(0), att.NextRunAt)

		var evt OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ? AND event_type = ?", adm.Operation.ID, OutboxEventTypeImageJobExecute).First(&evt).Error)
		assert.Equal(t, OutboxStateDeadLetter, evt.State)

		// Subsequent pending -> submitting fence claim must match 0 rows.
		claimRes := fx.db.Model(&OperationAttempt{}).
			Where("id = ? AND operation_id = ? AND submit_state = ?", adm.Attempt.ID, adm.Operation.ID, AttemptSubmitPending).
			Update("submit_state", AttemptSubmitSubmitting)
		require.NoError(t, claimRes.Error)
		assert.Equal(t, int64(0), claimRes.RowsAffected)
	})
}
