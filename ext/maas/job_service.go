package maas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"gorm.io/gorm"
)

const (
	// MaxImageCount caps MaaS image generation and edit quantities at 10 per request
	// (matching the MaaS OpenAPI maximum: 10 contract).
	MaxImageCount = 10

	defaultImageReservationTTL   = 15 * time.Minute
	defaultJobPageSize           = 20
	maxJobPageSize               = 100
	defaultAssetTransferMaxTries = 5
	defaultImageJobMaxTries      = 5
	maxAsyncImageJobBodyBytes    = 56 * 1024
)

// JobService orchestrates P3 image operation admission/settlement and standardized
// async job creation, listing, and retrieval.
type JobService struct {
	db         *gorm.DB
	now        func() time.Time
	ledgerSvc  *LedgerService
	pricingSvc *PricingService
	opSvc      *OperationService
	assetSvc   *AssetService
}

// NewJobService constructs a JobService backed by db and an optional clock.
func NewJobService(db *gorm.DB, clock func() time.Time) *JobService {
	if clock == nil {
		clock = time.Now
	}
	opSvc := NewOperationService(db)
	opSvc.now = func() int64 { return clock().UTC().Unix() }
	return &JobService{
		db:         db,
		now:        clock,
		ledgerSvc:  NewLedgerService(db, clock),
		pricingSvc: NewPricingService(db, clock),
		opSvc:      opSvc,
		assetSvc:   NewAssetService(db, nil, clock),
	}
}

func (s *JobService) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *JobService) requireDB(ctx context.Context) (*gorm.DB, error) {
	if s == nil || s.db == nil {
		return nil, ErrMaaSUnavailable
	}
	return s.db.WithContext(ctx), nil
}

// GeneratedOutputAsset describes a pre-stored output artifact (e.g. decoded image bytes,
// synthesized TTS audio, or ASR transcript) to persist as a ready Asset + OperationAsset
// inside operation settlement.
type GeneratedOutputAsset struct {
	StorageKey string `json:"storage_key"`
	MimeType   string `json:"mime_type"`
	SHA256     string `json:"sha256,omitempty"`
	Kind       string `json:"kind,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
}

// AdmitImageInput defines parameters for admitting a P3 image generation or edit operation.
type AdmitImageInput struct {
	Principal       MaaSPrincipal
	ModelID         string
	Operation       string
	Scenario        string
	RequestID       string
	RootRequestID   string
	ParentRequestID string
	PayloadHash     string
	IdempotencyKey  string
	ImageCount      int
	InputAssetIDs   []string
	Headers         map[string]string
	Body            []byte
	BudgetScopes    []BudgetScopeInput
	Async           bool
}

// SettleImageInput defines parameters for settling a completed P3 image operation.
type SettleImageInput struct {
	OrganizationID    int64
	OperationID       int64
	AttemptID         int64
	ExpectedVersion   int
	ProviderRequestID string
	HTTPStatus        int
	LatencyMs         int64
	ActualImageCount  int
	PromptTokens      int64
	CompletionTokens  int64
	ImageInputTokens  int64
	ImageOutputTokens int64
	OutputURLs        []string
	OutputBase64Count int
	OutputAssets      []GeneratedOutputAsset
	Headers           map[string]string
	Body              []byte
}

// CreateJobInput defines parameters for creating a standardized async job via POST /maas/v1/jobs.
type CreateJobInput struct {
	Principal       MaaSPrincipal
	ModelID         string            `json:"model_id"`
	Operation       string            `json:"operation"`
	Scenario        string            `json:"scenario,omitempty"`
	RequestID       string            `json:"-"`
	RootRequestID   string            `json:"-"`
	ParentRequestID string            `json:"-"`
	IdempotencyKey  string            `json:"-"`
	PayloadHash     string            `json:"-"`
	ImageCount      int               `json:"image_count,omitempty"`
	DurationSeconds int               `json:"duration_seconds,omitempty"`
	InputAssetIDs   []string          `json:"input_asset_ids,omitempty"`
	Headers         map[string]string `json:"-"`
	Body            []byte            `json:"-"`
}

// ListJobsInput defines filter and pagination parameters for listing jobs.
type ListJobsInput struct {
	OrganizationID int64
	ProjectID      int64
	ProjectKeyID   int64
	OperationType  string
	ExecutionState string
	DeliveryState  string
	Page           int
	PageSize       int
}

// JobView is the standardized customer-facing job projection backed by Operation.PublicID.
type JobView struct {
	ID                string               `json:"id"`
	OperationID       int64                `json:"operation_id"`
	ParentOperationID int64                `json:"parent_operation_id,omitempty"`
	RetryNo           int                  `json:"retry_no"`
	PollAfterSeconds  int                  `json:"poll_after_seconds"`
	OrganizationID    int64                `json:"organization_id"`
	ProjectID         int64                `json:"project_id"`
	ProjectKeyID      int64                `json:"project_key_id"`
	OperationType     string               `json:"operation_type"`
	Scenario          string               `json:"scenario"`
	RequestedModel    string               `json:"requested_model"`
	ExecutionState    string               `json:"execution_state"`
	DeliveryState     string               `json:"delivery_state"`
	FundingState      string               `json:"funding_state"`
	MaxChargeQuota    int64                `json:"max_charge_quota"`
	LatencyMs         int64                `json:"latency_ms"`
	ErrorCode         string               `json:"error_code,omitempty"`
	Version           int64                `json:"version"`
	Replayed          bool                 `json:"replayed,omitempty"`
	Assets            []OperationAssetView `json:"assets,omitempty"`
	CreatedAt         int64                `json:"created_at"`
	UpdatedAt         int64                `json:"updated_at"`
}

func pollAfterSecondsForState(execState string) int {
	if slices.Contains(validTerminalExecStates, execState) {
		return 0
	}
	return 3
}

func extractRetryNo(admissionSnapshot string) int {
	if strings.TrimSpace(admissionSnapshot) == "" {
		return 0
	}
	var snap struct {
		RetryNo int `json:"retry_no"`
	}
	if err := common.UnmarshalJsonStr(admissionSnapshot, &snap); err != nil || snap.RetryNo < 0 {
		return 0
	}
	return snap.RetryNo
}

func toJobView(op *Operation, assets []OperationAssetView, replayed bool) *JobView {
	if assets == nil {
		assets = []OperationAssetView{}
	}
	return &JobView{
		ID:                op.PublicID,
		OperationID:       op.ID,
		ParentOperationID: op.ParentOperationID,
		RetryNo:           extractRetryNo(op.AdmissionSnapshot),
		PollAfterSeconds:  pollAfterSecondsForState(op.ExecutionState),
		OrganizationID:    op.OrganizationID,
		ProjectID:         op.ProjectID,
		ProjectKeyID:      op.ProjectKeyID,
		OperationType:     op.OperationType,
		Scenario:          op.Scenario,
		RequestedModel:    op.RequestedModel,
		ExecutionState:    op.ExecutionState,
		DeliveryState:     op.DeliveryState,
		FundingState:      op.FundingState,
		MaxChargeQuota:    op.MaxChargeQuota,
		LatencyMs:         op.LatencyMs,
		ErrorCode:         op.ErrorCode,
		Version:           op.Version,
		Replayed:          replayed,
		Assets:            assets,
		CreatedAt:         op.CreatedAt,
		UpdatedAt:         op.UpdatedAt,
	}
}

// AdmitImageOperation validates principal/policy/key-scope authorization, bounds ImageCount to
// 1..MaxImageCount, verifies all input assets are ready within (orgID, projectID), resolves the
// published revision, verified binding, and sale/cost price revisions, reserves funds, and
// persists the Operation, Attempt #1, and input OperationAsset links.
func (s *JobService) AdmitImageOperation(ctx context.Context, input AdmitImageInput) (*AdmittedLanguageOperation, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}

	if err := verifyImageInvokePrincipal(ctx, db, input.Principal); err != nil {
		return nil, err
	}

	opName := strings.TrimSpace(input.Operation)
	if !isImageOperation(opName) {
		return nil, fmt.Errorf("%w: operation %q is not ready for P3 image admission", ErrInvocationNotReady, opName)
	}
	scenario := strings.TrimSpace(input.Scenario)
	if scenario == "" {
		scenario = DefaultScenario
	}
	if !IsValidScenario(scenario) {
		return nil, fmt.Errorf("%w: invalid scenario %q", ErrInvalidInput, scenario)
	}
	modelKey := strings.TrimSpace(input.ModelID)
	if modelKey == "" {
		return nil, fmt.Errorf("%w: model_id is required", ErrInvalidInput)
	}
	payloadHash := strings.TrimSpace(input.PayloadHash)
	if payloadHash == "" {
		return nil, fmt.Errorf("%w: payload_hash is required", ErrInvalidInput)
	}
	idemKey := strings.TrimSpace(input.IdempotencyKey)
	if input.Async && idemKey == "" {
		return nil, fmt.Errorf("%w: idempotency_key is required for async image jobs", ErrInvalidInput)
	}
	if input.Async && len(input.Body) > maxAsyncImageJobBodyBytes {
		return nil, fmt.Errorf("%w: async image job request body exceeds %d bytes", ErrInvalidInput, maxAsyncImageJobBodyBytes)
	}
	imgCount, err := resolveAdmittedImageCount(input.ImageCount, input.Body, input.Async)
	if err != nil {
		return nil, err
	}

	nowUnix := s.currentTime().UTC().Unix()
	orderedInputAssetIDs, err := normalizeInputAssetIDs(input.InputAssetIDs)
	if err != nil {
		return nil, err
	}
	if len(orderedInputAssetIDs) > 0 {
		if _, err := loadAndValidateInputAssets(db, input.Principal.OrganizationID, input.Principal.ProjectID, input.Principal.ProjectKeyID, orderedInputAssetIDs, nowUnix, false); err != nil {
			return nil, err
		}
	}

	var model CatalogModel
	if err := db.Where("(public_id = ? OR model_key_hash = ?) AND status = ?", modelKey, SHA256Hex(modelKey), CatalogStatusActive).
		First(&model).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load catalog model: %v", ErrMaaSUnavailable, err)
	}
	var prod ModelProduct
	if err := db.Where("id = ? AND status = ?", model.ProductID, CatalogStatusActive).First(&prod).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load model product: %v", ErrMaaSUnavailable, err)
	}

	policy, err := findProjectModelPolicy(ctx, db, input.Principal.OrganizationID, input.Principal.ProjectID, model.ID)
	if err != nil {
		return nil, err
	}
	if policy == nil || policy.Status != PolicyStatusActive {
		return nil, fmt.Errorf("%w: model %q is not enabled for project", ErrForbidden, model.PublicModelID)
	}
	target := OperationScenario{Operation: opName, Scenario: scenario}
	if input.Principal.IsProjectKey() {
		allowedSet, allowed := intersectPolicyWithKeyScope(policy, input.Principal, model.PublicID)
		if !allowed {
			return nil, fmt.Errorf("%w: project key scope does not authorize model %q", ErrForbidden, model.PublicModelID)
		}
		if _, ok := allowedSet[target]; !ok {
			return nil, fmt.Errorf("%w: operation scenario (%s, %s) is not permitted by policy and key scope", ErrForbidden, opName, scenario)
		}
	} else {
		policyScenarios, parseErr := policy.ParseOperationScenarios()
		if parseErr != nil || !slices.Contains(policyScenarios, target) {
			return nil, fmt.Errorf("%w: operation scenario (%s, %s) is not permitted by project policy", ErrForbidden, opName, scenario)
		}
	}

	if model.ActiveRevisionID <= 0 {
		return nil, fmt.Errorf("%w: model %q has no active published revision", ErrInvocationNotReady, model.PublicModelID)
	}
	var rev ModelRevision
	if err := db.Where("id = ? AND catalog_model_id = ?", model.ActiveRevisionID, model.ID).First(&rev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: active revision not found", ErrInvocationNotReady)
		}
		return nil, fmt.Errorf("%w: load active revision: %v", ErrMaaSUnavailable, err)
	}
	if rev.Lifecycle != RevisionLifecyclePublished {
		return nil, fmt.Errorf("%w: active revision %s is in lifecycle %q", ErrInvocationNotReady, rev.PublicID, rev.Lifecycle)
	}
	validatedSchema, err := ValidateCapabilitySchema(rev.SchemaVersion, rev.CapabilitySchema)
	if err != nil || rev.SchemaHash != validatedSchema.SchemaHash {
		return nil, fmt.Errorf("%w: active revision %s capability schema is invalid", ErrInvocationNotReady, rev.PublicID)
	}
	if !slices.Contains(validatedSchema.OperationScenarios, target) {
		return nil, fmt.Errorf("%w: revision %s does not declare (%s, %s)", ErrInvocationNotReady, rev.PublicID, opName, scenario)
	}

	if rev.SalePriceRevisionID <= 0 {
		return nil, fmt.Errorf("%w: revision %s has no sale price revision", ErrPricingNotReady, rev.PublicID)
	}
	var saleRev PriceRevision
	if err := db.Where("id = ?", rev.SalePriceRevisionID).First(&saleRev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: sale price revision %d not found", ErrPricingNotReady, rev.SalePriceRevisionID)
		}
		return nil, fmt.Errorf("%w: load sale price revision: %v", ErrMaaSUnavailable, err)
	}
	if saleRev.Kind != PriceKindSale || saleRev.Status != PriceStatusPublished {
		return nil, fmt.Errorf("%w: sale price revision %s is not published", ErrPricingNotReady, saleRev.PublicID)
	}
	if err := verifyAdmissionBillingCurrency(ctx, db, input.Principal.OrganizationID, &saleRev, nil); err != nil {
		return nil, err
	}

	bindings, verifByBinding, err := loadRevisionBindingsAndVerifications(ctx, db, rev.ID)
	if err != nil {
		return nil, err
	}

	var (
		selectedBinding  *EndpointBinding
		selectedCostRev  *PriceRevision
		hadVerifiedRoute bool
	)
	for i := range bindings {
		b := bindings[i]
		if b.Status != BindingStatusActive {
			continue
		}
		declared, parseErr := UnmarshalOperationScenarios(b.OperationScenarios)
		if parseErr != nil || !slices.Contains(declared, target) {
			continue
		}
		if !hasValidTrustedEvidence(b, rev.SchemaHash, target, verifByBinding[b.ID], nowUnix) {
			continue
		}
		hadVerifiedRoute = true
		if b.CostPriceRevisionID <= 0 {
			continue
		}
		var costRev PriceRevision
		if err := db.Where("id = ?", b.CostPriceRevisionID).First(&costRev).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return nil, fmt.Errorf("%w: load cost price revision: %v", ErrMaaSUnavailable, err)
		}
		if costRev.Kind != PriceKindCost || costRev.Status != PriceStatusPublished {
			continue
		}
		selectedBinding = &b
		selectedCostRev = &costRev
		break
	}
	if selectedBinding == nil || selectedCostRev == nil {
		if hadVerifiedRoute {
			return nil, fmt.Errorf("%w: no active verified binding has a published cost price revision", ErrPricingNotReady)
		}
		return nil, fmt.Errorf("%w: no active binding with valid contract_test evidence for (%s, %s)", ErrInvocationNotReady, opName, scenario)
	}
	if err := verifyAdmissionBillingCurrency(ctx, db, input.Principal.OrganizationID, &saleRev, selectedCostRev); err != nil {
		return nil, err
	}

	taskUsage := map[string]any{"image_count": imgCount}
	estimate, err := s.pricingSvc.EstimateOperation(ctx, EstimateInput{
		RevisionPublicID: rev.PublicID,
		AllowUnpublished: true,
		Operation:        opName,
		Scenario:         scenario,
		ImageCount:       &imgCount,
		Headers:          input.Headers,
		Body:             input.Body,
		TaskUsage:        taskUsage,
	})
	if err != nil {
		return nil, err
	}
	if estimate.MaxChargeQuota <= 0 {
		return nil, fmt.Errorf("%w: computed max_charge_quota must be positive", ErrInvalidInput)
	}

	costIsTaskExpr := selectedCostRev.Unit == "task" || len(billingexpr.UsedUsageKeys(selectedCostRev.Expression)) > 0
	var worstCostImgOut int64
	if !costIsTaskExpr {
		worstCostImgOut = estimate.BoundedMaxOutTokens
	}
	worstCostRes, err := s.pricingSvc.EvaluateExpressionQuota(selectedCostRev.Expression, UsageEstimateInput{
		PromptTokens:      estimate.BoundedPromptTokens,
		CompletionTokens:  estimate.BoundedMaxOutTokens,
		ImageOutputTokens: worstCostImgOut,
		ContextLength:     estimate.BoundedPromptTokens,
		ImageCount:        &imgCount,
		Headers:           input.Headers,
		Body:              input.Body,
		TaskUsage:         taskUsage,
		TaskUsageBilling:  costIsTaskExpr,
		QuotaPerUnit:      effectiveQuotaPerUnit(selectedCostRev.QuotaPerUnit),
		RoundingMode:      selectedCostRev.RoundingMode,
		MinChargeQuota:    selectedCostRev.MinChargeQuota,
	})
	if err != nil {
		return nil, err
	}
	if worstCostRes.Clamped {
		return nil, fmt.Errorf("%w: worst-case cost estimate saturated safety boundary", ErrCostExposureExceeded)
	}

	maxCostPerOp := selectedBinding.MaxCostPerOperation
	if maxCostPerOp == 0 && selectedCostRev.MaxCostPerOperation > 0 {
		maxCostPerOp = selectedCostRev.MaxCostPerOperation
	}
	if maxCostPerOp > 0 {
		if err := s.pricingSvc.CheckCostExposure(0, 0, worstCostRes.Quota, maxCostPerOp); err != nil {
			return nil, err
		}
	}

	admissionSnapshotBytes, err := common.Marshal(map[string]any{
		"model_public_id":        model.PublicModelID,
		"revision_public_id":     rev.PublicID,
		"sale_price_revision_id": saleRev.ID,
		"max_charge_quota":       estimate.MaxChargeQuota,
		"estimated_quota":        estimate.EstimatedQuota,
		"reserved_image_count":   imgCount,
		"async":                  input.Async,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: marshal admission snapshot: %v", ErrMaaSUnavailable, err)
	}

	op, replayed, err := s.opSvc.AdmitOperation(ctx, AdmitOperationInput{
		OrganizationID:     input.Principal.OrganizationID,
		ProjectID:          input.Principal.ProjectID,
		ProjectKeyID:       input.Principal.ProjectKeyID,
		ActorUserID:        input.Principal.ActorUserID,
		RootRequestID:      input.RootRequestID,
		RequestID:          input.RequestID,
		ParentRequestID:    input.ParentRequestID,
		OperationType:      opName,
		Scenario:           scenario,
		RequestedModel:     model.PublicModelID,
		CatalogModelID:     model.ID,
		ResolvedRevisionID: rev.ID,
		SalePriceRevID:     saleRev.ID,
		PayloadHash:        payloadHash,
		MaxChargeQuota:     estimate.MaxChargeQuota,
		AdmissionSnapshot:  string(admissionSnapshotBytes),
		IdempotencyKey:     idemKey,
	})
	if err != nil {
		return nil, err
	}

	if replayed {
		return s.loadReplayedAdmission(ctx, db, op, *estimate, *selectedBinding)
	}

	budgetScopes := input.BudgetScopes
	if len(budgetScopes) == 0 {
		resolvedScopes, scopeErr := ResolveProjectBudgetScopes(ctx, db, op.OrganizationID, op.ProjectID, nowUnix)
		if scopeErr != nil {
			_ = s.compensateFailedAdmission(ctx, db, op, ErrorCode(scopeErr), "", "")
			return nil, scopeErr
		}
		budgetScopes = resolvedScopes
	}

	reserveBizKey := fmt.Sprintf("reserve:op:%d", op.ID)
	reservation, _, err := s.ledgerSvc.ReserveFunds(ctx, ReserveFundsInput{
		BusinessKey:    reserveBizKey,
		OrganizationID: op.OrganizationID,
		OperationID:    op.ID,
		AmountQuota:    estimate.MaxChargeQuota,
		ExpiresAt:      nowUnix + int64(defaultImageReservationTTL.Seconds()),
		BudgetScopes:   budgetScopes,
	})
	if err != nil {
		_ = s.compensateFailedAdmission(ctx, db, op, ErrorCode(err), "", "")
		return nil, err
	}

	costSnapshotBytes, err := common.Marshal(map[string]any{
		"cost_price_revision_id":        selectedCostRev.ID,
		"cost_price_revision_public_id": selectedCostRev.PublicID,
		"expression":                    selectedCostRev.Expression,
		"currency":                      selectedCostRev.Currency,
		"quota_per_unit":                effectiveQuotaPerUnit(selectedCostRev.QuotaPerUnit),
		"estimated_cost_quota":          worstCostRes.Quota,
		"reserved_image_count":          imgCount,
	})
	if err != nil {
		if compErr := s.compensateFailedAdmission(
			ctx,
			db,
			op,
			ErrorCode(ErrMaaSUnavailable),
			fmt.Sprintf("release:op:%d:admit_abort", op.ID),
			"cost_snapshot_marshal_failed",
		); compErr != nil {
			return nil, compErr
		}
		return nil, fmt.Errorf("%w: marshal cost snapshot: %v", ErrMaaSUnavailable, err)
	}

	attempt, err := s.opSvc.CreateAttemptBeforeDispatch(ctx, CreateAttemptInput{
		OperationID:        op.ID,
		RetryNo:            0,
		FallbackNo:         0,
		BindingID:          selectedBinding.ID,
		ChannelID:          selectedBinding.ChannelID,
		CostPriceRevID:     selectedCostRev.ID,
		EstimatedCostQuota: worstCostRes.Quota,
		CostSnapshot:       string(costSnapshotBytes),
		NextRunAt:          nowUnix,
	})
	if err != nil {
		if compErr := s.compensateFailedAdmission(
			ctx,
			db,
			op,
			ErrorCode(err),
			fmt.Sprintf("release:op:%d:attempt_failed", op.ID),
			"create_attempt_failed",
		); compErr != nil {
			return nil, compErr
		}
		return nil, err
	}

	if len(orderedInputAssetIDs) > 0 || input.Async {
		if finalizeErr := db.Transaction(func(tx *gorm.DB) error {
			if len(orderedInputAssetIDs) > 0 {
				lockedAssets, err := loadAndValidateInputAssets(tx, input.Principal.OrganizationID, input.Principal.ProjectID, input.Principal.ProjectKeyID, orderedInputAssetIDs, nowUnix, true)
				if err != nil {
					return err
				}
				for pos, asset := range lockedAssets {
					if err := s.assetSvc.AttachOperationAssetTx(tx, op.ID, asset.ID, OperationAssetRoleInput, pos, attempt.ID); err != nil {
						return err
					}
				}
			}
			if input.Async {
				execPayloadBytes, err := common.Marshal(ImageJobExecutionRequest{
					OperationID:    op.ID,
					AttemptID:      attempt.ID,
					OrganizationID: op.OrganizationID,
					ProjectID:      op.ProjectID,
					BindingID:      selectedBinding.ID,
					ChannelID:      selectedBinding.ChannelID,
					UpstreamModel:  selectedBinding.UpstreamModel,
					Operation:      opName,
					Scenario:       scenario,
					ImageCount:     imgCount,
					InputAssetIDs:  orderedInputAssetIDs,
					RequestBody:    string(input.Body),
				})
				if err != nil {
					return fmt.Errorf("%w: marshal image job execute outbox payload: %v", ErrMaaSUnavailable, err)
				}
				if len(execPayloadBytes) > maxOperationTextBytes {
					return fmt.Errorf("%w: async image job outbox payload exceeds %d bytes", ErrInvalidInput, maxOperationTextBytes)
				}
				outboxEvt := OutboxEvent{
					EventKey:      fmt.Sprintf("maas.job.image.execute:op:%d:attempt:%d", op.ID, attempt.ID),
					AggregateType: "operation",
					AggregateID:   op.ID,
					EventType:     OutboxEventTypeImageJobExecute,
					Destination:   outboxDestinationInternal,
					Payload:       string(execPayloadBytes),
					State:         OutboxStatePending,
					MaxAttempts:   defaultImageJobMaxTries,
					NextRunAt:     nowUnix,
					LeaseVersion:  1,
					CreatedAt:     nowUnix,
					UpdatedAt:     nowUnix,
				}
				if err := tx.Create(&outboxEvt).Error; err != nil {
					return fmt.Errorf("%w: enqueue image job execute outbox event: %w", ErrMaaSUnavailable, err)
				}
			}
			return nil
		}); finalizeErr != nil {
			if compErr := s.compensateFailedAdmission(
				ctx,
				db,
				op,
				ErrorCode(finalizeErr),
				fmt.Sprintf("release:op:%d:finalize_admit_failed", op.ID),
				"finalize_image_admission_failed",
			); compErr != nil {
				return nil, compErr
			}
			return nil, finalizeErr
		}
	}

	var refreshedOp Operation
	if err := db.Where("id = ?", op.ID).First(&refreshedOp).Error; err == nil {
		op = &refreshedOp
	}

	return &AdmittedLanguageOperation{
		Operation:   *op,
		Attempt:     *attempt,
		Binding:     *selectedBinding,
		Reservation: *reservation,
		Estimate:    *estimate,
		Replayed:    false,
	}, nil
}

// SettleImageOperation atomically settles an image operation inside a single DB transaction
// (following global lock order: BillingAccount -> FundReservation -> BudgetPeriod -> Operation -> OperationAttempt),
// bounding ActualImageCount to 1..MaxImageCount (falling back to reserved count when out of range),
// creating output Assets and OperationAsset links, and enqueueing maas.asset.transfer outbox events
// for any upstream OutputURLs so transfer retries never re-generate images.
func (s *JobService) SettleImageOperation(ctx context.Context, input SettleImageInput) (*SettledLanguageOperation, error) {
	return s.settleImageOperation(ctx, input, false, UsageSourceUpstream, "")
}

func (s *JobService) settleImageOperation(
	ctx context.Context,
	input SettleImageInput,
	allowOutcomeUnknown bool,
	usageSource string,
	evidenceRef string,
) (*SettledLanguageOperation, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	if input.OrganizationID <= 0 || input.OperationID <= 0 || input.AttemptID <= 0 {
		return nil, fmt.Errorf("%w: organization_id, operation_id, and attempt_id are required", ErrInvalidInput)
	}
	if input.LatencyMs < 0 ||
		input.OutputBase64Count < 0 ||
		input.PromptTokens < 0 ||
		input.CompletionTokens < 0 ||
		input.ImageInputTokens < 0 ||
		input.ImageOutputTokens < 0 {
		return nil, fmt.Errorf("%w: latency_ms, output_base64_count, and token counts must be non-negative", ErrInvalidInput)
	}

	var op Operation
	if err := db.Where("id = ? AND organization_id = ?", input.OperationID, input.OrganizationID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load operation: %v", ErrMaaSUnavailable, err)
	}
	alreadySettled := op.ExecutionState == ExecStateSucceeded &&
		(op.FundingState == FundingStateSettled || op.FundingState == FundingStateReconciliationRequired)
	if !alreadySettled {
		isBlockedTerminal := slices.Contains(validTerminalExecStates, op.ExecutionState) &&
			!(allowOutcomeUnknown && op.ExecutionState == ExecStateOutcomeUnknown)
		if isBlockedTerminal {
			return nil, fmt.Errorf("%w: operation %d is already in terminal state %s", ErrConflict, op.ID, op.ExecutionState)
		}
		if input.ExpectedVersion > 0 && op.Version != int64(input.ExpectedVersion) {
			return nil, ErrVersionConflict
		}
	}

	var attempt OperationAttempt
	if err := db.Where("id = ? AND operation_id = ?", input.AttemptID, op.ID).First(&attempt).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load attempt: %v", ErrMaaSUnavailable, err)
	}

	var saleRev PriceRevision
	if err := db.Where("id = ?", op.SalePriceRevID).First(&saleRev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrPricingNotReady
		}
		return nil, fmt.Errorf("%w: load sale price revision: %v", ErrMaaSUnavailable, err)
	}
	var costRev PriceRevision
	if err := db.Where("id = ?", attempt.CostPriceRevID).First(&costRev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrPricingNotReady
		}
		return nil, fmt.Errorf("%w: load cost price revision: %v", ErrMaaSUnavailable, err)
	}

	reservedImageCount := extractReservedImageCount(op.AdmissionSnapshot)
	billableImageCount := input.ActualImageCount
	if billableImageCount <= 0 || billableImageCount > MaxImageCount {
		billableImageCount = reservedImageCount
	}

	cleanOutputURLs := make([]string, 0, len(input.OutputURLs))
	for _, raw := range input.OutputURLs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			cleanOutputURLs = append(cleanOutputURLs, trimmed)
		}
	}

	usageMap := map[string]any{
		"image_count":          billableImageCount,
		"reserved_image_count": reservedImageCount,
		"output_url_count":     len(cleanOutputURLs),
		"output_base64_count":  input.OutputBase64Count,
	}
	if input.PromptTokens > 0 || input.CompletionTokens > 0 || input.ImageInputTokens > 0 || input.ImageOutputTokens > 0 {
		usageMap["prompt_tokens"] = input.PromptTokens
		usageMap["completion_tokens"] = input.CompletionTokens
		usageMap["image_input_tokens"] = input.ImageInputTokens
		usageMap["image_output_tokens"] = input.ImageOutputTokens
	}
	usagePayloadBytes, err := common.Marshal(usageMap)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal usage snapshot: %v", ErrMaaSUnavailable, err)
	}
	usageSnapshot := string(usagePayloadBytes)

	taskUsage := map[string]any{"image_count": billableImageCount}
	costIsTaskExpr := costRev.Unit == "task" || len(billingexpr.UsedUsageKeys(costRev.Expression)) > 0
	saleIsTaskExpr := saleRev.Unit == "task" || len(billingexpr.UsedUsageKeys(saleRev.Expression)) > 0
	missingImageTokens := input.PromptTokens == 0 &&
		input.CompletionTokens == 0 &&
		input.ImageInputTokens == 0 &&
		input.ImageOutputTokens == 0
	fallbackImageOutTokens := int64(billableImageCount) * defaultEstimateMaxOutputTokens

	if missingImageTokens && billableImageCount > 0 && !saleIsTaskExpr {
		usageMap["usage_source"] = UsageSourceEstimated
		usageMap["estimated_image_output_tokens"] = fallbackImageOutTokens
		usagePayloadBytes, err = common.Marshal(usageMap)
		if err != nil {
			return nil, fmt.Errorf("%w: marshal usage snapshot: %v", ErrMaaSUnavailable, err)
		}
		usageSnapshot = string(usagePayloadBytes)
	}

	baseUsage := UsageEstimateInput{
		PromptTokens:      input.PromptTokens,
		CompletionTokens:  input.CompletionTokens,
		ContextLength:     input.PromptTokens,
		ImageInputTokens:  input.ImageInputTokens,
		ImageOutputTokens: input.ImageOutputTokens,
		ImageCount:        &billableImageCount,
		Headers:           input.Headers,
		Body:              input.Body,
		TaskUsage:         taskUsage,
	}

	costUsage := baseUsage
	costUsage.TaskUsageBilling = costIsTaskExpr
	if missingImageTokens && billableImageCount > 0 && !costIsTaskExpr {
		costUsage.CompletionTokens = fallbackImageOutTokens
		costUsage.ImageOutputTokens = fallbackImageOutTokens
	}
	costUsage.QuotaPerUnit = effectiveQuotaPerUnit(costRev.QuotaPerUnit)
	costUsage.RoundingMode = costRev.RoundingMode
	costUsage.MinChargeQuota = costRev.MinChargeQuota
	costEval, err := s.pricingSvc.EvaluateExpressionQuota(costRev.Expression, costUsage)
	if err != nil {
		return nil, err
	}

	saleUsage := baseUsage
	saleUsage.TaskUsageBilling = saleIsTaskExpr
	if missingImageTokens && billableImageCount > 0 && !saleIsTaskExpr {
		saleUsage.CompletionTokens = fallbackImageOutTokens
		saleUsage.ImageOutputTokens = fallbackImageOutTokens
	}
	saleUsage.QuotaPerUnit = effectiveQuotaPerUnit(saleRev.QuotaPerUnit)
	saleUsage.RoundingMode = saleRev.RoundingMode
	saleUsage.MinChargeQuota = saleRev.MinChargeQuota
	saleEval, err := s.pricingSvc.EvaluateExpressionQuota(saleRev.Expression, saleUsage)
	if err != nil {
		return nil, err
	}

	captureQuota := max(min(saleEval.Quota, op.MaxChargeQuota), int64(0))

	costPriceSnapshotBytes, err := common.Marshal(map[string]any{
		"price_revision_id":        costRev.ID,
		"price_revision_public_id": costRev.PublicID,
		"expression":               costRev.Expression,
		"currency":                 costRev.Currency,
		"quota_per_unit":           effectiveQuotaPerUnit(costRev.QuotaPerUnit),
		"tier_name":                costEval.TierName,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: marshal cost price snapshot: %v", ErrMaaSUnavailable, err)
	}
	salePriceSnapshotBytes, err := common.Marshal(map[string]any{
		"price_revision_id":        saleRev.ID,
		"price_revision_public_id": saleRev.PublicID,
		"expression":               saleRev.Expression,
		"currency":                 saleRev.Currency,
		"quota_per_unit":           effectiveQuotaPerUnit(saleRev.QuotaPerUnit),
		"tier_name":                saleEval.TierName,
		"raw_sale_quota":           saleEval.Quota,
		"capped_to_max_charge":     saleEval.Quota > op.MaxChargeQuota,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: marshal sale price snapshot: %v", ErrMaaSUnavailable, err)
	}

	httpStatus := input.HTTPStatus
	if httpStatus == 0 {
		httpStatus = 200
	}
	completeAttemptIn := CompleteAttemptInput{
		AttemptID:         attempt.ID,
		SubmitState:       AttemptSubmitSucceeded,
		ProviderRequestID: input.ProviderRequestID,
		ActualCostQuota:   costEval.Quota,
		HTTPStatus:        httpStatus,
		Billable:          true,
		UsageSnapshot:     usageSnapshot,
		PriceSnapshot:     string(costPriceSnapshotBytes),
		Currency:          costRev.Currency,
		Confidence:        ChargeConfidenceConfirmed,
	}

	if usageSource == "" {
		usageSource = UsageSourceUpstream
	}
	usageEvt, err := validateUsageEventInput(RecordUsageEventInput{
		OperationID:     op.ID,
		AttemptID:       attempt.ID,
		Source:          usageSource,
		EventKey:        fmt.Sprintf("usage:op:%d:attempt:%d", op.ID, attempt.ID),
		EvidenceRef:     truncateText(evidenceRef, maxOperationTextBytes),
		NormalizedUsage: usageSnapshot,
		Completeness:    UsageCompletenessComplete,
	})
	if err != nil {
		return nil, err
	}

	settleBizKey := fmt.Sprintf("settle:op:%d", op.ID)
	outboxEventKey := "maas.billing.settled:" + settleBizKey
	settleIn := SettleReservationInput{
		BusinessKey:     settleBizKey,
		OrganizationID:  op.OrganizationID,
		ProjectID:       op.ProjectID,
		OperationID:     op.ID,
		AttemptID:       attempt.ID,
		PriceRevisionID: saleRev.ID,
		CaptureQuota:    captureQuota,
		UsageSnapshot:   usageSnapshot,
		PriceSnapshot:   string(salePriceSnapshotBytes),
		Confidence:      ChargeConfidenceConfirmed,
		EmitOutboxEvent: true,
		OutboxEventKey:  outboxEventKey,
	}
	preparedSettle, err := prepareSettleReservationInput(settleIn)
	if err != nil {
		return nil, err
	}

	targetDeliveryState := DeliveryStateReady
	if len(cleanOutputURLs) > 0 {
		targetDeliveryState = DeliveryStateTransferring
	}

	nowUnix := s.currentTime().UTC().Unix()
	var settledResult SettledLanguageOperation
	for txAttempt := range 2 {
		err = db.Transaction(func(tx *gorm.DB) error {
			// 1. Settle reservation (locks BillingAccount -> FundReservation -> BudgetPeriod).
			res, billingOp, saleCharge, outboxEvt, txErr := s.ledgerSvc.settleReservationTx(tx, settleIn, preparedSettle, nowUnix)
			if txErr != nil {
				return txErr
			}

			// 2. Lock Operation and transition to terminal state (strictly after BudgetPeriod).
			var lockedOp Operation
			if err := lockForUpdate(tx).Where("id = ? AND organization_id = ?", op.ID, input.OrganizationID).First(&lockedOp).Error; err != nil {
				return fmt.Errorf("%w: load operation for settled transition: %v", ErrMaaSUnavailable, err)
			}
			opAlreadySettled := lockedOp.ExecutionState == ExecStateSucceeded &&
				(lockedOp.FundingState == FundingStateSettled || lockedOp.FundingState == FundingStateReconciliationRequired)
			if !opAlreadySettled {
				isBlockedTerminal := slices.Contains(validTerminalExecStates, lockedOp.ExecutionState) &&
					!(allowOutcomeUnknown && lockedOp.ExecutionState == ExecStateOutcomeUnknown)
				if isBlockedTerminal {
					return fmt.Errorf("%w: operation %d is already in terminal state %s", ErrConflict, lockedOp.ID, lockedOp.ExecutionState)
				}
				if input.ExpectedVersion > 0 && lockedOp.Version != int64(input.ExpectedVersion) {
					return ErrVersionConflict
				}
				fundingState := FundingStateSettled
				if billingOp.UncoveredQuota > 0 {
					fundingState = FundingStateReconciliationRequired
				}
				updateRes := tx.Model(&Operation{}).
					Where("id = ? AND version = ?", lockedOp.ID, lockedOp.Version).
					Updates(map[string]any{
						"execution_state": ExecStateSucceeded,
						"delivery_state":  targetDeliveryState,
						"funding_state":   fundingState,
						"latency_ms":      input.LatencyMs,
						"error_code":      "",
						"version":         lockedOp.Version + 1,
						"updated_at":      nowUnix,
					})
				if updateRes.Error != nil {
					return fmt.Errorf("%w: mark operation settled: %v", ErrMaaSUnavailable, updateRes.Error)
				}
				if updateRes.RowsAffected == 0 {
					return ErrVersionConflict
				}
				lockedOp.ExecutionState = ExecStateSucceeded
				lockedOp.DeliveryState = targetDeliveryState
				lockedOp.FundingState = fundingState
				lockedOp.LatencyMs = input.LatencyMs
				lockedOp.ErrorCode = ""
				lockedOp.Version++
				lockedOp.UpdatedAt = nowUnix
			}

			// 3. Complete OperationAttempt and append cost ChargeRecord on the same tx.
			completedAttempt, costCharge, txErr := completeAttemptTx(tx, &lockedOp, completeAttemptIn, nowUnix)
			if txErr != nil {
				return txErr
			}

			// 4. Append UsageEvent idempotently on the same tx.
			usageEvent, txErr := recordUsageEventTx(tx, usageEvt, nowUnix)
			if txErr != nil {
				return txErr
			}

			// 5. Persist output Assets, OperationAsset links, and maas.asset.transfer outbox events idempotently.
			if txErr := s.recordImageOutputsTx(tx, &lockedOp, completedAttempt.ID, cleanOutputURLs, input.OutputBase64Count, input.OutputAssets, nowUnix); txErr != nil {
				return txErr
			}

			var outboxVal OutboxEvent
			if outboxEvt != nil {
				outboxVal = *outboxEvt
			}
			settledResult = SettledLanguageOperation{
				Operation:       lockedOp,
				Attempt:         *completedAttempt,
				UsageEvent:      *usageEvent,
				Reservation:     *res,
				SaleCharge:      *saleCharge,
				CostCharge:      costCharge,
				BillingOp:       *billingOp,
				OutboxEvent:     outboxVal,
				CapturedQuota:   billingOp.AppliedQuota,
				ReleasedQuota:   res.ReleasedQuota,
				ActualCostQuota: costEval.Quota,
			}
			return nil
		})
		if err == nil {
			InvalidateJobStatusCache(ctx, settledResult.Operation.OrganizationID, settledResult.Operation.ProjectID, settledResult.Operation.PublicID)
			return &settledResult, nil
		}
		if txAttempt == 0 && isUniqueConstraintError(err) {
			continue
		}
		return nil, err
	}
	InvalidateJobStatusCache(ctx, settledResult.Operation.OrganizationID, settledResult.Operation.ProjectID, settledResult.Operation.PublicID)
	return &settledResult, nil
}

func (s *JobService) recordImageOutputsTx(tx *gorm.DB, op *Operation, attemptID int64, outputURLs []string, outputBase64Count int, outputAssets []GeneratedOutputAsset, now int64) error {
	if len(outputURLs) == 0 && outputBase64Count == 0 && len(outputAssets) == 0 {
		return nil
	}
	var existingCount int64
	if err := tx.Model(&OperationAsset{}).
		Where("operation_id = ? AND attempt_id = ? AND role = ?", op.ID, attemptID, OperationAssetRoleOutput).
		Count(&existingCount).Error; err != nil {
		return fmt.Errorf("%w: check existing output assets: %v", ErrMaaSUnavailable, err)
	}
	if existingCount > 0 {
		return nil
	}

	expiresAt := now + int64(defaultAssetRetentionTTL.Seconds())
	pos := 0
	for _, rawURL := range outputURLs {
		if len(rawURL) > maxOperationTextBytes {
			return fmt.Errorf("%w: output url exceeds %d bytes", ErrInvalidInput, maxOperationTextBytes)
		}
		astPubID, err := NewPublicID(PrefixAsset)
		if err != nil {
			return fmt.Errorf("%w: generate output asset public id: %v", ErrMaaSUnavailable, err)
		}
		storageKey := fmt.Sprintf("org_%d/prj_%d/%s", op.OrganizationID, op.ProjectID, astPubID)
		asset := Asset{
			PublicID:        astPubID,
			OrganizationID:  op.OrganizationID,
			ProjectID:       op.ProjectID,
			OwnerUserID:     op.ActorUserID,
			ProjectKeyID:    op.ProjectKeyID,
			Kind:            AssetKindOutput,
			Source:          AssetSourceUpstreamTransfer,
			StorageBackend:  AssetStorageBackendLocal,
			StorageKey:      storageKey,
			OriginalURL:     rawURL,
			MimeType:        "image/png",
			ValidationState: AssetValidationPending,
			DeliveryState:   DeliveryStateTransferring,
			ExpiresAt:       expiresAt,
			Version:         1,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := tx.Create(&asset).Error; err != nil {
			return fmt.Errorf("%w: create output transfer asset: %v", ErrMaaSUnavailable, err)
		}
		if err := s.assetSvc.AttachOperationAssetTx(tx, op.ID, asset.ID, OperationAssetRoleOutput, pos, attemptID); err != nil {
			return err
		}

		transferPayload := assetTransferOutboxPayload{
			OrganizationID: op.OrganizationID,
			ProjectID:      op.ProjectID,
			OperationID:    op.ID,
			AssetID:        asset.ID,
			AssetPublicID:  asset.PublicID,
			OriginalURL:    rawURL,
		}
		payloadBytes, err := common.Marshal(transferPayload)
		if err != nil {
			return fmt.Errorf("%w: marshal asset transfer outbox payload: %v", ErrMaaSUnavailable, err)
		}
		if len(payloadBytes) > maxOperationTextBytes {
			transferPayload.OriginalURL = ""
			payloadBytes, err = common.Marshal(transferPayload)
			if err != nil {
				return fmt.Errorf("%w: marshal compact asset transfer outbox payload: %v", ErrMaaSUnavailable, err)
			}
		}
		outboxEvt := OutboxEvent{
			EventKey:      fmt.Sprintf("maas.asset.transfer:op:%d:asset:%d", op.ID, asset.ID),
			AggregateType: "asset",
			AggregateID:   asset.ID,
			EventType:     OutboxEventTypeAssetTransfer,
			Destination:   outboxDestinationInternal,
			Payload:       string(payloadBytes),
			State:         OutboxStatePending,
			MaxAttempts:   defaultAssetTransferMaxTries,
			NextRunAt:     now,
			LeaseVersion:  1,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := tx.Create(&outboxEvt).Error; err != nil {
			return fmt.Errorf("%w: enqueue asset transfer outbox event: %w", ErrMaaSUnavailable, err)
		}
		pos++
	}

	persistedGenerated := 0
	for _, ga := range outputAssets {
		storageKey := strings.TrimSpace(ga.StorageKey)
		if storageKey == "" {
			continue
		}
		if err := s.createGeneratedOutputAssetTx(tx, op, attemptID, ga, "image/png", pos, expiresAt, now); err != nil {
			return err
		}
		pos++
		persistedGenerated++
	}

	inlinePlaceholders := max(outputBase64Count-persistedGenerated, 0)
	for range inlinePlaceholders {
		astPubID, err := NewPublicID(PrefixAsset)
		if err != nil {
			return fmt.Errorf("%w: generate inline output asset public id: %v", ErrMaaSUnavailable, err)
		}
		asset := Asset{
			PublicID:        astPubID,
			OrganizationID:  op.OrganizationID,
			ProjectID:       op.ProjectID,
			OwnerUserID:     op.ActorUserID,
			ProjectKeyID:    op.ProjectKeyID,
			Kind:            AssetKindOutput,
			Source:          AssetSourceGenerated,
			StorageBackend:  "inline",
			StorageKey:      fmt.Sprintf("inline/%s", astPubID),
			MimeType:        "image/png",
			ValidationState: AssetValidationValidated,
			DeliveryState:   DeliveryStateReady,
			ExpiresAt:       expiresAt,
			Version:         1,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := tx.Create(&asset).Error; err != nil {
			return fmt.Errorf("%w: create inline output asset: %v", ErrMaaSUnavailable, err)
		}
		if err := s.assetSvc.AttachOperationAssetTx(tx, op.ID, asset.ID, OperationAssetRoleOutput, pos, attemptID); err != nil {
			return err
		}
		pos++
	}
	return nil
}

func (s *JobService) createGeneratedOutputAssetTx(
	tx *gorm.DB,
	op *Operation,
	attemptID int64,
	ga GeneratedOutputAsset,
	defaultMime string,
	pos int,
	expiresAt int64,
	now int64,
) error {
	astPubID, err := NewPublicID(PrefixAsset)
	if err != nil {
		return fmt.Errorf("%w: generate output asset public id: %v", ErrMaaSUnavailable, err)
	}
	kind := strings.TrimSpace(ga.Kind)
	if kind == "" {
		kind = AssetKindOutput
	}
	mimeType := strings.TrimSpace(ga.MimeType)
	if mimeType == "" {
		mimeType = defaultMime
	}
	asset := Asset{
		PublicID:        astPubID,
		OrganizationID:  op.OrganizationID,
		ProjectID:       op.ProjectID,
		OwnerUserID:     op.ActorUserID,
		ProjectKeyID:    op.ProjectKeyID,
		Kind:            kind,
		Source:          AssetSourceGenerated,
		StorageBackend:  AssetStorageBackendLocal,
		StorageKey:      strings.TrimSpace(ga.StorageKey),
		MimeType:        mimeType,
		SizeBytes:       max(ga.SizeBytes, int64(0)),
		SHA256:          strings.TrimSpace(ga.SHA256),
		ValidationState: AssetValidationValidated,
		DeliveryState:   DeliveryStateReady,
		ExpiresAt:       expiresAt,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := tx.Create(&asset).Error; err != nil {
		return fmt.Errorf("%w: create generated output asset: %v", ErrMaaSUnavailable, err)
	}
	return s.assetSvc.AttachOperationAssetTx(tx, op.ID, asset.ID, OperationAssetRoleOutput, pos, attemptID)
}

func (s *JobService) recordGeneratedOutputAssetsTx(tx *gorm.DB, op *Operation, attemptID int64, outputAssets []GeneratedOutputAsset, defaultMime string, now int64) error {
	if len(outputAssets) == 0 {
		return nil
	}
	var existingCount int64
	if err := tx.Model(&OperationAsset{}).
		Where("operation_id = ? AND attempt_id = ? AND role = ?", op.ID, attemptID, OperationAssetRoleOutput).
		Count(&existingCount).Error; err != nil {
		return fmt.Errorf("%w: check existing output assets: %v", ErrMaaSUnavailable, err)
	}
	if existingCount > 0 {
		return nil
	}
	expiresAt := now + int64(defaultAssetRetentionTTL.Seconds())
	pos := 0
	for _, ga := range outputAssets {
		if strings.TrimSpace(ga.StorageKey) == "" {
			continue
		}
		if err := s.createGeneratedOutputAssetTx(tx, op, attemptID, ga, defaultMime, pos, expiresAt, now); err != nil {
			return err
		}
		pos++
	}
	return nil
}

// CreateJob admits a standardized async job (requiring IdempotencyKey), delegating image
// operations to AdmitImageOperation(Async: true) and video operations to
// AdmitVideoOperation(Async: true), returning a JobView reusing Operation.PublicID.
func (s *JobService) CreateJob(ctx context.Context, input CreateJobInput) (*JobView, error) {
	idemKey := strings.TrimSpace(input.IdempotencyKey)
	if idemKey == "" {
		return nil, fmt.Errorf("%w: idempotency_key is required to create a job", ErrInvalidInput)
	}
	opName := strings.TrimSpace(input.Operation)
	switch {
	case isImageOperation(opName):
		imageCount := input.ImageCount
		if imageCount == 0 {
			imageCount = 1
		}

		payloadHash := strings.TrimSpace(input.PayloadHash)
		if payloadHash == "" {
			payloadHash = computeJobPayloadHash(input.ModelID, opName, input.Scenario, imageCount, input.InputAssetIDs, input.Body)
		}

		admitted, err := s.AdmitImageOperation(ctx, AdmitImageInput{
			Principal:       input.Principal,
			ModelID:         input.ModelID,
			Operation:       opName,
			Scenario:        input.Scenario,
			RequestID:       input.RequestID,
			RootRequestID:   input.RootRequestID,
			ParentRequestID: input.ParentRequestID,
			PayloadHash:     payloadHash,
			IdempotencyKey:  idemKey,
			ImageCount:      imageCount,
			InputAssetIDs:   input.InputAssetIDs,
			Headers:         input.Headers,
			Body:            input.Body,
			Async:           true,
		})
		if err != nil {
			return nil, err
		}

		assets, err := s.assetSvc.ListOperationAssets(ctx, admitted.Operation.ID)
		if err != nil {
			return nil, err
		}
		return toJobView(&admitted.Operation, assets, admitted.Replayed), nil

	case isVideoOperation(opName):
		payloadHash := strings.TrimSpace(input.PayloadHash)
		if payloadHash == "" {
			payloadHash = computeJobPayloadHash(input.ModelID, opName, input.Scenario, input.DurationSeconds, input.InputAssetIDs, input.Body)
		}

		admitted, err := s.AdmitVideoOperation(ctx, AdmitVideoInput{
			Principal:       input.Principal,
			ModelID:         input.ModelID,
			Operation:       opName,
			Scenario:        input.Scenario,
			RequestID:       input.RequestID,
			RootRequestID:   input.RootRequestID,
			ParentRequestID: input.ParentRequestID,
			PayloadHash:     payloadHash,
			IdempotencyKey:  idemKey,
			DurationSeconds: input.DurationSeconds,
			InputAssetIDs:   input.InputAssetIDs,
			Headers:         input.Headers,
			Body:            input.Body,
			Async:           true,
		})
		if err != nil {
			return nil, err
		}

		assets, err := s.assetSvc.ListOperationAssets(ctx, admitted.Operation.ID)
		if err != nil {
			return nil, err
		}
		return toJobView(&admitted.Operation, assets, admitted.Replayed), nil

	default:
		return nil, fmt.Errorf("%w: operation %q is not supported for async jobs", ErrInvocationNotReady, opName)
	}
}

// ListJobs returns a paginated list of jobs scoped to an organization (and optional project,
// project key, operation type, execution state, and delivery state filters).
func (s *JobService) ListJobs(ctx context.Context, input ListJobsInput) (*PageResponse[JobView], error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	if input.OrganizationID <= 0 {
		return nil, fmt.Errorf("%w: organization_id is required", ErrInvalidInput)
	}

	page := max(input.Page, 1)
	size := input.PageSize
	if size <= 0 {
		size = defaultJobPageSize
	}
	size = min(size, maxJobPageSize)

	query := db.Model(&Operation{}).Where("organization_id = ?", input.OrganizationID)
	if input.ProjectID > 0 {
		query = query.Where("project_id = ?", input.ProjectID)
	}
	if input.ProjectKeyID > 0 {
		query = query.Where("project_key_id = ?", input.ProjectKeyID)
	}
	if opType := strings.TrimSpace(input.OperationType); opType != "" {
		query = query.Where("operation_type = ?", opType)
	}
	if execState := strings.TrimSpace(input.ExecutionState); execState != "" {
		query = query.Where("execution_state = ?", execState)
	}
	if deliveryState := strings.TrimSpace(input.DeliveryState); deliveryState != "" {
		query = query.Where("delivery_state = ?", deliveryState)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, fmt.Errorf("%w: count jobs: %v", ErrMaaSUnavailable, err)
	}
	if total == 0 {
		return &PageResponse[JobView]{
			Items: []JobView{},
			Total: 0,
			Page:  page,
			Size:  size,
		}, nil
	}

	var ops []Operation
	offset := (page - 1) * size
	if err := query.Order("created_at DESC, id DESC").Offset(offset).Limit(size).Find(&ops).Error; err != nil {
		return nil, fmt.Errorf("%w: list jobs: %v", ErrMaaSUnavailable, err)
	}

	items := make([]JobView, 0, len(ops))
	for i := range ops {
		items = append(items, *toJobView(&ops[i], nil, false))
	}
	return &PageResponse[JobView]{
		Items: items,
		Total: total,
		Page:  page,
		Size:  size,
	}, nil
}

// GetJob loads a single job by public ID within (orgID, projectID).
// When projectKeyID > 0, enforces op.ProjectKeyID == projectKeyID and returns ErrNotFound otherwise.
func (s *JobService) GetJob(ctx context.Context, orgID, projectID, projectKeyID int64, publicID string) (*JobView, error) {
	db, err := s.requireDB(ctx)
	if err != nil {
		return nil, err
	}
	publicID = strings.TrimSpace(publicID)
	if orgID <= 0 || projectID <= 0 || publicID == "" {
		return nil, fmt.Errorf("%w: organization_id, project_id, and public_id are required", ErrInvalidInput)
	}

	var op Operation
	if err := db.Where("organization_id = ? AND project_id = ? AND public_id = ?", orgID, projectID, publicID).
		First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load job: %v", ErrMaaSUnavailable, err)
	}
	if projectKeyID > 0 && op.ProjectKeyID != projectKeyID {
		return nil, ErrNotFound
	}

	assets, err := s.assetSvc.ListOperationAssets(ctx, op.ID)
	if err != nil {
		return nil, err
	}
	return toJobView(&op, assets, false), nil
}

func verifyImageInvokePrincipal(ctx context.Context, db *gorm.DB, principal MaaSPrincipal) error {
	if !principal.IsProjectKey() && !principal.IsSession() {
		return fmt.Errorf("%w: image operation requires a project_key or session principal", ErrForbidden)
	}
	if err := verifyProjectReadPrincipal(ctx, db, principal); err != nil {
		return err
	}
	if principal.IsSession() {
		orgRole, err := ResolveOrgRole(db, principal.OrganizationID, principal.ActorUserID)
		if err != nil {
			return err
		}
		projectRole, err := ResolveProjectRole(db, principal.OrganizationID, principal.ProjectID, principal.ActorUserID)
		if err != nil {
			return err
		}
		if !CanInvokeProject(orgRole, projectRole) {
			return fmt.Errorf("%w: session principal lacks invoke permission for project", ErrForbidden)
		}
	}
	return nil
}

func normalizeInputAssetIDs(inputAssetIDs []string) ([]string, error) {
	if len(inputAssetIDs) == 0 {
		return nil, nil
	}
	orderedIDs := make([]string, 0, len(inputAssetIDs))
	for _, raw := range inputAssetIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("%w: input_asset_ids must not contain empty values", ErrInvalidInput)
		}
		orderedIDs = append(orderedIDs, id)
	}
	return orderedIDs, nil
}

func loadAndValidateInputAssets(db *gorm.DB, orgID, projectID, projectKeyID int64, orderedIDs []string, nowUnix int64, forUpdate bool) ([]Asset, error) {
	if len(orderedIDs) == 0 {
		return nil, nil
	}
	uniqueIDs := make([]string, 0, len(orderedIDs))
	seen := make(map[string]struct{}, len(orderedIDs))
	for _, id := range orderedIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	// Sort unique IDs deterministically before row locking to prevent cross-transaction deadlocks.
	slices.Sort(uniqueIDs)

	byPublicID := make(map[string]Asset, len(uniqueIDs))
	for start := 0; start < len(uniqueIDs); start += maxSQLInChunkSize {
		end := min(start+maxSQLInChunkSize, len(uniqueIDs))
		var batch []Asset
		query := db
		if forUpdate {
			query = lockForUpdate(query)
		}
		query = query.Where("organization_id = ? AND project_id = ? AND public_id IN ?", orgID, projectID, uniqueIDs[start:end])
		if projectKeyID > 0 {
			query = query.Where("project_key_id = ?", projectKeyID)
		}
		if err := query.Order("public_id ASC").Find(&batch).Error; err != nil {
			return nil, fmt.Errorf("%w: load input assets: %v", ErrMaaSUnavailable, err)
		}
		for _, a := range batch {
			byPublicID[a.PublicID] = a
		}
	}

	result := make([]Asset, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		asset, ok := byPublicID[id]
		if !ok || asset.DeletedAt > 0 {
			return nil, fmt.Errorf("%w: input asset %q not found", ErrNotFound, id)
		}
		if asset.DeliveryState != DeliveryStateReady {
			return nil, fmt.Errorf("%w: input asset %q is not ready (state=%s)", ErrInvalidInput, id, asset.DeliveryState)
		}
		if asset.ExpiresAt > 0 && asset.ExpiresAt <= nowUnix {
			return nil, fmt.Errorf("%w: input asset %q has expired", ErrInvalidInput, id)
		}
		result = append(result, asset)
	}
	return result, nil
}

func resolveAdmittedImageCount(inputCount int, body []byte, async bool) (int, error) {
	if inputCount < 1 || inputCount > MaxImageCount {
		return 0, fmt.Errorf("%w: image_count %d must be between 1 and %d", ErrInvalidInput, inputCount, MaxImageCount)
	}
	resolved := inputCount
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return resolved, nil
	}

	var bodyFields map[string]json.RawMessage
	if err := common.Unmarshal(trimmed, &bodyFields); err != nil {
		return 0, fmt.Errorf("%w: invalid JSON request body for image operation", ErrInvalidInput)
	}

	var (
		hasTopN bool
		topN    int
	)
	for topKey, rawVal := range bodyFields {
		switch {
		case strings.EqualFold(topKey, "n"):
			if isJSONNullOrEmpty(rawVal) {
				continue
			}
			parsedN, err := parseBoundedImageCountRaw("n", rawVal, !async)
			if err != nil {
				return 0, err
			}
			if hasTopN && parsedN != topN {
				return 0, fmt.Errorf("%w: conflicting image_count (%d) and n (%d)", ErrInvalidInput, topN, parsedN)
			}
			hasTopN = true
			topN = parsedN
			resolved = max(resolved, topN)
		case strings.EqualFold(topKey, "image_count"):
			if isJSONNullOrEmpty(rawVal) {
				continue
			}
			parsedCount, err := parseBoundedImageCountRaw("image_count", rawVal, !async)
			if err != nil {
				return 0, err
			}
			if hasTopN && parsedCount != topN {
				return 0, fmt.Errorf("%w: conflicting image_count (%d) and n (%d)", ErrInvalidInput, parsedCount, topN)
			}
			hasTopN = true
			topN = parsedCount
			resolved = max(resolved, parsedCount)
		}
	}
	for topKey, rawParams := range bodyFields {
		if !strings.EqualFold(topKey, "parameters") || isJSONNullOrEmpty(rawParams) {
			continue
		}
		trimmedParams := bytes.TrimSpace(rawParams)
		// Sync multipart form maps may carry parameters as a JSON-encoded string; unwrap if object.
		if !async && len(trimmedParams) > 0 && trimmedParams[0] == '"' {
			var paramsStr string
			if err := common.Unmarshal(trimmedParams, &paramsStr); err == nil {
				trimmedParams = bytes.TrimSpace([]byte(paramsStr))
			}
		}
		if len(trimmedParams) > 0 {
			if trimmedParams[0] != '{' {
				return 0, fmt.Errorf("%w: parameters must be a JSON object", ErrInvalidInput)
			}
			var paramsMap map[string]json.RawMessage
			if err := common.Unmarshal(trimmedParams, &paramsMap); err != nil {
				return 0, fmt.Errorf("%w: invalid parameters object", ErrInvalidInput)
			}
			var (
				hasParamCount bool
				paramCount    int
			)
			for key, rawVal := range paramsMap {
				if (!strings.EqualFold(key, "n") && !strings.EqualFold(key, "image_count")) || isJSONNullOrEmpty(rawVal) {
					continue
				}
				fieldName := "parameters.n"
				if strings.EqualFold(key, "image_count") {
					fieldName = "parameters.image_count"
				}
				parsedParam, err := parseBoundedImageCountRaw(fieldName, rawVal, false)
				if err != nil {
					return 0, err
				}
				if hasParamCount && parsedParam != paramCount {
					return 0, fmt.Errorf("%w: conflicting parameters.n and parameters.image_count (%d vs %d)", ErrInvalidInput, paramCount, parsedParam)
				}
				if async && hasTopN && parsedParam != topN {
					return 0, fmt.Errorf("%w: conflicting image count (%d) and %s (%d)", ErrInvalidInput, topN, fieldName, parsedParam)
				}
				hasParamCount = true
				paramCount = parsedParam
				resolved = max(resolved, parsedParam)
			}
		}
	}
	return resolved, nil
}

func isJSONNullOrEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func parseBoundedImageCountRaw(fieldName string, raw json.RawMessage, allowQuotedInt bool) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if allowQuotedInt && len(trimmed) >= 2 && trimmed[0] == '"' {
		var s string
		if err := common.Unmarshal(trimmed, &s); err != nil {
			return 0, fmt.Errorf("%w: %s must be an integer between 1 and %d", ErrInvalidInput, fieldName, MaxImageCount)
		}
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || v < 1 || v > MaxImageCount {
			return 0, fmt.Errorf("%w: %s must be an integer between 1 and %d", ErrInvalidInput, fieldName, MaxImageCount)
		}
		return v, nil
	}
	var num json.Number
	if err := common.Unmarshal(trimmed, &num); err != nil {
		return 0, fmt.Errorf("%w: %s must be an integer between 1 and %d", ErrInvalidInput, fieldName, MaxImageCount)
	}
	v, err := strconv.Atoi(strings.TrimSpace(num.String()))
	if err != nil || v < 1 || v > MaxImageCount {
		return 0, fmt.Errorf("%w: %s must be an integer between 1 and %d", ErrInvalidInput, fieldName, MaxImageCount)
	}
	return v, nil
}

func extractReservedImageCount(admissionSnapshot string) int {
	if strings.TrimSpace(admissionSnapshot) == "" {
		return 1
	}
	var snap struct {
		ReservedImageCount int `json:"reserved_image_count"`
	}
	if err := common.UnmarshalJsonStr(admissionSnapshot, &snap); err != nil {
		return 1
	}
	if snap.ReservedImageCount < 1 || snap.ReservedImageCount > MaxImageCount {
		return 1
	}
	return snap.ReservedImageCount
}

func computeJobPayloadHash(modelID, opName, scenario string, imageCount int, inputAssetIDs []string, body []byte) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(modelID))
	b.WriteByte('|')
	b.WriteString(opName)
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(scenario))
	b.WriteByte('|')
	fmt.Fprintf(&b, "%d", imageCount)
	for _, id := range inputAssetIDs {
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(id))
	}
	if len(body) > 0 {
		b.WriteByte('|')
		b.Write(body)
	}
	return SHA256Hex(b.String())
}

func (s *JobService) loadReplayedAdmission(
	ctx context.Context,
	db *gorm.DB,
	op *Operation,
	estimate OperationEstimate,
	fallbackBinding EndpointBinding,
) (*AdmittedLanguageOperation, error) {
	var res FundReservation
	if err := db.WithContext(ctx).Where("operation_id = ?", op.ID).First(&res).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: replayed operation %s reservation is still in progress; retry shortly", ErrConflict, op.PublicID)
		}
		return nil, fmt.Errorf("%w: load replayed reservation: %v", ErrMaaSUnavailable, err)
	}
	var attempt OperationAttempt
	if err := db.WithContext(ctx).Where("operation_id = ?", op.ID).Order("attempt_no ASC").First(&attempt).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: replayed operation %s attempt is still in progress; retry shortly", ErrConflict, op.PublicID)
		}
		return nil, fmt.Errorf("%w: load replayed attempt: %v", ErrMaaSUnavailable, err)
	}
	binding := fallbackBinding
	if attempt.BindingID > 0 {
		var loadedBinding EndpointBinding
		if err := db.WithContext(ctx).Where("id = ?", attempt.BindingID).First(&loadedBinding).Error; err == nil {
			binding = loadedBinding
		}
	}
	return &AdmittedLanguageOperation{
		Operation:   *op,
		Attempt:     attempt,
		Binding:     binding,
		Reservation: res,
		Estimate:    estimate,
		Replayed:    true,
	}, nil
}

func (s *JobService) compensateFailedAdmission(
	ctx context.Context,
	db *gorm.DB,
	op *Operation,
	errCode string,
	releaseBizKey string,
	releaseReason string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	nowUnix := s.currentTime().UTC().Unix()
	terminalStates := []string{ExecStateSucceeded, ExecStateFailed, ExecStateCancelled}
	if releaseBizKey != "" {
		if _, _, relErr := s.ledgerSvc.ReleaseReservation(cleanupCtx, ReleaseReservationInput{
			BusinessKey:    releaseBizKey,
			OrganizationID: op.OrganizationID,
			OperationID:    op.ID,
			Reason:         releaseReason,
		}); relErr != nil {
			_ = db.WithContext(cleanupCtx).Model(&Operation{}).
				Where("id = ? AND execution_state NOT IN ?", op.ID, terminalStates).
				Updates(map[string]any{
					"execution_state": ExecStateFailed,
					"funding_state":   FundingStateReconciliationRequired,
					"error_code":      errCode,
					"version":         gorm.Expr("version + 1"),
					"updated_at":      nowUnix,
				}).Error
			return fmt.Errorf("%w: failed to release reservation for operation %d: %v", ErrReconciliationRequired, op.ID, relErr)
		}
	}
	if err := db.WithContext(cleanupCtx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Operation{}).
			Where("id = ? AND execution_state NOT IN ?", op.ID, terminalStates).
			Updates(map[string]any{
				"execution_state": ExecStateFailed,
				"funding_state":   FundingStateReleased,
				"error_code":      errCode,
				"version":         gorm.Expr("version + 1"),
				"updated_at":      nowUnix,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		return tx.Where("operation_id = ?", op.ID).Delete(&IdempotencyKey{}).Error
	}); err != nil {
		return fmt.Errorf("%w: compensate failed admission for operation %d: %v", ErrMaaSUnavailable, op.ID, err)
	}
	return nil
}
