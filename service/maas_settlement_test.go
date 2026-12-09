package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testSettleLanguageSchema = `{
  "modalities": ["text"],
  "operations": [
    {
      "operation": "chat",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["text"],
      "parameters": {
        "max_tokens": {"type": "integer", "min": 1, "max": 8192}
      }
    },
    {
      "operation": "responses",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["text"],
      "parameters": {
        "max_output_tokens": {"type": "integer", "min": 1, "max": 8192}
      }
    }
  ]
}`

const testSettleImageSchema = `{
  "modalities": ["text", "image"],
  "operations": [
    {
      "operation": "image.generate",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["image"]
    }
  ]
}`

const testSettleASRSchema = `{
  "modalities": ["text", "audio"],
  "operations": [
    {
      "operation": "audio.transcribe",
      "scenario": "default",
      "input_modalities": ["audio"],
      "output_modalities": ["text"]
    }
  ]
}`

type maasSettlementFixture struct {
	db           *gorm.DB
	now          *time.Time
	admissionSvc *maas.AdmissionService
	jobSvc       *maas.JobService
	ledgerSvc    *maas.LedgerService
	orgID        int64
	principal    maas.MaaSPrincipal
	langModelID  string
	imgModelID   string
	asrModelID   string
}

func setupMaaSSettlementFixture(t *testing.T) maasSettlementFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", filepath.Join(t.TempDir(), "maas_settle.db"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, maas.MigrateMaaS(db))

	prevDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = prevDB })

	prevDelay := maasSettlementRetryDelay
	maasSettlementRetryDelay = time.Millisecond
	t.Cleanup(func() { maasSettlementRetryDelay = prevDelay })

	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	catalogSvc := maas.NewCatalogService(db)
	pricingSvc := maas.NewPricingService(db, clock)
	ledgerSvc := maas.NewLedgerService(db, clock)
	admissionSvc := maas.NewAdmissionService(db, clock)
	jobSvc := maas.NewJobService(db, clock)

	orgPubID, err := maas.NewPublicID(maas.PrefixOrganization)
	require.NoError(t, err)
	org := maas.Organization{
		PublicID:    orgPubID,
		Name:        "Settle Org",
		OwnerUserID: 1,
		Status:      maas.StatusActive,
		Version:     1,
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix(),
	}
	require.NoError(t, db.Create(&org).Error)

	projPubID, err := maas.NewPublicID(maas.PrefixProject)
	require.NoError(t, err)
	proj := maas.Project{
		PublicID:       projPubID,
		OrganizationID: org.ID,
		Name:           "Settle Project",
		Status:         maas.StatusActive,
		Version:        1,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&proj).Error)

	_, err = ledgerSvc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	_, err = ledgerSvc.Deposit(ctx, maas.DepositInput{
		BusinessKey:    "dep:settle:init",
		OrganizationID: org.ID,
		AmountQuota:    500_000_000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	seedModel := func(key, publicID, schema, unit, saleExpr, costExpr string, ops []string) *maas.CatalogModel {
		prod, err := catalogSvc.CreateProduct(ctx, maas.CreateProductInput{
			ProductKey:   key,
			Name:         key,
			DeveloperKey: "acme",
		})
		require.NoError(t, err)
		mdl, err := catalogSvc.CreateCatalogModel(ctx, maas.CreateCatalogModelInput{
			PublicModelID: publicID,
			ProductID:     prod.ID,
			Visibility:    maas.VisibilityPublic,
		})
		require.NoError(t, err)
		rev, err := catalogSvc.CreateRevision(ctx, mdl.PublicID, maas.CreateRevisionInput{
			Revision:         "v1",
			CapabilitySchema: schema,
			SchemaVersion:    1,
		})
		require.NoError(t, err)
		rev, err = catalogSvc.UpdateOrValidateRevision(ctx, rev.PublicID, maas.UpdateRevisionInput{
			Validate:        true,
			ExpectedVersion: rev.Version,
		})
		require.NoError(t, err)

		scenarios := make([]maas.OperationScenario, 0, len(ops))
		for _, op := range ops {
			scenarios = append(scenarios, maas.OperationScenario{Operation: op, Scenario: maas.DefaultScenario})
		}
		binding, err := catalogSvc.CreateBinding(ctx, rev.PublicID, maas.CreateBindingInput{
			OperationScenarios: scenarios,
			ChannelID:          101,
			UpstreamModel:      "up-" + key,
			Protocol:           "openai-chat",
		})
		require.NoError(t, err)
		for _, sc := range scenarios {
			require.NoError(t, db.Create(&maas.CapabilityVerification{
				BindingID:         binding.ID,
				Operation:         sc.Operation,
				Scenario:          sc.Scenario,
				ContractHash:      rev.SchemaHash,
				ConfigFingerprint: binding.ConfigFingerprint,
				EvidenceKind:      maas.EvidenceKindContractTest,
				EvidenceRef:       "ci://pass",
				Result:            maas.VerificationResultPassed,
				VerifiedAt:        now.Unix() - 60,
				ExpiresAt:         now.Unix() + 3600,
				ActorUserID:       1,
				CreatedAt:         now.Unix() - 60,
			}).Error)
		}

		saleRev, err := pricingSvc.CreatePriceRevision(ctx, maas.CreatePriceRevisionInput{
			Kind:       maas.PriceKindSale,
			TargetType: maas.PriceTargetModelRevision,
			TargetID:   rev.ID,
			Revision:   "sale-v1",
			Unit:       unit,
			Expression: saleExpr,
		})
		require.NoError(t, err)
		saleRev, err = pricingSvc.PublishPriceRevision(ctx, saleRev.PublicID, saleRev.Version)
		require.NoError(t, err)

		costRev, err := pricingSvc.CreatePriceRevision(ctx, maas.CreatePriceRevisionInput{
			Kind:       maas.PriceKindCost,
			TargetType: maas.PriceTargetEndpointBinding,
			TargetID:   binding.ID,
			Revision:   "cost-v1",
			Unit:       unit,
			Expression: costExpr,
		})
		require.NoError(t, err)
		costRev, err = pricingSvc.PublishPriceRevision(ctx, costRev.PublicID, costRev.Version)
		require.NoError(t, err)

		rev, err = catalogSvc.UpdateOrValidateRevision(ctx, rev.PublicID, maas.UpdateRevisionInput{
			SalePriceRevisionID: &saleRev.ID,
			ExpectedVersion:     rev.Version,
		})
		require.NoError(t, err)
		_, err = catalogSvc.UpdateBinding(ctx, binding.PublicID, maas.UpdateBindingInput{
			CostPriceRevisionID: &costRev.ID,
			ExpectedVersion:     binding.Version,
		})
		require.NoError(t, err)
		_, err = catalogSvc.PublishRevisionWithCAS(ctx, rev.PublicID, rev.Version)
		require.NoError(t, err)

		encoded, err := maas.MarshalOperationScenarios(scenarios)
		require.NoError(t, err)
		require.NoError(t, db.Create(&maas.ProjectModelPolicy{
			OrganizationID:     org.ID,
			ProjectID:          proj.ID,
			CatalogModelID:     mdl.ID,
			OperationScenarios: encoded,
			Status:             maas.PolicyStatusActive,
			Version:            1,
			CreatedAt:          now.Unix(),
			UpdatedAt:          now.Unix(),
		}).Error)
		return mdl
	}

	langMdl := seedModel("s-lang", "acme/s-lang", testSettleLanguageSchema, "token", `tier("base", p * 2 + c * 10)`, `tier("base", p * 1 + c * 5)`, []string{maas.OperationChat, maas.OperationResponses})
	imgMdl := seedModel("s-img", "acme/s-img", testSettleImageSchema, "image", `tier("base", fixed(0.10)) * image_count`, `tier("base", fixed(0.05)) * image_count`, []string{maas.OperationImageGenerate})
	asrMdl := seedModel("s-asr", "acme/s-asr", testSettleASRSchema, maas.PriceUnitAudio, `u("audio_seconds") * 0.01`, `u("audio_seconds") * 0.005`, []string{maas.OperationAudioTranscribe})

	principal := maas.MaaSPrincipal{
		Kind:           maas.PrincipalKindProjectKey,
		ProjectKeyID:   99,
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		Scopes: []maas.KeyModelScope{
			{
				ModelID: langMdl.PublicID,
				OperationScenarios: []maas.OperationScenario{
					{Operation: maas.OperationChat, Scenario: maas.DefaultScenario},
					{Operation: maas.OperationResponses, Scenario: maas.DefaultScenario},
				},
			},
			{
				ModelID: imgMdl.PublicID,
				OperationScenarios: []maas.OperationScenario{
					{Operation: maas.OperationImageGenerate, Scenario: maas.DefaultScenario},
				},
			},
			{
				ModelID: asrMdl.PublicID,
				OperationScenarios: []maas.OperationScenario{
					{Operation: maas.OperationAudioTranscribe, Scenario: maas.DefaultScenario},
				},
			},
		},
	}

	return maasSettlementFixture{
		db:           db,
		now:          &now,
		admissionSvc: admissionSvc,
		jobSvc:       jobSvc,
		ledgerSvc:    ledgerSvc,
		orgID:        org.ID,
		principal:    principal,
		langModelID:  langMdl.PublicModelID,
		imgModelID:   imgMdl.PublicModelID,
		asrModelID:   asrMdl.PublicModelID,
	}
}

func TestMaaSSettlementRegressions(t *testing.T) {
	fx := setupMaaSSettlementFixture(t)
	ctx := context.Background()

	t.Run("ASR prefers upstream reported duration with Ceil and MaxASRAudioDurationSeconds cap", func(t *testing.T) {
		admitted, err := fx.jobSvc.AdmitAudioOperation(ctx, maas.AdmitAudioInput{
			Principal:            fx.principal,
			ModelID:              fx.asrModelID,
			Operation:            maas.OperationAudioTranscribe,
			RequestID:            "req-asr-1",
			RootRequestID:        "req-asr-1",
			PayloadHash:          maas.SHA256Hex("asr-1"),
			AudioDurationSeconds: 100,
			AudioBytes:           200_000,
		})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)
		c.Set(maasReservedAudioDurationContextKey, int64(100))
		c.Set(MaaSUpstreamAudioDurationContextKey, 12.2) // math.Ceil(12.2) == 13s ($0.13 => 65,000 quota)

		SettleMaaSAdmittedOperation(c, &relaycommon.RelayInfo{}, &dto.Usage{}, false)

		var res maas.FundReservation
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&res).Error)
		assert.Equal(t, maas.ReservationStateSettled, res.State)
		// $0.01 * 13s * 500,000 quota/USD = 65,000 quota (vs 100s reserved = 500,000 quota).
		assert.Equal(t, int64(65_000), res.CapturedQuota)
	})

	t.Run("PostAudioConsumeQuota applies effectiveBillingUsage before settling MaaS operation", func(t *testing.T) {
		maxTok := int64(500)
		admitted, err := fx.admissionSvc.AdmitLanguageOperation(ctx, maas.AdmitLanguageInput{
			Principal:             fx.principal,
			ModelID:               fx.langModelID,
			Operation:             maas.OperationChat,
			RequestID:             "req-audio-bu",
			RootRequestID:         "req-audio-bu",
			PayloadHash:           maas.SHA256Hex("audio-bu"),
			EstimatedPromptTokens: 100,
			MaxTokens:             &maxTok,
		})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)

		// Top-level usage carries stale values, while authoritative BillingUsage carries 1000 input + 200 output tokens.
		usage := &dto.Usage{
			PromptTokens:     99999,
			CompletionTokens: 99999,
			TotalTokens:      199998,
			BillingUsage: dto.NewOpenAIChatBillingUsage(&dto.Usage{
				PromptTokens:     1000,
				CompletionTokens: 200,
				TotalTokens:      1200,
			}),
		}
		PostAudioConsumeQuota(c, &relaycommon.RelayInfo{}, usage, nil)

		var op maas.Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, maas.ExecStateSucceeded, op.ExecutionState)
		assert.Equal(t, maas.FundingStateSettled, op.FundingState)

		var res maas.FundReservation
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&res).Error)
		// (1000 * $2/1M + 200 * $10/1M) * 500,000 = ($0.002 + $0.002) * 500,000 = 2,000 quota.
		assert.Equal(t, int64(2_000), res.CapturedQuota)
	})

	t.Run("response.failed with zero usage releases reservation instead of estimating prompt tokens", func(t *testing.T) {
		maxTok := int64(500)
		admitted, err := fx.admissionSvc.AdmitLanguageOperation(ctx, maas.AdmitLanguageInput{
			Principal:             fx.principal,
			ModelID:               fx.langModelID,
			Operation:             maas.OperationResponses,
			RequestID:             "req-resp-failed",
			RootRequestID:         "req-resp-failed",
			PayloadHash:           maas.SHA256Hex("resp-failed"),
			EstimatedPromptTokens: 2000,
			MaxTokens:             &maxTok,
		})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)
		c.Set("maas_estimated_prompt_tokens", int64(2000))

		info := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
		info.SetEstimatePromptTokens(2000)
		info.StreamStatus.MarkFailed("server_error", "server_error", http.StatusBadGateway)

		SettleMaaSAdmittedOperation(c, info, &dto.Usage{}, false)

		var op maas.Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, maas.ExecStateFailed, op.ExecutionState)
		assert.Equal(t, maas.FundingStateReleased, op.FundingState)

		var res maas.FundReservation
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&res).Error)
		assert.Equal(t, maas.ReservationStateReleased, res.State)
		assert.Zero(t, res.CapturedQuota)
	})

	t.Run("failed stream with zero output tokens releases reservation even when prompt_tokens was populated", func(t *testing.T) {
		maxTok := int64(500)
		admitted, err := fx.admissionSvc.AdmitLanguageOperation(ctx, maas.AdmitLanguageInput{
			Principal:             fx.principal,
			ModelID:               fx.langModelID,
			Operation:             maas.OperationResponses,
			RequestID:             "req-zero-out-prompt",
			RootRequestID:         "req-zero-out-prompt",
			PayloadHash:           maas.SHA256Hex("zero-out-prompt"),
			EstimatedPromptTokens: 1500,
			MaxTokens:             &maxTok,
		})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)

		info := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
		info.StreamStatus.MarkFailed("server_error", "server_error", http.StatusBadGateway)

		SettleMaaSAdmittedOperation(c, info, &dto.Usage{PromptTokens: 1500, CompletionTokens: 0, TotalTokens: 1500}, false)

		var op maas.Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, maas.ExecStateFailed, op.ExecutionState)
		assert.Equal(t, maas.FundingStateReleased, op.FundingState)
	})

	t.Run("mid-stream failure AFTER delivering real output tokens still settles partial tokens", func(t *testing.T) {
		maxTok := int64(1000)
		admitted, err := fx.admissionSvc.AdmitLanguageOperation(ctx, maas.AdmitLanguageInput{
			Principal:             fx.principal,
			ModelID:               fx.langModelID,
			Operation:             maas.OperationChat,
			RequestID:             "req-partial-stream",
			RootRequestID:         "req-partial-stream",
			PayloadHash:           maas.SHA256Hex("partial-stream"),
			EstimatedPromptTokens: 500,
			MaxTokens:             &maxTok,
		})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)

		info := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
		info.StreamStatus.MarkFailed("overloaded_error", "overloaded_error", http.StatusBadGateway)

		partialUsage := &dto.Usage{PromptTokens: 500, CompletionTokens: 300, TotalTokens: 800}
		SettleMaaSAdmittedOperation(c, info, partialUsage, false)

		var op maas.Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, maas.ExecStateSucceeded, op.ExecutionState)
		assert.Equal(t, maas.FundingStateSettled, op.FundingState)

		var res maas.FundReservation
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&res).Error)
		// (500 * $2/1M + 300 * $10/1M) * 500,000 = ($0.001 + $0.003) * 500,000 = 2,000 quota.
		assert.Equal(t, int64(2_000), res.CapturedQuota)
	})

	t.Run("0-image error stream releases reservation instead of billing requested n", func(t *testing.T) {
		admitted, err := fx.jobSvc.AdmitImageOperation(ctx, maas.AdmitImageInput{
			Principal:     fx.principal,
			ModelID:       fx.imgModelID,
			Operation:     maas.OperationImageGenerate,
			RequestID:     "req-img-err",
			RootRequestID: "req-img-err",
			PayloadHash:   maas.SHA256Hex("img-err"),
			ImageCount:    4,
		})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)

		info := &relaycommon.RelayInfo{
			IsStream:          true,
			ImageRequestCount: 4,
			StreamStatus:      relaycommon.NewStreamStatus(),
		}
		info.PriceData.UsePrice = true
		info.PriceData.AddOtherRatio("n", 4)
		info.StreamStatus.RecordError("INTERNAL_ERROR")
		info.StreamStatus.MarkFailed("upstream_error", "upstream_error", http.StatusBadGateway)

		SettleMaaSAdmittedImageOperation(c, info, 4)

		var op maas.Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, maas.ExecStateFailed, op.ExecutionState)
		assert.Equal(t, maas.FundingStateReleased, op.FundingState)

		var res maas.FundReservation
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&res).Error)
		assert.Equal(t, maas.ReservationStateReleased, res.State)
		assert.Zero(t, res.CapturedQuota)
	})

	t.Run("non-terminal DB settlement error retries once and transitions to outcome_unknown + reconciliation_required", func(t *testing.T) {
		maxTok := int64(500)
		admitted, err := fx.admissionSvc.AdmitLanguageOperation(ctx, maas.AdmitLanguageInput{
			Principal:             fx.principal,
			ModelID:               fx.langModelID,
			Operation:             maas.OperationChat,
			RequestID:             "req-db-fail",
			RootRequestID:         "req-db-fail",
			PayloadHash:           maas.SHA256Hex("db-fail"),
			EstimatedPromptTokens: 200,
			MaxTokens:             &maxTok,
		})
		require.NoError(t, err)

		var settleQueryAttempts atomic.Int32
		const cbName = "test:fail_price_revision_lookup"
		require.NoError(t, fx.db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == (maas.PriceRevision{}).TableName() {
				settleQueryAttempts.Add(1)
				tx.AddError(errors.New("simulated transient database error"))
			}
		}))
		defer func() {
			_ = fx.db.Callback().Query().Remove(cbName)
		}()

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(maasAdmittedOperationContextKey, admitted)

		SettleMaaSAdmittedOperation(c, &relaycommon.RelayInfo{}, &dto.Usage{PromptTokens: 200, CompletionTokens: 100}, false)

		assert.Equal(t, int32(2), settleQueryAttempts.Load(), "settlement must attempt once and retry once")
		assert.True(t, c.GetBool(maasOperationFinalizedKey))

		var op maas.Operation
		require.NoError(t, fx.db.First(&op, admitted.Operation.ID).Error)
		assert.Equal(t, maas.ExecStateOutcomeUnknown, op.ExecutionState)
		assert.Equal(t, maas.FundingStateReconciliationRequired, op.FundingState)
		assert.Equal(t, "settlement_failed", op.ErrorCode)

		var outbox maas.OutboxEvent
		require.NoError(t, fx.db.Where("aggregate_id = ?", admitted.Operation.ID).First(&outbox).Error)
		assert.Contains(t, outbox.Payload, "durable settlement failed; requires reconciliation")

		var res maas.FundReservation
		require.NoError(t, fx.db.Where("operation_id = ?", admitted.Operation.ID).First(&res).Error)
		assert.Equal(t, maas.ReservationStateReserved, res.State)
	})
}
