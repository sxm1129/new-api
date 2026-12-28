package maas

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const imageGenEditSchema = `{
  "modalities": ["text", "image"],
  "operations": [
    {
      "operation": "image.generate",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["image"]
    },
    {
      "operation": "image.edit",
      "scenario": "default",
      "input_modalities": ["text", "image"],
      "output_modalities": ["image"]
    }
  ]
}`

type imageJobTestFixture struct {
	db         *gorm.DB
	now        time.Time
	jobSvc     *JobService
	ledgerSvc  *LedgerService
	catalogSvc *CatalogService
	org        Organization
	project    Project
	model      *CatalogModel
	revision   *ModelRevision
	principal  MaaSPrincipal
}

func setupImageJobTestFixture(t *testing.T, saleExpr, costExpr string, initialQuota int64) imageJobTestFixture {
	t.Helper()
	ctx := context.Background()
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	now := time.Unix(1_760_000_000, 0).UTC()
	clock := func() time.Time { return now }

	catalogSvc := NewCatalogService(db)
	catalogSvc.now = func() int64 { return now.Unix() }
	pricingSvc := NewPricingService(db, clock)
	ledgerSvc := NewLedgerService(db, clock)
	jobSvc := NewJobService(db, clock)

	org := createLedgerTestOrg(t, db, "Image Jobs Test Org", 401)
	projPubID, err := NewPublicID(PrefixProject)
	require.NoError(t, err)
	proj := Project{
		PublicID:       projPubID,
		OrganizationID: org.ID,
		Name:           "Image Jobs Project",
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
			BusinessKey:    "dep:img-job:init",
			OrganizationID: org.ID,
			AmountQuota:    initialQuota,
			Currency:       "USD",
		})
		require.NoError(t, err)
	}

	prod, err := catalogSvc.CreateProduct(ctx, CreateProductInput{
		ProductKey:   "acme-image",
		Name:         "Acme Image",
		DeveloperKey: "acme",
	})
	require.NoError(t, err)
	mdl, err := catalogSvc.CreateCatalogModel(ctx, CreateCatalogModelInput{
		PublicModelID: "acme/image-v1",
		ProductID:     prod.ID,
		Visibility:    VisibilityPublic,
	})
	require.NoError(t, err)
	rev, err := catalogSvc.CreateRevision(ctx, mdl.PublicID, CreateRevisionInput{
		Revision:         "2026-08",
		CapabilitySchema: imageGenEditSchema,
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
			{Operation: OperationImageGenerate, Scenario: DefaultScenario},
			{Operation: OperationImageEdit, Scenario: DefaultScenario},
		},
		ChannelID:     77,
		UpstreamModel: "gpt-image-1",
		Protocol:      "openai-image",
	})
	require.NoError(t, err)
	insertTrustedContractVerification(t, db, *binding, *rev, OperationImageGenerate, DefaultScenario, now.Unix())
	insertTrustedContractVerification(t, db, *binding, *rev, OperationImageEdit, DefaultScenario, now.Unix())

	saleRev, err := pricingSvc.CreatePriceRevision(ctx, CreatePriceRevisionInput{
		Kind:       PriceKindSale,
		TargetType: PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "sale-v1",
		Expression: saleExpr,
	})
	require.NoError(t, err)
	saleRev, err = pricingSvc.PublishPriceRevision(ctx, saleRev.PublicID, saleRev.Version)
	require.NoError(t, err)

	costRev, err := pricingSvc.CreatePriceRevision(ctx, CreatePriceRevisionInput{
		Kind:       PriceKindCost,
		TargetType: PriceTargetEndpointBinding,
		TargetID:   binding.ID,
		Revision:   "cost-v1",
		Expression: costExpr,
	})
	require.NoError(t, err)
	costRev, err = pricingSvc.PublishPriceRevision(ctx, costRev.PublicID, costRev.Version)
	require.NoError(t, err)

	rev, err = catalogSvc.UpdateOrValidateRevision(ctx, rev.PublicID, UpdateRevisionInput{
		SalePriceRevisionID: &saleRev.ID,
		ExpectedVersion:     rev.Version,
	})
	require.NoError(t, err)
	binding, err = catalogSvc.UpdateBinding(ctx, binding.PublicID, UpdateBindingInput{
		CostPriceRevisionID: &costRev.ID,
		ExpectedVersion:     binding.Version,
	})
	require.NoError(t, err)

	// P3 delivery gate must recognize image.generate and image.edit as delivery-ready and publishable.
	readiness, err := catalogSvc.GetRevisionReadiness(ctx, rev.PublicID, now.Unix())
	require.NoError(t, err)
	require.Equal(t, ReadinessStatusReady, readiness.Checks["delivery"].Status)
	require.Empty(t, readiness.NotReadyReasons)

	rev, err = catalogSvc.PublishRevisionWithCAS(ctx, rev.PublicID, rev.Version)
	require.NoError(t, err)

	encodedScenarios, err := MarshalOperationScenarios([]OperationScenario{
		{Operation: OperationImageGenerate, Scenario: DefaultScenario},
		{Operation: OperationImageEdit, Scenario: DefaultScenario},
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
		ProjectKeyID:   99,
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		Scopes: []KeyModelScope{
			{
				ModelID: mdl.PublicID,
				OperationScenarios: []OperationScenario{
					{Operation: OperationImageGenerate, Scenario: DefaultScenario},
					{Operation: OperationImageEdit, Scenario: DefaultScenario},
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

func createTestAsset(t *testing.T, db *gorm.DB, orgID, projectID int64, deliveryState string, now int64, projectKeyID ...int64) Asset {
	t.Helper()
	pubID, err := NewPublicID(PrefixAsset)
	require.NoError(t, err)
	var keyID int64
	if len(projectKeyID) > 0 {
		keyID = projectKeyID[0]
	}
	asset := Asset{
		PublicID:        pubID,
		OrganizationID:  orgID,
		ProjectID:       projectID,
		ProjectKeyID:    keyID,
		Kind:            AssetKindInput,
		Source:          AssetSourceUpload,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      "test/" + pubID,
		MimeType:        "image/png",
		SizeBytes:       128,
		SHA256:          SHA256Hex(pubID),
		ValidationState: AssetValidationValidated,
		DeliveryState:   deliveryState,
		ExpiresAt:       now + 3600,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, db.Create(&asset).Error)
	return asset
}

func TestJobService_AdmitImageOperation_BoundsAssetsAndIdempotency(t *testing.T) {
	// Sale: $0.04/image (20,000 quota/image); Cost: $0.02/image (10,000 quota/image).
	fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
	ctx := context.Background()

	// 1. Out-of-bounds ImageCount rejected.
	for _, badCount := range []int{-1, 0, MaxImageCount + 1} {
		_, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:   fx.principal,
			ModelID:     fx.model.PublicModelID,
			Operation:   OperationImageGenerate,
			PayloadHash: SHA256Hex("bounds-check"),
			ImageCount:  badCount,
		})
		require.ErrorIs(t, err, ErrInvalidInput)
	}

	// 2. Async without IdempotencyKey rejected.
	_, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:   fx.principal,
		ModelID:     fx.model.PublicModelID,
		Operation:   OperationImageGenerate,
		PayloadHash: SHA256Hex("async-no-idem"),
		ImageCount:  1,
		Async:       true,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// 3. Input asset validation: pending asset rejected, missing/foreign/cross-key asset rejected, ready asset succeeds.
	pendingAsset := createTestAsset(t, fx.db, fx.org.ID, fx.project.ID, DeliveryStatePending, fx.now.Unix(), fx.principal.ProjectKeyID)
	_, err = fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:     fx.principal,
		ModelID:       fx.model.PublicModelID,
		Operation:     OperationImageEdit,
		PayloadHash:   SHA256Hex("pending-asset"),
		ImageCount:    1,
		InputAssetIDs: []string{pendingAsset.PublicID},
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	foreignAsset := createTestAsset(t, fx.db, fx.org.ID, fx.project.ID+999, DeliveryStateReady, fx.now.Unix(), fx.principal.ProjectKeyID)
	_, err = fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:     fx.principal,
		ModelID:       fx.model.PublicModelID,
		Operation:     OperationImageEdit,
		PayloadHash:   SHA256Hex("foreign-asset"),
		ImageCount:    1,
		InputAssetIDs: []string{foreignAsset.PublicID},
	})
	require.ErrorIs(t, err, ErrNotFound)

	otherKeyAsset := createTestAsset(t, fx.db, fx.org.ID, fx.project.ID, DeliveryStateReady, fx.now.Unix(), fx.principal.ProjectKeyID+77)
	_, err = fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:     fx.principal,
		ModelID:       fx.model.PublicModelID,
		Operation:     OperationImageEdit,
		PayloadHash:   SHA256Hex("other-key-asset"),
		ImageCount:    1,
		InputAssetIDs: []string{otherKeyAsset.PublicID},
	})
	require.ErrorIs(t, err, ErrNotFound)

	readyAsset := createTestAsset(t, fx.db, fx.org.ID, fx.project.ID, DeliveryStateReady, fx.now.Unix(), fx.principal.ProjectKeyID)
	admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:      fx.principal,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageEdit,
		PayloadHash:    SHA256Hex("valid-edit-2-images"),
		IdempotencyKey: "idem-img-edit-1",
		ImageCount:     2,
		InputAssetIDs:  []string{readyAsset.PublicID},
		Async:          true,
	})
	require.NoError(t, err)
	assert.False(t, admitted.Replayed)
	assert.Equal(t, int64(40_000), admitted.Estimate.MaxChargeQuota)
	assert.Equal(t, int64(40_000), admitted.Reservation.ReservedQuota)
	assert.Equal(t, 77, admitted.Binding.ChannelID)

	// Verify OperationAsset link was created.
	links, err := fx.jobSvc.assetSvc.ListOperationAssets(ctx, admitted.Operation.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, readyAsset.PublicID, links[0].AssetPublicID)
	assert.Equal(t, OperationAssetRoleInput, links[0].Role)

	// 4. Idempotency replay returns Replayed=true without double-reserving.
	replayed, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:      fx.principal,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageEdit,
		PayloadHash:    SHA256Hex("valid-edit-2-images"),
		IdempotencyKey: "idem-img-edit-1",
		ImageCount:     2,
		InputAssetIDs:  []string{readyAsset.PublicID},
		Async:          true,
	})
	require.NoError(t, err)
	assert.True(t, replayed.Replayed)
	assert.Equal(t, admitted.Operation.ID, replayed.Operation.ID)

	acct, err := fx.ledgerSvc.GetAccountSummary(ctx, fx.org.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(40_000), acct.Account.ReservedQuota)
	assert.Equal(t, int64(960_000), acct.Account.AvailableQuota)

	// Same idempotency key with different payload hash -> ErrIdempotencyConflict.
	_, err = fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:      fx.principal,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageEdit,
		PayloadHash:    SHA256Hex("different-payload"),
		IdempotencyKey: "idem-img-edit-1",
		ImageCount:     2,
		InputAssetIDs:  []string{readyAsset.PublicID},
		Async:          true,
	})
	require.ErrorIs(t, err, ErrIdempotencyConflict)
}

func TestJobService_SettleImageOperation_OutputsOutboxAndBoundedCount(t *testing.T) {
	t.Setenv("MAAS_ALLOW_EXTERNAL_ASSET_FETCH", "false")
	// Sale: $0.04/image (20,000 quota/image); Cost: $0.02/image (10,000 quota/image).
	fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
	ctx := context.Background()

	// Case A: Reserve 3 images (60,000), settle with ActualImageCount=2 and 2 OutputURLs.
	admittedA, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:   fx.principal,
		ModelID:     fx.model.PublicModelID,
		Operation:   OperationImageGenerate,
		PayloadHash: SHA256Hex("settle-urls"),
		ImageCount:  3,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(60_000), admittedA.Reservation.ReservedQuota)

	settledA, err := fx.jobSvc.SettleImageOperation(ctx, SettleImageInput{
		OrganizationID:    fx.org.ID,
		OperationID:       admittedA.Operation.ID,
		AttemptID:         admittedA.Attempt.ID,
		ExpectedVersion:   int(admittedA.Operation.Version),
		ProviderRequestID: "prov-img-1",
		HTTPStatus:        200,
		LatencyMs:         1250,
		ActualImageCount:  2,
		OutputURLs:        []string{"https://cdn.example.com/1.png", "https://cdn.example.com/2.png"},
	})
	require.NoError(t, err)
	assert.Equal(t, ExecStateSucceeded, settledA.Operation.ExecutionState)
	assert.Equal(t, DeliveryStateTransferring, settledA.Operation.DeliveryState)
	assert.Equal(t, FundingStateSettled, settledA.Operation.FundingState)
	assert.Equal(t, int64(40_000), settledA.CapturedQuota)
	assert.Equal(t, int64(20_000), settledA.ReleasedQuota)
	assert.Equal(t, int64(20_000), settledA.ActualCostQuota)
	require.NotNil(t, settledA.CostCharge)
	assert.Equal(t, int64(20_000), settledA.CostCharge.AmountQuota)

	// Output assets + maas.asset.transfer outbox events created atomically.
	outAssets, err := fx.jobSvc.assetSvc.ListOperationAssets(ctx, admittedA.Operation.ID)
	require.NoError(t, err)
	require.Len(t, outAssets, 2)
	for _, oa := range outAssets {
		assert.Equal(t, OperationAssetRoleOutput, oa.Role)
		assert.Equal(t, DeliveryStateTransferring, oa.DeliveryState)
	}

	var transferEvents []OutboxEvent
	require.NoError(t, fx.db.Where("event_type = ?", OutboxEventTypeAssetTransfer).Find(&transferEvents).Error)
	require.Len(t, transferEvents, 2)

	// Running outbox ticks with external fetch disabled transitions assets + op deterministically without re-generating.
	// SQLite clamps claim batch size to 2*concurrency (=2) to stay safely inside the 180s lease, so drain until empty.
	totalProcessed := 0
	for range 5 {
		n, tickErr := RunOutboxTick(ctx, fx.db, 50)
		require.NoError(t, tickErr)
		totalProcessed += n
		if n == 0 {
			break
		}
	}
	assert.Equal(t, 3, totalProcessed) // 1 billing.settled + 2 asset.transfer

	var opAfterTick Operation
	require.NoError(t, fx.db.First(&opAfterTick, admittedA.Operation.ID).Error)
	assert.Equal(t, DeliveryStateTransferFailed, opAfterTick.DeliveryState)

	// Case B: Out-of-range ActualImageCount (0 or > MaxImageCount) keeps reserved image count (2 -> 40,000).
	// Inline base64 output sets DeliveryStateReady with zero asset transfer outbox events.
	admittedB, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:   fx.principal,
		ModelID:     fx.model.PublicModelID,
		Operation:   OperationImageGenerate,
		PayloadHash: SHA256Hex("settle-b64-fallback"),
		ImageCount:  2,
	})
	require.NoError(t, err)

	settledB, err := fx.jobSvc.SettleImageOperation(ctx, SettleImageInput{
		OrganizationID:    fx.org.ID,
		OperationID:       admittedB.Operation.ID,
		AttemptID:         admittedB.Attempt.ID,
		HTTPStatus:        200,
		LatencyMs:         900,
		ActualImageCount:  999, // out of range -> keeps reserved count 2
		OutputBase64Count: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, DeliveryStateReady, settledB.Operation.DeliveryState)
	assert.Equal(t, int64(40_000), settledB.CapturedQuota)
	assert.Equal(t, int64(0), settledB.ReleasedQuota)

	outAssetsB, err := fx.jobSvc.assetSvc.ListOperationAssets(ctx, admittedB.Operation.ID)
	require.NoError(t, err)
	require.Len(t, outAssetsB, 2)
	for _, oa := range outAssetsB {
		assert.Equal(t, DeliveryStateReady, oa.DeliveryState)
	}
}

func TestJobService_CreateListGetJob_KeyScopeIsolation(t *testing.T) {
	fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
	ctx := context.Background()

	// CreateJob requires IdempotencyKey.
	_, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal: fx.principal,
		ModelID:   fx.model.PublicModelID,
		Operation: OperationImageGenerate,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// CreateJob with key 99.
	job1, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:      fx.principal,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageGenerate,
		IdempotencyKey: "job-idem-1",
		ImageCount:     1,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, job1.ID)
	assert.Equal(t, OperationImageGenerate, job1.OperationType)
	assert.Equal(t, int64(99), job1.ProjectKeyID)
	assert.False(t, job1.Replayed)

	// CreateJob with a second key (key 100).
	principal2 := fx.principal
	principal2.ProjectKeyID = 100
	job2, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:      principal2,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageGenerate,
		IdempotencyKey: "job-idem-2",
		ImageCount:     2,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(100), job2.ProjectKeyID)

	// GetJob enforces projectKeyID isolation.
	gotOwn, err := fx.jobSvc.GetJob(ctx, fx.org.ID, fx.project.ID, 99, job1.ID)
	require.NoError(t, err)
	assert.Equal(t, job1.ID, gotOwn.ID)

	// Key 100 cannot read Key 99's job -> ErrNotFound.
	_, err = fx.jobSvc.GetJob(ctx, fx.org.ID, fx.project.ID, 100, job1.ID)
	require.ErrorIs(t, err, ErrNotFound)

	// Session (projectKeyID == 0) can read both jobs.
	gotSession, err := fx.jobSvc.GetJob(ctx, fx.org.ID, fx.project.ID, 0, job1.ID)
	require.NoError(t, err)
	assert.Equal(t, job1.ID, gotSession.ID)

	// ListJobs filtered by ProjectKeyID returns only that key's jobs.
	pageKey99, err := fx.jobSvc.ListJobs(ctx, ListJobsInput{
		OrganizationID: fx.org.ID,
		ProjectID:      fx.project.ID,
		ProjectKeyID:   99,
		Page:           1,
		PageSize:       10,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), pageKey99.Total)
	require.Len(t, pageKey99.Items, 1)
	assert.Equal(t, job1.ID, pageKey99.Items[0].ID)

	// ListJobs without ProjectKeyID returns both.
	pageAll, err := fx.jobSvc.ListJobs(ctx, ListJobsInput{
		OrganizationID: fx.org.ID,
		ProjectID:      fx.project.ID,
		Page:           1,
		PageSize:       10,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), pageAll.Total)
	require.Len(t, pageAll.Items, 2)
}

func TestJobService_AsyncOutboxEnqueue_ExpiryAndBounds(t *testing.T) {
	fx := setupImageJobTestFixture(t, `tier("image", fixed(0.04)) * image_count`, `tier("image", fixed(0.02)) * image_count`, 1_000_000)
	ctx := context.Background()

	// 1. Async CreateJob enqueues a maas.job.image.execute outbox event in the same admission flow.
	job, err := fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:      fx.principal,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageGenerate,
		IdempotencyKey: "job-outbox-1",
		ImageCount:     2,
		Body:           []byte(`{"prompt":"a sunrise over mountains"}`),
	})
	require.NoError(t, err)
	require.NotNil(t, job)

	var outboxEvt OutboxEvent
	require.NoError(t, fx.db.Where("event_type = ? AND aggregate_id = ?", OutboxEventTypeImageJobExecute, job.OperationID).First(&outboxEvt).Error)
	assert.Equal(t, OutboxStatePending, outboxEvt.State)
	assert.Equal(t, outboxDestinationInternal, outboxEvt.Destination)

	var payload ImageJobExecutionRequest
	require.NoError(t, common.UnmarshalJsonStr(outboxEvt.Payload, &payload))
	assert.Equal(t, job.OperationID, payload.OperationID)
	assert.Greater(t, payload.AttemptID, int64(0))
	assert.Equal(t, fx.org.ID, payload.OrganizationID)
	assert.Equal(t, fx.project.ID, payload.ProjectID)
	assert.Equal(t, 77, payload.ChannelID)
	assert.Equal(t, "gpt-image-1", payload.UpstreamModel)
	assert.Equal(t, OperationImageGenerate, payload.Operation)
	assert.Equal(t, 2, payload.ImageCount)
	assert.Equal(t, `{"prompt":"a sunrise over mountains"}`, payload.RequestBody)

	// 2. Oversized async request body (> 56 KiB) is rejected with ErrInvalidInput.
	oversizedBody := make([]byte, maxAsyncImageJobBodyBytes+1)
	for i := range oversizedBody {
		oversizedBody[i] = 'a'
	}
	_, err = fx.jobSvc.CreateJob(ctx, CreateJobInput{
		Principal:      fx.principal,
		ModelID:        fx.model.PublicModelID,
		Operation:      OperationImageGenerate,
		IdempotencyKey: "job-oversized-body",
		ImageCount:     1,
		Body:           oversizedBody,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// 3. Expired input asset is rejected with ErrInvalidInput.
	expiredAssetPubID, err := NewPublicID(PrefixAsset)
	require.NoError(t, err)
	expiredAsset := Asset{
		PublicID:        expiredAssetPubID,
		OrganizationID:  fx.org.ID,
		ProjectID:       fx.project.ID,
		ProjectKeyID:    fx.principal.ProjectKeyID,
		Kind:            AssetKindInput,
		Source:          AssetSourceUpload,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      "org/prj/" + expiredAssetPubID,
		MimeType:        "image/png",
		ValidationState: AssetValidationValidated,
		DeliveryState:   DeliveryStateReady,
		ExpiresAt:       fx.now.Unix() - 1,
		Version:         1,
		CreatedAt:       fx.now.Unix() - 100,
		UpdatedAt:       fx.now.Unix() - 100,
	}
	require.NoError(t, fx.db.Create(&expiredAsset).Error)

	_, err = fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:     fx.principal,
		ModelID:       fx.model.PublicModelID,
		Operation:     OperationImageEdit,
		Scenario:      DefaultScenario,
		PayloadHash:   SHA256Hex("expired-input-asset"),
		ImageCount:    1,
		InputAssetIDs: []string{expiredAsset.PublicID},
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// 4. Oversized OutputURL (> 65535 bytes) is rejected during settlement.
	admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
		Principal:   fx.principal,
		ModelID:     fx.model.PublicModelID,
		Operation:   OperationImageGenerate,
		Scenario:    DefaultScenario,
		PayloadHash: SHA256Hex("oversized-output-url"),
		ImageCount:  1,
	})
	require.NoError(t, err)

	longURL := "https://cdn.example.com/" + string(make([]byte, maxOperationTextBytes))
	_, err = fx.jobSvc.SettleImageOperation(ctx, SettleImageInput{
		OrganizationID:   fx.org.ID,
		OperationID:      admitted.Operation.ID,
		AttemptID:        admitted.Attempt.ID,
		ActualImageCount: 1,
		OutputURLs:       []string{longURL},
	})
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestMaaSJobServiceRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("admit_image_validates_parameters_n_bounds_and_conflicts", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 1_000_000)

		// parameters.n exceeding MaxImageCount rejected.
		_, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-params-n-over"),
			IdempotencyKey: "idem-img-params-n-over",
			ImageCount:     1,
			Body:           []byte(`{"prompt":"cat","parameters":{"n":11}}`),
			Async:          true,
		})
		require.ErrorIs(t, err, ErrInvalidInput)

		// Conflicting top-level n and parameters.n on async job rejected.
		_, err = fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-params-n-conflict"),
			IdempotencyKey: "idem-img-params-n-conflict",
			ImageCount:     1,
			Body:           []byte(`{"prompt":"cat","n":1,"parameters":{"n":4}}`),
			Async:          true,
		})
		require.ErrorIs(t, err, ErrInvalidInput)

		// Valid parameters.n=4 without top-level n raises reserved image count to max(1, 4) = 4 (80,000 quota).
		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-params-n-4"),
			IdempotencyKey: "idem-img-params-n-4",
			ImageCount:     1,
			Body:           []byte(`{"prompt":"cat","parameters":{"n":4}}`),
			Async:          true,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(80_000), admitted.Operation.MaxChargeQuota)
		assert.Equal(t, int64(80_000), admitted.Reservation.ReservedQuota)
	})

	t.Run("settle_image_evaluates_upstream_token_usage_fields", func(t *testing.T) {
		// Token-billed image model: $5/1M text prompt + $10/1M image input + $40/1M image output.
		fx := setupImageJobTestFixture(
			t,
			`tier("base", p * 5 + img * 10 + img_o * 40 + c * 40)`,
			`tier("base", p * 2 + img * 5 + img_o * 20 + c * 20)`,
			2_000_000,
		)

		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-token-settle"),
			IdempotencyKey: "idem-img-token-settle",
			ImageCount:     1,
		})
		require.NoError(t, err)
		require.Greater(t, admitted.Operation.MaxChargeQuota, int64(0))

		// Settle with PromptTokens=1000 (inclusive of 400 ImageInputTokens -> 600 text p + 400 img)
		// and CompletionTokens=2000 (inclusive of 2000 ImageOutputTokens -> 0 text c + 2000 img_o):
		// Sale = (600*5 + 400*10 + 2000*40) / 1e6 * 500,000 = 43,500 quota.
		settled, err := fx.jobSvc.SettleImageOperation(ctx, SettleImageInput{
			OrganizationID:    fx.org.ID,
			OperationID:       admitted.Operation.ID,
			AttemptID:         admitted.Attempt.ID,
			HTTPStatus:        200,
			ActualImageCount:  1,
			PromptTokens:      1000,
			CompletionTokens:  2000,
			ImageInputTokens:  400,
			ImageOutputTokens: 2000,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(43_500), settled.CapturedQuota)
	})

	t.Run("image_admission_rejects_currency_mismatch_before_reserving_funds", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 1_000_000)
		require.NoError(t, fx.db.Model(&PriceRevision{}).Where("1 = 1").Update("currency", "CNY").Error)

		_, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("img-cny-mismatch"),
			IdempotencyKey: "idem-img-cny-mismatch",
			ImageCount:     1,
		})
		require.ErrorIs(t, err, ErrPricingNotReady)

		acct, err := fx.ledgerSvc.GetAccountSummary(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), acct.Account.ReservedQuota)
		var opCount int64
		require.NoError(t, fx.db.Model(&Operation{}).Count(&opCount).Error)
		assert.Equal(t, int64(0), opCount)
	})

	t.Run("compensate_failed_admission_survives_canceled_caller_context", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)

		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("b5a-comp-canceled"),
			IdempotencyKey: "b5a-comp-canceled",
			ImageCount:     2,
			Async:          true,
		})
		require.NoError(t, err)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		err = fx.jobSvc.compensateFailedAdmission(
			canceledCtx,
			fx.db,
			&admitted.Operation,
			"client_disconnected",
			fmt.Sprintf("release:op:%d:canceled_ctx", admitted.Operation.ID),
			"caller_canceled",
		)
		require.NoError(t, err)

		var op Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateFailed, op.ExecutionState)
		assert.Equal(t, FundingStateReleased, op.FundingState)
		assert.Equal(t, "client_disconnected", op.ErrorCode)

		var idemCount int64
		require.NoError(t, fx.db.Model(&IdempotencyKey{}).Where("operation_id = ?", admitted.Operation.ID).Count(&idemCount).Error)
		assert.Equal(t, int64(0), idemCount)

		acct, err := fx.ledgerSvc.GetAccountSummary(ctx, fx.org.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(500_000), acct.Account.AvailableQuota)
		assert.Equal(t, int64(0), acct.Account.ReservedQuota)
	})

	t.Run("compensate_failed_admission_preserves_succeeded_operation_and_idempotency_key", func(t *testing.T) {
		fx := setupImageJobTestFixture(t, `u("image_count") * 0.04`, `u("image_count") * 0.02`, 500_000)

		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:      fx.principal,
			ModelID:        fx.model.PublicModelID,
			Operation:      OperationImageGenerate,
			PayloadHash:    SHA256Hex("r2-comp-terminal"),
			IdempotencyKey: "r2-comp-terminal",
			ImageCount:     1,
		})
		require.NoError(t, err)

		_, err = fx.jobSvc.SettleImageOperation(ctx, SettleImageInput{
			OrganizationID:   fx.org.ID,
			OperationID:      admitted.Operation.ID,
			AttemptID:        admitted.Attempt.ID,
			HTTPStatus:       200,
			ActualImageCount: 1,
		})
		require.NoError(t, err)

		// Both release-error branch and compensation tx branch must leave succeeded op & idempotency key intact.
		err = fx.jobSvc.compensateFailedAdmission(
			ctx,
			fx.db,
			&admitted.Operation,
			"late_cleanup_err",
			fmt.Sprintf("release:op:%d:missing", admitted.Operation.ID),
			"late_cleanup",
		)
		require.ErrorIs(t, err, ErrReconciliationRequired)

		var opAfterRelErr Operation
		require.NoError(t, fx.db.First(&opAfterRelErr, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateSucceeded, opAfterRelErr.ExecutionState)
		assert.Equal(t, FundingStateSettled, opAfterRelErr.FundingState)

		err = fx.jobSvc.compensateFailedAdmission(ctx, fx.db, &admitted.Operation, "late_cleanup_err", "", "")
		require.NoError(t, err)

		var opAfterTx Operation
		require.NoError(t, fx.db.First(&opAfterTx, admitted.Operation.ID).Error)
		assert.Equal(t, ExecStateSucceeded, opAfterTx.ExecutionState)
		assert.Equal(t, FundingStateSettled, opAfterTx.FundingState)

		var idemCount int64
		require.NoError(t, fx.db.Model(&IdempotencyKey{}).Where("operation_id = ?", admitted.Operation.ID).Count(&idemCount).Error)
		assert.Equal(t, int64(1), idemCount)
	})
}
