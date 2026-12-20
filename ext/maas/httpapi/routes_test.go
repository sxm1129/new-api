package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type testEnv struct {
	db     *gorm.DB
	engine *gin.Engine
	ready  *atomic.Bool
}

type testEnvelope struct {
	Success   bool            `json:"success"`
	Message   string          `json:"message"`
	Code      string          `json:"code"`
	RequestID string          `json:"request_id"`
	Data      json.RawMessage `json:"data"`
}

func setupHTTPAPITest(t *testing.T, opts ...ControlRouteOptions) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	t.Setenv("MAAS_ASSET_STORAGE_DIR", t.TempDir())

	prevDB := model.DB
	prevLogDB := model.LOG_DB
	prevType := common.MainDatabaseType()
	prevRedis := common.RedisEnabled
	prevSecret := common.SessionSecret
	prevPwdLogin := common.PasswordLoginEnabled

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&model.User{},
		&model.UserSession{},
		&model.UserAccessToken{},
		&model.AuthFlow{},
		&model.TwoFA{},
		&model.PasskeyCredential{},
		&model.AuditLog{},
		&model.Option{},
	))
	require.NoError(t, maas.MigrateMaaS(db))

	model.DB = db
	model.LOG_DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.SessionSecret = "maas-httpapi-test-secret"
	common.PasswordLoginEnabled = true
	require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))

	t.Cleanup(func() {
		model.DB = prevDB
		model.LOG_DB = prevLogDB
		common.SetMainDatabaseType(prevType)
		common.RedisEnabled = prevRedis
		common.SessionSecret = prevSecret
		common.PasswordLoginEnabled = prevPwdLogin
	})

	ready := &atomic.Bool{}
	ready.Store(true)

	engine := gin.New()
	engine.Use(middleware.RequestId())
	apiGroup := engine.Group("/api")
	RegisterMaaSControlRoutes(apiGroup, db, ready.Load, opts...)
	RegisterMaaSPublicRoutes(engine, db, ready.Load)
	// Simulate host SPA fallback mounted after MaaS routes.
	engine.NoRoute(func(c *gin.Context) {
		c.String(http.StatusOK, "<html>spa</html>")
	})

	return &testEnv{
		db:     db,
		engine: engine,
		ready:  ready,
	}
}

func (e *testEnv) createUserAndSession(t *testing.T, username string, role int) (*model.User, string, service.AuthIdentity) {
	t.Helper()
	user := &model.User{
		Username:    username,
		Password:    "hashed-password-placeholder",
		Role:        role,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AuthVersion: 1,
		AffCode:     "aff-" + username,
	}
	require.NoError(t, e.db.Create(user).Error)
	bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "maas-test")
	require.NoError(t, err)
	identity, internal, err := service.ParseDashboardAccessToken(bundle.AccessToken)
	require.NoError(t, err)
	require.True(t, internal)
	return user, bundle.AccessToken, identity
}

func (e *testEnv) createScopedPAT(t *testing.T, userID int, name string, scopes []string) string {
	t.Helper()
	suffix, err := common.GenerateRandomCharsKey(43)
	require.NoError(t, err)
	raw := model.AccessTokenPrefix + suffix
	token := model.UserAccessToken{
		Name:      name,
		TokenHash: model.AccessTokenFingerprint(raw),
		TokenHint: model.AccessTokenHint(raw),
	}
	require.NoError(t, token.SetScopes(scopes))
	require.NoError(t, model.CreateUserAccessToken(userID, &token, service.AccessTokenMaxPerUser))
	return raw
}

func issueProof(t *testing.T, identity service.AuthIdentity, scope string, ctxPayload any) string {
	t.Helper()
	rawCtx, err := common.Marshal(ctxPayload)
	require.NoError(t, err)
	binding, err := service.BindVerificationOperation(service.VerificationOperation{
		Scope:   scope,
		Context: rawCtx,
	})
	require.NoError(t, err)
	proof, err := service.CompleteSecurityVerification(identity, binding, service.VerificationMethodPassword)
	require.NoError(t, err)
	return proof.ProofToken
}

func (e *testEnv) doJSON(t *testing.T, method, path, bearer string, headers map[string]string, body any) (*httptest.ResponseRecorder, testEnvelope) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		raw, err := common.Marshal(body)
		require.NoError(t, err)
		buf.Write(raw)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	var env testEnvelope
	if len(rec.Body.Bytes()) > 0 {
		_ = common.Unmarshal(rec.Body.Bytes(), &env)
	}
	return rec, env
}

func (e *testEnv) doRawJSON(t *testing.T, method, path, bearer string, headers map[string]string, rawBody string) (*httptest.ResponseRecorder, testEnvelope) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	var env testEnvelope
	if len(rec.Body.Bytes()) > 0 {
		_ = common.Unmarshal(rec.Body.Bytes(), &env)
	}
	return rec, env
}

func buildTestWAVBytes(pcmBytes int) []byte {
	buf := make([]byte, 44+pcmBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+pcmBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], 16000)
	binary.LittleEndian.PutUint32(buf[28:32], 32000)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(pcmBytes))
	return buf
}

func TestMaaSControlPlaneAndCatalogEndToEnd(t *testing.T) {
	env := setupHTTPAPITest(t)

	rootUser, rootToken, rootIdentity := env.createUserAndSession(t, "root-admin", common.RoleRootUser)
	ownerUser, ownerToken, ownerIdentity := env.createUserAndSession(t, "tenant-owner", common.RoleCommonUser)
	memberUser, memberToken, _ := env.createUserAndSession(t, "tenant-member", common.RoleCommonUser)
	outsiderUser, outsiderToken, _ := env.createUserAndSession(t, "tenant-outsider", common.RoleCommonUser)
	_ = rootUser
	_ = outsiderUser

	// 1. Admin A01–A07 (permission check + full catalog authoring lifecycle)
	rec, envResp := env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/model-products", ownerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)
	assert.Contains(t, rec.Header().Get("Cache-Control"), "no-store")

	// A01: Create, List, Update product
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-products", rootToken, nil, map[string]any{
		"product_key":   "acme-chat",
		"name":          "Acme Chat",
		"developer_key": "acme",
		"description":   "Flagship chat family",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	require.True(t, envResp.Success)
	var product maas.ModelProduct
	require.NoError(t, common.Unmarshal(envResp.Data, &product))
	require.NotEmpty(t, product.PublicID)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/model-products?developer=acme", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var prodList maas.ProductListResult
	require.NoError(t, common.Unmarshal(envResp.Data, &prodList))
	assert.Equal(t, int64(1), prodList.Total)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-products/"+product.PublicID, rootToken, nil, map[string]any{
		"name":             "Acme Chat v2",
		"expected_version": product.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &product))
	assert.Equal(t, "Acme Chat v2", product.Name)
	assert.Equal(t, int64(2), product.Version)

	// A02: Create, List, Get, Update catalog model (public + private)
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models", rootToken, nil, map[string]any{
		"product_id":      product.ID,
		"public_model_id": "acme/chat-pro",
		"visibility":      maas.VisibilityPublic,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var pubModel maas.CatalogModel
	require.NoError(t, common.Unmarshal(envResp.Data, &pubModel))

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/catalog-models/"+pubModel.PublicID, rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var gotModel maas.CatalogModel
	require.NoError(t, common.Unmarshal(envResp.Data, &gotModel))
	assert.Equal(t, pubModel.PublicID, gotModel.PublicID)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/catalog-models?product_id="+product.PublicID, rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var modelList maas.CatalogModelListResult
	require.NoError(t, common.Unmarshal(envResp.Data, &modelList))
	assert.Equal(t, int64(1), modelList.Total)

	// A03: Create draft revision, List, Get, Validate
	validSchema := `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models/"+pubModel.PublicID+"/revisions", rootToken, nil, map[string]any{
		"revision":          "r1",
		"capability_schema": validSchema,
		"schema_version":    1,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var rev maas.ModelRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))
	assert.Equal(t, maas.RevisionLifecycleDraft, rev.Lifecycle)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/catalog-models/"+pubModel.PublicID+"/revisions", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var revPage PageResponse[maas.ModelRevision]
	require.NoError(t, common.Unmarshal(envResp.Data, &revPage))
	assert.Equal(t, int64(1), revPage.Total)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, rootToken, nil, map[string]any{
		"validate":         true,
		"expected_version": rev.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))
	assert.Equal(t, maas.RevisionLifecycleValidated, rev.Lifecycle)

	// Point catalog model preview_revision_id to validated revision (A02 PATCH)
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/catalog-models/"+pubModel.PublicID, rootToken, nil, map[string]any{
		"preview_revision_id": rev.ID,
		"expected_version":    pubModel.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &pubModel))
	assert.Equal(t, rev.ID, pubModel.PreviewRevisionID)

	// A04: Create, List, Update endpoint binding
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/bindings", rootToken, nil, map[string]any{
		"channel_id":     10,
		"upstream_model": "gpt-4o",
		"protocol":       "openai",
		"operation_scenarios": []map[string]string{
			{"operation": "chat", "scenario": "text_generation"},
		},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var binding maas.EndpointBinding
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/bindings", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, rootToken, nil, map[string]any{
		"status":           maas.BindingStatusActive,
		"expected_version": binding.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))

	// A05: Append manual attestation + List verifications
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID+"/verifications", rootToken, nil, map[string]any{
		"operation":     "chat",
		"scenario":      "text_generation",
		"evidence_kind": maas.EvidenceKindManualAttestation,
		"result":        maas.VerificationResultPassed,
		"evidence_ref":  "ticket-123",
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID+"/verifications", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// A06: Revision readiness
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/readiness", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var readiness maas.RevisionReadinessResult
	require.NoError(t, common.Unmarshal(envResp.Data, &readiness))
	assert.False(t, readiness.Callable)
	assert.Contains(t, readiness.NotReadyReasons, maas.ReasonPricingNotReady)

	// A07: Publish revision requires Step-Up proof, then returns 409 pricing_not_ready in P1
	publishProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSCatalogPublish, service.MaaSCatalogPublishContext{
		RevisionID: rev.PublicID,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": publishProof,
	}, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "pricing_not_ready", envResp.Code)

	// 2. Tenant T01–T17
	// T02: Create organization
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "Alpha Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))
	assert.Equal(t, maas.OrgRoleOwner, org.Role)

	// T01: List organizations
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var orgPage PageResponse[orgSummary]
	require.NoError(t, common.Unmarshal(envResp.Data, &orgPage))
	assert.Equal(t, int64(1), orgPage.Total)

	// T03: Get organization + cross-tenant 404
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID, ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var orgDetail maas.OrganizationDetail
	require.NoError(t, common.Unmarshal(envResp.Data, &orgDetail))
	assert.Equal(t, org.PublicID, orgDetail.Organization.PublicID)

	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID, outsiderToken, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// T04: Update organization
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID, ownerToken, nil, map[string]any{
		"name":             "Alpha Org Renamed",
		"expected_version": org.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &org))
	assert.Equal(t, int64(2), org.Version)

	// T06: Seed org member via TenantService (direct HTTP POST requires platform admin), T05: List org members, T07: Update org member
	orgMemberPtr, err := maas.NewTenantService(env.db).AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: memberUser.Id,
		Role:   maas.OrgRoleMember,
	})
	require.NoError(t, err)
	orgMember := *orgMemberPtr

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/members", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/maas/v1/organizations/%s/members/%d", org.PublicID, memberUser.Id), ownerToken, nil, map[string]any{
		"role":             maas.OrgRoleAdmin,
		"expected_version": orgMember.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// T11: Create project, T10: List projects, T12: Get project, T13: Update project
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "Prod Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/projects/"+proj.PublicID, ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var projDetail maas.ProjectDetail
	require.NoError(t, common.Unmarshal(envResp.Data, &projDetail))
	assert.Equal(t, proj.PublicID, projDetail.Project.PublicID)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/projects/"+proj.PublicID, ownerToken, nil, map[string]any{
		"name":             "Prod Project v2",
		"expected_version": proj.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// T15, T14, T16, T17: Project members
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/members", ownerToken, nil, map[string]any{
		"user_id": memberUser.Id,
		"role":    maas.ProjectRoleDeveloper,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var projMember maas.ProjectMember
	require.NoError(t, common.Unmarshal(envResp.Data, &projMember))

	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/projects/"+proj.PublicID+"/members", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/maas/v1/projects/%s/members/%d", proj.PublicID, memberUser.Id), ownerToken, nil, map[string]any{
		"role":             maas.ProjectRoleViewer,
		"expected_version": projMember.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	rec, _ = env.doJSON(t, http.MethodDelete, fmt.Sprintf("/api/maas/v1/projects/%s/members/%d", proj.PublicID, memberUser.Id), ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// 3. Policy M01–M03
	// M02: Upsert project model policy
	rec, envResp = env.doJSON(t, http.MethodPut, fmt.Sprintf("/api/maas/v1/projects/%s/model-policies/%s", proj.PublicID, pubModel.PublicID), ownerToken, nil, map[string]any{
		"operation_scenarios": []map[string]string{
			{"operation": "chat", "scenario": "text_generation"},
		},
		"limits":           map[string]any{"rpm": 60},
		"status":           maas.PolicyStatusActive,
		"expected_version": 0,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var polView maas.ProjectModelPolicyView
	require.NoError(t, common.Unmarshal(envResp.Data, &polView))
	assert.Equal(t, pubModel.PublicID, polView.ModelID)

	// M01: List project model policies
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var polPage PageResponse[maas.ProjectModelPolicyView]
	require.NoError(t, common.Unmarshal(envResp.Data, &polPage))
	assert.Equal(t, int64(1), polPage.Total)

	// M03: Get project model access
	rec, envResp = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/projects/%s/model-access/%s", proj.PublicID, pubModel.PublicID), ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var accessView maas.ProjectModelAccessView
	require.NoError(t, common.Unmarshal(envResp.Data, &accessView))
	assert.True(t, accessView.ProjectAllowed)
	assert.False(t, accessView.Callable)

	// 4. Keys K01–K05
	// K02 without security proof -> 403
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, nil, map[string]any{
		"name": "backend-key",
		"scopes": []map[string]any{
			{
				"model_id":            pubModel.PublicID,
				"operation_scenarios": []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
			},
		},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// K02 with valid security proof -> 201 + Cache-Control: no-store
	keyProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
		ProjectID: proj.PublicID,
		Name:      "backend-key",
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof,
	}, map[string]any{
		"name": "backend-key",
		"scopes": []map[string]any{
			{
				"model_id":            pubModel.PublicID,
				"operation_scenarios": []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
			},
		},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Header().Get("Cache-Control"), "no-store")
	var createdKey maas.CreateProjectKeyResult
	require.NoError(t, common.Unmarshal(envResp.Data, &createdKey))
	require.NotEmpty(t, createdKey.RawKey)

	// K01: List project keys, K03: Get project key, K04: Update project key
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, _ = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/projects/%s/keys/%s", proj.PublicID, createdKey.Key.PublicID), ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/maas/v1/projects/%s/keys/%s", proj.PublicID, createdKey.Key.PublicID), ownerToken, nil, map[string]any{
		"name":             "backend-key-v2",
		"expected_version": createdKey.Key.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var updatedKey maas.ProjectKeyView
	require.NoError(t, common.Unmarshal(envResp.Data, &updatedKey))
	assert.Equal(t, int64(2), updatedKey.Version)

	// 5. Public Catalog C01–C04 (anonymous, session project view, project key view)
	// Anonymous C01–C04
	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/products", "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models?developer=acme", "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models/"+pubModel.PublicID, "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models/"+pubModel.PublicID+"/capabilities", "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Session project view C03/C04 (Cache-Control: private, no-store)
	rec, envResp = env.doJSON(t, http.MethodGet, fmt.Sprintf("/maas/v1/catalog/models/%s/capabilities?organization_id=%s&project_id=%s", pubModel.PublicID, org.PublicID, proj.PublicID), ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	var capView maas.ModelCapabilitiesView
	require.NoError(t, common.Unmarshal(envResp.Data, &capView))
	assert.True(t, capView.ProjectAllowed)

	// Project key view C04
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models/"+pubModel.PublicID+"/capabilities", createdKey.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))

	// Project key rejected on control-plane routes (401)
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations", createdKey.RawKey, nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// K05: Revoke project key without MFA barrier -> 200, then key fails catalog auth with 401
	rec, _ = env.doJSON(t, http.MethodDelete, fmt.Sprintf("/api/maas/v1/projects/%s/keys/%s", proj.PublicID, createdKey.Key.PublicID), ownerToken, nil, map[string]any{
		"expected_version": updatedKey.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models/"+pubModel.PublicID+"/capabilities", createdKey.RawKey, nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, "key_revoked", envResp.Code)

	// 6. T09 Ownership transfer with security proof + T08 Remove member
	transferProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSOrgTransferOwnership, service.MaaSOrgTransferOwnershipContext{
		OrganizationID: org.PublicID,
		TargetUserID:   memberUser.Id,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", ownerToken, map[string]string{
		"X-Security-Proof": transferProof,
	}, map[string]any{
		"target_user_id":   memberUser.Id,
		"expected_version": org.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &org))
	assert.Equal(t, memberUser.Id, org.OwnerUserID)

	// T08: New owner removes former owner
	rec, _ = env.doJSON(t, http.MethodDelete, fmt.Sprintf("/api/maas/v1/organizations/%s/members/%d", org.PublicID, ownerUser.Id), memberToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// 7. PAT rejection (403 on control-plane, 401 on public catalog)
	pat := env.createScopedPAT(t, ownerUser.Id, "test-pat", []string{"profile:read"})
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations", pat, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/products", pat, nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 8. Prefix-scoped unknown paths return JSON 404 (not SPA HTML)
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/nonexistent", ownerToken, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/nonexistent", "", nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	// 9. Unready gate returns JSON 503 maas_unavailable on both control and public routes
	env.ready.Store(false)
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations", ownerToken, nil, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "maas_unavailable", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/products", "", nil, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "maas_unavailable", envResp.Code)
}

func TestControlPlaneAuthMiddlewareChain(t *testing.T) {
	env := setupHTTPAPITest(t)
	user, sessionToken, identity := env.createUserAndSession(t, "auth-chain-user", common.RoleAdminUser)
	pat := env.createScopedPAT(t, user.Id, "auth-chain-pat", []string{"profile:read"})

	var handlerCalls atomic.Int32
	var seenUserID atomic.Int64
	var seenRole atomic.Int64

	newProbeEngine := func(preMiddleware ...gin.HandlerFunc) *gin.Engine {
		r := gin.New()
		r.Use(middleware.RequestId())
		for _, mw := range preMiddleware {
			r.Use(mw)
		}
		v1 := r.Group("/api/maas/v1")
		v1.Use(
			PrivateNoStoreMiddleware(),
			RequireMaaSReady(env.ready.Load),
			RejectProjectKeyBearer(),
			EnsureDashboardUserAuth(),
			RequireDashboardSessionOnly(),
		)
		v1.GET("/probe", func(c *gin.Context) {
			handlerCalls.Add(1)
			uid := c.GetInt(contextKeyActorUserID)
			role := c.GetInt(contextKeyActorRole)
			seenUserID.Store(int64(uid))
			seenRole.Store(int64(role))
			writeSuccess(c, http.StatusOK, map[string]int{
				"actor_user_id": uid,
				"actor_role":    role,
			})
		})
		return r
	}

	probeRequest := func(r *gin.Engine, bearer string) (*httptest.ResponseRecorder, testEnvelope) {
		req := httptest.NewRequest(http.MethodGet, "/api/maas/v1/probe", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var resp testEnvelope
		if len(rec.Body.Bytes()) > 0 {
			_ = common.Unmarshal(rec.Body.Bytes(), &resp)
		}
		return rec, resp
	}

	// 1. PAT is blocked with 403 before the handler ever runs.
	handlerCalls.Store(0)
	rec, _ := probeRequest(newProbeEngine(), pat)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, int32(0), handlerCalls.Load())

	// 2. Even when upstream auth sets use_access_token=true and advances, RequireDashboardSessionOnly
	//    rejects with 403 before the handler executes.
	handlerCalls.Store(0)
	preInjectPAT := func(c *gin.Context) {
		c.Set("auth_identity", identity)
		c.Set("role", user.Role)
		c.Set("use_access_token", true)
		c.Next()
	}
	rec, resp := probeRequest(newProbeEngine(preInjectPAT), "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", resp.Code)
	assert.Equal(t, int32(0), handlerCalls.Load())

	// 3. Project key is rejected with 401 before UserAuth or handler runs.
	handlerCalls.Store(0)
	rec, resp = probeRequest(newProbeEngine(), maas.ProjectKeyPrefix+"dummy")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, "unauthorized", resp.Code)
	assert.Equal(t, int32(0), handlerCalls.Load())

	// 4. Valid dashboard session invokes the handler exactly once (no double c.Next())
	//    with actorUserID and actorRole populated during handler execution.
	handlerCalls.Store(0)
	seenUserID.Store(0)
	seenRole.Store(0)
	rec, resp = probeRequest(newProbeEngine(), sessionToken)
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, resp.Success)
	assert.Equal(t, int32(1), handlerCalls.Load())
	assert.Equal(t, int64(user.Id), seenUserID.Load())
	assert.Equal(t, int64(user.Role), seenRole.Load())
}

func TestWriteErrorRedactsServerErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name         string
		err          error
		wantStatus   int
		wantCode     string
		wantMessage  string
		forbidSubstr string
	}{
		{
			name:         "503 redacts wrapped SQL error",
			err:          fmt.Errorf("%w: pq: relation maas_organizations does not exist", maas.ErrMaaSUnavailable),
			wantStatus:   http.StatusServiceUnavailable,
			wantCode:     "maas_unavailable",
			wantMessage:  "service temporarily unavailable",
			forbidSubstr: "maas_organizations",
		},
		{
			name:         "500 redacts unexpected internal error",
			err:          errors.New("sql: database is closed"),
			wantStatus:   http.StatusInternalServerError,
			wantCode:     "internal_error",
			wantMessage:  "internal server error",
			forbidSubstr: "database is closed",
		},
		{
			name:        "400 preserves client error message",
			err:         fmt.Errorf("%w: name is required", maas.ErrInvalidInput),
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_input",
			wantMessage: "maas invalid input: name is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/maas/v1/organizations", nil)

			writeError(c, tc.err)

			assert.Equal(t, tc.wantStatus, rec.Code)
			var env testEnvelope
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &env))
			assert.False(t, env.Success)
			assert.Equal(t, tc.wantCode, env.Code)
			assert.Equal(t, tc.wantMessage, env.Message)
			if tc.forbidSubstr != "" {
				assert.NotContains(t, rec.Body.String(), tc.forbidSubstr)
			}
		})
	}
}

func TestStepUpChecksAuthorizationBeforeProof(t *testing.T) {
	env := setupHTTPAPITest(t)

	ownerUser, ownerToken, ownerIdentity := env.createUserAndSession(t, "stepup-owner", common.RoleCommonUser)
	adminUser, adminToken, _ := env.createUserAndSession(t, "stepup-admin", common.RoleCommonUser)
	viewerUser, viewerToken, _ := env.createUserAndSession(t, "stepup-viewer", common.RoleCommonUser)
	_, outsiderToken, _ := env.createUserAndSession(t, "stepup-outsider", common.RoleCommonUser)

	// Create org and project as owner.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "StepUp Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	tenantSvc := maas.NewTenantService(env.db)
	_, err := tenantSvc.AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: adminUser.Id,
		Role:   maas.OrgRoleAdmin,
	})
	require.NoError(t, err)

	_, err = tenantSvc.AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: viewerUser.Id,
		Role:   maas.OrgRoleMember,
	})
	require.NoError(t, err)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "StepUp Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/members", ownerToken, nil, map[string]any{
		"user_id": viewerUser.Id,
		"role":    maas.ProjectRoleViewer,
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	// 1. transferOwnership: outsider gets 404 not_found, non-owner org admin gets 403 forbidden (not SECURITY_PROOF_REQUIRED).
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", outsiderToken, nil, map[string]any{
		"target_user_id":   adminUser.Id,
		"expected_version": org.Version,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", adminToken, nil, map[string]any{
		"target_user_id":   viewerUser.Id,
		"expected_version": org.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// 2. createProjectKey: outsider gets 404 not_found, project viewer gets 403 forbidden (not SECURITY_PROOF_REQUIRED).
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", outsiderToken, nil, map[string]any{
		"name":   "outsider-key",
		"scopes": []map[string]any{},
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", viewerToken, nil, map[string]any{
		"name":   "viewer-key",
		"scopes": []map[string]any{},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// 3. Suspended project returns 409 conflict WITHOUT burning owner's single-use proof.
	require.NoError(t, env.db.Model(&maas.Project{}).Where("id = ?", proj.ID).Update("status", maas.StatusSuspended).Error)
	keyProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
		ProjectID: proj.PublicID,
		Name:      "reusable-proof-key",
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof,
	}, map[string]any{
		"name":   "reusable-proof-key",
		"scopes": []map[string]any{},
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	require.NoError(t, env.db.Model(&maas.Project{}).Where("id = ?", proj.ID).Update("status", maas.StatusActive).Error)
	oversizedScopes := make([]map[string]any, 0, 900)
	for i := range 900 {
		oversizedScopes = append(oversizedScopes, map[string]any{
			"model_id": fmt.Sprintf("mdl_%04d_%s", i, strings.Repeat("a", 40)),
			"operation_scenarios": []map[string]any{
				{"operation": maas.OperationVideoGenerate, "scenario": "text_to_video"},
			},
		})
	}
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof,
	}, map[string]any{
		"name":   "reusable-proof-key",
		"scopes": oversizedScopes,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof,
	}, map[string]any{
		"name":   "reusable-proof-key",
		"scopes": []map[string]any{},
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	// 4. Suspended org returns 409 conflict on transferOwnership WITHOUT burning owner's single-use proof.
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusSuspended).Error)
	transferProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSOrgTransferOwnership, service.MaaSOrgTransferOwnershipContext{
		OrganizationID: org.PublicID,
		TargetUserID:   adminUser.Id,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", ownerToken, map[string]string{
		"X-Security-Proof": transferProof,
	}, map[string]any{
		"target_user_id":   adminUser.Id,
		"expected_version": org.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusActive).Error)
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", ownerToken, map[string]string{
		"X-Security-Proof": transferProof,
	}, map[string]any{
		"target_user_id":   adminUser.Id,
		"expected_version": org.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestResolveCatalogPrincipalRejectsInactiveTenant(t *testing.T) {
	env := setupHTTPAPITest(t)

	_, ownerToken, _ := env.createUserAndSession(t, "catalog-inactive-owner", common.RoleCommonUser)
	_, outsiderToken, _ := env.createUserAndSession(t, "catalog-inactive-outsider", common.RoleCommonUser)

	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "Catalog Tenant Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "Catalog Tenant Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	catalogPath := fmt.Sprintf("/maas/v1/catalog/models?organization_id=%s&project_id=%s", org.PublicID, proj.PublicID)

	// Active org and project succeed for member.
	rec, _ = env.doJSON(t, http.MethodGet, catalogPath, ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Suspended project rejects member with 403 forbidden while outsider still gets 404 not_found.
	require.NoError(t, env.db.Model(&maas.Project{}).Where("id = ?", proj.ID).Update("status", maas.StatusSuspended).Error)
	rec, envResp = env.doJSON(t, http.MethodGet, catalogPath, ownerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, catalogPath, outsiderToken, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	// Active project under suspended org rejects member with 403 forbidden.
	require.NoError(t, env.db.Model(&maas.Project{}).Where("id = ?", proj.ID).Update("status", maas.StatusActive).Error)
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusSuspended).Error)
	rec, envResp = env.doJSON(t, http.MethodGet, catalogPath, ownerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)
}

func TestMaaSP2BillingAdminEstimateAndQoS(t *testing.T) {
	env := setupHTTPAPITest(t)

	_, rootToken, rootIdentity := env.createUserAndSession(t, "p2-root", common.RoleRootUser)
	ownerUser, ownerToken, ownerIdentity := env.createUserAndSession(t, "p2-owner", common.RoleCommonUser)
	billingUser, billingToken, _ := env.createUserAndSession(t, "p2-billing", common.RoleCommonUser)
	memberUser, memberToken, _ := env.createUserAndSession(t, "p2-member", common.RoleCommonUser)
	_, outsiderToken, _ := env.createUserAndSession(t, "p2-outsider", common.RoleCommonUser)

	// 1. Setup product, public catalog model, and validated revision.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-products", rootToken, nil, map[string]any{
		"product_key":   "p2-chat",
		"name":          "P2 Chat",
		"developer_key": "acme",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var product maas.ModelProduct
	require.NoError(t, common.Unmarshal(envResp.Data, &product))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models", rootToken, nil, map[string]any{
		"product_id":      product.ID,
		"public_model_id": "acme/p2-pro",
		"visibility":      maas.VisibilityPublic,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var mdl maas.CatalogModel
	require.NoError(t, common.Unmarshal(envResp.Data, &mdl))

	validSchema := `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models/"+mdl.PublicID+"/revisions", rootToken, nil, map[string]any{
		"revision":          "r1",
		"capability_schema": validSchema,
		"schema_version":    1,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var rev maas.ModelRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))
	require.NoError(t, env.db.Model(&maas.ModelRevision{}).Where("id = ?", rev.ID).Update("lifecycle", maas.RevisionLifecycleValidated).Error)

	// 2. Admin price revisions: create sale & cost, list, publish, anti-inversion check.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions", rootToken, nil, map[string]any{
		"kind":        maas.PriceKindSale,
		"target_type": maas.PriceTargetModelRevision,
		"target_id":   rev.ID,
		"revision":    "v1",
		"expression":  "p * 2.0 + c * 6.0",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var salePrice maas.PriceRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &salePrice))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions", rootToken, nil, map[string]any{
		"kind":        maas.PriceKindCost,
		"target_type": maas.PriceTargetEndpointBinding,
		"target_id":   100,
		"revision":    "v1",
		"expression":  "p * 1.0 + c * 3.0",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var costPrice maas.PriceRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &costPrice))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions", rootToken, nil, map[string]any{
		"kind":        maas.PriceKindCost,
		"target_type": maas.PriceTargetEndpointBinding,
		"target_id":   101,
		"revision":    "v1",
		"expression":  "p * 5.0 + c * 10.0",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var invertedCost maas.PriceRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &invertedCost))

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/price-revisions?kind=sale", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var pricePage PageResponse[maas.PriceRevision]
	require.NoError(t, common.Unmarshal(envResp.Data, &pricePage))
	assert.Equal(t, int64(1), pricePage.Total)

	// Non-admin rejected on admin pricing endpoints.
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/price-revisions", ownerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Publish price revision requires Step-Up MFA proof.
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/"+salePrice.PublicID+"/publish", rootToken, nil, map[string]any{
		"expected_version": salePrice.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	pricePublishProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingPricePublish, service.MaaSBillingPricePublishContext{
		PriceRevisionID: salePrice.PublicID,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/"+salePrice.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": pricePublishProof,
	}, map[string]any{
		"expected_version": salePrice.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &salePrice))
	assert.Equal(t, maas.PriceStatusPublished, salePrice.Status)

	// Anti-inversion check: passing & failing reports.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/anti-inversion-check", rootToken, nil, map[string]any{
		"sale_price_revision_id": salePrice.PublicID,
		"cost_price_revision_id": costPrice.PublicID,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var antiReport maas.AntiInversionReport
	require.NoError(t, common.Unmarshal(envResp.Data, &antiReport))
	assert.True(t, antiReport.Passed)
	assert.Empty(t, antiReport.Inversions)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/anti-inversion-check", rootToken, nil, map[string]any{
		"sale_price_revision_id": salePrice.PublicID,
		"cost_price_revision_id": invertedCost.PublicID,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &antiReport))
	assert.False(t, antiReport.Passed)
	assert.NotEmpty(t, antiReport.Inversions)

	// Link published active revision + published sale price for POST /maas/v1/estimates.
	require.NoError(t, env.db.Model(&maas.ModelRevision{}).Where("id = ?", rev.ID).Updates(map[string]any{
		"sale_price_revision_id": salePrice.ID,
		"lifecycle":              maas.RevisionLifecyclePublished,
	}).Error)
	require.NoError(t, env.db.Model(&maas.CatalogModel{}).Where("id = ?", mdl.ID).Update("active_revision_id", rev.ID).Error)

	maxTok := int64(1000)
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/estimates", "", nil, map[string]any{
		"model_id":                   mdl.PublicID,
		"estimated_prompt_tokens":    1000,
		"expected_completion_tokens": 500,
		"max_tokens":                 maxTok,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var est maas.OperationEstimate
	require.NoError(t, common.Unmarshal(envResp.Data, &est))
	assert.Greater(t, est.EstimatedQuota, int64(0))
	assert.GreaterOrEqual(t, est.MaxChargeQuota, est.EstimatedQuota)

	// Anonymous estimates must reject use_preview and explicit revision_id (403) and hide private models (404).
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/estimates", "", nil, map[string]any{
		"model_id":                mdl.PublicID,
		"use_preview":             true,
		"estimated_prompt_tokens": 1000,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/estimates", "", nil, map[string]any{
		"model_id":                mdl.PublicID,
		"revision_id":             rev.PublicID,
		"estimated_prompt_tokens": 1000,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models", rootToken, nil, map[string]any{
		"product_id":      product.ID,
		"public_model_id": "acme/p2-private",
		"visibility":      maas.VisibilityPrivate,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var privModel maas.CatalogModel
	require.NoError(t, common.Unmarshal(envResp.Data, &privModel))

	rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/estimates", "", nil, map[string]any{
		"model_id":                privModel.PublicID,
		"estimated_prompt_tokens": 1000,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 3. Setup org, billing/member roles, project, and project key.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "P2 Billing Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	tenantSvc := maas.NewTenantService(env.db)
	_, err := tenantSvc.AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: billingUser.Id,
		Role:   maas.OrgRoleBilling,
	})
	require.NoError(t, err)

	_, err = tenantSvc.AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: memberUser.Id,
		Role:   maas.OrgRoleMember,
	})
	require.NoError(t, err)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "P2 Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/members", ownerToken, nil, map[string]any{
		"user_id": memberUser.Id,
		"role":    maas.ProjectRoleViewer,
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	keyProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
		ProjectID: proj.PublicID,
		Name:      "p2-ops-key",
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof,
	}, map[string]any{
		"name":   "p2-ops-key",
		"scopes": []map[string]any{},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var createdKey maas.CreateProjectKeyResult
	require.NoError(t, common.Unmarshal(envResp.Data, &createdKey))

	// 4. Tenant Console billing endpoints + RBAC enforcement.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/account", memberToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/account", outsiderToken, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/account", billingToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var acctSummary maas.BillingAccountSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &acctSummary))
	assert.Equal(t, org.ID, acctSummary.Account.OrganizationID)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID+"/billing/account", billingToken, nil, map[string]any{
		"low_balance_threshold_quota": 50000,
		"expected_version":            acctSummary.Account.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var updatedAcct maas.BillingAccount
	require.NoError(t, common.Unmarshal(envResp.Data, &updatedAcct))
	assert.Equal(t, int64(50000), updatedAcct.LowBalanceThresholdQuota)

	// Deposit is platform-admin-only (tenant route removed -> 404; tenant billing role on admin route -> 403; admin -> 201).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/billing/deposits", billingToken, nil, map[string]any{
		"business_key": "dep-http-tenant-denied",
		"amount_quota": 250000,
		"currency":     "USD",
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", billingToken, nil, map[string]any{
		"business_key": "dep-http-tenant-denied",
		"amount_quota": 250000,
		"currency":     "USD",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// Deposit requires Step-Up MFA proof even for authorized billing admins.
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, nil, map[string]any{
		"business_key": "dep-http-001",
		"amount_quota": 250000,
		"currency":     "USD",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	depositProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingDeposit, service.MaaSBillingDepositContext{
		OrganizationID: org.PublicID,
		AmountQuota:    250000,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, map[string]string{
		"X-Security-Proof": depositProof,
	}, map[string]any{
		"business_key": "dep-http-001",
		"amount_quota": 250000,
		"currency":     "USD",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var depOp maas.BillingOperation
	require.NoError(t, common.Unmarshal(envResp.Data, &depOp))
	assert.Equal(t, int64(250000), depOp.AppliedQuota)

	// Suspended org cannot update low-balance threshold (403), then restore active status.
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusSuspended).Error)
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID+"/billing/account", billingToken, nil, map[string]any{
		"low_balance_threshold_quota": 60000,
		"expected_version":            updatedAcct.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusActive).Error)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/ledger", billingToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var ledgerPage PageResponse[maas.LedgerEntry]
	require.NoError(t, common.Unmarshal(envResp.Data, &ledgerPage))
	assert.Equal(t, int64(1), ledgerPage.Total)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/operations", billingToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var billOpsPage PageResponse[maas.BillingOperation]
	require.NoError(t, common.Unmarshal(envResp.Data, &billOpsPage))
	assert.Equal(t, int64(1), billOpsPage.Total)

	// 5. Operations (platform + console) & QoS isolation.
	var keyRow maas.ProjectKey
	require.NoError(t, env.db.Where("public_id = ?", createdKey.Key.PublicID).First(&keyRow).Error)
	opSvc := maas.NewOperationService(env.db)
	op, _, err := opSvc.AdmitOperation(t.Context(), maas.AdmitOperationInput{
		OrganizationID:     org.ID,
		ProjectID:          proj.ID,
		ProjectKeyID:       keyRow.ID,
		OperationType:      "chat",
		Scenario:           "text_generation",
		RequestedModel:     mdl.PublicModelID,
		CatalogModelID:     mdl.ID,
		ResolvedRevisionID: rev.ID,
		SalePriceRevID:     salePrice.ID,
		PayloadHash:        maas.SHA256Hex("hello"),
		MaxChargeQuota:     1000,
	})
	require.NoError(t, err)
	att, err := opSvc.CreateAttemptBeforeDispatch(t.Context(), maas.CreateAttemptInput{
		OperationID:        op.ID,
		BindingID:          999,
		ChannelID:          42,
		CostPriceRevID:     costPrice.ID,
		CredentialRef:      "secret-cred-ref",
		EstimatedCostQuota: 500,
	})
	require.NoError(t, err)
	_, _, err = opSvc.CompleteAttempt(t.Context(), maas.CompleteAttemptInput{
		AttemptID:         att.ID,
		SubmitState:       maas.AttemptSubmitSucceeded,
		ProviderRequestID: "upstream-req-secret",
		ActualCostQuota:   320,
		HTTPStatus:        200,
		Billable:          true,
	})
	require.NoError(t, err)
	_, outboxEvt, err := opSvc.FinalizeOperationAndEnqueueOutbox(t.Context(), maas.FinalizeOperationInput{
		OperationID:    op.ID,
		ExecutionState: maas.ExecStateSucceeded,
		DeliveryState:  maas.DeliveryStateReady,
		FundingState:   maas.FundingStateSettlementPending,
		LatencyMs:      420,
		TTFTMs:         95,
	})
	require.NoError(t, err)

	// Project viewer can list project operations; outsider gets 404.
	rec, envResp = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/organizations/%s/projects/%s/operations", org.PublicID, proj.PublicID), memberToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var opsPage PageResponse[maas.Operation]
	require.NoError(t, common.Unmarshal(envResp.Data, &opsPage))
	assert.Equal(t, int64(1), opsPage.Total)

	rec, _ = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/organizations/%s/projects/%s/operations", org.PublicID, proj.PublicID), outsiderToken, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Platform GET /maas/v1/operations/:operation rejects anonymous and strips internal fields for project key.
	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/operations/"+op.PublicID, "", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/operations/"+op.PublicID, createdKey.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	assert.NotContains(t, rec.Body.String(), "secret-cred-ref")
	assert.NotContains(t, rec.Body.String(), "upstream-req-secret")
	var opDetail maas.OperationDetail
	require.NoError(t, common.Unmarshal(envResp.Data, &opDetail))
	assert.Equal(t, op.PublicID, opDetail.Operation.PublicID)
	assert.Len(t, opDetail.Attempts, 1)

	// Platform GET /maas/v1/catalog/models/:id/qos
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models/"+mdl.PublicID+"/qos?window_minutes=60", "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var qos maas.ModelQoSTelemetry
	require.NoError(t, common.Unmarshal(envResp.Data, &qos))
	assert.Equal(t, int64(1), qos.TotalRequests)
	assert.Equal(t, int64(420), qos.LatencyP50Ms)
	assert.Equal(t, int64(95), qos.TTFTP50Ms)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/catalog/models/"+mdl.PublicID+"/qos?window_minutes=2", "", nil, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 6. Admin watchdogs & recovery: margin-summary, reconcile, stuck-payments, outbox replay.
	now := time.Now().Unix()
	rec, envResp = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/admin/billing/margin-summary?from_unix=%d&to_unix=%d", now-3600, now+3600), rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var marginReport maas.MarginSummaryReport
	require.NoError(t, common.Unmarshal(envResp.Data, &marginReport))
	assert.Equal(t, int64(320), marginReport.TotalCostQuota)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/billing/reconcile", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var reconcileResp struct {
		Results []maas.ReconciliationResult `json:"results"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &reconcileResp))
	require.Len(t, reconcileResp.Results, 1)
	assert.False(t, reconcileResp.Results[0].Drifted)

	// Seed a stuck payment event older than 10 minutes.
	require.NoError(t, env.db.Create(&maas.PaymentEvent{
		Provider:        "stripe",
		ProviderEventID: "evt_stuck_1",
		ProviderOrderID: "ord_1",
		OrganizationID:  org.ID,
		EventType:       maas.BillingOpTypeDeposit,
		AmountQuota:     1000,
		Currency:        "USD",
		SourceAmount:    "2.00",
		State:           maas.PaymentEventStateReceived,
		CreatedAt:       now - 600,
		UpdatedAt:       now - 600,
	}).Error)
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/billing/stuck-payments?older_than_seconds=300", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var stuckResp struct {
		Items []maas.PaymentEvent `json:"items"`
		Total int64               `json:"total"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &stuckResp))
	assert.Equal(t, int64(1), stuckResp.Total)

	// Transition outbox event to dead_letter and replay it via admin API.
	require.NoError(t, env.db.Model(&maas.OutboxEvent{}).Where("id = ?", outboxEvt.ID).Updates(map[string]any{
		"state":    maas.OutboxStateDeadLetter,
		"attempts": 10,
	}).Error)
	rec, envResp = env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/maas/v1/admin/outbox/%d/replay", outboxEvt.ID), rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var replayed maas.OutboxEvent
	require.NoError(t, common.Unmarshal(envResp.Data, &replayed))
	assert.Equal(t, maas.OutboxStatePending, replayed.State)
	assert.Equal(t, 0, replayed.Attempts)
}

func TestPublishRevisionStepUpPreAuthAndProof(t *testing.T) {
	env := setupHTTPAPITest(t)

	_, rootToken, rootIdentity := env.createUserAndSession(t, "pub-stepup-root", common.RoleRootUser)
	_, commonToken, _ := env.createUserAndSession(t, "pub-stepup-common", common.RoleCommonUser)

	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-products", rootToken, nil, map[string]any{
		"product_key":   "stepup-pub",
		"name":          "StepUp Pub",
		"developer_key": "acme",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var product maas.ModelProduct
	require.NoError(t, common.Unmarshal(envResp.Data, &product))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models", rootToken, nil, map[string]any{
		"product_id":      product.ID,
		"public_model_id": "acme/stepup-pub",
		"visibility":      maas.VisibilityPublic,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var mdl maas.CatalogModel
	require.NoError(t, common.Unmarshal(envResp.Data, &mdl))

	validSchema := `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models/"+mdl.PublicID+"/revisions", rootToken, nil, map[string]any{
		"revision":          "r1",
		"capability_schema": validSchema,
		"schema_version":    1,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var rev maas.ModelRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))
	catSvc := maas.NewCatalogService(env.db)
	validatedRev, err := catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
		Validate:        true,
		ExpectedVersion: rev.Version,
	})
	require.NoError(t, err)
	rev = *validatedRev

	// 1. Non-admin gets 403 forbidden before Step-Up.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", commonToken, nil, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// 2. Missing expected_version -> 400 invalid_input before Step-Up.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, nil, map[string]any{})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// 3. Nonexistent revision -> 404 not_found before Step-Up.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/rev_does_not_exist/publish", rootToken, nil, map[string]any{
		"expected_version": 1,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	// 4. Stale expected_version returns 409 version_conflict WITHOUT burning single-use proof.
	proof := issueProof(t, rootIdentity, service.VerificationScopeMaaSCatalogPublish, service.MaaSCatalogPublishContext{
		RevisionID: rev.PublicID,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": proof,
	}, map[string]any{
		"expected_version": rev.Version + 99,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "version_conflict", envResp.Code)

	// 5. Unready revision (missing binding/evidence/pricing) returns 409 pricing_not_ready WITHOUT burning single-use proof.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": proof,
	}, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "pricing_not_ready", envResp.Code)

	// Make revision fully ready (binding + contract_test evidence + published sale & cost pricing).
	pricingSvc := maas.NewPricingService(env.db, nil)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindSale,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "sale-stepup",
		Expression: `tier("base", p * 4 + c * 12)`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)
	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindCost,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "cost-stepup",
		Expression: `tier("base", p * 1 + c * 3)`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)

	updatedRev, err := catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
		SalePriceRevisionID: &salePrice.ID,
		ExpectedVersion:     rev.Version,
	})
	require.NoError(t, err)
	rev = *updatedRev

	binding, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{
		ChannelID:           10,
		UpstreamModel:       "stepup-upstream",
		Protocol:            "openai",
		CostPriceRevisionID: costPrice.ID,
		OperationScenarios: []maas.OperationScenario{
			{Operation: maas.OperationChat, Scenario: "text_generation"},
		},
	})
	require.NoError(t, err)
	prevRunner := maas.DefaultContractTestRunner()
	t.Cleanup(func() {
		maas.SetDefaultContractTestRunner(prevRunner)
	})
	maas.SetDefaultContractTestRunner(func(_ context.Context, _ maas.ContractTestProbeInput) (*maas.ContractTestProbeResult, error) {
		return &maas.ContractTestProbeResult{Passed: true, Summary: "ok", LatencyMs: 5}, nil
	})
	_, err = catSvc.RunBindingContractTest(t.Context(), maas.RunBindingContractTestInput{
		BindingPublicID: binding.PublicID,
		ActorUserID:     rootIdentity.UserID,
	})
	require.NoError(t, err)

	// 6. Missing proof on fully ready revision & matching version -> 403 SECURITY_PROOF_REQUIRED.
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, nil, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	// 7. Previously unburned proof now succeeds through Step-Up and publishes the revision.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": proof,
	}, map[string]any{
		"expected_version": rev.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var published maas.ModelRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &published))
	assert.Equal(t, maas.RevisionLifecyclePublished, published.Lifecycle)
}

func TestMaaSControlRoutesHaveAccessTokenSessionRules(t *testing.T) {
	env := setupHTTPAPITest(t)

	registered := map[string]bool{}
	for _, route := range env.engine.Routes() {
		if route.Path == "/api/maas/v1" || len(route.Path) > len("/api/maas/v1/") && route.Path[:len("/api/maas/v1/")] == "/api/maas/v1/" {
			key := route.Method + " " + route.Path
			registered[key] = true
			rule, ok := middleware.AccessTokenRouteRule(key)
			require.True(t, ok, "route %s missing from middleware.accessTokenRouteRules", key)
			assert.Equal(t, "session", rule.Kind(), "route %s must use accessTokenSessionRule", key)
		}
	}

	assert.Equal(t, 73, len(registered), "expected exact 73 MaaS control-plane routes")
	for _, key := range middleware.AccessTokenRouteRuleKeys() {
		if len(key) > 0 && (containsMaaSControlPath(key)) {
			assert.True(t, registered[key], "declared MaaS rule %s has no registered route", key)
		}
	}
}

func TestMaaSAdminBillingRBACAndStepUpPreChecks(t *testing.T) {
	env := setupHTTPAPITest(t)
	wasMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() {
		common.IsMasterNode = wasMaster
	})
	require.NoError(t, env.db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(env.db))

	_, rootToken, _ := env.createUserAndSession(t, "rbac-root", common.RoleRootUser)
	catalogAdmin, catalogAdminToken, _ := env.createUserAndSession(t, "rbac-catalog-admin", common.RoleAdminUser)
	billingAdmin, billingAdminToken, billingAdminIdentity := env.createUserAndSession(t, "rbac-billing-admin", common.RoleAdminUser)

	// Grant catalogAdmin full maas.catalog:* permissions ONLY (no maas.billing:*).
	require.NoError(t, authz.SetUserPermissions(catalogAdmin.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionRead:    true,
			authz.ActionWrite:   true,
			authz.ActionPublish: true,
		},
	}))
	// Grant billingAdmin maas.billing:write + maas.billing:publish.
	require.NoError(t, authz.SetUserPermissions(billingAdmin.Id, authz.PermissionsMap{
		authz.ResourceMaaSBilling: {
			authz.ActionRead:    true,
			authz.ActionWrite:   true,
			authz.ActionPublish: true,
		},
	}))

	// Create org and draft price revision as root.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", rootToken, nil, map[string]any{
		"name": "RBAC Billing Org",
		"slug": "rbac-billing-org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org maas.Organization
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions", rootToken, nil, map[string]any{
		"kind":        maas.PriceKindSale,
		"target_type": maas.PriceTargetModelRevision,
		"target_id":   9001,
		"revision":    "v1",
		"expression":  "p * 2.0 + c * 6.0",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var priceRev maas.PriceRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &priceRev))

	// 1. maas.catalog:write user gets 403 on POST /api/maas/v1/admin/organizations/:org/billing/deposits
	// and on POST /api/maas/v1/admin/price-revisions/:price_rev/publish.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", catalogAdminToken, nil, map[string]any{
		"business_key": "dep-catalog-denied",
		"amount_quota": 100000,
		"currency":     "USD",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/"+priceRev.PublicID+"/publish", catalogAdminToken, nil, map[string]any{
		"expected_version": priceRev.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// 2. Deposit pre-check: invalid input (400) does NOT burn single-use proof; valid request with proof succeeds.
	depositProof := issueProof(t, billingAdminIdentity, service.VerificationScopeMaaSBillingDeposit, service.MaaSBillingDepositContext{
		OrganizationID: org.PublicID,
		AmountQuota:    100000,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", billingAdminToken, map[string]string{
		"X-Security-Proof": depositProof,
	}, map[string]any{
		"business_key": "",
		"amount_quota": 100000,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", billingAdminToken, map[string]string{
		"X-Security-Proof": depositProof,
	}, map[string]any{
		"business_key": "dep-billing-admin-001",
		"amount_quota": 100000,
		"currency":     "USD",
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	// 3. PublishPriceRevision pre-check: stale version (409) does NOT burn single-use proof; valid version with proof succeeds.
	publishProof := issueProof(t, billingAdminIdentity, service.VerificationScopeMaaSBillingPricePublish, service.MaaSBillingPricePublishContext{
		PriceRevisionID: priceRev.PublicID,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/"+priceRev.PublicID+"/publish", billingAdminToken, map[string]string{
		"X-Security-Proof": publishProof,
	}, map[string]any{
		"expected_version": priceRev.Version + 99,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "version_conflict", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/price-revisions/"+priceRev.PublicID+"/publish", billingAdminToken, map[string]string{
		"X-Security-Proof": publishProof,
	}, map[string]any{
		"expected_version": priceRev.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var publishedPrice maas.PriceRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &publishedPrice))
	assert.Equal(t, maas.PriceStatusPublished, publishedPrice.Status)
}

func TestMaaSBatch2P1Guardrails(t *testing.T) {
	env := setupHTTPAPITest(t)
	wasMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() {
		common.IsMasterNode = wasMaster
	})
	require.NoError(t, env.db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(env.db))

	_, rootToken, rootIdentity := env.createUserAndSession(t, "b2-root", common.RoleRootUser)
	writeAdmin, writeAdminToken, _ := env.createUserAndSession(t, "b2-write-admin", common.RoleAdminUser)
	ownerUser, ownerToken, ownerIdentity := env.createUserAndSession(t, "b2-owner", common.RoleCommonUser)
	adminMember, adminMemberToken, _ := env.createUserAndSession(t, "b2-org-admin", common.RoleCommonUser)
	outsider, _, _ := env.createUserAndSession(t, "b2-outsider", common.RoleCommonUser)

	// Grant writeAdmin maas.catalog:read + maas.catalog:write ONLY (no maas.catalog:publish).
	require.NoError(t, authz.SetUserPermissions(writeAdmin.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionRead:  true,
			authz.ActionWrite: true,
		},
	}))

	// --- Setup product, model, revision, and published prices ---
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-products", rootToken, nil, map[string]any{
		"product_key":   "b2-chat",
		"name":          "B2 Chat",
		"developer_key": "acme",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var product maas.ModelProduct
	require.NoError(t, common.Unmarshal(envResp.Data, &product))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models", rootToken, nil, map[string]any{
		"product_id":      product.ID,
		"public_model_id": "acme/b2-chat",
		"visibility":      maas.VisibilityPublic,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var mdl maas.CatalogModel
	require.NoError(t, common.Unmarshal(envResp.Data, &mdl))

	validSchema := `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/catalog-models/"+mdl.PublicID+"/revisions", rootToken, nil, map[string]any{
		"revision":          "r1",
		"capability_schema": validSchema,
		"schema_version":    1,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var rev maas.ModelRevision
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))

	// P1 #15: publishRevision rejects draft revision BEFORE consuming single-use Step-Up proof.
	pubProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSCatalogPublish, service.MaaSCatalogPublishContext{
		RevisionID: rev.PublicID,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": pubProof,
	}, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	// Validate revision; disabled model or disabled product also rejects BEFORE consuming proof.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, rootToken, nil, map[string]any{
		"validate":         true,
		"expected_version": rev.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))

	require.NoError(t, env.db.Model(&maas.ModelProduct{}).Where("id = ?", product.ID).Update("status", maas.CatalogStatusDisabled).Error)
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": pubProof,
	}, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)
	require.NoError(t, env.db.Model(&maas.ModelProduct{}).Where("id = ?", product.ID).Update("status", maas.CatalogStatusActive).Error)

	// Unburned proof now reaches PublishRevisionWithCAS (returns pricing_not_ready).
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/publish", rootToken, map[string]string{
		"X-Security-Proof": pubProof,
	}, map[string]any{
		"expected_version": rev.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "pricing_not_ready", envResp.Code)

	// Create and publish sale & cost price revisions.
	pricingSvc := maas.NewPricingService(env.db, nil)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindSale,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "sale-v1",
		Expression: `tier("base", p * 4 + c * 16)`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)

	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindCost,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "cost-v1",
		Expression: `tier("base", p * 1 + c * 5)`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)

	// P1 #13: POST /admin/model-revisions/:revision/bindings enforces MaaSCatalogPublish for subsidy_approved=1
	// and persists cost_price_revision_id, subsidy_approved, max_cost_per_operation.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/bindings", writeAdminToken, nil, map[string]any{
		"channel_id":             11,
		"upstream_model":         "b2-upstream",
		"protocol":               "openai",
		"cost_price_revision_id": costPrice.ID,
		"subsidy_approved":       1,
		"max_cost_per_operation": 50000,
		"operation_scenarios":    []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/bindings", rootToken, nil, map[string]any{
		"channel_id":             11,
		"upstream_model":         "b2-upstream",
		"protocol":               "openai",
		"cost_price_revision_id": costPrice.ID,
		"subsidy_approved":       1,
		"max_cost_per_operation": 50000,
		"operation_scenarios":    []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var binding maas.EndpointBinding
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))
	assert.Equal(t, costPrice.ID, binding.CostPriceRevisionID)
	assert.Equal(t, 1, binding.SubsidyApproved)
	assert.Equal(t, int64(50000), binding.MaxCostPerOperation)

	// P1 #15: Published revision binding immutability & last-active-binding guard.
	require.NoError(t, env.db.Model(&maas.ModelRevision{}).Where("id = ?", rev.ID).Updates(map[string]any{
		"sale_price_revision_id": salePrice.ID,
		"lifecycle":              maas.RevisionLifecyclePublished,
	}).Error)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, rootToken, nil, map[string]any{
		"channel_id":       99,
		"expected_version": binding.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, rootToken, nil, map[string]any{
		"upstream_model":   "other-upstream",
		"expected_version": binding.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, rootToken, nil, map[string]any{
		"execution_config": map[string]any{"timeout_ms": 5000},
		"expected_version": binding.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, rootToken, nil, map[string]any{
		"status":           maas.BindingStatusDisabled,
		"expected_version": binding.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	// --- Tenant lifecycle guardrails + Step-Up pre-checks + P1 #14 operation key scope ---
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "B2 Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	_, err = maas.NewTenantService(env.db).AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: adminMember.Id,
		Role:   maas.OrgRoleAdmin,
	})
	require.NoError(t, err)

	// OrgRoleAdmin cannot change org status (403).
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID, adminMemberToken, nil, map[string]any{
		"status":           maas.StatusSuspended,
		"expected_version": org.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "B2 Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	// UpdateProject rejected when parent org is suspended (409).
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusSuspended).Error)
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/projects/"+proj.PublicID, ownerToken, nil, map[string]any{
		"name":             "B2 Project Renamed",
		"expected_version": proj.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusActive).Error)

	// Archived -> active transition rejected on both org and project (409).
	require.NoError(t, env.db.Model(&maas.Project{}).Where("id = ?", proj.ID).Update("status", maas.CatalogStatusArchived).Error)
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/projects/"+proj.PublicID, ownerToken, nil, map[string]any{
		"status":           maas.StatusActive,
		"expected_version": proj.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)
	require.NoError(t, env.db.Model(&maas.Project{}).Where("id = ?", proj.ID).Update("status", maas.StatusActive).Error)

	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.CatalogStatusArchived).Error)
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID, ownerToken, nil, map[string]any{
		"status":           maas.StatusActive,
		"expected_version": org.Version,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)
	require.NoError(t, env.db.Model(&maas.Organization{}).Where("id = ?", org.ID).Update("status", maas.StatusActive).Error)

	// P1 #15: createProjectKey validates ExpiresAt and Scopes BEFORE consuming single-use proof.
	keyProof1 := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
		ProjectID: proj.PublicID,
		Name:      "b2-key-1",
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof1,
	}, map[string]any{
		"name":       "b2-key-1",
		"expires_at": int64(1),
		"scopes":     []map[string]any{},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof1,
	}, map[string]any{
		"name": "b2-key-1",
		"scopes": []map[string]any{
			{
				"model_id":            mdl.PublicID,
				"operation_scenarios": []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
			},
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// Same proof still works for a valid key creation!
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof1,
	}, map[string]any{
		"name":   "b2-key-1",
		"scopes": []map[string]any{},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var key1 maas.CreateProjectKeyResult
	require.NoError(t, common.Unmarshal(envResp.Data, &key1))

	keyProof2 := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
		ProjectID: proj.PublicID,
		Name:      "b2-key-2",
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
		"X-Security-Proof": keyProof2,
	}, map[string]any{
		"name":   "b2-key-2",
		"scopes": []map[string]any{},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var key2 maas.CreateProjectKeyResult
	require.NoError(t, common.Unmarshal(envResp.Data, &key2))

	// P1 #14: GET /maas/v1/operations/:operation enforces ProjectKeyID ownership (404 for another key in same project).
	var key1Row maas.ProjectKey
	require.NoError(t, env.db.Where("public_id = ?", key1.Key.PublicID).First(&key1Row).Error)
	opSvc := maas.NewOperationService(env.db)
	op, _, err := opSvc.AdmitOperation(t.Context(), maas.AdmitOperationInput{
		OrganizationID:     org.ID,
		ProjectID:          proj.ID,
		ProjectKeyID:       key1Row.ID,
		OperationType:      "chat",
		Scenario:           "text_generation",
		RequestedModel:     mdl.PublicModelID,
		CatalogModelID:     mdl.ID,
		ResolvedRevisionID: rev.ID,
		SalePriceRevID:     salePrice.ID,
		PayloadHash:        maas.SHA256Hex("b2-scope-check"),
		MaxChargeQuota:     1000,
	})
	require.NoError(t, err)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/operations/"+op.PublicID, key1.RawKey, nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/operations/"+op.PublicID, key2.RawKey, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	// P1 #15: transferOwnership validates ExpectedVersion and active TargetUserID BEFORE consuming proof.
	transferProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSOrgTransferOwnership, service.MaaSOrgTransferOwnershipContext{
		OrganizationID: org.PublicID,
		TargetUserID:   adminMember.Id,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", ownerToken, map[string]string{
		"X-Security-Proof": transferProof,
	}, map[string]any{
		"target_user_id":   adminMember.Id,
		"expected_version": org.Version + 99,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "version_conflict", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", ownerToken, nil, map[string]any{
		"target_user_id":   outsider.Id,
		"expected_version": org.Version,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	// Previously unburned transferProof now succeeds on valid transfer.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/transfer-ownership", ownerToken, map[string]string{
		"X-Security-Proof": transferProof,
	}, map[string]any{
		"target_user_id":   adminMember.Id,
		"expected_version": org.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
}

func containsMaaSControlPath(ruleKey string) bool {
	return len(ruleKey) > 0 && (bytes.Contains([]byte(ruleKey), []byte(" /api/maas/v1/")) || bytes.HasSuffix([]byte(ruleKey), []byte(" /api/maas/v1")))
}

func TestMaaSP3AssetsJobsAndOptionCEndpoints(t *testing.T) {
	t.Setenv("MAAS_ASSET_STORAGE_DIR", t.TempDir())

	var capturedChannelQuery string
	var capturedChannelLimit int
	var capturedStripeInput StripeCheckoutInput

	env := setupHTTPAPITest(t, ControlRouteOptions{
		ChannelLister: func(_ context.Context, query string, limit int) ([]ChannelPickerItem, error) {
			capturedChannelQuery = query
			capturedChannelLimit = limit
			return []ChannelPickerItem{
				{ID: 7, Name: "openai-image-prod", Type: 1, Status: 1, Models: []string{"gpt-image-1", "dall-e-3"}},
			}, nil
		},
		StripeCheckoutCreator: func(_ context.Context, input StripeCheckoutInput) (*StripeCheckoutResult, error) {
			capturedStripeInput = input
			return &StripeCheckoutResult{
				CheckoutURL: "https://checkout.stripe.com/c/pay/cs_test_maas_123",
				SessionID:   "cs_test_maas_123",
			}, nil
		},
	})

	_, rootToken, _ := env.createUserAndSession(t, "p3-root", common.RoleRootUser)
	ownerUser, ownerToken, ownerIdentity := env.createUserAndSession(t, "p3-owner", common.RoleCommonUser)
	billingUser, billingToken, _ := env.createUserAndSession(t, "p3-billing", common.RoleCommonUser)

	// Create organization, project, and add billing member.
	tenantSvc := maas.NewTenantService(env.db)
	orgDetail, err := tenantSvc.CreateOrganization(t.Context(), ownerUser.Id, maas.CreateOrganizationInput{Name: "P3 Media Org"})
	require.NoError(t, err)
	org := orgDetail.Organization
	_, err = tenantSvc.AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: billingUser.Id,
		Role:   maas.OrgRoleBilling,
	})
	require.NoError(t, err)
	projDetail, err := tenantSvc.CreateProject(t.Context(), ownerUser.Id, org.PublicID, maas.CreateProjectInput{Name: "P3 Image Studio"})
	require.NoError(t, err)
	proj := projDetail.Project

	// Fund organization ledger account so image job admission succeeds.
	ledgerSvc := maas.NewLedgerService(env.db, nil)
	_, err = ledgerSvc.Deposit(t.Context(), maas.DepositInput{
		OrganizationID: org.ID,
		BusinessKey:    "p3-httpapi-seed-deposit",
		AmountQuota:    500_000,
		Currency:       "USD",
		SourceAmount:   "1.00",
	})
	require.NoError(t, err)

	// --- Option C: GET /api/maas/v1/admin/organizations ---
	rec, envResp := env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/organizations?q=media&page=1&size=50", ownerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/organizations?q=media&page=1&size=50", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var orgPage PageResponse[AdminOrganizationItem]
	require.NoError(t, common.Unmarshal(envResp.Data, &orgPage))
	require.Equal(t, int64(1), orgPage.Total)
	require.Len(t, orgPage.Items, 1)
	assert.Equal(t, org.PublicID, orgPage.Items[0].PublicID)
	assert.Equal(t, "P3 Media Org", orgPage.Items[0].Name)
	assert.Equal(t, maas.StatusActive, orgPage.Items[0].Status)
	assert.Equal(t, "USD", orgPage.Items[0].Currency)
	assert.Equal(t, int64(500_000), orgPage.Items[0].AvailableQuota)

	// --- Option C: GET /api/maas/v1/admin/channels ---
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/channels?q=image&limit=25", ownerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/channels?q=image&limit=25", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "image", capturedChannelQuery)
	assert.Equal(t, 25, capturedChannelLimit)
	var chanResp struct {
		Items []ChannelPickerItem `json:"items"`
		Total int64               `json:"total"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &chanResp))
	require.Equal(t, int64(1), chanResp.Total)
	require.Len(t, chanResp.Items, 1)
	assert.Equal(t, 7, chanResp.Items[0].ID)
	assert.Equal(t, []string{"gpt-image-1", "dall-e-3"}, chanResp.Items[0].Models)

	// --- Option C: POST /api/maas/v1/organizations/:org/billing/stripe-checkout ---
	// Billing role is read-only and must be forbidden from starting checkout.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/billing/stripe-checkout", billingToken, nil, map[string]any{
		"amount_usd": 25.5,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// Invalid amount rejected with 400.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/billing/stripe-checkout", ownerToken, nil, map[string]any{
		"amount_usd": 0,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// Owner succeeds and receives checkout_url + session_id.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/billing/stripe-checkout", ownerToken, nil, map[string]any{
		"amount_usd":  49.99,
		"success_url": "https://console.example.com/maas?ok=1",
		"cancel_url":  "https://console.example.com/maas?cancel=1",
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var checkoutRes StripeCheckoutResult
	require.NoError(t, common.Unmarshal(envResp.Data, &checkoutRes))
	assert.Equal(t, "https://checkout.stripe.com/c/pay/cs_test_maas_123", checkoutRes.CheckoutURL)
	assert.Equal(t, "cs_test_maas_123", checkoutRes.SessionID)
	assert.Equal(t, org.PublicID, capturedStripeInput.OrganizationPublicID)
	assert.Equal(t, ownerUser.Id, capturedStripeInput.ActorUserID)
	assert.InDelta(t, 49.99, capturedStripeInput.AmountUSD, 0.0001)

	// Publish an image.generate catalog model + binding + sale/cost pricing + project keys.
	catSvc := maas.NewCatalogService(env.db)
	prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{
		ProductKey:   "p3-image-prod",
		Name:         "P3 Image Product",
		DeveloperKey: "openai",
		Status:       maas.CatalogStatusActive,
	})
	require.NoError(t, err)
	mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{
		PublicModelID: "p3-image-gen-1",
		ProductID:     prod.ID,
		Visibility:    maas.VisibilityPublic,
		Status:        maas.CatalogStatusActive,
	})
	require.NoError(t, err)
	imgSchema := `{"modalities":["image"],"operations":[{"operation":"image.generate","scenario":"image_generation","input_modalities":["text"],"output_modalities":["image"]}]}`
	rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{
		Revision:         "2026-12-05",
		CapabilitySchema: imgSchema,
		SchemaVersion:    1,
	})
	require.NoError(t, err)

	pricingSvc := maas.NewPricingService(env.db, nil)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:         maas.PriceKindSale,
		TargetType:   maas.PriceTargetModelRevision,
		TargetID:     rev.ID,
		Revision:     "sale-v1",
		Currency:     "USD",
		Unit:         "task",
		RoundingMode: maas.RoundingModeCeil,
		Expression:   `tier("base", image_count * 0.04)`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)

	rev, err = catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
		SalePriceRevisionID: &salePrice.ID,
		Validate:            true,
		ExpectedVersion:     rev.Version,
	})
	require.NoError(t, err)

	binding, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{
		OperationScenarios: []maas.OperationScenario{{Operation: maas.OperationImageGenerate, Scenario: "image_generation"}},
		ChannelID:          7,
		UpstreamModel:      "gpt-image-1",
		Protocol:           "openai_image",
		Status:             maas.CatalogStatusActive,
	})
	require.NoError(t, err)
	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:         maas.PriceKindCost,
		TargetType:   maas.PriceTargetEndpointBinding,
		TargetID:     binding.ID,
		Revision:     "cost-v1",
		Currency:     "USD",
		Unit:         "task",
		RoundingMode: maas.RoundingModeCeil,
		Expression:   `tier("base", image_count * 0.02)`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)
	binding, err = catSvc.UpdateBinding(t.Context(), binding.PublicID, maas.UpdateBindingInput{
		CostPriceRevisionID: &costPrice.ID,
		ExpectedVersion:     binding.Version,
	})
	require.NoError(t, err)
	nowUnix := time.Now().Unix()
	require.NoError(t, env.db.Create(&maas.CapabilityVerification{
		BindingID:         binding.ID,
		Operation:         maas.OperationImageGenerate,
		Scenario:          "image_generation",
		EvidenceKind:      maas.EvidenceKindContractTest,
		EvidenceRef:       "p3-httpapi-contract-test",
		ContractHash:      rev.SchemaHash,
		ConfigFingerprint: binding.ConfigFingerprint,
		Result:            maas.VerificationResultPassed,
		VerifiedAt:        nowUnix - 5,
		ExpiresAt:         nowUnix + 3600,
		CreatedAt:         nowUnix,
	}).Error)
	_, err = catSvc.PublishRevisionWithCAS(t.Context(), rev.PublicID, rev.Version)
	require.NoError(t, err)

	// Enable the image model in the project's model policy (fail-closed by default).
	rec, _ = env.doJSON(t, http.MethodPut, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies/"+mdl.PublicID, ownerToken, nil, map[string]any{
		"status":              maas.StatusActive,
		"operation_scenarios": []map[string]string{{"operation": maas.OperationImageGenerate, "scenario": "image_generation"}},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// Create two project keys (key1 and key2) in the same project.
	createKey := func(name string) maas.CreateProjectKeyResult {
		proof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
			ProjectID: proj.PublicID,
			Name:      name,
		})
		r, e := env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
			"X-Security-Proof": proof,
		}, map[string]any{
			"name": name,
			"scopes": []map[string]any{
				{
					"model_id":            mdl.PublicID,
					"operation_scenarios": []map[string]string{{"operation": maas.OperationImageGenerate, "scenario": "image_generation"}},
				},
			},
		})
		require.Equal(t, http.StatusCreated, r.Code)
		var out maas.CreateProjectKeyResult
		require.NoError(t, common.Unmarshal(e.Data, &out))
		return out
	}
	key1 := createKey("p3-key-1")
	key2 := createKey("p3-key-2")

	// --- P3 Assets: upload-intent -> signed PUT -> complete -> list/get -> download-url -> signed GET -> delete ---
	// Unauthenticated upload-intent rejected with 401.
	rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/assets/upload-intents", "", nil, map[string]any{
		"kind":      maas.AssetKindInput,
		"mime_type": "image/png",
	})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/assets/upload-intents", key1.RawKey, nil, map[string]any{
		"kind":       maas.AssetKindInput,
		"mime_type":  "image/png",
		"size_bytes": 11,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, cacheControlPrivateNoStore, rec.Header().Get("Cache-Control"))
	var intent maas.UploadIntentView
	require.NoError(t, common.Unmarshal(envResp.Data, &intent))
	require.NotEmpty(t, intent.Asset.PublicID)
	require.NotEmpty(t, intent.UploadToken)
	assert.Contains(t, intent.UploadURL, "/maas/v1/assets/"+intent.Asset.PublicID+"/upload?token=")

	// Signed upload without token fails 401.
	putReq := httptest.NewRequest(http.MethodPut, "/maas/v1/assets/"+intent.Asset.PublicID+"/upload", bytes.NewReader([]byte("hello-image")))
	putRec := httptest.NewRecorder()
	env.engine.ServeHTTP(putRec, putReq)
	assert.Equal(t, http.StatusUnauthorized, putRec.Code)

	// Signed upload with token (no Bearer header!) succeeds.
	putReq = httptest.NewRequest(http.MethodPut, intent.UploadURL, bytes.NewReader([]byte("hello-image")))
	putReq.Header.Set("Content-Type", "image/png")
	putRec = httptest.NewRecorder()
	env.engine.ServeHTTP(putRec, putReq)
	require.Equal(t, http.StatusOK, putRec.Code)

	// Complete upload.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/assets/"+intent.Asset.PublicID+"/complete", key1.RawKey, nil, map[string]any{
		"width":  512,
		"height": 512,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var completedAsset maas.AssetView
	require.NoError(t, common.Unmarshal(envResp.Data, &completedAsset))
	assert.Equal(t, maas.DeliveryStateReady, completedAsset.DeliveryState)
	assert.Equal(t, maas.AssetValidationValidated, completedAsset.ValidationState)
	assert.Equal(t, int64(11), completedAsset.SizeBytes)

	// List & Get assets.
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/assets?page=1&size=10", key1.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var assetPage maas.PageResponse[maas.AssetView]
	require.NoError(t, common.Unmarshal(envResp.Data, &assetPage))
	require.Equal(t, int64(1), assetPage.Total)
	assert.Equal(t, intent.Asset.PublicID, assetPage.Items[0].PublicID)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/assets/"+intent.Asset.PublicID, key1.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Issue download URL and fetch bytes via signed GET (no Bearer header!).
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/assets/"+intent.Asset.PublicID+"/download-url", key1.RawKey, nil, map[string]any{
		"audience": maas.AssetDownloadAudienceUser,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var dlView maas.DownloadURLView
	require.NoError(t, common.Unmarshal(envResp.Data, &dlView))
	assert.Contains(t, dlView.URL, "/maas/v1/assets/"+intent.Asset.PublicID+"/download?token=")

	dlReq := httptest.NewRequest(http.MethodGet, dlView.URL, nil)
	dlRec := httptest.NewRecorder()
	env.engine.ServeHTTP(dlRec, dlReq)
	require.Equal(t, http.StatusOK, dlRec.Code)
	assert.Equal(t, cacheControlPrivateNoStore, dlRec.Header().Get("Cache-Control"))
	assert.Equal(t, "nosniff", dlRec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "hello-image", dlRec.Body.String())

	// Delete asset.
	rec, _ = env.doJSON(t, http.MethodDelete, "/maas/v1/assets/"+intent.Asset.PublicID, key1.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/assets/"+intent.Asset.PublicID, key1.RawKey, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// --- P3 Jobs: POST /maas/v1/jobs, GET /maas/v1/jobs, GET /maas/v1/jobs/:job ---
	// Missing Idempotency-Key fails 400.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, nil, map[string]any{
		"model_id":    "p3-image-gen-1",
		"operation":   maas.OperationImageGenerate,
		"scenario":    "image_generation",
		"image_count": 2,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// Negative n and negative image_count fail 400 invalid_input.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p3-job-neg-n",
	}, map[string]any{
		"model_id":  "p3-image-gen-1",
		"operation": maas.OperationImageGenerate,
		"scenario":  "image_generation",
		"n":         -1,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p3-job-neg-count",
	}, map[string]any{
		"model_id":    "p3-image-gen-1",
		"operation":   maas.OperationImageGenerate,
		"scenario":    "image_generation",
		"image_count": -2,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// Valid async job creation with Idempotency-Key header returns 201.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p3-job-idem-1",
	}, map[string]any{
		"model_id":    "p3-image-gen-1",
		"operation":   maas.OperationImageGenerate,
		"scenario":    "image_generation",
		"image_count": 2,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, cacheControlPrivateNoStore, rec.Header().Get("Cache-Control"))
	var createdJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &createdJob))
	require.NotEmpty(t, createdJob.ID)
	assert.Equal(t, maas.OperationImageGenerate, createdJob.OperationType)
	assert.False(t, createdJob.Replayed)

	// Replaying same Idempotency-Key returns 200 with Replayed=true and same ID.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p3-job-idem-1",
	}, map[string]any{
		"model_id":    "p3-image-gen-1",
		"operation":   maas.OperationImageGenerate,
		"scenario":    "image_generation",
		"image_count": 2,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var replayedJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &replayedJob))
	assert.Equal(t, createdJob.ID, replayedJob.ID)
	assert.True(t, replayedJob.Replayed)

	// List jobs for key1.
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs?page=1&size=10", key1.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var jobsPage maas.PageResponse[maas.JobView]
	require.NoError(t, common.Unmarshal(envResp.Data, &jobsPage))
	require.Equal(t, int64(1), jobsPage.Total)
	assert.Equal(t, createdJob.ID, jobsPage.Items[0].ID)

	// Get job succeeds for key1, returns 404 for key2 (project-key isolation).
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+createdJob.ID, key1.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+createdJob.ID, key2.RawKey, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)
}

func TestMaaSP4VideoJobsCancelRetryCacheAndAdminReconcile(t *testing.T) {
	env := setupHTTPAPITest(t)

	_, rootToken, rootIdentity := env.createUserAndSession(t, "p4-root", common.RoleRootUser)
	ownerUser, ownerToken, ownerIdentity := env.createUserAndSession(t, "p4-owner", common.RoleCommonUser)
	viewerUser, viewerToken, _ := env.createUserAndSession(t, "p4-viewer", common.RoleCommonUser)

	// Create org, project, add viewer member, and fund org account.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "P4 Video Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "P4 Video Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	_, err := maas.NewTenantService(env.db).AddOrganizationMember(t.Context(), ownerUser.Id, org.PublicID, maas.AddOrganizationMemberInput{
		UserID: viewerUser.Id,
		Role:   maas.OrgRoleMember,
	})
	require.NoError(t, err)
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/members", ownerToken, nil, map[string]any{
		"user_id": viewerUser.Id,
		"role":    maas.ProjectRoleViewer,
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	ledgerSvc := maas.NewLedgerService(env.db, nil)
	_, err = ledgerSvc.Deposit(t.Context(), maas.DepositInput{
		BusinessKey:    "p4-httpapi-deposit-1",
		OrganizationID: org.ID,
		AmountQuota:    20_000_000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// Setup published video catalog model + binding + sale/cost pricing + verification.
	catSvc := maas.NewCatalogService(env.db)
	pricingSvc := maas.NewPricingService(env.db, nil)

	prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{
		ProductKey:   "p4-video-prod",
		Name:         "P4 Video Gen",
		DeveloperKey: "acme",
	})
	require.NoError(t, err)
	mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{
		ProductID:     prod.ID,
		PublicModelID: "p4-video-gen-1",
		Visibility:    maas.VisibilityPublic,
	})
	require.NoError(t, err)
	rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{
		Revision: "v1",
		CapabilitySchema: `{
			"modalities":["text","video"],
			"operations":[{"operation":"video.generate","scenario":"text_to_video","input_modalities":["text"],"output_modalities":["video"]}]
		}`,
		SchemaVersion: 1,
	})
	require.NoError(t, err)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:         maas.PriceKindSale,
		TargetType:   maas.PriceTargetModelRevision,
		TargetID:     rev.ID,
		Revision:     "sale-v1",
		Currency:     "USD",
		Unit:         "task",
		RoundingMode: maas.RoundingModeCeil,
		Expression:   `u("seconds") * 0.10`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)
	rev, err = catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
		SalePriceRevisionID: &salePrice.ID,
		Validate:            true,
		ExpectedVersion:     rev.Version,
	})
	require.NoError(t, err)
	binding, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{
		ChannelID:          21,
		UpstreamModel:      "sora-2",
		OperationScenarios: []maas.OperationScenario{{Operation: maas.OperationVideoGenerate, Scenario: "text_to_video"}},
		Protocol:           "openai_video",
		Status:             maas.CatalogStatusActive,
	})
	require.NoError(t, err)
	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:         maas.PriceKindCost,
		TargetType:   maas.PriceTargetEndpointBinding,
		TargetID:     binding.ID,
		Revision:     "cost-v1",
		Currency:     "USD",
		Unit:         "task",
		RoundingMode: maas.RoundingModeCeil,
		Expression:   `u("seconds") * 0.04`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)
	binding, err = catSvc.UpdateBinding(t.Context(), binding.PublicID, maas.UpdateBindingInput{
		CostPriceRevisionID: &costPrice.ID,
		ExpectedVersion:     binding.Version,
	})
	require.NoError(t, err)
	nowUnix := time.Now().Unix()
	require.NoError(t, env.db.Create(&maas.CapabilityVerification{
		BindingID:         binding.ID,
		Operation:         maas.OperationVideoGenerate,
		Scenario:          "text_to_video",
		EvidenceKind:      maas.EvidenceKindContractTest,
		EvidenceRef:       "p4-httpapi-contract-test",
		ContractHash:      rev.SchemaHash,
		ConfigFingerprint: binding.ConfigFingerprint,
		Result:            maas.VerificationResultPassed,
		VerifiedAt:        nowUnix - 5,
		ExpiresAt:         nowUnix + 3600,
		CreatedAt:         nowUnix,
	}).Error)
	_, err = catSvc.PublishRevisionWithCAS(t.Context(), rev.PublicID, rev.Version)
	require.NoError(t, err)

	rec, _ = env.doJSON(t, http.MethodPut, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies/"+mdl.PublicID, ownerToken, nil, map[string]any{
		"status":              maas.StatusActive,
		"operation_scenarios": []map[string]string{{"operation": maas.OperationVideoGenerate, "scenario": "text_to_video"}},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	createKey := func(name string) maas.CreateProjectKeyResult {
		proof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
			ProjectID: proj.PublicID,
			Name:      name,
		})
		r, e := env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
			"X-Security-Proof": proof,
		}, map[string]any{
			"name": name,
			"scopes": []map[string]any{
				{
					"model_id":            mdl.PublicID,
					"operation_scenarios": []map[string]string{{"operation": maas.OperationVideoGenerate, "scenario": "text_to_video"}},
				},
			},
		})
		require.Equal(t, http.StatusCreated, r.Code)
		var out maas.CreateProjectKeyResult
		require.NoError(t, common.Unmarshal(e.Data, &out))
		return out
	}
	key1 := createKey("p4-key-1")
	key2 := createKey("p4-key-2")

	// 1. Video job create via POST /maas/v1/jobs (reject out-of-bounds duration, accept valid duration_seconds).
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p4-vid-bad-dur",
	}, map[string]any{
		"model_id":         "p4-video-gen-1",
		"operation":        maas.OperationVideoGenerate,
		"scenario":         "text_to_video",
		"duration_seconds": 301,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p4-vid-1",
	}, map[string]any{
		"model_id":         "p4-video-gen-1",
		"operation":        maas.OperationVideoGenerate,
		"scenario":         "text_to_video",
		"duration_seconds": 5,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var vidJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &vidJob))
	require.NotEmpty(t, vidJob.ID)
	assert.Equal(t, maas.OperationVideoGenerate, vidJob.OperationType)
	assert.Equal(t, 3, vidJob.PollAfterSeconds)

	// 2. GET /maas/v1/jobs/:job emits ETag & X-MaaS-Poll-After, supports 304 Not Modified,
	//    and enforces ProjectKey isolation strictly BEFORE 304 even on cache hit.
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+vidJob.ID, key1.RawKey, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	etag := rec.Header().Get("ETag")
	require.Equal(t, fmt.Sprintf(`W/"%s-v%d"`, vidJob.ID, vidJob.Version), etag)
	assert.Equal(t, "3", rec.Header().Get("X-MaaS-Poll-After"))

	rec, _ = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+vidJob.ID, key1.RawKey, map[string]string{
		"If-None-Match": etag,
	}, nil)
	assert.Equal(t, http.StatusNotModified, rec.Code)
	assert.Equal(t, etag, rec.Header().Get("ETag"))

	// key2 in the same project MUST receive 404 even with matching If-None-Match on warm cache!
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+vidJob.ID, key2.RawKey, map[string]string{
		"If-None-Match": etag,
	}, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	// 3. POST /maas/v1/jobs/:job/cancel: viewer forbidden, key2 not found, key1 transitions to cancel_requested & invalidates cache.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+vidJob.ID+"/cancel?project_id="+proj.PublicID, viewerToken, nil, map[string]any{"reason": "viewer attempt"})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+vidJob.ID+"/cancel", key2.RawKey, nil, map[string]any{"reason": "other key"})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+vidJob.ID+"/cancel", key1.RawKey, nil, map[string]any{"reason": "user requested"})
	require.Equal(t, http.StatusOK, rec.Code)
	var cancelledJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &cancelledJob))
	assert.Equal(t, maas.ExecStateCancelRequested, cancelledJob.ExecutionState)
	assert.Greater(t, cancelledJob.Version, vidJob.Version)

	// Old ETag must NOT return 304 after cancel invalidated the cache.
	rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+vidJob.ID, key1.RawKey, map[string]string{
		"If-None-Match": etag,
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotEqual(t, etag, rec.Header().Get("ETag"))

	// 4. Create second video job, mark outcome_unknown -> retry MUST be blocked (409).
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p4-vid-unknown-1",
	}, map[string]any{
		"model_id":  "p4-video-gen-1",
		"operation": maas.OperationVideoGenerate,
		"scenario":  "text_to_video",
		"seconds":   6,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var unknownJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &unknownJob))

	var unknownAttempt maas.OperationAttempt
	require.NoError(t, env.db.Where("operation_id = ?", unknownJob.OperationID).First(&unknownAttempt).Error)
	jobSvc := maas.NewJobService(env.db, nil)
	require.NoError(t, jobSvc.MarkJobOutcomeUnknown(t.Context(), org.ID, unknownJob.OperationID, unknownAttempt.ID, "provider submit timeout"))

	// Retry missing Idempotency-Key -> 400.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+unknownJob.ID+"/retry", key1.RawKey, nil, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Retry on outcome_unknown -> 409 conflict!
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+unknownJob.ID+"/retry", key1.RawKey, map[string]string{
		"Idempotency-Key": "p4-retry-blocked-1",
	}, nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	// 5. Admin Step-Up MFA reconcile-unknown:
	//    - Non-admin forbidden (403).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/"+unknownJob.ID+"/reconcile-unknown", ownerToken, nil, map[string]any{
		"decision": "confirm_failed_release",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	//    - Pre-check BEFORE consuming proof: calling on non-outcome_unknown op returns 409 without consuming proof.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/"+vidJob.ID+"/reconcile-unknown", rootToken, nil, map[string]any{
		"decision": "confirm_failed_release",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)

	//    - Missing Step-Up proof on outcome_unknown op returns 403 SECURITY_PROOF_REQUIRED.
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/"+unknownJob.ID+"/reconcile-unknown", rootToken, nil, map[string]any{
		"decision": "confirm_failed_release",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	//    - Valid Step-Up proof succeeds (confirm_failed_release -> failed).
	reconcileProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingOperationReconcile, service.MaaSBillingOperationReconcileContext{
		OperationID: unknownJob.ID,
		Decision:    "confirm_failed_release",
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/"+unknownJob.ID+"/reconcile-unknown", rootToken, map[string]string{
		"X-Security-Proof": reconcileProof,
	}, map[string]any{
		"decision":      "confirm_failed_release",
		"evidence_note": "provider confirmed task not accepted",
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var reconciledJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &reconciledJob))
	assert.Equal(t, maas.ExecStateFailed, reconciledJob.ExecutionState)
	assert.Equal(t, 0, reconciledJob.PollAfterSeconds)

	// 6. Now that unknownJob is confirmed failed, POST /maas/v1/jobs/:job/retry succeeds (201) and replays (200).
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+unknownJob.ID+"/retry", key1.RawKey, map[string]string{
		"Idempotency-Key": "p4-retry-allowed-1",
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var retriedJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &retriedJob))
	assert.NotEqual(t, unknownJob.ID, retriedJob.ID)
	assert.Equal(t, unknownJob.OperationID, retriedJob.ParentOperationID)
	assert.Equal(t, 1, retriedJob.RetryNo)
	assert.False(t, retriedJob.Replayed)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+unknownJob.ID+"/retry", key1.RawKey, map[string]string{
		"Idempotency-Key": "p4-retry-allowed-1",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var replayedRetry maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &replayedRetry))
	assert.Equal(t, retriedJob.ID, replayedRetry.ID)
	assert.True(t, replayedRetry.Replayed)
}

func TestMaaSP5AudioJobsCreateReplayAndRetrieve(t *testing.T) {
	env := setupHTTPAPITest(t)

	_, ownerToken, ownerIdentity := env.createUserAndSession(t, "p5-owner", common.RoleCommonUser)

	// Create org, project, and fund org account.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "P5 Audio Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{
		"name": "P5 Audio Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj projectSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	ledgerSvc := maas.NewLedgerService(env.db, nil)
	_, err := ledgerSvc.Deposit(t.Context(), maas.DepositInput{
		BusinessKey:    "p5-httpapi-deposit-1",
		OrganizationID: org.ID,
		AmountQuota:    20_000_000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	// Setup published audio catalog model supporting both audio.synthesize & audio.transcribe.
	catSvc := maas.NewCatalogService(env.db)
	pricingSvc := maas.NewPricingService(env.db, nil)

	prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{
		ProductKey:   "p5-audio-prod",
		Name:         "P5 Audio Suite",
		DeveloperKey: "acme",
	})
	require.NoError(t, err)
	mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{
		ProductID:     prod.ID,
		PublicModelID: "p5-audio-1",
		Visibility:    maas.VisibilityPublic,
	})
	require.NoError(t, err)
	rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{
		Revision: "v1",
		CapabilitySchema: `{
			"modalities":["text","audio"],
			"operations":[
				{"operation":"audio.synthesize","scenario":"default","input_modalities":["text"],"output_modalities":["audio"]},
				{"operation":"audio.transcribe","scenario":"default","input_modalities":["audio"],"output_modalities":["text"]}
			]
		}`,
		SchemaVersion: 1,
	})
	require.NoError(t, err)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:         maas.PriceKindSale,
		TargetType:   maas.PriceTargetModelRevision,
		TargetID:     rev.ID,
		Revision:     "sale-v1",
		Currency:     "USD",
		Unit:         maas.PriceUnitAudio,
		RoundingMode: maas.RoundingModeCeil,
		Expression:   `u("characters") * 0.000015 + u("audio_seconds") * 0.0001`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)
	rev, err = catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
		SalePriceRevisionID: &salePrice.ID,
		Validate:            true,
		ExpectedVersion:     rev.Version,
	})
	require.NoError(t, err)
	binding, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{
		ChannelID:     31,
		UpstreamModel: "gpt-4o-audio",
		OperationScenarios: []maas.OperationScenario{
			{Operation: maas.OperationAudioSynthesize, Scenario: maas.DefaultScenario},
			{Operation: maas.OperationAudioTranscribe, Scenario: maas.DefaultScenario},
		},
		Protocol: "openai_audio",
		Status:   maas.CatalogStatusActive,
	})
	require.NoError(t, err)
	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:         maas.PriceKindCost,
		TargetType:   maas.PriceTargetEndpointBinding,
		TargetID:     binding.ID,
		Revision:     "cost-v1",
		Currency:     "USD",
		Unit:         maas.PriceUnitAudio,
		RoundingMode: maas.RoundingModeCeil,
		Expression:   `u("characters") * 0.000005 + u("audio_seconds") * 0.00005`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)
	binding, err = catSvc.UpdateBinding(t.Context(), binding.PublicID, maas.UpdateBindingInput{
		CostPriceRevisionID: &costPrice.ID,
		ExpectedVersion:     binding.Version,
	})
	require.NoError(t, err)
	nowUnix := time.Now().Unix()
	for _, op := range []string{maas.OperationAudioSynthesize, maas.OperationAudioTranscribe} {
		require.NoError(t, env.db.Create(&maas.CapabilityVerification{
			BindingID:         binding.ID,
			Operation:         op,
			Scenario:          maas.DefaultScenario,
			EvidenceKind:      maas.EvidenceKindContractTest,
			EvidenceRef:       "p5-httpapi-contract-test-" + op,
			ContractHash:      rev.SchemaHash,
			ConfigFingerprint: binding.ConfigFingerprint,
			Result:            maas.VerificationResultPassed,
			VerifiedAt:        nowUnix - 5,
			ExpiresAt:         nowUnix + 3600,
			CreatedAt:         nowUnix,
		}).Error)
	}
	_, err = catSvc.PublishRevisionWithCAS(t.Context(), rev.PublicID, rev.Version)
	require.NoError(t, err)

	rec, _ = env.doJSON(t, http.MethodPut, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies/"+mdl.PublicID, ownerToken, nil, map[string]any{
		"status": maas.StatusActive,
		"operation_scenarios": []map[string]string{
			{"operation": maas.OperationAudioSynthesize, "scenario": maas.DefaultScenario},
			{"operation": maas.OperationAudioTranscribe, "scenario": maas.DefaultScenario},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	createKey := func(name string) maas.CreateProjectKeyResult {
		proof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{
			ProjectID: proj.PublicID,
			Name:      name,
		})
		r, e := env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{
			"X-Security-Proof": proof,
		}, map[string]any{
			"name": name,
			"scopes": []map[string]any{
				{
					"model_id": mdl.PublicID,
					"operation_scenarios": []map[string]string{
						{"operation": maas.OperationAudioSynthesize, "scenario": maas.DefaultScenario},
						{"operation": maas.OperationAudioTranscribe, "scenario": maas.DefaultScenario},
					},
				},
			},
		})
		require.Equal(t, http.StatusCreated, r.Code)
		var out maas.CreateProjectKeyResult
		require.NoError(t, common.Unmarshal(e.Data, &out))
		return out
	}
	key1 := createKey("p5-key-1")
	key2 := createKey("p5-key-2")

	// 1. audio.synthesize: reject missing/empty input (400), ignore spoofed input_characters, accept valid input (201), replay (200).
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p5-tts-missing-input",
	}, map[string]any{
		"model_id":         "p5-audio-1",
		"operation":        maas.OperationAudioSynthesize,
		"input_characters": 1200,
		"voice":            "alloy",
		"format":           "mp3",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	ttsText := strings.Repeat("你a", 600) // 1200 UTF-8 runes (2400 bytes)
	require.Equal(t, 1200, utf8.RuneCountInString(ttsText))
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p5-tts-job-1",
	}, map[string]any{
		"model_id":         "p5-audio-1",
		"operation":        maas.OperationAudioSynthesize,
		"input":            ttsText,
		"input_characters": 1, // untrusted client spoof ignored
		"voice":            "alloy",
		"format":           "mp3",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var ttsJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &ttsJob))
	require.NotEmpty(t, ttsJob.ID)
	assert.Equal(t, maas.OperationAudioSynthesize, ttsJob.OperationType)
	assert.False(t, ttsJob.Replayed)
	// 1200 runes * $0.000015 * 500,000 quota/USD (ceil) >= 9,000 quota (NOT spoofed 1 rune = 8 quota).
	assert.GreaterOrEqual(t, ttsJob.MaxChargeQuota, int64(9000))

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p5-tts-job-1",
	}, map[string]any{
		"model_id":         "p5-audio-1",
		"operation":        maas.OperationAudioSynthesize,
		"input":            ttsText,
		"input_characters": 1,
		"voice":            "alloy",
		"format":           "mp3",
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var ttsReplay maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &ttsReplay))
	assert.Equal(t, ttsJob.ID, ttsReplay.ID)
	assert.True(t, ttsReplay.Replayed)

	// 2. audio.transcribe: upload a ready WAV asset (90s metadata) and verify spoofed client audio_duration_seconds=1 is ignored.
	wavBytes := buildTestWAVBytes(64000)
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/assets/upload-intents", key1.RawKey, nil, map[string]any{
		"kind":       maas.AssetKindInput,
		"mime_type":  "audio/wav",
		"size_bytes": len(wavBytes),
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var asrIntent maas.UploadIntentView
	require.NoError(t, common.Unmarshal(envResp.Data, &asrIntent))

	putReq := httptest.NewRequest(http.MethodPut, asrIntent.UploadURL, bytes.NewReader(wavBytes))
	putReq.Header.Set("Content-Type", "audio/wav")
	putRec := httptest.NewRecorder()
	env.engine.ServeHTTP(putRec, putReq)
	require.Equal(t, http.StatusOK, putRec.Code)

	rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/assets/"+asrIntent.Asset.PublicID+"/complete", key1.RawKey, nil, map[string]any{
		"duration_ms": 90_000,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", key1.RawKey, map[string]string{
		"Idempotency-Key": "p5-asr-job-1",
	}, map[string]any{
		"model_id":               "p5-audio-1",
		"operation":              maas.OperationAudioTranscribe,
		"input_asset_ids":        []string{asrIntent.Asset.PublicID},
		"audio_duration_seconds": 1, // untrusted client spoof ignored
		"audio_bytes":            1, // untrusted client spoof ignored
		"format":                 "json",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var asrJob maas.JobView
	require.NoError(t, common.Unmarshal(envResp.Data, &asrJob))
	require.NotEmpty(t, asrJob.ID)
	assert.Equal(t, maas.OperationAudioTranscribe, asrJob.OperationType)
	assert.False(t, asrJob.Replayed)
	// Derived from stored asset (90s -> 4,500 quota), never 1s (50 quota).
	assert.GreaterOrEqual(t, asrJob.MaxChargeQuota, int64(4500))

	// 3. GET /maas/v1/jobs/:job succeeds for key1 (with ETag/poll headers) and returns 404 for key2.
	for _, job := range []maas.JobView{ttsJob, asrJob} {
		rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+job.ID, key1.RawKey, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.NotEmpty(t, rec.Header().Get("ETag"))
		assert.Equal(t, "3", rec.Header().Get("X-MaaS-Poll-After"))
		var fetched maas.JobView
		require.NoError(t, common.Unmarshal(envResp.Data, &fetched))
		assert.Equal(t, job.ID, fetched.ID)
		assert.Equal(t, job.OperationType, fetched.OperationType)

		rec, envResp = env.doJSON(t, http.MethodGet, "/maas/v1/jobs/"+job.ID, key2.RawKey, nil, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, "not_found", envResp.Code)
	}
}

func TestMaaSP6StatementsVendorReconcileAndLegacyMigration(t *testing.T) {
	env := setupHTTPAPITest(t)

	_, rootToken, rootIdentity := env.createUserAndSession(t, "p6-root", common.RoleRootUser)
	_, ownerToken, _ := env.createUserAndSession(t, "p6-owner", common.RoleCommonUser)
	_, outsiderToken, _ := env.createUserAndSession(t, "p6-outsider", common.RoleCommonUser)

	// Verify PATs are blocked from the two new session-only Step-Up scopes.
	rootPAT := env.createScopedPAT(t, rootIdentity.UserID, "p6-root-pat", []string{
		service.AccessTokenScopeOf(authz.MaaSBillingRead),
		service.AccessTokenScopeOf(authz.MaaSBillingWrite),
	})
	for _, scope := range []string{
		service.VerificationScopeMaaSBillingVendorApprove,
		service.VerificationScopeMaaSBillingMigrate,
	} {
		tokScope, listed := service.AccessTokenVerificationScope(scope)
		assert.True(t, listed, "scope %s must be listed in accessTokenVerificationScopes", scope)
		assert.Empty(t, tokScope, "scope %s must remain session-only", scope)
	}

	// Create org and seed initial deposit + billing activity.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{
		"name": "P6 Statements Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org orgSummary
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	// PAT cannot call P6 routes (session-only).
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/vendor-reconciliation/batches", rootPAT, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 1. Legacy Balance Migration (Step-Up MFA pre-checks + create + idempotent replay).
	legacyUser := &model.User{
		Id:          1001,
		Username:    "p6-legacy-1001",
		Password:    "hashed-password-placeholder",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		Quota:       10_000_000,
		AuthVersion: 1,
		AffCode:     "aff-p6-legacy-1001",
	}
	require.NoError(t, env.db.Create(legacyUser).Error)

	//    - Missing org returns 404 BEFORE consuming Step-Up proof.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/org_does_not_exist/billing/migrate-legacy-balance", rootToken, nil, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	//    - Invalid funding_source returns 400 BEFORE consuming Step-Up proof.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, nil, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"funding_source":    "invalid_source",
		"responsible_party": "finance-ops",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	//    - Valid input without Step-Up proof returns 403 SECURITY_PROOF_REQUIRED.
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, nil, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"currency":          "USD",
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
		"reference_note":    "initial migration",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	//    - Valid Step-Up proof is PRESERVED when currency mismatches existing/default ("USD") account or note exceeds 4096 bytes.
	migrateProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingMigrate, service.MaaSBillingMigrateContext{
		OrganizationID: org.PublicID,
		AmountQuota:    5_000_000,
		LegacyUserID:   1001,
		FundingSource:  maas.LegacyFundingSourcePaid,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
		"X-Security-Proof": migrateProof,
	}, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"currency":          "EUR",
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
		"reference_note":    "wrong currency should not burn proof",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
		"X-Security-Proof": migrateProof,
	}, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"currency":          "USD",
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
		"reference_note":    strings.Repeat("x", 4097),
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	//    - Same unburned Step-Up proof now migrates legacy balance (201).
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
		"X-Security-Proof": migrateProof,
	}, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"currency":          "USD",
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
		"reference_note":    "initial migration",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var migRes maas.LegacyBalanceMigrationResult
	require.NoError(t, common.Unmarshal(envResp.Data, &migRes))
	assert.Equal(t, int64(5_000_000), migRes.AmountQuota)
	assert.Equal(t, int64(5_000_000), migRes.AvailableAfter)
	assert.False(t, migRes.Replayed)

	//    - Existing bizKey intent mismatch (different amount_quota) returns 409 BEFORE Step-Up proof check.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, nil, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      9_999_999,
		"currency":          "USD",
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "billing_intent_mismatch", envResp.Code)

	//    - Re-running with fresh proof replays idempotently (200, balance unchanged).
	migrateProof2 := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingMigrate, service.MaaSBillingMigrateContext{
		OrganizationID: org.PublicID,
		AmountQuota:    5_000_000,
		LegacyUserID:   1001,
		FundingSource:  maas.LegacyFundingSourcePaid,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
		"X-Security-Proof": migrateProof2,
	}, map[string]any{
		"legacy_user_id":    1001,
		"amount_quota":      5_000_000,
		"currency":          "USD",
		"funding_source":    maas.LegacyFundingSourcePaid,
		"responsible_party": "finance-ops",
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var migReplay maas.LegacyBalanceMigrationResult
	require.NoError(t, common.Unmarshal(envResp.Data, &migReplay))
	assert.True(t, migReplay.Replayed)
	assert.Equal(t, migRes.BusinessKey, migReplay.BusinessKey)
	assert.Equal(t, int64(5_000_000), migReplay.AvailableAfter)

	// 2. Admin Monthly Statement Seal + Tenant List/Get/Download.
	periodKey := time.Now().UTC().Format("2006-01")
	watermark := time.Now().UTC().Unix()
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/statements/seal", rootToken, nil, map[string]any{
		"period_key":          periodKey,
		"currency":            "USD",
		"business_timezone":   "UTC",
		"cutoff_watermark_at": watermark,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var sealedStmt maas.MonthlyStatementView
	require.NoError(t, common.Unmarshal(envResp.Data, &sealedStmt))
	require.NotEmpty(t, sealedStmt.PublicID)
	assert.Equal(t, maas.StatementStatusSealed, sealedStmt.Status)
	assert.Equal(t, int64(5_000_000), sealedStmt.DepositsQuota)
	assert.False(t, sealedStmt.Replayed)

	//    - Sealing again with the same watermark replays idempotently (200).
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/statements/seal", rootToken, nil, map[string]any{
		"period_key":          periodKey,
		"currency":            "USD",
		"business_timezone":   "UTC",
		"cutoff_watermark_at": watermark,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var replayedStmt maas.MonthlyStatementView
	require.NoError(t, common.Unmarshal(envResp.Data, &replayedStmt))
	assert.True(t, replayedStmt.Replayed)
	assert.Equal(t, sealedStmt.PublicID, replayedStmt.PublicID)
	assert.Equal(t, sealedStmt.ContentSHA256, replayedStmt.ContentSHA256)

	//    - Non-member outsider gets 404 (anti-enumeration) from tenant statement endpoints.
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/statements", outsiderToken, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	//    - Org owner lists statements.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/statements?period_key="+periodKey, ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var stmtPage PageResponse[maas.MonthlyStatementView]
	require.NoError(t, common.Unmarshal(envResp.Data, &stmtPage))
	require.Len(t, stmtPage.Items, 1)
	assert.Equal(t, sealedStmt.PublicID, stmtPage.Items[0].PublicID)

	//    - Org owner gets single statement.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/statements/"+sealedStmt.PublicID, ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var fetchedStmt maas.MonthlyStatementView
	require.NoError(t, common.Unmarshal(envResp.Data, &fetchedStmt))
	assert.Equal(t, sealedStmt.PublicID, fetchedStmt.PublicID)
	assert.Equal(t, sealedStmt.ContentSHA256, fetchedStmt.ContentSHA256)

	//    - Org owner downloads immutable sealed JSON with exact security & ETag headers.
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID+"/billing/statements/"+sealedStmt.PublicID+"/download", ownerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "sandbox; default-src 'none'", rec.Header().Get("Content-Security-Policy"))
	assert.Equal(t, fmt.Sprintf(`attachment; filename="%s.json"`, sealedStmt.PublicID), rec.Header().Get("Content-Disposition"))
	assert.Equal(t, fmt.Sprintf(`"%s"`, sealedStmt.ContentSHA256), rec.Header().Get("ETag"))
	assert.Equal(t, sealedStmt.CanonicalPayload, rec.Body.String())

	// 3. Admin Vendor Procurement Reconciliation Batch Import, List, Get & Item Approval (Step-Up MFA).
	importPayload := map[string]any{
		"vendor_account":   "openai-prod-acct",
		"period_key":       periodKey,
		"import_batch_key": "batch-2026-11-01",
		"currency":         "USD",
		"source_currency":  "USD",
		"evidence_ref":     "s3://finance-bills/openai-nov.csv",
		"items": []map[string]any{
			{
				"line_key":            "line-001",
				"match_mode":          maas.VendorMatchModeAttempt,
				"provider_request_id": "req-unmatched-001",
				"model_name":          "gpt-4o",
				"vendor_currency":     "USD",
				"vendor_amount_str":   "1.50",
				"vendor_cost_quota":   750_000,
			},
		},
	}
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/batches", rootToken, nil, importPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var batchView maas.VendorReconciliationBatchView
	require.NoError(t, common.Unmarshal(envResp.Data, &batchView))
	require.NotEmpty(t, batchView.PublicID)
	assert.Equal(t, 1, batchView.TotalItems)
	assert.False(t, batchView.Replayed)

	//    - Re-importing the same batch key replays idempotently (200).
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/batches", rootToken, nil, importPayload)
	require.Equal(t, http.StatusOK, rec.Code)
	var batchReplay maas.VendorReconciliationBatchView
	require.NoError(t, common.Unmarshal(envResp.Data, &batchReplay))
	assert.True(t, batchReplay.Replayed)
	assert.Equal(t, batchView.PublicID, batchReplay.PublicID)

	//    - List vendor batches.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/vendor-reconciliation/batches?vendor_account=openai-prod-acct", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var batchList PageResponse[maas.VendorReconciliationBatchView]
	require.NoError(t, common.Unmarshal(envResp.Data, &batchList))
	require.Len(t, batchList.Items, 1)
	assert.Equal(t, batchView.PublicID, batchList.Items[0].PublicID)

	//    - Get vendor batch detail with items.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/vendor-reconciliation/batches/"+batchView.PublicID, rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var batchDetail vendorBatchDetailResponse
	require.NoError(t, common.Unmarshal(envResp.Data, &batchDetail))
	require.NotNil(t, batchDetail.Batch)
	assert.Equal(t, batchView.PublicID, batchDetail.Batch.PublicID)
	require.Len(t, batchDetail.Items, 1)
	item := batchDetail.Items[0]

	//    - Approve pre-check BEFORE Step-Up MFA: nonexistent item -> 404; wrong expected_version -> 409.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/items/vri_missing/approve", rootToken, nil, map[string]any{
		"decision":         maas.VendorApprovalDecisionApprove,
		"expected_version": 1,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/items/"+item.PublicID+"/approve", rootToken, nil, map[string]any{
		"decision":         maas.VendorApprovalDecisionApprove,
		"expected_version": 99,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "version_conflict", envResp.Code)

	//    - Oversized evidence_note (> 4096 bytes) returns 400 BEFORE Step-Up MFA check.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/items/"+item.PublicID+"/approve", rootToken, nil, map[string]any{
		"decision":         maas.VendorApprovalDecisionApprove,
		"expected_version": item.Version,
		"evidence_note":    strings.Repeat("n", 4097),
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	//    - Missing Step-Up proof on valid pending item -> 403 SECURITY_PROOF_REQUIRED.
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/items/"+item.PublicID+"/approve", rootToken, nil, map[string]any{
		"decision":         maas.VendorApprovalDecisionApprove,
		"expected_version": item.Version,
		"evidence_note":    "confirmed against vendor invoice",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	//    - Snapshot customer wallet balance & ledger count BEFORE vendor approval.
	var acctBefore maas.BillingAccount
	require.NoError(t, env.db.Where("organization_id = ?", org.ID).First(&acctBefore).Error)
	var ledgerCountBefore int64
	require.NoError(t, env.db.Model(&maas.LedgerEntry{}).Where("organization_id = ?", org.ID).Count(&ledgerCountBefore).Error)

	//    - Approve with valid Step-Up MFA proof succeeds (200) and appends procurement adjustment ONLY.
	approveProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingVendorApprove, service.MaaSBillingVendorApproveContext{
		ItemID:   item.PublicID,
		Decision: maas.VendorApprovalDecisionApprove,
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/items/"+item.PublicID+"/approve", rootToken, map[string]string{
		"X-Security-Proof": approveProof,
	}, map[string]any{
		"decision":         maas.VendorApprovalDecisionApprove,
		"expected_version": item.Version,
		"evidence_note":    "confirmed against vendor invoice",
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var approvedItem maas.VendorReconciliationItemView
	require.NoError(t, common.Unmarshal(envResp.Data, &approvedItem))
	assert.Equal(t, maas.VendorApprovalStatusApproved, approvedItem.ApprovalStatus)
	assert.Greater(t, approvedItem.AdjustmentChargeRecordID, int64(0))
	assert.False(t, approvedItem.Replayed)

	//    - Verify ZERO customer billing account / ledger mutation.
	var acctAfter maas.BillingAccount
	require.NoError(t, env.db.Where("organization_id = ?", org.ID).First(&acctAfter).Error)
	var ledgerCountAfter int64
	require.NoError(t, env.db.Model(&maas.LedgerEntry{}).Where("organization_id = ?", org.ID).Count(&ledgerCountAfter).Error)
	assert.Equal(t, acctBefore.AvailableQuota, acctAfter.AvailableQuota)
	assert.Equal(t, ledgerCountBefore, ledgerCountAfter)

	//    - Conflicting decision ("reject" after already approved) returns 409 BEFORE consuming proof.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/vendor-reconciliation/items/"+item.PublicID+"/approve", rootToken, nil, map[string]any{
		"decision": maas.VendorApprovalDecisionReject,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)
}

func TestGASprint1SecurityRBACAuditHydrationAndDepositPreChecks(t *testing.T) {
	type auditEvent struct {
		actorUserID int
		method      string
		path        string
		statusCode  int
		requestID   string
	}
	var audited []auditEvent
	env := setupHTTPAPITest(t, ControlRouteOptions{
		AuditRecorder: func(_ context.Context, actorUserID int, method, path string, statusCode int, requestID string) {
			audited = append(audited, auditEvent{
				actorUserID: actorUserID,
				method:      method,
				path:        path,
				statusCode:  statusCode,
				requestID:   requestID,
			})
		},
	})
	wasMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() {
		common.IsMasterNode = wasMaster
	})
	require.NoError(t, env.db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(env.db))

	rootUser, rootToken, _ := env.createUserAndSession(t, "ga1-root", common.RoleRootUser)
	catalogAdmin, catalogAdminToken, _ := env.createUserAndSession(t, "ga1-catalog-admin", common.RoleAdminUser)
	billingWriter, billingWriterToken, _ := env.createUserAndSession(t, "ga1-billing-writer", common.RoleAdminUser)
	billingPublisher, billingPublisherToken, _ := env.createUserAndSession(t, "ga1-billing-publisher", common.RoleAdminUser)

	// catalogAdmin has full maas.catalog:* (including Publish) but NO maas.billing:*.
	require.NoError(t, authz.SetUserPermissions(catalogAdmin.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionRead:    true,
			authz.ActionWrite:   true,
			authz.ActionPublish: true,
		},
	}))
	// billingWriter has catalog:write + billing:write, but NOT billing:publish.
	require.NoError(t, authz.SetUserPermissions(billingWriter.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionRead:  true,
			authz.ActionWrite: true,
		},
		authz.ResourceMaaSBilling: {
			authz.ActionRead:  true,
			authz.ActionWrite: true,
		},
	}))
	// billingPublisher has catalog:write + billing:write + billing:publish.
	require.NoError(t, authz.SetUserPermissions(billingPublisher.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionRead:  true,
			authz.ActionWrite: true,
		},
		authz.ResourceMaaSBilling: {
			authz.ActionRead:    true,
			authz.ActionWrite:   true,
			authz.ActionPublish: true,
		},
	}))

	// --- P1 #10: Audit Trail Middleware ---
	// GET requests must NOT be recorded; POST mutations MUST be recorded.
	rec, _ := env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, audited)

	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", rootToken, nil, map[string]any{
		"name": "GA1 Org",
		"slug": "ga1-org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org maas.Organization
	require.NoError(t, common.Unmarshal(envResp.Data, &org))
	require.Len(t, audited, 1)
	assert.Equal(t, rootUser.Id, audited[0].actorUserID)
	assert.Equal(t, http.MethodPost, audited[0].method)
	assert.Equal(t, "/api/maas/v1/organizations", audited[0].path)
	assert.Equal(t, http.StatusCreated, audited[0].statusCode)
	assert.NotEmpty(t, audited[0].requestID)

	// --- Step-Up Pre-Checks on createOrgDeposit ---
	// 1. AmountQuota > MaxWalletQuota fails with 400 BEFORE Step-Up MFA check.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, nil, map[string]any{
		"business_key": "dep-too-large",
		"amount_quota": int64(common.MaxWalletQuota) + 1,
		"currency":     "USD",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// 2. Currency mismatch against default USD (when no BillingAccount exists yet) fails with 400 BEFORE Step-Up MFA.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, nil, map[string]any{
		"business_key": "dep-bad-currency",
		"amount_quota": 1000,
		"currency":     "EUR",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// 3. Valid amount & matching currency reaches Step-Up MFA check (403 SECURITY_PROOF_REQUIRED).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, nil, map[string]any{
		"business_key": "dep-valid-needs-proof",
		"amount_quota": 1000,
		"currency":     "USD",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	// --- P1 #9: maas.billing RBAC on Subsidy & Cost Controls ---
	catSvc := maas.NewCatalogService(env.db)
	prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{
		ProductKey:   "ga1-prod",
		Name:         "GA1 Product",
		DeveloperKey: "acme",
	})
	require.NoError(t, err)
	mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{
		PublicModelID: "acme/ga1-model",
		ProductID:     prod.ID,
		Visibility:    maas.VisibilityPublic,
	})
	require.NoError(t, err)
	rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{
		Revision:         "v1",
		CapabilitySchema: `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`,
		SchemaVersion:    1,
	})
	require.NoError(t, err)

	pricingSvc := maas.NewPricingService(env.db, nil)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindSale,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "sale-ga1",
		Expression: `tier("base", p * 2 + c * 6)`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)

	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindCost,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "cost-ga1",
		Expression: `tier("base", p * 1 + c * 3)`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)

	// catalogAdmin (with catalog:publish but no billing:write) cannot set sale_price_revision_id.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, catalogAdminToken, nil, map[string]any{
		"sale_price_revision_id": salePrice.ID,
		"expected_version":       rev.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// billingWriter CAN set sale_price_revision_id.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, billingWriterToken, nil, map[string]any{
		"sale_price_revision_id": salePrice.ID,
		"expected_version":       rev.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// catalogAdmin cannot create binding with cost_price_revision_id, max_cost_per_operation, or subsidy_approved=1.
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{name: "cost_price_revision_id", extra: map[string]any{"cost_price_revision_id": costPrice.ID}},
		{name: "max_cost_per_operation", extra: map[string]any{"max_cost_per_operation": 50000}},
		{name: "subsidy_approved", extra: map[string]any{"subsidy_approved": 1}},
	} {
		payload := map[string]any{
			"channel_id":          21,
			"upstream_model":      "ga1-upstream",
			"protocol":            "openai",
			"operation_scenarios": []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
		}
		for k, v := range tc.extra {
			payload[k] = v
		}
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/bindings", catalogAdminToken, nil, payload)
		assert.Equal(t, http.StatusForbidden, rec.Code, "case=%s", tc.name)
		assert.Equal(t, "forbidden", envResp.Code, "case=%s", tc.name)
	}

	// catalogAdmin CAN create binding without billing/subsidy fields.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/bindings", catalogAdminToken, nil, map[string]any{
		"channel_id":          21,
		"upstream_model":      "ga1-upstream",
		"protocol":            "openai",
		"operation_scenarios": []map[string]string{{"operation": "chat", "scenario": "text_generation"}},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var binding maas.EndpointBinding
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))

	// catalogAdmin cannot PATCH cost_price_revision_id, max_cost_per_operation, or subsidy_approved=1.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, catalogAdminToken, nil, map[string]any{
		"cost_price_revision_id": costPrice.ID,
		"expected_version":       binding.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, catalogAdminToken, nil, map[string]any{
		"max_cost_per_operation": 25000,
		"expected_version":       binding.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, catalogAdminToken, nil, map[string]any{
		"subsidy_approved": 1,
		"expected_version": binding.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// billingWriter CAN PATCH cost_price_revision_id & max_cost_per_operation, but NOT subsidy_approved=1.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, billingWriterToken, nil, map[string]any{
		"cost_price_revision_id": costPrice.ID,
		"max_cost_per_operation": 25000,
		"expected_version":       binding.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))
	assert.Equal(t, costPrice.ID, binding.CostPriceRevisionID)
	assert.Equal(t, int64(25000), binding.MaxCostPerOperation)

	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, billingWriterToken, nil, map[string]any{
		"subsidy_approved": 1,
		"expected_version": binding.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// billingPublisher CAN PATCH subsidy_approved=1.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, billingPublisherToken, nil, map[string]any{
		"subsidy_approved": 1,
		"expected_version": binding.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))
	assert.Equal(t, 1, binding.SubsidyApproved)

	// --- P1 #14: Project Operation Detail Hydration ---
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", rootToken, nil, map[string]any{
		"name": "GA1 Project",
		"slug": "ga1-proj",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj maas.Project
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	now := time.Now().Unix()
	op := maas.Operation{
		PublicID:       "op_ga1_hydrate_1",
		RootRequestID:  "req_root_ga1",
		RequestID:      "req_ga1",
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		OperationType:  maas.OperationChat,
		Scenario:       maas.DefaultScenario,
		RequestedModel: mdl.PublicID,
		CatalogModelID: mdl.ID,
		PayloadHash:    maas.SHA256Hex("ga1-payload"),
		MaxChargeQuota: 10000,
		ExecutionState: maas.ExecStateFailed,
		DeliveryState:  maas.DeliveryStatePending,
		FundingState:   maas.FundingStateSettled,
		ErrorCode:      "upstream_error",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, env.db.Create(&op).Error)

	// Two attempts: latest (attempt_no=2) error_message should win.
	require.NoError(t, env.db.Create(&maas.OperationAttempt{
		OperationID:  op.ID,
		AttemptNo:    1,
		BindingID:    binding.ID,
		ChannelID:    21,
		SubmitState:  maas.AttemptSubmitFailed,
		HTTPStatus:   504,
		ErrorMessage: "transient timeout",
		NextRunAt:    now,
		CreatedAt:    now,
		UpdatedAt:    now,
	}).Error)
	require.NoError(t, env.db.Create(&maas.OperationAttempt{
		OperationID:  op.ID,
		AttemptNo:    2,
		BindingID:    binding.ID,
		ChannelID:    21,
		SubmitState:  maas.AttemptSubmitFailed,
		HTTPStatus:   502,
		ErrorMessage: "upstream 502 bad gateway",
		NextRunAt:    now,
		CreatedAt:    now,
		UpdatedAt:    now,
	}).Error)

	require.NoError(t, env.db.Create(&maas.FundReservation{
		OperationID:   op.ID,
		AccountID:     1,
		ReservedQuota: 10000,
		CapturedQuota: 8000,
		ReleasedQuota: 2000,
		State:         maas.ReservationStateSettled,
		ExpiresAt:     now + 3600,
		CreatedAt:     now,
		UpdatedAt:     now,
	}).Error)

	require.NoError(t, env.db.Create(&maas.BillingOperation{
		PublicID:       "bop_ga1_hydrate_1",
		BusinessKey:    "capture:op_ga1_hydrate_1",
		OrganizationID: org.ID,
		AccountID:      1,
		OperationID:    op.ID,
		Type:           maas.BillingOpTypeCapture,
		IntentHash:     maas.SHA256Hex("capture-ga1"),
		RequestedQuota: 10500,
		AppliedQuota:   8000,
		UncoveredQuota: 2500,
		Currency:       "USD",
		State:          maas.BillingOpStateReconcile,
		CreatedAt:      now,
		UpdatedAt:      now,
	}).Error)

	rec, envResp = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/organizations/%s/projects/%s/operations", org.PublicID, proj.PublicID), rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var hydratedPage PageResponse[maas.ProjectOperationItem]
	require.NoError(t, common.Unmarshal(envResp.Data, &hydratedPage))
	require.Equal(t, int64(1), hydratedPage.Total)
	require.Len(t, hydratedPage.Items, 1)
	assert.Equal(t, op.PublicID, hydratedPage.Items[0].PublicID)
	assert.Equal(t, "Upstream provider error", hydratedPage.Items[0].ErrorMessage)
	assert.Equal(t, int64(8000), hydratedPage.Items[0].SettledQuota)
	assert.Equal(t, int64(2500), hydratedPage.Items[0].UncoveredQuota)
}

func TestGA2AdminListsMultiModalEstimateAndProjectKeyV1Models(t *testing.T) {
	env := setupHTTPAPITest(t)
	_, rootToken, _ := env.createUserAndSession(t, "ga2-root", common.RoleRootUser)
	_, viewerToken, _ := env.createUserAndSession(t, "ga2-viewer", common.RoleCommonUser)

	// 1. Seed org, project, published & unpublished models, project policy, and sk-maas_ key.
	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", rootToken, nil, map[string]any{
		"name": "GA2 Scale Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org struct {
		ID       int64  `json:"id"`
		PublicID string `json:"public_id"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", rootToken, nil, map[string]any{
		"name": "GA2 Scale Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj struct {
		ID       int64  `json:"id"`
		PublicID string `json:"public_id"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	now := time.Now().Unix()
	prod := maas.ModelProduct{
		PublicID:     "prd_ga2_cat",
		ProductKey:   "ga2-cat",
		Name:         "GA2 Catalog",
		DeveloperKey: "openai",
		Status:       maas.CatalogStatusActive,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	require.NoError(t, env.db.Create(&prod).Error)

	// Published video model (visible to project key + estimable via POST /maas/v1/estimates).
	pubModel := maas.CatalogModel{
		PublicID:      "mdl_ga2_pub",
		ProductID:     prod.ID,
		PublicModelID: "openai/sora-2",
		ModelKeyHash:  maas.SHA256Hex("openai/sora-2"),
		Visibility:    maas.VisibilityPublic,
		Status:        maas.CatalogStatusActive,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	require.NoError(t, env.db.Create(&pubModel).Error)
	pubRev := maas.ModelRevision{
		PublicID:       "rev_ga2_pub",
		CatalogModelID: pubModel.ID,
		Revision:       "v1",
		SchemaVersion:  1,
		SchemaHash:     maas.SHA256Hex("rev_ga2_pub"),
		Lifecycle:      maas.RevisionLifecyclePublished,
		CreatedAt:      now - 10,
		UpdatedAt:      now - 5,
	}
	require.NoError(t, env.db.Create(&pubRev).Error)
	pricingSvc := maas.NewPricingService(env.db, nil)
	vidSale, err := pricingSvc.CreatePriceRevision(context.Background(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindSale,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   pubRev.ID,
		Revision:   "sale-v1",
		Unit:       maas.PriceUnitVideo,
		Expression: `u("seconds") * 0.10`,
	})
	require.NoError(t, err)
	vidSale, err = pricingSvc.PublishPriceRevision(context.Background(), vidSale.PublicID, vidSale.Version)
	require.NoError(t, err)
	require.NoError(t, env.db.Model(&maas.ModelRevision{}).Where("id = ?", pubRev.ID).Update("sale_price_revision_id", vidSale.ID).Error)
	require.NoError(t, env.db.Model(&maas.CatalogModel{}).Where("id = ?", pubModel.ID).Update("active_revision_id", pubRev.ID).Error)

	// Draft/unpublished model (must NOT appear in GET /v1/models).
	draftModel := maas.CatalogModel{
		PublicID:      "mdl_ga2_draft",
		ProductID:     prod.ID,
		PublicModelID: "openai/sora-draft",
		ModelKeyHash:  maas.SHA256Hex("openai/sora-draft"),
		Visibility:    maas.VisibilityPublic,
		Status:        maas.CatalogStatusActive,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	require.NoError(t, env.db.Create(&draftModel).Error)

	// Published model NOT in project key scope (must NOT appear in GET /v1/models).
	unscopedModel := maas.CatalogModel{
		PublicID:      "mdl_ga2_unscoped",
		ProductID:     prod.ID,
		PublicModelID: "openai/unscoped-model",
		ModelKeyHash:  maas.SHA256Hex("openai/unscoped-model"),
		Visibility:    maas.VisibilityPublic,
		Status:        maas.CatalogStatusActive,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	require.NoError(t, env.db.Create(&unscopedModel).Error)
	unscopedRev := maas.ModelRevision{
		PublicID:       "rev_ga2_unscoped",
		CatalogModelID: unscopedModel.ID,
		Revision:       "v1",
		SchemaVersion:  1,
		SchemaHash:     maas.SHA256Hex("rev_ga2_unscoped"),
		Lifecycle:      maas.RevisionLifecyclePublished,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, env.db.Create(&unscopedRev).Error)
	require.NoError(t, env.db.Model(&maas.CatalogModel{}).Where("id = ?", unscopedModel.ID).Update("active_revision_id", unscopedRev.ID).Error)

	// 2. Multi-modal POST /maas/v1/estimates with duration_seconds=5 and -1.
	rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/estimates", "", nil, map[string]any{
		"model_id":         pubModel.PublicID,
		"duration_seconds": 5,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var estResp maas.OperationEstimate
	require.NoError(t, common.Unmarshal(envResp.Data, &estResp))
	assert.Equal(t, int64(250_000), estResp.EstimatedQuota)

	rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/estimates", "", nil, map[string]any{
		"model_id":         pubModel.PublicID,
		"duration_seconds": maas.MaxVideoDurationSeconds + 1,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 3. Admin GET /api/maas/v1/admin/outbox/dead-letter.
	require.NoError(t, env.db.Create(&maas.OutboxEvent{
		EventKey:      "evt_dl_1",
		AggregateType: "operation",
		AggregateID:   101,
		EventType:     "billing.settle",
		Payload:       `{"op":101}`,
		State:         maas.OutboxStateDeadLetter,
		Attempts:      10,
		LastError:     "timeout",
		CreatedAt:     now - 100,
		UpdatedAt:     now - 20,
	}).Error)
	require.NoError(t, env.db.Create(&maas.OutboxEvent{
		EventKey:      "evt_dl_2",
		AggregateType: "operation",
		AggregateID:   102,
		EventType:     "asset.cleanup",
		Payload:       `{"op":102}`,
		State:         maas.OutboxStateDeadLetter,
		Attempts:      5,
		LastError:     "storage error",
		CreatedAt:     now - 90,
		UpdatedAt:     now - 10,
	}).Error)
	require.NoError(t, env.db.Create(&maas.OutboxEvent{
		EventKey:      "evt_pending_3",
		AggregateType: "operation",
		AggregateID:   103,
		EventType:     "billing.settle",
		Payload:       `{"op":103}`,
		State:         maas.OutboxStatePending,
		Attempts:      1,
		CreatedAt:     now,
		UpdatedAt:     now,
	}).Error)

	// Non-admin rejected with 403.
	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/outbox/dead-letter", viewerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Admin lists dead-letter events ordered by updated_at DESC.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/outbox/dead-letter?limit=1", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var dlResp struct {
		Items []adminDeadLetterOutboxItem `json:"items"`
		Total int64                       `json:"total"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &dlResp))
	assert.Equal(t, int64(2), dlResp.Total)
	require.Len(t, dlResp.Items, 1)
	assert.Equal(t, "asset.cleanup", dlResp.Items[0].EventType)
	assert.Equal(t, int64(102), dlResp.Items[0].AggregateID)

	// Filter by event_type.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/outbox/dead-letter?event_type=billing.settle", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &dlResp))
	assert.Equal(t, int64(1), dlResp.Total)
	require.Len(t, dlResp.Items, 1)
	assert.Equal(t, int64(101), dlResp.Items[0].AggregateID)

	// 4. Admin GET /api/maas/v1/admin/operations/outcome-unknown.
	require.NoError(t, env.db.Create(&maas.Operation{
		PublicID:           "op_ga2_unknown_1",
		RootRequestID:      "req_ga2_u1",
		RequestID:          "req_ga2_u1",
		OrganizationID:     org.ID,
		ProjectID:          proj.ID,
		ProjectKeyID:       1,
		ActorUserID:        1,
		OperationType:      maas.OperationVideoGenerate,
		Scenario:           "text_to_video",
		RequestedModel:     "openai/sora-2",
		CatalogModelID:     pubModel.ID,
		ResolvedRevisionID: pubRev.ID,
		SalePriceRevID:     vidSale.ID,
		PayloadHash:        maas.SHA256Hex("u1"),
		MaxChargeQuota:     500_000,
		ExecutionState:     maas.ExecStateOutcomeUnknown,
		DeliveryState:      maas.DeliveryStatePending,
		FundingState:       maas.FundingStateReserved,
		CreatedAt:          now - 50,
		UpdatedAt:          now - 5,
	}).Error)
	require.NoError(t, env.db.Create(&maas.Operation{
		PublicID:           "op_ga2_ok_1",
		RootRequestID:      "req_ga2_ok1",
		RequestID:          "req_ga2_ok1",
		OrganizationID:     org.ID,
		ProjectID:          proj.ID,
		ProjectKeyID:       1,
		ActorUserID:        1,
		OperationType:      maas.OperationVideoGenerate,
		Scenario:           "text_to_video",
		RequestedModel:     "openai/sora-2",
		CatalogModelID:     pubModel.ID,
		ResolvedRevisionID: pubRev.ID,
		SalePriceRevID:     vidSale.ID,
		PayloadHash:        maas.SHA256Hex("ok1"),
		MaxChargeQuota:     500_000,
		ExecutionState:     maas.ExecStateSucceeded,
		DeliveryState:      maas.DeliveryStateReady,
		FundingState:       maas.FundingStateSettled,
		CreatedAt:          now,
		UpdatedAt:          now,
	}).Error)

	rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/operations/outcome-unknown", viewerToken, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/operations/outcome-unknown?organization_id="+org.PublicID, rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var unkResp struct {
		Items []adminOutcomeUnknownOperationItem `json:"items"`
		Total int64                              `json:"total"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &unkResp))
	assert.Equal(t, int64(1), unkResp.Total)
	require.Len(t, unkResp.Items, 1)
	assert.Equal(t, "op_ga2_unknown_1", unkResp.Items[0].PublicID)
	assert.Equal(t, org.PublicID, unkResp.Items[0].OrganizationPublicID)
	assert.Equal(t, proj.PublicID, unkResp.Items[0].ProjectPublicID)
	assert.Equal(t, maas.OperationVideoGenerate, unkResp.Items[0].Operation)
	assert.Equal(t, "openai/sora-2", unkResp.Items[0].ModelID)
	assert.Equal(t, int64(500_000), unkResp.Items[0].MaxChargeQuota)

	// Unknown organization_id returns empty list.
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/operations/outcome-unknown?organization_id=org_nonexistent", rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &unkResp))
	assert.Equal(t, int64(0), unkResp.Total)
	assert.Empty(t, unkResp.Items)

	// 5. GET /v1/models with sk-maas_ key returns real published catalog models respecting policy & key scopes.
	scenariosJSON, err := common.Marshal([]maas.OperationScenario{{Operation: maas.OperationVideoGenerate, Scenario: "text_to_video"}})
	require.NoError(t, err)
	for _, mdlID := range []int64{pubModel.ID, draftModel.ID, unscopedModel.ID} {
		require.NoError(t, env.db.Create(&maas.ProjectModelPolicy{
			OrganizationID:     org.ID,
			ProjectID:          proj.ID,
			CatalogModelID:     mdlID,
			OperationScenarios: string(scenariosJSON),
			Status:             maas.PolicyStatusActive,
			CreatedAt:          now,
			UpdatedAt:          now,
		}).Error)
	}

	rawKey := "sk-maas_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	keyScopesJSON, err := common.Marshal([]maas.KeyModelScope{
		{ModelID: pubModel.PublicID, OperationScenarios: []maas.OperationScenario{{Operation: maas.OperationVideoGenerate, Scenario: "text_to_video"}}},
		{ModelID: draftModel.PublicID, OperationScenarios: []maas.OperationScenario{{Operation: maas.OperationVideoGenerate, Scenario: "text_to_video"}}},
	})
	require.NoError(t, err)
	require.NoError(t, env.db.Create(&maas.ProjectKey{
		PublicID:       "key_ga2_v1models",
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		Name:           "GA2 Models Key",
		KeyPrefix:      "sk-maas_ga2t",
		KeyHash:        maas.SHA256Hex(rawKey),
		Scopes:         string(keyScopesJSON),
		Status:         maas.ProjectKeyStatusActive,
		CreatedBy:      1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}).Error)

	origDB := model.DB
	model.DB = env.db
	middleware.SetMaaSSchemaReady(true)
	t.Cleanup(func() { model.DB = origDB })

	modelsRouter := gin.New()
	modelsRouter.GET("/v1/models", middleware.TokenAuthReadOnly(), func(c *gin.Context) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "should not reach host handler"})
	})
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+rawKey)
	modelsRec := httptest.NewRecorder()
	modelsRouter.ServeHTTP(modelsRec, modelsReq)
	require.Equal(t, http.StatusOK, modelsRec.Code)

	var modelsList struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Created int64  `json:"created"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(modelsRec.Body.Bytes(), &modelsList))
	assert.Equal(t, "list", modelsList.Object)
	require.Len(t, modelsList.Data, 1)
	assert.Equal(t, "openai/sora-2", modelsList.Data[0].ID)
	assert.Equal(t, "model", modelsList.Data[0].Object)
	assert.GreaterOrEqual(t, modelsList.Data[0].Created, now-5)
	assert.Equal(t, "openai", modelsList.Data[0].OwnedBy)
}

func TestGA2Sprint3SanitizedErrorsAndReconcilePreChecks(t *testing.T) {
	env := setupHTTPAPITest(t)
	_, rootToken, _ := env.createUserAndSession(t, "ga3-root", common.RoleRootUser)

	rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", rootToken, nil, map[string]any{
		"name": "GA3 Org",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var org struct {
		ID       int64  `json:"id"`
		PublicID string `json:"public_id"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &org))

	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", rootToken, nil, map[string]any{
		"name": "GA3 Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var proj struct {
		ID       int64  `json:"id"`
		PublicID string `json:"public_id"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &proj))

	now := time.Now().Unix()

	// 1. Tenant listProjectOperations must sanitize internal error details.
	cases := []struct {
		pubID       string
		opType      string
		execState   string
		errorCode   string
		rawErr      string
		expectedMsg string
	}{
		{
			pubID:       "op_ga3_san_failed_upstream",
			opType:      maas.OperationVideoGenerate,
			execState:   maas.ExecStateFailed,
			errorCode:   "upstream_failed",
			rawErr:      `channel 42 Post "https://internal-vendor.lan:8443/v1/videos": dial tcp 10.0.0.5:8443: open /var/lib/maas/tmp.mp4`,
			expectedMsg: "Upstream provider error",
		},
		{
			pubID:       "op_ga3_san_reconciled",
			opType:      maas.OperationImageGenerate,
			execState:   maas.ExecStateFailed,
			errorCode:   "reconciled_failed",
			rawErr:      "admin_reconcile:actor=99:decision=confirm_failed_release:secret internal ops note",
			expectedMsg: "Operation failed during reconciliation",
		},
		{
			pubID:       "op_ga3_san_unknown",
			opType:      maas.OperationAudioTranscribe,
			execState:   maas.ExecStateOutcomeUnknown,
			errorCode:   "",
			rawErr:      "channel 77 timeout at https://asr.internal/transcribe",
			expectedMsg: "Operation outcome is pending reconciliation",
		},
		{
			pubID:       "op_ga3_san_cancelled",
			opType:      maas.OperationVideoGenerate,
			execState:   maas.ExecStateCancelled,
			errorCode:   "",
			rawErr:      "channel 12 canceled by internal worker",
			expectedMsg: "Operation was canceled",
		},
		{
			pubID:       "op_ga3_san_succeeded",
			opType:      maas.OperationChat,
			execState:   maas.ExecStateSucceeded,
			errorCode:   "",
			rawErr:      "channel 8 transient retry error",
			expectedMsg: "",
		},
	}

	for i, tc := range cases {
		op := maas.Operation{
			PublicID:       tc.pubID,
			RootRequestID:  "req_root_" + tc.pubID,
			RequestID:      "req_" + tc.pubID,
			OrganizationID: org.ID,
			ProjectID:      proj.ID,
			OperationType:  tc.opType,
			Scenario:       maas.DefaultScenario,
			RequestedModel: "mdl_ga3_test",
			CatalogModelID: 1,
			PayloadHash:    maas.SHA256Hex(tc.pubID),
			MaxChargeQuota: 1000,
			ExecutionState: tc.execState,
			DeliveryState:  maas.DeliveryStatePending,
			FundingState:   maas.FundingStateReleased,
			ErrorCode:      tc.errorCode,
			CreatedAt:      now + int64(i),
			UpdatedAt:      now + int64(i),
		}
		require.NoError(t, env.db.Create(&op).Error)
		require.NoError(t, env.db.Create(&maas.OperationAttempt{
			OperationID:  op.ID,
			AttemptNo:    1,
			BindingID:    1,
			ChannelID:    42,
			SubmitState:  maas.AttemptSubmitFailed,
			HTTPStatus:   502,
			ErrorMessage: tc.rawErr,
			NextRunAt:    now,
			CreatedAt:    now,
			UpdatedAt:    now,
		}).Error)
	}

	rec, envResp = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/maas/v1/organizations/%s/projects/%s/operations?size=20", org.PublicID, proj.PublicID), rootToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var page PageResponse[maas.ProjectOperationItem]
	require.NoError(t, common.Unmarshal(envResp.Data, &page))
	byPubID := make(map[string]maas.ProjectOperationItem, len(page.Items))
	for _, item := range page.Items {
		byPubID[item.PublicID] = item
	}
	for _, tc := range cases {
		item, ok := byPubID[tc.pubID]
		require.True(t, ok, "missing operation %s", tc.pubID)
		assert.Equal(t, tc.expectedMsg, item.ErrorMessage)
		assert.NotContains(t, item.ErrorMessage, "channel ")
		assert.NotContains(t, item.ErrorMessage, "https://")
		assert.NotContains(t, item.ErrorMessage, "/var/lib/")
		assert.NotContains(t, item.ErrorMessage, "admin_reconcile:")
	}

	// 2. reconcileOutcomeUnknownOperation validates modality & bounds BEFORE Step-Up MFA.
	seedUnknownOp := func(pubID, opType string) {
		require.NoError(t, env.db.Create(&maas.Operation{
			PublicID:       pubID,
			RootRequestID:  "req_root_" + pubID,
			RequestID:      "req_" + pubID,
			OrganizationID: org.ID,
			ProjectID:      proj.ID,
			OperationType:  opType,
			Scenario:       maas.DefaultScenario,
			RequestedModel: "mdl_ga3_test",
			CatalogModelID: 1,
			PayloadHash:    maas.SHA256Hex(pubID),
			MaxChargeQuota: 5000,
			ExecutionState: maas.ExecStateOutcomeUnknown,
			DeliveryState:  maas.DeliveryStatePending,
			FundingState:   maas.FundingStateReconciliationRequired,
			CreatedAt:      now,
			UpdatedAt:      now,
		}).Error)
	}
	seedUnknownOp("op_ga3_unk_video", maas.OperationVideoGenerate)
	seedUnknownOp("op_ga3_unk_asr", maas.OperationAudioTranscribe)
	seedUnknownOp("op_ga3_unk_tts", maas.OperationAudioSynthesize)
	seedUnknownOp("op_ga3_unk_img", maas.OperationImageGenerate)
	seedUnknownOp("op_ga3_unk_chat", maas.OperationChat)

	// Video > 300s -> 400 invalid_input before MFA.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_video/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":                maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_duration_seconds": maas.MaxVideoDurationSeconds + 1,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// ASR > 7200s -> 400 invalid_input before MFA.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_asr/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":                maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_duration_seconds": int(maas.MaxASRAudioDurationSeconds) + 1,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// ASR with 600s (> 300 video cap, <= 7200 ASR cap) passes pre-checks and hits Step-Up MFA (403).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_asr/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":                maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_duration_seconds": 600,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	// TTS > 100000 chars -> 400 invalid_input before MFA.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_tts/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":          maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_characters": maas.MaxTTSInputCharacters + 1,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// TTS valid chars -> passes pre-checks and hits Step-Up MFA (403).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_tts/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":          maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_characters": 2500,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	// Image > 10 -> 400 invalid_input before MFA.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_img/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":           maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_image_count": maas.MaxImageCount + 1,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// Image valid count -> passes pre-checks and hits Step-Up MFA (403).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_img/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":           maas.ReconcileDecisionConfirmSucceededSettle,
		"actual_image_count": 2,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	// Language op (chat) confirm_succeeded_settle is now supported -> passes pre-checks and hits Step-Up MFA (403).
	rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_chat/reconcile-unknown", rootToken, nil, map[string]any{
		"decision": maas.ReconcileDecisionConfirmSucceededSettle,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

	// Invalid output_urls scheme -> 400 invalid_input BEFORE MFA.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_img/reconcile-unknown", rootToken, nil, map[string]any{
		"decision":    maas.ReconcileDecisionConfirmSucceededSettle,
		"output_urls": []string{"javascript:alert(1)"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_input", envResp.Code)

	// Unsupported custom operation type confirm_succeeded_settle -> 409 conflict BEFORE MFA.
	seedUnknownOp("op_ga3_unk_custom", "custom.unsupported")
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/operations/op_ga3_unk_custom/reconcile-unknown", rootToken, nil, map[string]any{
		"decision": maas.ReconcileDecisionConfirmSucceededSettle,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "conflict", envResp.Code)
}

func TestGA5ContractTestProbeAndAdminSoDRelief(t *testing.T) {
	env := setupHTTPAPITest(t)
	wasMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() {
		common.IsMasterNode = wasMaster
	})
	require.NoError(t, env.db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(env.db))

	// Seed users with strictly separated permissions:
	// - catalogWriter: MaaSCatalogWrite only (no publish, no billing)
	// - catalogPublisher: MaaSCatalogRead + MaaSCatalogWrite + MaaSCatalogPublish (no billing)
	// - billingOnlyWriter: MaaSBillingWrite only (NO MaaSCatalogWrite, NO MaaSBillingPublish)
	// - billingOnlyPublisher: MaaSBillingPublish only (NO MaaSCatalogWrite, NO MaaSBillingWrite)
	catalogWriter, catWriterToken, _ := env.createUserAndSession(t, "ga5-cat-writer", common.RoleAdminUser)
	catalogPublisher, catPubToken, _ := env.createUserAndSession(t, "ga5-cat-pub", common.RoleAdminUser)
	billingOnlyWriter, billWriterToken, _ := env.createUserAndSession(t, "ga5-bill-writer", common.RoleAdminUser)
	billingOnlyPublisher, billPubToken, _ := env.createUserAndSession(t, "ga5-bill-pub", common.RoleAdminUser)

	require.NoError(t, authz.SetUserPermissions(catalogWriter.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionWrite: true,
		},
	}))
	require.NoError(t, authz.SetUserPermissions(catalogPublisher.Id, authz.PermissionsMap{
		authz.ResourceMaaSCatalog: {
			authz.ActionRead:    true,
			authz.ActionWrite:   true,
			authz.ActionPublish: true,
		},
	}))
	require.NoError(t, authz.SetUserPermissions(billingOnlyWriter.Id, authz.PermissionsMap{
		authz.ResourceMaaSBilling: {
			authz.ActionWrite: true,
		},
	}))
	require.NoError(t, authz.SetUserPermissions(billingOnlyPublisher.Id, authz.PermissionsMap{
		authz.ResourceMaaSBilling: {
			authz.ActionPublish: true,
		},
	}))

	// Seed product, model, revision, binding, and published sale/cost prices.
	catSvc := maas.NewCatalogService(env.db)
	prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{
		ProductKey:   "ga5-prod",
		Name:         "GA5 Product",
		DeveloperKey: "acme",
	})
	require.NoError(t, err)
	mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{
		PublicModelID: "acme/ga5-model",
		ProductID:     prod.ID,
		Visibility:    maas.VisibilityPublic,
	})
	require.NoError(t, err)
	rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{
		Revision:         "v1",
		CapabilitySchema: `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]},{"operation":"responses","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`,
		SchemaVersion:    1,
	})
	require.NoError(t, err)
	rev, err = catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
		Validate:        true,
		ExpectedVersion: rev.Version,
	})
	require.NoError(t, err)

	binding, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{
		ChannelID:     42,
		UpstreamModel: "ga5-upstream",
		Protocol:      "openai",
		OperationScenarios: []maas.OperationScenario{
			{Operation: maas.OperationChat, Scenario: "text_generation"},
			{Operation: maas.OperationResponses, Scenario: "text_generation"},
		},
	})
	require.NoError(t, err)

	pricingSvc := maas.NewPricingService(env.db, nil)
	salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindSale,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "sale-ga5",
		Expression: `tier("base", p * 2 + c * 6)`,
	})
	require.NoError(t, err)
	salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
	require.NoError(t, err)

	costPrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
		Kind:       maas.PriceKindCost,
		TargetType: maas.PriceTargetModelRevision,
		TargetID:   rev.ID,
		Revision:   "cost-ga5",
		Expression: `tier("base", p * 1 + c * 3)`,
	})
	require.NoError(t, err)
	costPrice, err = pricingSvc.PublishPriceRevision(t.Context(), costPrice.PublicID, costPrice.Version)
	require.NoError(t, err)

	// --- P1 #10: Admin SoD Relief ---
	// 1. Billing-only admin (NO MaaSCatalogWrite) CAN attach sale_price_revision_id to a revision.
	rec, envResp := env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, billWriterToken, nil, map[string]any{
		"sale_price_revision_id": salePrice.ID,
		"expected_version":       rev.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &rev))
	assert.Equal(t, salePrice.ID, rev.SalePriceRevisionID)

	// 2. Billing-only admin CANNOT modify catalog fields on a revision.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, billWriterToken, nil, map[string]any{
		"capability_schema": `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation"}]}`,
		"expected_version":  rev.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// 3. Billing-only admin (NO MaaSCatalogWrite) CAN attach cost_price_revision_id & max_cost_per_operation to a binding.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, billWriterToken, nil, map[string]any{
		"cost_price_revision_id": costPrice.ID,
		"max_cost_per_operation": 40000,
		"expected_version":       binding.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))
	assert.Equal(t, costPrice.ID, binding.CostPriceRevisionID)
	assert.Equal(t, int64(40000), binding.MaxCostPerOperation)

	// 4. Billing-only admin CANNOT modify catalog fields on a binding (upstream_model, protocol, status, etc.).
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "upstream_model", payload: map[string]any{"upstream_model": "hijacked-model", "expected_version": binding.Version}},
		{name: "protocol", payload: map[string]any{"protocol": "anthropic", "expected_version": binding.Version}},
		{name: "status", payload: map[string]any{"status": maas.BindingStatusDisabled, "expected_version": binding.Version}},
		{name: "execution_config", payload: map[string]any{"execution_config": map[string]any{"timeout": 10}, "expected_version": binding.Version}},
		{name: "subsidy_approved", payload: map[string]any{"subsidy_approved": 1, "expected_version": binding.Version}},
	} {
		rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, billWriterToken, nil, tc.payload)
		assert.Equal(t, http.StatusForbidden, rec.Code, "case=%s", tc.name)
		assert.Equal(t, "forbidden", envResp.Code, "case=%s", tc.name)
	}

	// 5. Billing-publish-only admin CAN approve subsidy_approved without MaaSCatalogWrite or MaaSBillingWrite.
	rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/"+binding.PublicID, billPubToken, nil, map[string]any{
		"subsidy_approved": 1,
		"expected_version": binding.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &binding))
	assert.Equal(t, 1, binding.SubsidyApproved)

	// --- P0 #1: Production contract_test Verification Path ---
	prevRunner := maas.DefaultContractTestRunner()
	t.Cleanup(func() {
		maas.SetDefaultContractTestRunner(prevRunner)
	})

	maas.SetDefaultContractTestRunner(func(_ context.Context, in maas.ContractTestProbeInput) (*maas.ContractTestProbeResult, error) {
		return &maas.ContractTestProbeResult{
			Passed:    true,
			Summary:   "host channel verified for " + in.Binding.UpstreamModel,
			LatencyMs: 12,
			EvidencePayload: map[string]any{
				"channel_id": in.Binding.ChannelID,
				"operation":  in.Operation,
				"scenario":   in.Scenario,
			},
		}, nil
	})

	// Catalog-write-only admin lacks MaaSCatalogPublish -> 403 Forbidden.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/bindings/"+binding.PublicID+"/contract-test", catWriterToken, nil, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "forbidden", envResp.Code)

	// Catalog publisher runs contract test across all binding scenarios -> 201 Created.
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/bindings/"+binding.PublicID+"/contract-test", catPubToken, nil, map[string]any{})
	require.Equal(t, http.StatusCreated, rec.Code)
	var ctResp struct {
		Verifications []maas.CapabilityVerification `json:"verifications"`
	}
	require.NoError(t, common.Unmarshal(envResp.Data, &ctResp))
	require.Len(t, ctResp.Verifications, 2)
	for _, v := range ctResp.Verifications {
		assert.Equal(t, maas.EvidenceKindContractTest, v.EvidenceKind)
		assert.Equal(t, maas.VerificationResultPassed, v.Result)
		assert.Equal(t, binding.ConfigFingerprint, v.ConfigFingerprint)
		assert.Equal(t, rev.SchemaHash, v.ContractHash)
		assert.Equal(t, catalogPublisher.Id, v.ActorUserID)
		assert.Greater(t, v.ExpiresAt, v.VerifiedAt)
		assert.Contains(t, v.EvidenceRef, "host channel verified")
	}

	// Revision readiness now reports evidence=ready!
	rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/model-revisions/"+rev.PublicID+"/readiness", catPubToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var readiness maas.RevisionReadinessResult
	require.NoError(t, common.Unmarshal(envResp.Data, &readiness))
	assert.Equal(t, maas.ReadinessStatusReady, readiness.Checks["evidence"].Status)

	// Filtered probe for a single operation returning Passed=false records a failed contract_test row.
	maas.SetDefaultContractTestRunner(func(_ context.Context, _ maas.ContractTestProbeInput) (*maas.ContractTestProbeResult, error) {
		return &maas.ContractTestProbeResult{
			Passed:    false,
			Summary:   "channel disabled",
			LatencyMs: 5,
		}, nil
	})
	rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/bindings/"+binding.PublicID+"/contract-test", catPubToken, nil, map[string]any{
		"operation": maas.OperationChat,
		"scenario":  "text_generation",
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	require.NoError(t, common.Unmarshal(envResp.Data, &ctResp))
	require.Len(t, ctResp.Verifications, 1)
	assert.Equal(t, maas.OperationChat, ctResp.Verifications[0].Operation)
	assert.Equal(t, maas.VerificationResultFailed, ctResp.Verifications[0].Result)
}

func TestGA9APISecurityAndContractRegressions(t *testing.T) {
	stripeCreatorCalled := false
	env := setupHTTPAPITest(t, ControlRouteOptions{
		ChannelLister: func(_ context.Context, _ string, _ int) ([]ChannelPickerItem, error) {
			return []ChannelPickerItem{{ID: 1, Name: "ga9-ch", Type: 1, Status: 1, Models: []string{"gpt-4o"}}}, nil
		},
		StripeCheckoutCreator: func(_ context.Context, _ StripeCheckoutInput) (*StripeCheckoutResult, error) {
			stripeCreatorCalled = true
			return &StripeCheckoutResult{
				CheckoutURL: "https://checkout.stripe.test/c/pay/cs_ga9",
				SessionID:   "cs_ga9",
			}, nil
		},
	})
	wasMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() {
		common.IsMasterNode = wasMaster
	})
	require.NoError(t, env.db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(env.db))

	_, rootToken, rootIdentity := env.createUserAndSession(t, "ga9-root", common.RoleRootUser)
	adminOwner, adminOwnerToken, _ := env.createUserAndSession(t, "ga9-admin-owner", common.RoleAdminUser)
	_, commonOwnerToken, _ := env.createUserAndSession(t, "ga9-common-owner", common.RoleCommonUser)
	targetUser, targetToken, _ := env.createUserAndSession(t, "ga9-target", common.RoleCommonUser)
	billingAdmin, billingAdminToken, _ := env.createUserAndSession(t, "ga9-billing-only", common.RoleAdminUser)
	noPermAdmin, noPermAdminToken, _ := env.createUserAndSession(t, "ga9-noperm-admin", common.RoleAdminUser)

	require.NoError(t, authz.SetUserPermissions(billingAdmin.Id, authz.PermissionsMap{
		authz.ResourceMaaSBilling: {
			authz.ActionRead:  true,
			authz.ActionWrite: true,
		},
	}))
	require.NoError(t, authz.SetUserPermissions(noPermAdmin.Id, authz.PermissionsMap{}))

	t.Run("P1 #15 non-USD Stripe checkout blocked and non-USD legacy migration defaults currency from BillingAccount", func(t *testing.T) {
		rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", commonOwnerToken, nil, map[string]any{
			"name": "GA9 EUR Org",
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		var eurOrg orgSummary
		require.NoError(t, common.Unmarshal(envResp.Data, &eurOrg))

		now := time.Now().Unix()
		require.NoError(t, env.db.Create(&maas.BillingAccount{
			PublicID:       "acct_ga9_eur_1",
			OrganizationID: eurOrg.ID,
			Currency:       "EUR",
			AvailableQuota: 0,
			NextEntrySeq:   1,
			Status:         maas.BillingAccountStatusActive,
			Version:        1,
			CreatedAt:      now,
			UpdatedAt:      now,
		}).Error)

		// Non-USD org cannot create Stripe Checkout session (400, creator never called).
		stripeCreatorCalled = false
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+eurOrg.PublicID+"/billing/stripe-checkout", commonOwnerToken, nil, map[string]any{
			"amount_usd": 20.0,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, "invalid_input", envResp.Code)
		assert.Contains(t, envResp.Message, "USD billing accounts only")
		assert.False(t, stripeCreatorCalled)

		// Legacy migration with empty currency resolves to EUR (not hardcoded USD) and succeeds.
		legacyEUR := &model.User{
			Id:          2001,
			Username:    "ga9-legacy-eur",
			Password:    "hashed-password-placeholder",
			Role:        common.RoleCommonUser,
			Status:      common.UserStatusEnabled,
			Group:       "default",
			Quota:       5_000_000,
			AuthVersion: 1,
			AffCode:     "aff-ga9-legacy-eur",
		}
		require.NoError(t, env.db.Create(legacyEUR).Error)

		eurProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingMigrate, service.MaaSBillingMigrateContext{
			OrganizationID: eurOrg.PublicID,
			AmountQuota:    2_000_000,
			LegacyUserID:   2001,
			FundingSource:  maas.LegacyFundingSourcePaid,
		})

		// Explicit mismatched USD on EUR org fails 400 WITHOUT burning proof.
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+eurOrg.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
			"X-Security-Proof": eurProof,
		}, map[string]any{
			"legacy_user_id":    2001,
			"amount_quota":      2_000_000,
			"currency":          "USD",
			"funding_source":    maas.LegacyFundingSourcePaid,
			"responsible_party": "finance-eu",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, "invalid_input", envResp.Code)

		// Omitted currency resolves to EUR and succeeds with the same unburned proof.
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+eurOrg.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
			"X-Security-Proof": eurProof,
		}, map[string]any{
			"legacy_user_id":    2001,
			"amount_quota":      2_000_000,
			"funding_source":    maas.LegacyFundingSourcePaid,
			"responsible_party": "finance-eu",
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		var migRes maas.LegacyBalanceMigrationResult
		require.NoError(t, common.Unmarshal(envResp.Data, &migRes))
		assert.Equal(t, "EUR", migRes.Currency)
		assert.Equal(t, int64(2_000_000), migRes.AmountQuota)
	})

	t.Run("P1 #16 pure billing admin SoD catalog read access without catalog write privileges", func(t *testing.T) {
		catSvc := maas.NewCatalogService(env.db)
		prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{
			ProductKey:   "ga9-sod-prod",
			Name:         "GA9 SoD Product",
			DeveloperKey: "acme",
		})
		require.NoError(t, err)
		mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{
			PublicModelID: "acme/ga9-sod-model",
			ProductID:     prod.ID,
			Visibility:    maas.VisibilityPublic,
		})
		require.NoError(t, err)
		rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{
			Revision:         "v1",
			CapabilitySchema: `{"modalities":["text"],"operations":[{"operation":"chat","scenario":"text_generation","input_modalities":["text"],"output_modalities":["text"]}]}`,
			SchemaVersion:    1,
		})
		require.NoError(t, err)
		rev, err = catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{
			Validate:        true,
			ExpectedVersion: rev.Version,
		})
		require.NoError(t, err)
		binding, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{
			ChannelID:     1,
			UpstreamModel: "gpt-4o",
			Protocol:      "openai",
			OperationScenarios: []maas.OperationScenario{
				{Operation: maas.OperationChat, Scenario: "text_generation"},
			},
		})
		require.NoError(t, err)

		// All 9 read-only catalog GET routes succeed for pure maas.billing:read admin and fail 403 for admin lacking both permissions.
		readPaths := []string{
			"/api/maas/v1/admin/model-products",
			"/api/maas/v1/admin/catalog-models",
			"/api/maas/v1/admin/catalog-models/" + mdl.PublicID,
			"/api/maas/v1/admin/catalog-models/" + mdl.PublicID + "/revisions",
			"/api/maas/v1/admin/model-revisions/" + rev.PublicID,
			"/api/maas/v1/admin/model-revisions/" + rev.PublicID + "/bindings",
			"/api/maas/v1/admin/endpoint-bindings/" + binding.PublicID + "/verifications",
			"/api/maas/v1/admin/model-revisions/" + rev.PublicID + "/readiness",
			"/api/maas/v1/admin/channels",
		}
		for _, p := range readPaths {
			rec, _ := env.doJSON(t, http.MethodGet, p, billingAdminToken, nil, nil)
			assert.Equal(t, http.StatusOK, rec.Code, "billing-only admin should GET %s", p)

			rec, _ = env.doJSON(t, http.MethodGet, p, noPermAdminToken, nil, nil)
			assert.Equal(t, http.StatusForbidden, rec.Code, "no-perm admin must get 403 on GET %s", p)
		}

		// Billing-only admin can PATCH pricing fields, but still gets 403 on catalog mutations.
		pricingSvc := maas.NewPricingService(env.db, nil)
		salePrice, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{
			Kind:       maas.PriceKindSale,
			TargetType: maas.PriceTargetModelRevision,
			TargetID:   rev.ID,
			Revision:   "ga9-sale-v1",
			Expression: `tier("base", p * 2 + c * 6)`,
		})
		require.NoError(t, err)
		salePrice, err = pricingSvc.PublishPriceRevision(t.Context(), salePrice.PublicID, salePrice.Version)
		require.NoError(t, err)

		rec, envResp := env.doJSON(t, http.MethodPatch, "/api/maas/v1/admin/model-revisions/"+rev.PublicID, billingAdminToken, nil, map[string]any{
			"sale_price_revision_id": salePrice.ID,
			"expected_version":       rev.Version,
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.NoError(t, common.Unmarshal(envResp.Data, &rev))
		assert.Equal(t, salePrice.ID, rev.SalePriceRevisionID)

		catalogMutations := []struct {
			method string
			path   string
			body   map[string]any
		}{
			{http.MethodPost, "/api/maas/v1/admin/model-products", map[string]any{"product_key": "blocked", "name": "Blocked", "developer_key": "acme"}},
			{http.MethodPatch, "/api/maas/v1/admin/model-products/" + prod.PublicID, map[string]any{"name": "Blocked", "expected_version": prod.Version}},
			{http.MethodPost, "/api/maas/v1/admin/catalog-models", map[string]any{"product_id": prod.ID, "public_model_id": "acme/blocked"}},
			{http.MethodPatch, "/api/maas/v1/admin/catalog-models/" + mdl.PublicID, map[string]any{"visibility": maas.VisibilityPrivate, "expected_version": mdl.Version}},
			{http.MethodPost, "/api/maas/v1/admin/catalog-models/" + mdl.PublicID + "/revisions", map[string]any{"revision": "v2", "capability_schema": "{}", "schema_version": 1}},
			{http.MethodPatch, "/api/maas/v1/admin/model-revisions/" + rev.PublicID, map[string]any{"schema_version": 2, "expected_version": rev.Version}},
			{http.MethodPost, "/api/maas/v1/admin/model-revisions/" + rev.PublicID + "/bindings", map[string]any{"channel_id": 1, "upstream_model": "gpt-4o", "protocol": "openai"}},
			{http.MethodPatch, "/api/maas/v1/admin/endpoint-bindings/" + binding.PublicID, map[string]any{"upstream_model": "hijacked", "expected_version": binding.Version}},
			{http.MethodPost, "/api/maas/v1/admin/endpoint-bindings/" + binding.PublicID + "/verifications", map[string]any{"operation": "chat", "scenario": "text_generation", "evidence_kind": "manual_attestation", "result": "passed"}},
			{http.MethodPost, "/api/maas/v1/admin/bindings/" + binding.PublicID + "/contract-test", map[string]any{}},
			{http.MethodPost, "/api/maas/v1/admin/model-revisions/" + rev.PublicID + "/publish", map[string]any{"expected_version": rev.Version}},
		}
		for _, tc := range catalogMutations {
			rec, _ := env.doJSON(t, tc.method, tc.path, billingAdminToken, nil, tc.body)
			assert.Equal(t, http.StatusForbidden, rec.Code, "billing-only admin must get 403 on %s %s", tc.method, tc.path)
		}
	})

	t.Run("P1 #17 OWASP anti-enumeration, admin-gated direct member add, and member self-leave", func(t *testing.T) {
		prevChecker := maas.DefaultHostUserExistsChecker()
		t.Cleanup(func() {
			maas.SetDefaultHostUserExistsChecker(prevChecker)
		})
		checkerCalls := 0
		maas.SetDefaultHostUserExistsChecker(func(_ context.Context, userID int) (bool, error) {
			checkerCalls++
			return userID == targetUser.Id, nil
		})

		// Non-admin org owner calling POST /organizations/:org/members gets 403 for BOTH existing and non-existent user IDs without invoking HostUserExistsChecker.
		rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", commonOwnerToken, nil, map[string]any{
			"name": "GA9 Common Owner Org",
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		var commonOrg orgSummary
		require.NoError(t, common.Unmarshal(envResp.Data, &commonOrg))

		for _, probeID := range []int{targetUser.Id, 999999} {
			rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+commonOrg.PublicID+"/members", commonOwnerToken, nil, map[string]any{
				"user_id": probeID,
				"role":    maas.OrgRoleMember,
			})
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Equal(t, "forbidden", envResp.Code)
			assert.Contains(t, envResp.Message, "platform administrator")
		}
		assert.Zero(t, checkerCalls, "non-admin must never trigger HostUserExistsChecker")

		// Platform admin org owner adding non-existent user_id gets sanitized 400 (no user ID / not-found oracle).
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", adminOwnerToken, nil, map[string]any{
			"name": "GA9 Admin Owner Org",
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		var adminOrg orgSummary
		require.NoError(t, common.Unmarshal(envResp.Data, &adminOrg))

		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+adminOrg.PublicID+"/members", adminOwnerToken, nil, map[string]any{
			"user_id": 888777,
			"role":    maas.OrgRoleMember,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, "invalid_input", envResp.Code)
		assert.Contains(t, envResp.Message, "unable to add member")
		assert.NotContains(t, envResp.Message, "888777")
		assert.NotContains(t, strings.ToLower(envResp.Message), "not found")

		// Platform admin org owner adding existing user_id succeeds (201).
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+adminOrg.PublicID+"/members", adminOwnerToken, nil, map[string]any{
			"user_id": targetUser.Id,
			"role":    maas.OrgRoleMember,
		})
		require.Equal(t, http.StatusCreated, rec.Code)

		// Non-owner member can self-leave via DELETE /organizations/:org/members/:self, while owner cannot self-leave.
		rec, envResp = env.doJSON(t, http.MethodDelete, fmt.Sprintf("/api/maas/v1/organizations/%s/members/%d", adminOrg.PublicID, adminOwner.Id), adminOwnerToken, nil, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		rec, envResp = env.doJSON(t, http.MethodDelete, fmt.Sprintf("/api/maas/v1/organizations/%s/members/%d", adminOrg.PublicID, targetUser.Id), targetToken, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var leftMember maas.OrganizationMember
		require.NoError(t, common.Unmarshal(envResp.Data, &leftMember))
		assert.Equal(t, maas.StatusRevoked, leftMember.Status)
		assert.Equal(t, targetUser.Id, leftMember.UserID)
	})

	t.Run("P2 #24 Step-Up MFA pre-consumption guards and migrate context binding", func(t *testing.T) {
		rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", commonOwnerToken, nil, map[string]any{
			"name": "GA9 StepUp Precheck Org",
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		var org orgSummary
		require.NoError(t, common.Unmarshal(envResp.Data, &org))

		// Seed one existing deposit so we can test business_key intent mismatch pre-check.
		seedProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingDeposit, service.MaaSBillingDepositContext{
			OrganizationID: org.PublicID,
			AmountQuota:    100_000,
		})
		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, map[string]string{
			"X-Security-Proof": seedProof,
		}, map[string]any{
			"business_key": "ga9-dep-seed",
			"amount_quota": 100_000,
			"currency":     "USD",
		})
		require.Equal(t, http.StatusCreated, rec.Code)

		// Single-use deposit proof must NOT be burned by oversized metadata/payload, incomplete inbox, or business_key mismatch.
		depProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingDeposit, service.MaaSBillingDepositContext{
			OrganizationID: org.PublicID,
			AmountQuota:    250_000,
		})
		invalidDeposits := []struct {
			name   string
			status int
			code   string
			body   map[string]any
		}{
			{
				name:   "oversized metadata",
				status: http.StatusBadRequest,
				code:   "invalid_input",
				body:   map[string]any{"business_key": "ga9-dep-new", "amount_quota": 250_000, "metadata": strings.Repeat("m", maas.MaxP6TextBytes+1)},
			},
			{
				name:   "oversized payload",
				status: http.StatusBadRequest,
				code:   "invalid_input",
				body:   map[string]any{"business_key": "ga9-dep-new", "amount_quota": 250_000, "payload": strings.Repeat("p", maas.MaxP6TextBytes+1)},
			},
			{
				name:   "incomplete payment inbox",
				status: http.StatusBadRequest,
				code:   "invalid_input",
				body:   map[string]any{"business_key": "ga9-dep-new", "amount_quota": 250_000, "provider": "stripe"},
			},
			{
				name:   "business_key intent mismatch",
				status: http.StatusConflict,
				code:   "billing_intent_mismatch",
				body:   map[string]any{"business_key": "ga9-dep-seed", "amount_quota": 250_000, "currency": "USD"},
			},
		}
		for _, tc := range invalidDeposits {
			rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, map[string]string{
				"X-Security-Proof": depProof,
			}, tc.body)
			assert.Equal(t, tc.status, rec.Code, tc.name)
			assert.Equal(t, tc.code, envResp.Code, tc.name)
		}

		// Same unburned deposit proof still succeeds on a valid request!
		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, map[string]string{
			"X-Security-Proof": depProof,
		}, map[string]any{
			"business_key": "ga9-dep-new",
			"amount_quota": 250_000,
			"currency":     "USD",
		})
		require.Equal(t, http.StatusCreated, rec.Code)

		// Migrate legacy balance: missing legacy user (404) & insufficient legacy balance (402) must NOT burn proof;
		// retargeting proof to a different legacy_user_id or funding_source must be rejected with 403.
		lowUser := &model.User{
			Id:          3001,
			Username:    "ga9-low-quota",
			Password:    "hashed-password-placeholder",
			Role:        common.RoleCommonUser,
			Status:      common.UserStatusEnabled,
			Group:       "default",
			Quota:       100,
			AuthVersion: 1,
			AffCode:     "aff-ga9-low-quota",
		}
		richUser := &model.User{
			Id:          3002,
			Username:    "ga9-rich-quota",
			Password:    "hashed-password-placeholder",
			Role:        common.RoleCommonUser,
			Status:      common.UserStatusEnabled,
			Group:       "default",
			Quota:       5_000_000,
			AuthVersion: 1,
			AffCode:     "aff-ga9-rich-quota",
		}
		require.NoError(t, env.db.Create(lowUser).Error)
		require.NoError(t, env.db.Create(richUser).Error)

		migProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingMigrate, service.MaaSBillingMigrateContext{
			OrganizationID: org.PublicID,
			AmountQuota:    1_000_000,
			LegacyUserID:   3002,
			FundingSource:  maas.LegacyFundingSourcePaid,
		})

		// Non-existent legacy user -> 404 BEFORE proof consumption.
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
			"X-Security-Proof": migProof,
		}, map[string]any{
			"legacy_user_id":    999991,
			"amount_quota":      1_000_000,
			"funding_source":    maas.LegacyFundingSourcePaid,
			"responsible_party": "ops",
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, "not_found", envResp.Code)

		// Insufficient legacy balance -> 402 BEFORE proof consumption.
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
			"X-Security-Proof": migProof,
		}, map[string]any{
			"legacy_user_id":    3001,
			"amount_quota":      1_000_000,
			"funding_source":    maas.LegacyFundingSourcePaid,
			"responsible_party": "ops",
		})
		assert.Equal(t, http.StatusPaymentRequired, rec.Code)
		assert.Equal(t, "insufficient_funds", envResp.Code)

		// Retargeting proof bound to legacy_paid to legacy_grant fails context binding (403) without migrating!
		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
			"X-Security-Proof": migProof,
		}, map[string]any{
			"legacy_user_id":    3002,
			"amount_quota":      1_000_000,
			"funding_source":    maas.LegacyFundingSourceGrant,
			"responsible_party": "ops",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Same unburned proof still succeeds for the exact bound (org, amount, legacy_user_id=3002, funding_source=legacy_paid)!
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/migrate-legacy-balance", rootToken, map[string]string{
			"X-Security-Proof": migProof,
		}, map[string]any{
			"legacy_user_id":    3002,
			"amount_quota":      1_000_000,
			"funding_source":    maas.LegacyFundingSourcePaid,
			"responsible_party": "ops",
		})
		require.Equal(t, http.StatusCreated, rec.Code)
	})

	t.Run("P1 #20 OpenAPI maas.json parity for updated schemas and routes", func(t *testing.T) {
		raw, err := os.ReadFile("../../../docs/openapi/maas.json")
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, common.Unmarshal(raw, &doc))

		components := doc["components"].(map[string]any)
		schemas := components["schemas"].(map[string]any)
		paths := doc["paths"].(map[string]any)

		msiProps := schemas["MarginSummaryItem"].(map[string]any)["properties"].(map[string]any)
		assert.Contains(t, msiProps, "currency")

		msrProps := schemas["MarginSummaryReport"].(map[string]any)["properties"].(map[string]any)
		assert.Contains(t, msrProps, "truncated")
		assert.Contains(t, msrProps, "mixed_currency")
		assert.Contains(t, msrProps, "totals_by_currency")
		assert.Contains(t, schemas, "MarginSummaryCurrencyTotal")

		cssProps := schemas["CanonicalStatementSummary"].(map[string]any)["properties"].(map[string]any)
		assert.Contains(t, cssProps, "uncovered_quota")

		approveNote := schemas["ApproveVendorItemInput"].(map[string]any)["properties"].(map[string]any)["evidence_note"].(map[string]any)
		assert.EqualValues(t, 4096, approveNote["maxLength"])

		reconcileProps := schemas["ReconcileOutcomeUnknownInput"].(map[string]any)["properties"].(map[string]any)
		assert.EqualValues(t, 0, reconcileProps["actual_image_count"].(map[string]any)["minimum"])
		assert.EqualValues(t, 0, reconcileProps["actual_characters"].(map[string]any)["minimum"])

		bindingProps := schemas["AdminEndpointBinding"].(map[string]any)["properties"].(map[string]any)
		assert.Contains(t, bindingProps, "execution_config")

		revPatchSummary := paths["/api/maas/v1/admin/model-revisions/{revision}"].(map[string]any)["patch"].(map[string]any)["summary"].(string)
		assert.Contains(t, revPatchSummary, "maas.billing:write")

		bindPatchSummary := paths["/api/maas/v1/admin/endpoint-bindings/{binding}"].(map[string]any)["patch"].(map[string]any)["summary"].(string)
		assert.Contains(t, bindPatchSummary, "maas.billing:publish")

		catalogGetSummary := paths["/api/maas/v1/admin/catalog-models"].(map[string]any)["get"].(map[string]any)["summary"].(string)
		assert.Contains(t, catalogGetSummary, "maas.billing:read")

		membersPostDesc := paths["/api/maas/v1/organizations/{org}/members"].(map[string]any)["post"].(map[string]any)["description"].(string)
		assert.Contains(t, membersPostDesc, "platform administrator")

		membersDelDesc := paths["/api/maas/v1/organizations/{org}/members/{user}"].(map[string]any)["delete"].(map[string]any)["description"].(string)
		assert.Contains(t, membersDelDesc, "self-leave")
	})
}

func TestOpenAPISlice4ParityAndHTTPAPIRegressions(t *testing.T) {
	t.Run("OpenAPI maas.json Slice 4 contract parity", func(t *testing.T) {
		raw, err := os.ReadFile("../../../docs/openapi/maas.json")
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, common.Unmarshal(raw, &doc))

		components := doc["components"].(map[string]any)
		schemas := components["schemas"].(map[string]any)
		paths := doc["paths"].(map[string]any)

		// 1. ModelCapabilitiesView.callable & RevisionReadinessResult.callable: boolean with no enum:[false].
		mcvCallable := schemas["ModelCapabilitiesView"].(map[string]any)["properties"].(map[string]any)["callable"].(map[string]any)
		assert.Equal(t, "boolean", mcvCallable["type"])
		assert.NotContains(t, mcvCallable, "enum")

		rrrCallable := schemas["RevisionReadinessResult"].(map[string]any)["properties"].(map[string]any)["callable"].(map[string]any)
		assert.Equal(t, "boolean", rrrCallable["type"])
		assert.NotContains(t, rrrCallable, "enum")

		// 2. ReadinessReasonCode includes price_inversion.
		reasonEnums := schemas["ReadinessReasonCode"].(map[string]any)["enum"].([]any)
		assert.Contains(t, reasonEnums, "price_inversion")

		// 3. All 5 Step-Up endpoints include SecurityProofHeader in security and XSecurityProofHeader in parameters.
		stepUpRoutes := []string{
			"/api/maas/v1/admin/organizations/{org}/billing/deposits",
			"/api/maas/v1/admin/price-revisions/{price_rev}/publish",
			"/api/maas/v1/admin/operations/{operation}/reconcile-unknown",
			"/api/maas/v1/admin/vendor-reconciliation/items/{item}/approve",
			"/api/maas/v1/admin/organizations/{org}/billing/migrate-legacy-balance",
		}
		for _, route := range stepUpRoutes {
			postObj := paths[route].(map[string]any)["post"].(map[string]any)
			sec := postObj["security"].([]any)[0].(map[string]any)
			assert.Contains(t, sec, "SessionBearer", route)
			assert.Contains(t, sec, "SecurityProofHeader", route)

			params := postObj["parameters"].([]any)
			hasProofHeader := false
			for _, p := range params {
				if pMap, ok := p.(map[string]any); ok && pMap["$ref"] == "#/components/parameters/XSecurityProofHeader" {
					hasProofHeader = true
				}
			}
			assert.True(t, hasProofHeader, "missing XSecurityProofHeader parameter on %s", route)
		}

		// 4. All 9 /admin/ billing routes specify maas.billing:read/write/publish (no maas.catalog:* or MaaSCatalogWrite).
		billingPermChecks := []struct {
			path     string
			method   string
			expected string
		}{
			{"/api/maas/v1/admin/organizations/{org}/billing/deposits", "post", "maas.billing:write"},
			{"/api/maas/v1/admin/price-revisions", "get", "maas.billing:read"},
			{"/api/maas/v1/admin/price-revisions", "post", "maas.billing:write"},
			{"/api/maas/v1/admin/price-revisions/{price_rev}/publish", "post", "maas.billing:publish"},
			{"/api/maas/v1/admin/price-revisions/anti-inversion-check", "post", "maas.billing:read"},
			{"/api/maas/v1/admin/billing/margin-summary", "get", "maas.billing:read"},
			{"/api/maas/v1/admin/billing/reconcile", "post", "maas.billing:write"},
			{"/api/maas/v1/admin/billing/stuck-payments", "get", "maas.billing:read"},
			{"/api/maas/v1/admin/outbox/{event_id}/replay", "post", "maas.billing:write"},
		}
		for _, tc := range billingPermChecks {
			summary := paths[tc.path].(map[string]any)[tc.method].(map[string]any)["summary"].(string)
			assert.Contains(t, summary, tc.expected, "%s %s", tc.method, tc.path)
			assert.NotContains(t, summary, "maas.catalog", "%s %s", tc.method, tc.path)
			assert.NotContains(t, summary, "MaaSCatalog", "%s %s", tc.method, tc.path)
		}

		// 5. AssetDownloadAudience excludes "supplier", Organization includes billing_account_id.
		audEnums := schemas["AssetDownloadAudience"].(map[string]any)["enum"].([]any)
		assert.Equal(t, []any{"user"}, audEnums)

		orgProps := schemas["Organization"].(map[string]any)["properties"].(map[string]any)
		require.Contains(t, orgProps, "billing_account_id")
		assert.Equal(t, "int64", orgProps["billing_account_id"].(map[string]any)["format"])

		// 6. Query params product_public_id, developer_key, expected_version.
		hasParamName := func(path, method, paramName string) bool {
			for _, p := range paths[path].(map[string]any)[method].(map[string]any)["parameters"].([]any) {
				if pMap, ok := p.(map[string]any); ok && pMap["name"] == paramName {
					return true
				}
			}
			return false
		}
		assert.True(t, hasParamName("/api/maas/v1/admin/catalog-models", "get", "product_public_id"))
		assert.True(t, hasParamName("/maas/v1/catalog/products", "get", "developer_key"))
		assert.True(t, hasParamName("/maas/v1/catalog/models", "get", "developer_key"))
		assert.True(t, hasParamName("/api/maas/v1/projects/{project}/keys/{key}", "delete", "expected_version"))

		// 7. CreateJobInput documents input, parameters.n, and server-derived TTS/ASR metering.
		cji := schemas["CreateJobInput"].(map[string]any)
		cjiProps := cji["properties"].(map[string]any)
		require.Contains(t, cjiProps, "input")
		require.Contains(t, cjiProps, "parameters")
		assert.Contains(t, cji["description"].(string), "server")
	})

	t.Run("HTTPAPI duplicate-key scan, parameters.n, rate limits, context key, deposit recovery, TTL/older_than bounds, admin rename, and policy list", func(t *testing.T) {
		env := setupHTTPAPITest(t)
		_, rootToken, rootIdentity := env.createUserAndSession(t, "s4-root", common.RoleRootUser)
		_, ownerToken, ownerIdentity := env.createUserAndSession(t, "s4-owner", common.RoleAdminUser)
		adminUser, adminToken, _ := env.createUserAndSession(t, "s4-org-admin", common.RoleCommonUser)

		prevGlobalEnable := common.GlobalApiRateLimitEnable
		prevGlobalNum := common.GlobalApiRateLimitNum
		prevGlobalDur := common.GlobalApiRateLimitDuration
		prevModelEnable := setting.ModelRequestRateLimitEnabled
		prevModelCount := setting.ModelRequestRateLimitCount
		prevModelSucc := setting.ModelRequestRateLimitSuccessCount
		prevModelDur := setting.ModelRequestRateLimitDurationMinutes
		t.Cleanup(func() {
			common.GlobalApiRateLimitEnable = prevGlobalEnable
			common.GlobalApiRateLimitNum = prevGlobalNum
			common.GlobalApiRateLimitDuration = prevGlobalDur
			setting.ModelRequestRateLimitEnabled = prevModelEnable
			setting.ModelRequestRateLimitCount = prevModelCount
			setting.ModelRequestRateLimitSuccessCount = prevModelSucc
			setting.ModelRequestRateLimitDurationMinutes = prevModelDur
		})

		// Create org + project + deposit + org admin member.
		rec, envResp := env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations", ownerToken, nil, map[string]any{"name": "Slice4 Org"})
		require.Equal(t, http.StatusCreated, rec.Code)
		var org orgSummary
		require.NoError(t, common.Unmarshal(envResp.Data, &org))

		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/members", ownerToken, nil, map[string]any{
			"user_id": adminUser.Id,
			"role":    maas.OrgRoleAdmin,
		})
		require.Equal(t, http.StatusCreated, rec.Code)

		// Org admin rename with unchanged status ("active") succeeds (200); changing status fails (403).
		rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID, adminToken, nil, map[string]any{
			"name":             "Slice4 Org Renamed",
			"status":           maas.StatusActive,
			"expected_version": org.Version,
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.NoError(t, common.Unmarshal(envResp.Data, &org))
		assert.Equal(t, "Slice4 Org Renamed", org.Name)

		rec, _ = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID, adminToken, nil, map[string]any{
			"name":             "Slice4 Hijack Status",
			"status":           maas.StatusSuspended,
			"expected_version": org.Version,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/organizations/"+org.PublicID+"/projects", ownerToken, nil, map[string]any{"name": "Slice4 Proj"})
		require.Equal(t, http.StatusCreated, rec.Code)
		var proj projectSummary
		require.NoError(t, common.Unmarshal(envResp.Data, &proj))

		depProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingDeposit, service.MaaSBillingDepositContext{
			OrganizationID: org.PublicID,
			AmountQuota:    2_000_000,
		})
		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, map[string]string{
			"X-Security-Proof": depProof,
		}, map[string]any{"business_key": "s4-seed-dep", "amount_quota": 2_000_000, "currency": "USD"})
		require.Equal(t, http.StatusCreated, rec.Code)

		// Failed PaymentEvent with AmountQuota=0 passes createOrgDeposit pre-check (reaches SECURITY_PROOF_REQUIRED instead of 409).
		require.NoError(t, env.db.Create(&maas.PaymentEvent{
			Provider:        "stripe",
			ProviderEventID: "evt_s4_failed_zero",
			OrganizationID:  org.ID,
			EventType:       "checkout.session.completed",
			AmountQuota:     0,
			Currency:        "USD",
			State:           maas.PaymentEventStateFailed,
			CreatedAt:       time.Now().Unix(),
			UpdatedAt:       time.Now().Unix(),
		}).Error)
		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, nil, map[string]any{
			"business_key":      "stripe:deposit:evt_s4_failed_zero",
			"amount_quota":      500_000,
			"currency":          "USD",
			"provider":          "stripe",
			"provider_event_id": "evt_s4_failed_zero",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "SECURITY_PROOF_REQUIRED")

		// Stuck received PaymentEvent with AmountQuota > 0 recovers cleanly when event_type is omitted.
		require.NoError(t, env.db.Create(&maas.PaymentEvent{
			Provider:        "stripe",
			ProviderEventID: "evt_s4_received_ok",
			OrganizationID:  org.ID,
			EventType:       "checkout.session.completed",
			AmountQuota:     500_000,
			Currency:        "USD",
			State:           maas.PaymentEventStateReceived,
			CreatedAt:       time.Now().Unix() - 600,
			UpdatedAt:       time.Now().Unix() - 600,
		}).Error)
		recProof := issueProof(t, rootIdentity, service.VerificationScopeMaaSBillingDeposit, service.MaaSBillingDepositContext{
			OrganizationID: org.PublicID,
			AmountQuota:    500_000,
		})
		rec, _ = env.doJSON(t, http.MethodPost, "/api/maas/v1/admin/organizations/"+org.PublicID+"/billing/deposits", rootToken, map[string]string{
			"X-Security-Proof": recProof,
		}, map[string]any{
			"business_key":      "stripe:deposit:evt_s4_received_ok",
			"amount_quota":      500_000,
			"currency":          "USD",
			"provider":          "stripe",
			"provider_event_id": "evt_s4_received_ok",
		})
		require.Equal(t, http.StatusCreated, rec.Code)

		// Publish an image.generate model + policy + key.
		catSvc := maas.NewCatalogService(env.db)
		pricingSvc := maas.NewPricingService(env.db, nil)
		prod, err := catSvc.CreateProduct(t.Context(), maas.CreateProductInput{ProductKey: "s4-img-prod", Name: "S4 Img", DeveloperKey: "openai", Status: maas.CatalogStatusActive})
		require.NoError(t, err)
		mdl, err := catSvc.CreateCatalogModel(t.Context(), maas.CreateCatalogModelInput{PublicModelID: "s4-image-1", ProductID: prod.ID, Visibility: maas.VisibilityPublic, Status: maas.CatalogStatusActive})
		require.NoError(t, err)
		imgSchema := `{"modalities":["image"],"operations":[{"operation":"image.generate","scenario":"image_generation","input_modalities":["text"],"output_modalities":["image"]}]}`
		rev, err := catSvc.CreateRevision(t.Context(), mdl.PublicID, maas.CreateRevisionInput{Revision: "v1", CapabilitySchema: imgSchema, SchemaVersion: 1})
		require.NoError(t, err)
		sp, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{Kind: maas.PriceKindSale, TargetType: maas.PriceTargetModelRevision, TargetID: rev.ID, Revision: "s1", Currency: "USD", Unit: "task", RoundingMode: maas.RoundingModeCeil, Expression: `tier("base", image_count * 0.04)`})
		require.NoError(t, err)
		sp, err = pricingSvc.PublishPriceRevision(t.Context(), sp.PublicID, sp.Version)
		require.NoError(t, err)
		rev, err = catSvc.UpdateOrValidateRevision(t.Context(), rev.PublicID, maas.UpdateRevisionInput{SalePriceRevisionID: &sp.ID, Validate: true, ExpectedVersion: rev.Version})
		require.NoError(t, err)
		bnd, err := catSvc.CreateBinding(t.Context(), rev.PublicID, maas.CreateBindingInput{OperationScenarios: []maas.OperationScenario{{Operation: maas.OperationImageGenerate, Scenario: "image_generation"}}, ChannelID: 9, UpstreamModel: "gpt-image-1", Protocol: "openai_image", Status: maas.CatalogStatusActive})
		require.NoError(t, err)
		cp, err := pricingSvc.CreatePriceRevision(t.Context(), maas.CreatePriceRevisionInput{Kind: maas.PriceKindCost, TargetType: maas.PriceTargetEndpointBinding, TargetID: bnd.ID, Revision: "c1", Currency: "USD", Unit: "task", RoundingMode: maas.RoundingModeCeil, Expression: `tier("base", image_count * 0.02)`})
		require.NoError(t, err)
		cp, err = pricingSvc.PublishPriceRevision(t.Context(), cp.PublicID, cp.Version)
		require.NoError(t, err)
		bnd, err = catSvc.UpdateBinding(t.Context(), bnd.PublicID, maas.UpdateBindingInput{CostPriceRevisionID: &cp.ID, ExpectedVersion: bnd.Version})
		require.NoError(t, err)
		nowUnix := time.Now().Unix()
		require.NoError(t, env.db.Create(&maas.CapabilityVerification{BindingID: bnd.ID, Operation: maas.OperationImageGenerate, Scenario: "image_generation", EvidenceKind: maas.EvidenceKindContractTest, EvidenceRef: "s4", ContractHash: rev.SchemaHash, ConfigFingerprint: bnd.ConfigFingerprint, Result: maas.VerificationResultPassed, VerifiedAt: nowUnix - 5, ExpiresAt: nowUnix + 3600, CreatedAt: nowUnix}).Error)
		_, err = catSvc.PublishRevisionWithCAS(t.Context(), rev.PublicID, rev.Version)
		require.NoError(t, err)

		rec, _ = env.doJSON(t, http.MethodPut, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies/"+mdl.PublicID, ownerToken, nil, map[string]any{
			"status":              maas.StatusActive,
			"operation_scenarios": []map[string]string{{"operation": maas.OperationImageGenerate, "scenario": "image_generation"}},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		keyProof := issueProof(t, ownerIdentity, service.VerificationScopeMaaSKeyCreate, service.MaaSKeyCreateContext{ProjectID: proj.PublicID, Name: "s4-key"})
		rec, envResp = env.doJSON(t, http.MethodPost, "/api/maas/v1/projects/"+proj.PublicID+"/keys", ownerToken, map[string]string{"X-Security-Proof": keyProof}, map[string]any{
			"name":   "s4-key",
			"scopes": []map[string]any{{"model_id": mdl.PublicID, "operation_scenarios": []map[string]string{{"operation": maas.OperationImageGenerate, "scenario": "image_generation"}}}},
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		var pkey maas.CreateProjectKeyResult
		require.NoError(t, common.Unmarshal(envResp.Data, &pkey))

		// ResolveCatalogPrincipal context key consistency with middleware.MaaSPrincipalFromContext.
		probeEngine := gin.New()
		probeEngine.GET("/probe", ResolveCatalogPrincipal(env.db), func(c *gin.Context) {
			p, ok := middleware.MaaSPrincipalFromContext(c)
			if !ok || p == nil {
				c.JSON(http.StatusOK, gin.H{"has_principal": false})
				return
			}
			c.JSON(http.StatusOK, gin.H{"has_principal": true, "kind": p.Kind, "project_id": p.ProjectID})
		})
		for _, tc := range []struct {
			path, token string
			want        bool
		}{
			{"/probe", "", false},
			{"/probe", pkey.RawKey, true},
			{"/probe?project_id=" + proj.PublicID, ownerToken, true},
		} {
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			probeEngine.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code)
			if tc.want {
				assert.Contains(t, w.Body.String(), `"has_principal":true`)
			} else {
				assert.Contains(t, w.Body.String(), `"has_principal":false`)
			}
		}

		// RFC 8259 duplicate-key & parameters.n checks on POST /maas/v1/jobs.
		badJobPayloads := []string{
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","n":1,"N":4}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","n":1,"\u006e":4}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","seconds":5,"\u017feconds":10}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","parameters":{"n":1,"N":4}}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","parameters":[1,2]}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","parameters":{"n":0}}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","parameters":{"n":11}}`,
			`{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","n":1,"parameters":{"n":4}}`,
		}
		for i, payload := range badJobPayloads {
			rec, envResp = env.doRawJSON(t, http.MethodPost, "/maas/v1/jobs", pkey.RawKey, map[string]string{
				"Idempotency-Key": fmt.Sprintf("s4-bad-job-%d", i),
			}, payload)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "payload #%d", i)
			assert.Equal(t, "invalid_input", envResp.Code, "payload #%d", i)
		}

		// Valid parameters.n=4 reserves 4 images (4 * $0.04 * 500,000 = 80,000 quota).
		rec, envResp = env.doRawJSON(t, http.MethodPost, "/maas/v1/jobs", pkey.RawKey, map[string]string{
			"Idempotency-Key": "s4-params-n-4",
		}, `{"model_id":"s4-image-1","operation":"image.generate","scenario":"image_generation","parameters":{"n":4}}`)
		require.Equal(t, http.StatusCreated, rec.Code)
		var imgJob maas.JobView
		require.NoError(t, common.Unmarshal(envResp.Data, &imgJob))
		assert.Equal(t, int64(80_000), imgJob.MaxChargeQuota)

		// TTL bounds on POST /maas/v1/assets/upload-intents (no int64 overflow).
		for _, badTTL := range []int64{-1, 30*24*3600 + 1, math.MaxInt64} {
			rec, envResp = env.doJSON(t, http.MethodPost, "/maas/v1/assets/upload-intents", pkey.RawKey, nil, map[string]any{
				"mime_type":   "image/png",
				"size_bytes":  16,
				"ttl_seconds": badTTL,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, "ttl=%d", badTTL)
			assert.Equal(t, "invalid_input", envResp.Code, "ttl=%d", badTTL)
		}
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/assets/upload-intents", pkey.RawKey, nil, map[string]any{
			"mime_type":   "image/png",
			"size_bytes":  16,
			"ttl_seconds": int64(30 * 24 * 3600),
		})
		assert.Equal(t, http.StatusCreated, rec.Code)

		// older_than_seconds bounds on GET /api/maas/v1/admin/billing/stuck-payments.
		for _, badSec := range []string{"-1", "0", "31536001", "9223372036854775807"} {
			rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/billing/stuck-payments?older_than_seconds="+badSec, rootToken, nil, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "older_than_seconds=%s", badSec)
			assert.Equal(t, "invalid_input", envResp.Code, "older_than_seconds=%s", badSec)
		}
		rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/admin/billing/stuck-payments?older_than_seconds=31536000", rootToken, nil, nil)
		assert.Equal(t, http.StatusOK, rec.Code)

		// Dynamic GlobalAPIRateLimit + ModelRequestRateLimit on POST /maas/v1/jobs and /retry for both sk-maas_ and session callers.
		setting.ModelRequestRateLimitEnabled = true
		setting.ModelRequestRateLimitCount = 1
		setting.ModelRequestRateLimitSuccessCount = 0
		setting.ModelRequestRateLimitDurationMinutes = 1

		// Anonymous request still gets 401 before rate limiter runs.
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", "", map[string]string{"Idempotency-Key": "s4-anon"}, map[string]any{"model_id": "s4-image-1", "operation": maas.OperationImageGenerate})
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		// Project key caller: 1st request allowed (201), 2nd rate-limited (429), retry also rate-limited (429).
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", pkey.RawKey, map[string]string{"Idempotency-Key": "s4-rl-key-1"}, map[string]any{"model_id": "s4-image-1", "operation": maas.OperationImageGenerate, "scenario": "image_generation"})
		assert.Equal(t, http.StatusCreated, rec.Code)
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/jobs", pkey.RawKey, map[string]string{"Idempotency-Key": "s4-rl-key-2"}, map[string]any{"model_id": "s4-image-1", "operation": maas.OperationImageGenerate, "scenario": "image_generation"})
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/jobs/"+imgJob.ID+"/retry", pkey.RawKey, map[string]string{"Idempotency-Key": "s4-rl-retry"}, nil)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)

		// Session caller has independent MaaS subject ("maas:<org>:<proj>:0"): 1st request allowed (201), 2nd rate-limited (429).
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/jobs?project_id="+proj.PublicID, ownerToken, map[string]string{"Idempotency-Key": "s4-rl-sess-1"}, map[string]any{"model_id": "s4-image-1", "operation": maas.OperationImageGenerate, "scenario": "image_generation"})
		assert.Equal(t, http.StatusCreated, rec.Code)
		rec, _ = env.doJSON(t, http.MethodPost, "/maas/v1/jobs?project_id="+proj.PublicID, ownerToken, map[string]string{"Idempotency-Key": "s4-rl-sess-2"}, map[string]any{"model_id": "s4-image-1", "operation": maas.OperationImageGenerate, "scenario": "image_generation"})
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		setting.ModelRequestRateLimitEnabled = false

		// Toggling GlobalApiRateLimitEnable AFTER router init dynamically rate-limits public MaaS routes.
		common.GlobalApiRateLimitEnable = true
		common.GlobalApiRateLimitNum = 1
		common.GlobalApiRateLimitDuration = 60
		for attempt := range 2 {
			r := httptest.NewRequest(http.MethodGet, "/maas/v1/catalog/products", nil)
			r.RemoteAddr = "198.51.100.77:54321"
			w := httptest.NewRecorder()
			env.engine.ServeHTTP(w, r)
			if attempt == 0 {
				assert.Equal(t, http.StatusOK, w.Code)
			} else {
				assert.Equal(t, http.StatusTooManyRequests, w.Code)
			}
		}
		common.GlobalApiRateLimitEnable = false

		// Read-only GET /api/maas/v1/projects/:project/model-policies succeeds on disabled project and suspended org, while PUT is rejected.
		rec, envResp = env.doJSON(t, http.MethodPatch, "/api/maas/v1/projects/"+proj.PublicID, ownerToken, nil, map[string]any{
			"status":           maas.StatusDisabled,
			"expected_version": proj.Version,
		})
		require.Equal(t, http.StatusOK, rec.Code)

		rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies", ownerToken, nil, nil)
		assert.Equal(t, http.StatusOK, rec.Code)

		rec, envResp = env.doJSON(t, http.MethodGet, "/api/maas/v1/organizations/"+org.PublicID, ownerToken, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var latestOrg maas.OrganizationDetail
		require.NoError(t, common.Unmarshal(envResp.Data, &latestOrg))

		rec, _ = env.doJSON(t, http.MethodPatch, "/api/maas/v1/organizations/"+org.PublicID, ownerToken, nil, map[string]any{
			"status":           maas.StatusSuspended,
			"expected_version": latestOrg.Organization.Version,
		})
		require.Equal(t, http.StatusOK, rec.Code)

		rec, _ = env.doJSON(t, http.MethodGet, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies", ownerToken, nil, nil)
		assert.Equal(t, http.StatusOK, rec.Code)

		rec, _ = env.doJSON(t, http.MethodPut, "/api/maas/v1/projects/"+proj.PublicID+"/model-policies/"+mdl.PublicID, ownerToken, nil, map[string]any{
			"status":              maas.StatusActive,
			"operation_scenarios": []map[string]string{{"operation": maas.OperationImageGenerate, "scenario": "image_generation"}},
			"expected_version":    1,
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}
