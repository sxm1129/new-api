package httpapi

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	defaultQoSWindowMinutes = 60
	minQoSWindowMinutes     = 5
	maxQoSWindowMinutes     = 1440
	defaultMarginWindowSec  = 24 * 60 * 60
	defaultAdminListLimit   = 50
	maxAdminListLimit       = 200
	adminLookupChunkSize    = 500
)

type billingHandler struct {
	db                    *gorm.DB
	ledgerSvc             *maas.LedgerService
	pricingSvc            *maas.PricingService
	opSvc                 *maas.OperationService
	jobSvc                *maas.JobService
	outboxSvc             *maas.OutboxService
	qosSvc                *maas.QoSService
	catalogSvc            *maas.CatalogService
	stripeCheckoutCreator StripeCheckoutCreator
}

func newBillingHandler(db *gorm.DB, stripeCheckoutCreator StripeCheckoutCreator) *billingHandler {
	return &billingHandler{
		db:                    db,
		ledgerSvc:             maas.NewLedgerService(db, nil),
		pricingSvc:            maas.NewPricingService(db, nil),
		opSvc:                 maas.NewOperationService(db),
		jobSvc:                maas.NewJobService(db, nil),
		outboxSvc:             maas.NewOutboxService(db),
		qosSvc:                maas.NewQoSService(db),
		catalogSvc:            maas.NewCatalogService(db),
		stripeCheckoutCreator: stripeCheckoutCreator,
	}
}

func canAccessOrgBilling(orgRole string) bool {
	return orgRole == maas.OrgRoleOwner || orgRole == maas.OrgRoleAdmin || orgRole == maas.OrgRoleBilling
}

func (h *billingHandler) resolveOrgForBilling(ctx context.Context, actorUserID int, orgPublicID string) (*maas.Organization, string, error) {
	if h.db == nil {
		return nil, "", maas.ErrMaaSUnavailable
	}
	orgPublicID = strings.TrimSpace(orgPublicID)
	if orgPublicID == "" {
		return nil, "", maas.ErrNotFound
	}

	ctxDB := h.db.WithContext(ctx)
	var org maas.Organization
	if err := ctxDB.Where("public_id = ?", orgPublicID).First(&org).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", maas.ErrNotFound
		}
		return nil, "", maas.ErrMaaSUnavailable
	}

	orgRole, err := maas.ResolveOrgRole(ctxDB, org.ID, actorUserID)
	if err != nil {
		return nil, "", err
	}
	if !canAccessOrgBilling(orgRole) {
		return nil, "", maas.ErrForbidden
	}
	return &org, orgRole, nil
}

func (h *billingHandler) resolveProjectForOperations(ctx context.Context, actorUserID int, orgPublicID, projectPublicID string) (*maas.Organization, *maas.Project, error) {
	if h.db == nil {
		return nil, nil, maas.ErrMaaSUnavailable
	}
	orgPublicID = strings.TrimSpace(orgPublicID)
	projectPublicID = strings.TrimSpace(projectPublicID)
	if orgPublicID == "" || projectPublicID == "" {
		return nil, nil, maas.ErrNotFound
	}

	ctxDB := h.db.WithContext(ctx)
	var org maas.Organization
	if err := ctxDB.Where("public_id = ?", orgPublicID).First(&org).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, maas.ErrNotFound
		}
		return nil, nil, maas.ErrMaaSUnavailable
	}

	var proj maas.Project
	if err := ctxDB.Where("public_id = ? AND organization_id = ?", projectPublicID, org.ID).First(&proj).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, maas.ErrNotFound
		}
		return nil, nil, maas.ErrMaaSUnavailable
	}

	orgRole, err := maas.ResolveOrgRole(ctxDB, org.ID, actorUserID)
	if err != nil {
		return nil, nil, err
	}
	projRole, err := maas.ResolveProjectRole(ctxDB, org.ID, proj.ID, actorUserID)
	if err != nil {
		return nil, nil, err
	}
	if !maas.CanViewProject(orgRole, projRole) {
		return nil, nil, maas.ErrNotFound
	}
	return &org, &proj, nil
}

func parseOptionalPositiveInt64Query(c *gin.Context, name string) (int64, error) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, maas.ErrInvalidInput
	}
	return v, nil
}

func parsePositiveInt64Param(c *gin.Context, name string) (int64, error) {
	raw := strings.TrimSpace(c.Param(name))
	if raw == "" {
		return 0, maas.ErrInvalidInput
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, maas.ErrInvalidInput
	}
	return v, nil
}

func decodeOptionalJSONBody(c *gin.Context, dst any) error {
	if c.Request == nil || c.Request.Body == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxJSONBodyBytes+1))
	if err != nil {
		return maas.ErrInvalidInput
	}
	if len(body) > maxJSONBodyBytes {
		return maas.ErrInvalidInput
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := common.Unmarshal(body, dst); err != nil {
		return maas.ErrInvalidInput
	}
	return nil
}

// --- Platform /maas/v1 Endpoints ---

// POST /maas/v1/estimates
func (h *billingHandler) estimateOperation(c *gin.Context) {
	principal := catalogPrincipalFromContext(c)
	if principal != nil {
		setPrivateNoStore(c)
	}
	var input maas.EstimateInput
	if err := decodeJSONBody(c, &input); err != nil {
		writeError(c, err)
		return
	}
	modelID := strings.TrimSpace(input.ModelPublicID)
	if modelID == "" {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	reqRevID := strings.TrimSpace(input.RevisionPublicID)
	if principal == nil && (input.UsePreview || reqRevID != "") {
		writeError(c, maas.ErrForbidden)
		return
	}

	detail, err := h.catalogSvc.GetCatalogModelDetail(c.Request.Context(), modelID, principal)
	if err != nil {
		writeError(c, err)
		return
	}
	if principal != nil {
		if input.UsePreview && detail.PreviewRevision == "" {
			writeError(c, maas.ErrForbidden)
			return
		}
		if reqRevID != "" && reqRevID != detail.ActiveRevisionID && (detail.PreviewRevision == "" || reqRevID != detail.PreviewRevision) {
			writeError(c, maas.ErrForbidden)
			return
		}
		input.AllowUnpublished = input.UsePreview || reqRevID != ""
	}

	input.ModelPublicID = detail.ModelID
	estimate, err := h.pricingSvc.EstimateOperation(c.Request.Context(), input)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, estimate)
}

// GET /maas/v1/operations/:operation
func (h *billingHandler) getOperation(c *gin.Context) {
	setPrivateNoStore(c)
	principal := catalogPrincipalFromContext(c)
	if principal == nil || principal.OrganizationID <= 0 || principal.ProjectID <= 0 {
		writeErrorWithStatus(c, http.StatusUnauthorized, "unauthorized", "project-scoped credential required")
		return
	}
	detail, err := h.opSvc.GetOperationByPublicID(c.Request.Context(), principal.OrganizationID, principal.ProjectID, c.Param("operation"))
	if err != nil {
		writeError(c, err)
		return
	}
	if principal.IsProjectKey() && detail.Operation.ProjectKeyID != principal.ProjectKeyID {
		writeError(c, maas.ErrNotFound)
		return
	}
	writeSuccess(c, http.StatusOK, detail)
}

// GET /maas/v1/catalog/models/:id/qos
func (h *billingHandler) getModelQoS(c *gin.Context) {
	principal := catalogPrincipalFromContext(c)
	if principal != nil {
		setPrivateNoStore(c)
	}

	windowMinutes := defaultQoSWindowMinutes
	if rawWindow := strings.TrimSpace(c.Query("window_minutes")); rawWindow != "" {
		v, err := strconv.Atoi(rawWindow)
		if err != nil || v < minQoSWindowMinutes || v > maxQoSWindowMinutes {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		windowMinutes = v
	}

	detail, err := h.catalogSvc.GetCatalogModelDetail(c.Request.Context(), c.Param("id"), principal)
	if err != nil {
		writeError(c, err)
		return
	}
	mdl, err := h.catalogSvc.GetCatalogModel(c.Request.Context(), detail.ModelID)
	if err != nil {
		writeError(c, err)
		return
	}

	telemetry, err := h.qosSvc.GetModelQoS(c.Request.Context(), mdl.ID, time.Duration(windowMinutes)*time.Minute)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, telemetry)
}

// --- Tenant Console /api/maas/v1 Billing & Operations Endpoints ---

type updateBillingAccountRequest struct {
	LowBalanceThresholdQuota int64 `json:"low_balance_threshold_quota"`
	ExpectedVersion          int64 `json:"expected_version"`
}

type createDepositRequest struct {
	BusinessKey     string `json:"business_key"`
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

// GET /api/maas/v1/organizations/:org/billing/account
func (h *billingHandler) getOrgBillingAccount(c *gin.Context) {
	org, _, err := h.resolveOrgForBilling(c.Request.Context(), actorUserIDFromContext(c), c.Param("org"))
	if err != nil {
		writeError(c, err)
		return
	}
	summary, err := h.ledgerSvc.GetAccountSummary(c.Request.Context(), org.ID)
	if errors.Is(err, maas.ErrNotFound) {
		if _, ensureErr := h.ledgerSvc.EnsureAccount(c.Request.Context(), org.ID); ensureErr != nil {
			writeError(c, ensureErr)
			return
		}
		summary, err = h.ledgerSvc.GetAccountSummary(c.Request.Context(), org.ID)
	}
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, summary)
}

// PATCH /api/maas/v1/organizations/:org/billing/account
func (h *billingHandler) updateOrgBillingAccount(c *gin.Context) {
	org, _, err := h.resolveOrgForBilling(c.Request.Context(), actorUserIDFromContext(c), c.Param("org"))
	if err != nil {
		writeError(c, err)
		return
	}
	if org.Status != maas.StatusActive {
		writeError(c, maas.ErrForbidden)
		return
	}
	var req updateBillingAccountRequest
	if err := decodeJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	acct, err := h.ledgerSvc.UpdateLowBalanceThreshold(c.Request.Context(), org.ID, req.LowBalanceThresholdQuota, req.ExpectedVersion)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, acct)
}

// POST /api/maas/v1/admin/organizations/:org/billing/deposits
func (h *billingHandler) createOrgDeposit(c *gin.Context) {
	if h.db == nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	orgPublicID := strings.TrimSpace(c.Param("org"))
	if orgPublicID == "" {
		writeError(c, maas.ErrNotFound)
		return
	}
	var org maas.Organization
	if err := h.db.WithContext(c.Request.Context()).Where("public_id = ?", orgPublicID).First(&org).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(c, maas.ErrNotFound)
			return
		}
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	if org.Status != maas.StatusActive {
		writeError(c, maas.ErrForbidden)
		return
	}
	var req createDepositRequest
	if err := decodeJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	if strings.TrimSpace(req.BusinessKey) == "" || req.AmountQuota <= 0 || req.AmountQuota > int64(common.MaxWalletQuota) {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if rawCurrency := strings.TrimSpace(req.Currency); rawCurrency != "" {
		reqCurrency := strings.ToUpper(rawCurrency)
		if len(reqCurrency) > 12 {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		expectedCurrency := "USD"
		var acct maas.BillingAccount
		err := h.db.WithContext(c.Request.Context()).Where("organization_id = ?", org.ID).First(&acct).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		if err == nil && strings.TrimSpace(acct.Currency) != "" {
			expectedCurrency = strings.ToUpper(strings.TrimSpace(acct.Currency))
		}
		if reqCurrency != expectedCurrency {
			writeError(c, maas.ErrInvalidInput)
			return
		}
	}
	proofCtx, err := common.Marshal(service.MaaSBillingDepositContext{
		OrganizationID: org.PublicID,
		AmountQuota:    req.AmountQuota,
	})
	if err != nil {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if middleware.RequireSecurityProof(c, service.VerificationOperation{
		Scope:   service.VerificationScopeMaaSBillingDeposit,
		Context: proofCtx,
	}) == nil {
		return
	}
	op, err := h.ledgerSvc.Deposit(c.Request.Context(), maas.DepositInput{
		BusinessKey:     req.BusinessKey,
		OrganizationID:  org.ID,
		AmountQuota:     req.AmountQuota,
		Currency:        req.Currency,
		SourceAmount:    req.SourceAmount,
		ChargeRef:       req.ChargeRef,
		Metadata:        req.Metadata,
		Provider:        req.Provider,
		ProviderEventID: req.ProviderEventID,
		ProviderOrderID: req.ProviderOrderID,
		EventType:       req.EventType,
		Payload:         req.Payload,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusCreated, op)
}

// GET /api/maas/v1/organizations/:org/billing/ledger
func (h *billingHandler) listOrgBillingLedger(c *gin.Context) {
	org, _, err := h.resolveOrgForBilling(c.Request.Context(), actorUserIDFromContext(c), c.Param("org"))
	if err != nil {
		writeError(c, err)
		return
	}
	pageReq, err := parsePageQuery(c)
	if err != nil {
		writeError(c, err)
		return
	}
	page, size, _ := maas.NormalizePage(pageReq)
	items, total, err := h.ledgerSvc.ListLedgerEntries(c.Request.Context(), org.ID, pageReq)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, PageResponse[maas.LedgerEntry]{
		Items: items,
		Total: total,
		Page:  page,
		Size:  size,
	})
}

// GET /api/maas/v1/organizations/:org/billing/operations
func (h *billingHandler) listOrgBillingOperations(c *gin.Context) {
	org, _, err := h.resolveOrgForBilling(c.Request.Context(), actorUserIDFromContext(c), c.Param("org"))
	if err != nil {
		writeError(c, err)
		return
	}
	pageReq, err := parsePageQuery(c)
	if err != nil {
		writeError(c, err)
		return
	}
	page, size, _ := maas.NormalizePage(pageReq)
	items, total, err := h.ledgerSvc.ListBillingOperations(c.Request.Context(), org.ID, pageReq)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, PageResponse[maas.BillingOperation]{
		Items: items,
		Total: total,
		Page:  page,
		Size:  size,
	})
}

// GET /api/maas/v1/organizations/:org/projects/:project/operations
func (h *billingHandler) listProjectOperations(c *gin.Context) {
	org, proj, err := h.resolveProjectForOperations(c.Request.Context(), actorUserIDFromContext(c), c.Param("org"), c.Param("project"))
	if err != nil {
		writeError(c, err)
		return
	}
	pageReq, err := parsePageQuery(c)
	if err != nil {
		writeError(c, err)
		return
	}
	catalogModelID, err := parseOptionalPositiveInt64Query(c, "catalog_model_id")
	if err != nil {
		writeError(c, err)
		return
	}
	page, size, _ := maas.NormalizePage(pageReq)
	items, total, err := h.opSvc.ListProjectOperations(c.Request.Context(), maas.ListOperationsInput{
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		CatalogModelID: catalogModelID,
		ExecutionState: strings.TrimSpace(c.Query("execution_state")),
		FundingState:   strings.TrimSpace(c.Query("funding_state")),
		Page:           page,
		PageSize:       size,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, PageResponse[maas.ProjectOperationItem]{
		Items: items,
		Total: total,
		Page:  page,
		Size:  size,
	})
}

// --- Admin Console /api/maas/v1/admin Pricing, Watchdogs & Recovery Endpoints ---

type publishPriceRevisionRequest struct {
	ExpectedVersion int64 `json:"expected_version"`
}

type antiInversionCheckRequest struct {
	SalePriceRevisionID string `json:"sale_price_revision_id"`
	CostPriceRevisionID string `json:"cost_price_revision_id"`
	BindingPublicID     string `json:"binding_id,omitempty"`
	SubsidyApproved     *bool  `json:"subsidy_approved,omitempty"`
}

type reconcileBillingRequest struct {
	AccountID int64 `json:"account_id,omitempty"`
}

type reconcileOutcomeUnknownRequest struct {
	Decision              string   `json:"decision"`
	EvidenceNote          string   `json:"evidence_note,omitempty"`
	ActualDurationSeconds int      `json:"actual_duration_seconds,omitempty"`
	ActualImageCount      int      `json:"actual_image_count,omitempty"`
	ActualCharacters      int64    `json:"actual_characters,omitempty"`
	OutputURLs            []string `json:"output_urls,omitempty"`
}

// GET /api/maas/v1/admin/price-revisions
func (h *billingHandler) listPriceRevisions(c *gin.Context) {
	pageReq, err := parsePageQuery(c)
	if err != nil {
		writeError(c, err)
		return
	}
	targetID, err := parseOptionalPositiveInt64Query(c, "target_id")
	if err != nil {
		writeError(c, err)
		return
	}
	page, size, _ := maas.NormalizePage(pageReq)
	items, total, err := h.pricingSvc.ListPriceRevisions(c.Request.Context(), maas.ListPriceRevisionsInput{
		Kind:       strings.TrimSpace(c.Query("kind")),
		TargetType: strings.TrimSpace(c.Query("target_type")),
		TargetID:   targetID,
		Status:     strings.TrimSpace(c.Query("status")),
		Page:       page,
		PageSize:   size,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, PageResponse[maas.PriceRevision]{
		Items: items,
		Total: total,
		Page:  page,
		Size:  size,
	})
}

// POST /api/maas/v1/admin/price-revisions
func (h *billingHandler) createPriceRevision(c *gin.Context) {
	var input maas.CreatePriceRevisionInput
	if err := decodeJSONBody(c, &input); err != nil {
		writeError(c, err)
		return
	}
	rev, err := h.pricingSvc.CreatePriceRevision(c.Request.Context(), input)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusCreated, rev)
}

// POST /api/maas/v1/admin/price-revisions/:price_rev/publish
func (h *billingHandler) publishPriceRevision(c *gin.Context) {
	priceRevPublicID := strings.TrimSpace(c.Param("price_rev"))
	if priceRevPublicID == "" {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	var req publishPriceRevisionRequest
	if err := decodeJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	if req.ExpectedVersion <= 0 {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	existing, err := h.pricingSvc.GetPriceRevisionByPublicID(c.Request.Context(), priceRevPublicID)
	if err != nil {
		writeError(c, err)
		return
	}
	if existing.Version != req.ExpectedVersion {
		writeError(c, maas.ErrVersionConflict)
		return
	}
	if existing.Status != maas.PriceStatusDraft {
		writeError(c, maas.ErrConflict)
		return
	}
	proofCtx, err := common.Marshal(service.MaaSBillingPricePublishContext{
		PriceRevisionID: existing.PublicID,
	})
	if err != nil {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if middleware.RequireSecurityProof(c, service.VerificationOperation{
		Scope:   service.VerificationScopeMaaSBillingPricePublish,
		Context: proofCtx,
	}) == nil {
		return
	}
	rev, err := h.pricingSvc.PublishPriceRevision(c.Request.Context(), existing.PublicID, req.ExpectedVersion)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, rev)
}

// POST /api/maas/v1/admin/price-revisions/anti-inversion-check
func (h *billingHandler) checkAntiInversion(c *gin.Context) {
	var req antiInversionCheckRequest
	if err := decodeJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}

	saleRev, err := h.pricingSvc.GetPriceRevisionByPublicID(c.Request.Context(), req.SalePriceRevisionID)
	if err != nil {
		writeError(c, err)
		return
	}
	costRev, err := h.pricingSvc.GetPriceRevisionByPublicID(c.Request.Context(), req.CostPriceRevisionID)
	if err != nil {
		writeError(c, err)
		return
	}

	var binding *maas.EndpointBinding
	if bindingPubID := strings.TrimSpace(req.BindingPublicID); bindingPubID != "" {
		if h.db == nil {
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		var b maas.EndpointBinding
		if err := h.db.WithContext(c.Request.Context()).Where("public_id = ?", bindingPubID).First(&b).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				writeError(c, maas.ErrNotFound)
				return
			}
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		binding = &b
	} else if req.SubsidyApproved != nil && *req.SubsidyApproved {
		binding = &maas.EndpointBinding{SubsidyApproved: 1}
	}

	report, err := h.pricingSvc.ValidateAntiInversion(c.Request.Context(), saleRev, costRev, binding)
	if err != nil && !errors.Is(err, maas.ErrPriceInversion) {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, report)
}

// GET /api/maas/v1/admin/billing/margin-summary
func (h *billingHandler) getMarginSummary(c *gin.Context) {
	now := time.Now().Unix()
	toUnix := now
	fromUnix := now - defaultMarginWindowSec

	if rawFrom := strings.TrimSpace(c.Query("from_unix")); rawFrom != "" {
		v, err := strconv.ParseInt(rawFrom, 10, 64)
		if err != nil || v < 0 {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		fromUnix = v
	}
	if rawTo := strings.TrimSpace(c.Query("to_unix")); rawTo != "" {
		v, err := strconv.ParseInt(rawTo, 10, 64)
		if err != nil || v <= 0 {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		toUnix = v
	}

	report, err := h.pricingSvc.GenerateMarginSummary(c.Request.Context(), fromUnix, toUnix)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, report)
}

// POST /api/maas/v1/admin/billing/reconcile
func (h *billingHandler) reconcileBilling(c *gin.Context) {
	var req reconcileBillingRequest
	if err := decodeOptionalJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	if req.AccountID < 0 {
		writeError(c, maas.ErrInvalidInput)
		return
	}

	if req.AccountID > 0 {
		res, err := h.ledgerSvc.ReconcileAccount(c.Request.Context(), req.AccountID)
		if err != nil {
			writeError(c, err)
			return
		}
		writeSuccess(c, http.StatusOK, map[string]any{
			"results": []maas.ReconciliationResult{*res},
		})
		return
	}

	results, err := h.ledgerSvc.RunReconciliationWatchdog(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, map[string]any{
		"results": results,
	})
}

// GET /api/maas/v1/admin/billing/stuck-payments
func (h *billingHandler) listStuckPayments(c *gin.Context) {
	var olderThan time.Duration
	if rawSec := strings.TrimSpace(c.Query("older_than_seconds")); rawSec != "" {
		v, err := strconv.ParseInt(rawSec, 10, 64)
		if err != nil || v <= 0 {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		olderThan = time.Duration(v) * time.Second
	}

	var limit int
	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v <= 0 {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		limit = v
	}

	events, err := h.outboxSvc.FindStuckPaymentEvents(c.Request.Context(), olderThan, limit)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, map[string]any{
		"items": events,
		"total": int64(len(events)),
	})
}

type adminDeadLetterOutboxItem struct {
	ID          int64  `json:"id"`
	EventType   string `json:"event_type"`
	AggregateID int64  `json:"aggregate_id"`
	Attempts    int    `json:"attempts"`
	LastError   string `json:"last_error"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

type adminOutcomeUnknownOperationItem struct {
	PublicID             string `json:"public_id"`
	OrganizationPublicID string `json:"organization_public_id"`
	ProjectPublicID      string `json:"project_public_id"`
	Operation            string `json:"operation"`
	ModelID              string `json:"model_id"`
	MaxChargeQuota       int64  `json:"max_charge_quota"`
	ExecutionState       string `json:"execution_state"`
	FundingState         string `json:"funding_state"`
	CreatedAt            int64  `json:"created_at"`
	UpdatedAt            int64  `json:"updated_at"`
}

func parseAdminListLimit(c *gin.Context) (int, error) {
	raw := strings.TrimSpace(c.Query("limit"))
	if raw == "" {
		return defaultAdminListLimit, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, maas.ErrInvalidInput
	}
	return min(v, maxAdminListLimit), nil
}

// GET /api/maas/v1/admin/outbox/dead-letter
func (h *billingHandler) listDeadLetterOutbox(c *gin.Context) {
	if h.db == nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	limit, err := parseAdminListLimit(c)
	if err != nil {
		writeError(c, err)
		return
	}

	ctxDB := h.db.WithContext(c.Request.Context())
	query := ctxDB.Model(&maas.OutboxEvent{}).Where("state = ?", maas.OutboxStateDeadLetter)
	if eventType := strings.TrimSpace(c.Query("event_type")); eventType != "" {
		query = query.Where("event_type = ?", eventType)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	var events []maas.OutboxEvent
	if err := query.Order("updated_at DESC, id DESC").Limit(limit).Find(&events).Error; err != nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	items := make([]adminDeadLetterOutboxItem, 0, len(events))
	for _, evt := range events {
		items = append(items, adminDeadLetterOutboxItem{
			ID:          evt.ID,
			EventType:   evt.EventType,
			AggregateID: evt.AggregateID,
			Attempts:    evt.Attempts,
			LastError:   evt.LastError,
			CreatedAt:   evt.CreatedAt,
			UpdatedAt:   evt.UpdatedAt,
		})
	}
	writeSuccess(c, http.StatusOK, map[string]any{
		"items": items,
		"total": total,
	})
}

// GET /api/maas/v1/admin/operations/outcome-unknown
func (h *billingHandler) listOutcomeUnknownOperations(c *gin.Context) {
	if h.db == nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	limit, err := parseAdminListLimit(c)
	if err != nil {
		writeError(c, err)
		return
	}

	ctxDB := h.db.WithContext(c.Request.Context())
	query := ctxDB.Model(&maas.Operation{}).Where("execution_state = ?", maas.ExecStateOutcomeUnknown)
	if orgPubID := strings.TrimSpace(c.Query("organization_id")); orgPubID != "" {
		var org maas.Organization
		if err := ctxDB.Where("public_id = ?", orgPubID).First(&org).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				writeSuccess(c, http.StatusOK, map[string]any{
					"items": []adminOutcomeUnknownOperationItem{},
					"total": int64(0),
				})
				return
			}
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		query = query.Where("organization_id = ?", org.ID)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	var ops []maas.Operation
	if err := query.Order("updated_at DESC, id DESC").Limit(limit).Find(&ops).Error; err != nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	orgIDs := make([]int64, 0, len(ops))
	projIDs := make([]int64, 0, len(ops))
	for _, op := range ops {
		if op.OrganizationID > 0 {
			orgIDs = append(orgIDs, op.OrganizationID)
		}
		if op.ProjectID > 0 {
			projIDs = append(projIDs, op.ProjectID)
		}
	}
	slices.Sort(orgIDs)
	orgIDs = slices.Compact(orgIDs)
	slices.Sort(projIDs)
	projIDs = slices.Compact(projIDs)

	orgPubByID := make(map[int64]string, len(orgIDs))
	for chunk := range slices.Chunk(orgIDs, adminLookupChunkSize) {
		var orgs []maas.Organization
		if err := ctxDB.Select("id, public_id").Where("id IN ?", chunk).Find(&orgs).Error; err != nil {
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		for _, org := range orgs {
			orgPubByID[org.ID] = org.PublicID
		}
	}

	projPubByID := make(map[int64]string, len(projIDs))
	for chunk := range slices.Chunk(projIDs, adminLookupChunkSize) {
		var projs []maas.Project
		if err := ctxDB.Select("id, public_id").Where("id IN ?", chunk).Find(&projs).Error; err != nil {
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		for _, proj := range projs {
			projPubByID[proj.ID] = proj.PublicID
		}
	}

	items := make([]adminOutcomeUnknownOperationItem, 0, len(ops))
	for _, op := range ops {
		items = append(items, adminOutcomeUnknownOperationItem{
			PublicID:             op.PublicID,
			OrganizationPublicID: orgPubByID[op.OrganizationID],
			ProjectPublicID:      projPubByID[op.ProjectID],
			Operation:            op.OperationType,
			ModelID:              op.RequestedModel,
			MaxChargeQuota:       op.MaxChargeQuota,
			ExecutionState:       op.ExecutionState,
			FundingState:         op.FundingState,
			CreatedAt:            op.CreatedAt,
			UpdatedAt:            op.UpdatedAt,
		})
	}
	writeSuccess(c, http.StatusOK, map[string]any{
		"items": items,
		"total": total,
	})
}

// POST /api/maas/v1/admin/outbox/:event_id/replay
func (h *billingHandler) replayOutboxEvent(c *gin.Context) {
	eventID, err := parsePositiveInt64Param(c, "event_id")
	if err != nil {
		writeError(c, err)
		return
	}
	evt, err := h.outboxSvc.ReplayDeadLetterEvent(c.Request.Context(), eventID)
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, evt)
}

// POST /api/maas/v1/admin/operations/:operation/reconcile-unknown
func (h *billingHandler) reconcileOutcomeUnknownOperation(c *gin.Context) {
	if h.db == nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	opPublicID := strings.TrimSpace(c.Param("operation"))
	if opPublicID == "" {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	var req reconcileOutcomeUnknownRequest
	if err := decodeJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	decision := strings.TrimSpace(req.Decision)
	if decision != maas.ReconcileDecisionConfirmFailedRelease && decision != maas.ReconcileDecisionConfirmSucceededSettle {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if req.ActualDurationSeconds < 0 || req.ActualImageCount < 0 || req.ActualCharacters < 0 {
		writeError(c, maas.ErrInvalidInput)
		return
	}

	// Pre-check target existence, state, and modality bounds BEFORE consuming one-time Step-Up MFA proof.
	var op maas.Operation
	if err := h.db.WithContext(c.Request.Context()).Where("public_id = ?", opPublicID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(c, maas.ErrNotFound)
			return
		}
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	if op.ExecutionState != maas.ExecStateOutcomeUnknown {
		writeError(c, maas.ErrConflict)
		return
	}
	if decision == maas.ReconcileDecisionConfirmSucceededSettle {
		switch {
		case strings.HasPrefix(op.OperationType, "video."):
			if req.ActualDurationSeconds > maas.MaxVideoDurationSeconds {
				writeError(c, maas.ErrInvalidInput)
				return
			}
		case op.OperationType == maas.OperationAudioTranscribe:
			if int64(req.ActualDurationSeconds) > maas.MaxASRAudioDurationSeconds {
				writeError(c, maas.ErrInvalidInput)
				return
			}
		case op.OperationType == maas.OperationAudioSynthesize || op.OperationType == "audio.speech":
			if req.ActualCharacters > maas.MaxTTSInputCharacters {
				writeError(c, maas.ErrInvalidInput)
				return
			}
		case strings.HasPrefix(op.OperationType, "image."):
			if req.ActualImageCount > maas.MaxImageCount {
				writeError(c, maas.ErrInvalidInput)
				return
			}
		default:
			writeError(c, maas.ErrConflict)
			return
		}
	}

	proofCtx, err := common.Marshal(service.MaaSBillingOperationReconcileContext{
		OperationID: op.PublicID,
		Decision:    decision,
	})
	if err != nil {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if middleware.RequireSecurityProof(c, service.VerificationOperation{
		Scope:   service.VerificationScopeMaaSBillingOperationReconcile,
		Context: proofCtx,
	}) == nil {
		return
	}

	job, err := h.jobSvc.ReconcileOutcomeUnknownJob(c.Request.Context(), maas.ReconcileOutcomeUnknownInput{
		OperationPublicID:     op.PublicID,
		Decision:              decision,
		EvidenceNote:          strings.TrimSpace(req.EvidenceNote),
		ActualDurationSeconds: req.ActualDurationSeconds,
		ActualImageCount:      req.ActualImageCount,
		ActualCharacters:      req.ActualCharacters,
		OutputURLs:            req.OutputURLs,
		ActorUserID:           int64(actorUserIDFromContext(c)),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	maas.InvalidateJobStatusCache(c.Request.Context(), op.OrganizationID, op.ProjectID, op.PublicID)
	writeSuccess(c, http.StatusOK, job)
}

// AdminOrganizationItem is a lightweight organization + balance summary for admin pickers.
type AdminOrganizationItem struct {
	PublicID       string `json:"public_id"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	Currency       string `json:"currency"`
	AvailableQuota int64  `json:"available_quota"`
}

type createStripeCheckoutRequest struct {
	AmountUSD  float64 `json:"amount_usd"`
	SuccessURL string  `json:"success_url,omitempty"`
	CancelURL  string  `json:"cancel_url,omitempty"`
}

// GET /api/maas/v1/admin/organizations
func (h *billingHandler) listAdminOrganizations(c *gin.Context) {
	if h.db == nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}
	pageReq, err := parsePageQuery(c)
	if err != nil {
		writeError(c, err)
		return
	}
	if strings.TrimSpace(c.Query("size")) == "" {
		pageReq.Size = 50
	}
	page, size, offset := maas.NormalizePage(pageReq)

	ctxDB := h.db.WithContext(c.Request.Context())
	query := ctxDB.Model(&maas.Organization{})
	if q := strings.TrimSpace(c.Query("q")); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		query = query.Where("LOWER(name) LIKE ? OR LOWER(public_id) LIKE ?", like, like)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	var orgs []maas.Organization
	if err := query.Order("id DESC").Offset(offset).Limit(size).Find(&orgs).Error; err != nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	acctByOrg := make(map[int64]maas.BillingAccount, len(orgs))
	if len(orgs) > 0 {
		orgIDs := make([]int64, 0, len(orgs))
		for _, org := range orgs {
			orgIDs = append(orgIDs, org.ID)
		}
		var accts []maas.BillingAccount
		if err := ctxDB.Where("organization_id IN ?", orgIDs).Find(&accts).Error; err != nil {
			writeError(c, maas.ErrMaaSUnavailable)
			return
		}
		for _, acct := range accts {
			acctByOrg[acct.OrganizationID] = acct
		}
	}

	items := make([]AdminOrganizationItem, 0, len(orgs))
	for _, org := range orgs {
		currency := "USD"
		var availableQuota int64
		if acct, ok := acctByOrg[org.ID]; ok {
			if strings.TrimSpace(acct.Currency) != "" {
				currency = acct.Currency
			}
			availableQuota = acct.AvailableQuota
		}
		items = append(items, AdminOrganizationItem{
			PublicID:       org.PublicID,
			Name:           org.Name,
			Status:         org.Status,
			Currency:       currency,
			AvailableQuota: availableQuota,
		})
	}

	writeSuccess(c, http.StatusOK, PageResponse[AdminOrganizationItem]{
		Items: items,
		Total: total,
		Page:  page,
		Size:  size,
	})
}

// POST /api/maas/v1/organizations/:org/billing/stripe-checkout
func (h *billingHandler) createOrgStripeCheckout(c *gin.Context) {
	org, orgRole, err := h.resolveOrgForBilling(c.Request.Context(), actorUserIDFromContext(c), c.Param("org"))
	if err != nil {
		writeError(c, err)
		return
	}
	if orgRole != maas.OrgRoleOwner && orgRole != maas.OrgRoleAdmin {
		writeError(c, maas.ErrForbidden)
		return
	}
	if org.Status != maas.StatusActive {
		writeError(c, maas.ErrForbidden)
		return
	}

	var req createStripeCheckoutRequest
	if err := decodeJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	if math.IsNaN(req.AmountUSD) || math.IsInf(req.AmountUSD, 0) || req.AmountUSD <= 0 {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if h.stripeCheckoutCreator == nil {
		writeError(c, maas.ErrMaaSUnavailable)
		return
	}

	res, err := h.stripeCheckoutCreator(c.Request.Context(), StripeCheckoutInput{
		OrganizationPublicID: org.PublicID,
		OrganizationName:     org.Name,
		ActorUserID:          actorUserIDFromContext(c),
		AmountUSD:            req.AmountUSD,
		SuccessURL:           strings.TrimSpace(req.SuccessURL),
		CancelURL:            strings.TrimSpace(req.CancelURL),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, res)
}
