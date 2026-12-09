package middleware

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testMaaSLanguageSchema = `{
  "modalities": ["text"],
  "operations": [
    {
      "operation": "chat",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["text"],
      "parameters": {
        "max_tokens": {"type": "integer", "min": 1, "max": 65536}
      }
    },
    {
      "operation": "responses",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["text"],
      "parameters": {
        "max_output_tokens": {"type": "integer", "min": 1, "max": 65536}
      }
    }
  ]
}`

const testMaaSImageSchema = `{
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

const testMaaSAudioSchema = `{
  "modalities": ["text", "audio"],
  "operations": [
    {
      "operation": "audio.synthesize",
      "scenario": "default",
      "input_modalities": ["text"],
      "output_modalities": ["audio"]
    },
    {
      "operation": "audio.transcribe",
      "scenario": "default",
      "input_modalities": ["audio"],
      "output_modalities": ["text"]
    }
  ]
}`

type maasMiddlewareFixture struct {
	db        *gorm.DB
	principal maas.MaaSPrincipal
	chatModel string
	imgModel  string
	audModel  string
}

func setupMaaSMiddlewareFixture(t *testing.T) maasMiddlewareFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", filepath.Join(t.TempDir(), "maas_mw.db"))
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

	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	catalogSvc := maas.NewCatalogService(db)
	pricingSvc := maas.NewPricingService(db, clock)
	ledgerSvc := maas.NewLedgerService(db, clock)

	orgPubID, err := maas.NewPublicID(maas.PrefixOrganization)
	require.NoError(t, err)
	org := maas.Organization{
		PublicID:    orgPubID,
		Name:        "MW Org",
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
		Name:           "MW Project",
		Status:         maas.StatusActive,
		Version:        1,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, db.Create(&proj).Error)

	_, err = ledgerSvc.EnsureAccount(ctx, org.ID)
	require.NoError(t, err)
	_, err = ledgerSvc.Deposit(ctx, maas.DepositInput{
		BusinessKey:    "dep:mw:init",
		OrganizationID: org.ID,
		AmountQuota:    1_000_000_000,
		Currency:       "USD",
	})
	require.NoError(t, err)

	seedPublishedModel := func(key, publicModelID, schema, unit, saleExpr, costExpr string, ops []string) *maas.CatalogModel {
		prod, err := catalogSvc.CreateProduct(ctx, maas.CreateProductInput{
			ProductKey:   key,
			Name:         key,
			DeveloperKey: "acme",
		})
		require.NoError(t, err)
		mdl, err := catalogSvc.CreateCatalogModel(ctx, maas.CreateCatalogModelInput{
			PublicModelID: publicModelID,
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
			UpstreamModel:      "upstream-" + key,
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

		encodedScenarios, err := maas.MarshalOperationScenarios(scenarios)
		require.NoError(t, err)
		require.NoError(t, db.Create(&maas.ProjectModelPolicy{
			OrganizationID:     org.ID,
			ProjectID:          proj.ID,
			CatalogModelID:     mdl.ID,
			OperationScenarios: encodedScenarios,
			Status:             maas.PolicyStatusActive,
			Version:            1,
			CreatedAt:          now.Unix(),
			UpdatedAt:          now.Unix(),
		}).Error)
		return mdl
	}

	chatMdl := seedPublishedModel(
		"mw-chat",
		"acme/mw-chat",
		testMaaSLanguageSchema,
		"token",
		`tier("base", p * 2 + c * 10) * (param("service_tier") == "priority" ? 2 : 1)`,
		`tier("base", p * 1 + c * 5)`,
		[]string{maas.OperationChat, maas.OperationResponses},
	)
	imgMdl := seedPublishedModel(
		"mw-img",
		"acme/mw-img",
		testMaaSImageSchema,
		"image",
		`(param("quality") == "high" ? tier("high", fixed(0.20)) : tier("std", fixed(0.05))) * image_count`,
		`tier("base", fixed(0.02)) * image_count`,
		[]string{maas.OperationImageGenerate, maas.OperationImageEdit},
	)
	audMdl := seedPublishedModel(
		"mw-aud",
		"acme/mw-aud",
		testMaaSAudioSchema,
		maas.PriceUnitAudio,
		`u("characters") * 0.00002 + u("audio_seconds") * 0.001`,
		`u("characters") * 0.00001 + u("audio_seconds") * 0.0005`,
		[]string{maas.OperationAudioSynthesize, maas.OperationAudioTranscribe},
	)

	principal := maas.MaaSPrincipal{
		Kind:           maas.PrincipalKindProjectKey,
		ProjectKeyID:   77,
		OrganizationID: org.ID,
		ProjectID:      proj.ID,
		Scopes: []maas.KeyModelScope{
			{
				ModelID: chatMdl.PublicID,
				OperationScenarios: []maas.OperationScenario{
					{Operation: maas.OperationChat, Scenario: maas.DefaultScenario},
					{Operation: maas.OperationResponses, Scenario: maas.DefaultScenario},
				},
			},
			{
				ModelID: imgMdl.PublicID,
				OperationScenarios: []maas.OperationScenario{
					{Operation: maas.OperationImageGenerate, Scenario: maas.DefaultScenario},
					{Operation: maas.OperationImageEdit, Scenario: maas.DefaultScenario},
				},
			},
			{
				ModelID: audMdl.PublicID,
				OperationScenarios: []maas.OperationScenario{
					{Operation: maas.OperationAudioSynthesize, Scenario: maas.DefaultScenario},
					{Operation: maas.OperationAudioTranscribe, Scenario: maas.DefaultScenario},
				},
			},
		},
	}

	return maasMiddlewareFixture{
		db:        db,
		principal: principal,
		chatModel: chatMdl.PublicModelID,
		imgModel:  imgMdl.PublicModelID,
		audModel:  audMdl.PublicModelID,
	}
}

func buildTestWAVHeader(audioFormat, channels uint16, sampleRate, byteRate uint32, bitsPerSample uint16, dataSize uint32) []byte {
	buf := make([]byte, 44)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 36+dataSize)
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], audioFormat)
	binary.LittleEndian.PutUint16(buf[22:24], channels)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], byteRate)
	binary.LittleEndian.PutUint16(buf[32:34], channels*(bitsPerSample/8))
	binary.LittleEndian.PutUint16(buf[34:36], bitsPerSample)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], dataSize)
	return buf
}

func TestMaaSAdmissionMaxTokensShadowingAndDuplicateKeys(t *testing.T) {
	fx := setupMaaSMiddlewareFixture(t)

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(MaaSPrincipalContextKey, &fx.principal)
		c.Next()
	})
	engine.Use(MaaSLanguageAdmissionByPath())
	for _, p := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/images/generations", "/v1/images/edits", "/v1/audio/speech"} {
		engine.POST(p, func(c *gin.Context) {
			admitted, ok := MaaSAdmittedOperationFromContext(c)
			require.True(t, ok)
			MarkMaaSOperationFinalized(c)
			var bodyValid bool
			if raw, exists := c.Get(MaaSRequestBodyContextKey); exists {
				if b, isBytes := raw.([]byte); isBytes && len(b) > 0 {
					var obj map[string]any
					bodyValid = common.Unmarshal(b, &obj) == nil
				}
			}
			c.JSON(http.StatusOK, gin.H{
				"max_out":       admitted.Estimate.BoundedMaxOutTokens,
				"max_charge":    admitted.Estimate.MaxChargeQuota,
				"bounded_cap":   c.GetInt64(MaaSBoundedMaxTokensContextKey),
				"per_choice":    c.GetInt64(MaaSPerChoiceMaxTokensContextKey),
				"reserved_imgs": c.GetInt(MaaSReservedImageCountContextKey),
				"body_valid":    bodyValid,
			})
		})
	}

	pad70K := strings.Repeat("p", 70*1024)

	rejectCases := []struct {
		name string
		path string
		body string
	}{
		{
			name: "claude zero max_completion_tokens shadowing max_tokens=64000",
			path: "/v1/messages",
			body: fmt.Sprintf(`{"model":%q,"max_completion_tokens":0,"max_tokens":64000}`, fx.chatModel),
		},
		{
			name: "claude foreign max_completion_tokens=1 shadowing max_tokens=64000",
			path: "/v1/messages",
			body: fmt.Sprintf(`{"model":%q,"max_completion_tokens":1,"max_tokens":64000}`, fx.chatModel),
		},
		{
			name: "chat zero max_output_tokens shadowing max_tokens=16384",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_output_tokens":0,"max_tokens":16384}`, fx.chatModel),
		},
		{
			name: "chat foreign max_output_tokens=1",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_output_tokens":1}`, fx.chatModel),
		},
		{
			name: "chat negative max_tokens",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":-5}`, fx.chatModel),
		},
		{
			name: "chat zero max_completion_tokens alongside max_tokens",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_completion_tokens":0,"max_tokens":64000}`, fx.chatModel),
		},
		{
			name: "responses zero max_completion_tokens shadowing max_output_tokens=64000",
			path: "/v1/responses",
			body: fmt.Sprintf(`{"model":%q,"max_completion_tokens":0,"max_output_tokens":64000}`, fx.chatModel),
		},
		{
			name: "responses foreign max_tokens=1 under-reservation attempt",
			path: "/v1/responses",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":1}`, fx.chatModel),
		},
		{
			name: "duplicate max_tokens on >64KB language body",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":16,"pad":%q,"max_tokens":32000}`, fx.chatModel, pad70K),
		},
		{
			name: "duplicate input on >64KB TTS body",
			path: "/v1/audio/speech",
			body: fmt.Sprintf(`{"model":%q,"input":"a","pad":%q,"input":%q}`, fx.audModel, pad70K, strings.Repeat("x", 120_000)),
		},
		{
			name: "unicode-escaped duplicate input on >64KB TTS body",
			path: "/v1/audio/speech",
			body: fmt.Sprintf(`{"model":%q,"input":"a","pad":%q,"\u0069nput":"hello world"}`, fx.audModel, pad70K),
		},
		{
			name: "duplicate n inside nested parameters on sync image",
			path: "/v1/images/generations",
			body: fmt.Sprintf(`{"model":%q,"parameters":{"n":1,"n":8}}`, fx.imgModel),
		},
		{
			name: "unicode SimpleFold long-s duplicate max_tokens on >64KB body",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":1,"pad":%q,"max_token\u017f":100000}`, fx.chatModel, pad70K),
		},
		{
			name: "unicode SimpleFold long-s duplicate service_tier on <=64KB body",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"service_tier":"default","\u017fervice_tier":"priority"}`, fx.chatModel),
		},
		{
			name: "foreign max_tokens_to_sample on /v1/chat/completions",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens_to_sample":1024}`, fx.chatModel),
		},
		{
			name: "foreign max_tokens_to_sample on >64KB /v1/chat/completions",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens_to_sample":1024}`, fx.chatModel, pad70K),
		},
		{
			name: "foreign max_tokens_to_sample on >64KB /v1/responses",
			path: "/v1/responses",
			body: fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens_to_sample":1024}`, fx.chatModel, pad70K),
		},
		{
			name: "language n=0 rejected",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":100,"n":0}`, fx.chatModel),
		},
		{
			name: "language n=17 rejected on >64KB body",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens":100,"n":17}`, fx.chatModel, pad70K),
		},
		{
			name: "language n*max_tokens exceeding schema ceiling 65536 rejected",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":20000,"n":4}`, fx.chatModel),
		},
		{
			name: "language reasoning.max_tokens <= 0 rejected",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":100,"reasoning":{"max_tokens":0}}`, fx.chatModel),
		},
		{
			name: "language thinking.budget_tokens <= 0 rejected on >64KB body",
			path: "/v1/messages",
			body: fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens":100,"thinking":{"type":"enabled","budget_tokens":-10}}`, fx.chatModel, pad70K),
		},
		{
			name: "duplicate nested budget_tokens inside thinking rejected on <=64KB body",
			path: "/v1/messages",
			body: fmt.Sprintf(`{"model":%q,"max_tokens":100,"thinking":{"type":"enabled","budget_tokens":100,"budget_tokens":50000}}`, fx.chatModel),
		},
		{
			name: "sync image n=11 exceeds maas.MaxImageCount(10)",
			path: "/v1/images/generations",
			body: fmt.Sprintf(`{"model":%q,"n":11}`, fx.imgModel),
		},
		{
			name: "sync image parameters.n=11 exceeds maas.MaxImageCount(10) on >64KB body",
			path: "/v1/images/generations",
			body: fmt.Sprintf(`{"model":%q,"pad":%q,"parameters":{"n":11}}`, fx.imgModel, pad70K),
		},
		{
			name: "malformed >64-char numeric literal with trailing garbage",
			path: "/v1/chat/completions",
			body: fmt.Sprintf(`{"model":%q,"extra":%sGARBAGE}`, fx.chatModel, strings.Repeat("1", 70)),
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}

	t.Run("chat takes strict max when both max_completion_tokens and max_tokens are positive", func(t *testing.T) {
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"model":%q,"max_completion_tokens":32,"max_tokens":4096}`, fx.chatModel)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp map[string]any
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
		assert.EqualValues(t, 4096, resp["max_out"])
	})

	t.Run("messages honors max_tokens_to_sample and scanner accepts >64-char valid JSON number", func(t *testing.T) {
		w := httptest.NewRecorder()
		longNum := "1." + strings.Repeat("2", 80) + "e+5"
		body := fmt.Sprintf(`{"model":%q,"max_tokens_to_sample":2048,"precision":%s}`, fx.chatModel, longNum)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp map[string]any
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
		assert.EqualValues(t, 2048, resp["max_out"])
	})

	t.Run(">64KB language and image JSON reconstruct compact valid JSON preserving request.body.* pricing", func(t *testing.T) {
		wBase := httptest.NewRecorder()
		baseBody := fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens":1000}`, fx.chatModel, pad70K)
		reqBase := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(baseBody))
		reqBase.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wBase, reqBase)
		require.Equal(t, http.StatusOK, wBase.Code, wBase.Body.String())
		var baseResp map[string]any
		require.NoError(t, common.Unmarshal(wBase.Body.Bytes(), &baseResp))
		assert.Equal(t, true, baseResp["body_valid"])

		wPrio := httptest.NewRecorder()
		// Place service_tier AFTER the 70KB pad so old 64KB truncation would have dropped it and corrupted JSON.
		prioBody := fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens":1000,"service_tier":"priority"}`, fx.chatModel, pad70K)
		reqPrio := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(prioBody))
		reqPrio.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wPrio, reqPrio)
		require.Equal(t, http.StatusOK, wPrio.Code, wPrio.Body.String())
		var prioResp map[string]any
		require.NoError(t, common.Unmarshal(wPrio.Body.Bytes(), &prioResp))
		assert.Equal(t, true, prioResp["body_valid"])
		assert.Greater(t, prioResp["max_charge"].(float64), baseResp["max_charge"].(float64), "priority tier after >64KB pad must double reserved max_charge")

		wImgStd := httptest.NewRecorder()
		imgStdBody := fmt.Sprintf(`{"model":%q,"pad":%q,"n":2,"quality":"standard"}`, fx.imgModel, pad70K)
		reqImgStd := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imgStdBody))
		reqImgStd.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wImgStd, reqImgStd)
		require.Equal(t, http.StatusOK, wImgStd.Code, wImgStd.Body.String())
		var imgStdResp map[string]any
		require.NoError(t, common.Unmarshal(wImgStd.Body.Bytes(), &imgStdResp))
		assert.Equal(t, true, imgStdResp["body_valid"])

		wImgHigh := httptest.NewRecorder()
		imgHighBody := fmt.Sprintf(`{"model":%q,"pad":%q,"n":2,"quality":"high"}`, fx.imgModel, pad70K)
		reqImgHigh := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imgHighBody))
		reqImgHigh.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wImgHigh, reqImgHigh)
		require.Equal(t, http.StatusOK, wImgHigh.Code, wImgHigh.Body.String())
		var imgHighResp map[string]any
		require.NoError(t, common.Unmarshal(wImgHigh.Body.Bytes(), &imgHighResp))
		assert.Equal(t, true, imgHighResp["body_valid"])
		assert.Greater(t, imgHighResp["max_charge"].(float64), imgStdResp["max_charge"].(float64), "quality=high after >64KB pad must reserve high-tier price")
	})

	t.Run("sync image edit multipart rejects duplicate scalar fields while allowing image[] array", func(t *testing.T) {
		var badBuf bytes.Buffer
		badWriter := multipart.NewWriter(&badBuf)
		require.NoError(t, badWriter.WriteField("model", fx.imgModel))
		require.NoError(t, badWriter.WriteField("n", "1"))
		require.NoError(t, badWriter.WriteField("n", "10"))
		part, err := badWriter.CreateFormFile("image[]", "a.png")
		require.NoError(t, err)
		_, err = part.Write([]byte("pngdata"))
		require.NoError(t, err)
		require.NoError(t, badWriter.Close())

		wBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &badBuf)
		reqBad.Header.Set("Content-Type", badWriter.FormDataContentType())
		engine.ServeHTTP(wBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, wBad.Code, wBad.Body.String())

		var okBuf bytes.Buffer
		okWriter := multipart.NewWriter(&okBuf)
		require.NoError(t, okWriter.WriteField("model", fx.imgModel))
		require.NoError(t, okWriter.WriteField("n", "2"))
		for _, fn := range []string{"a.png", "b.png"} {
			p, err := okWriter.CreateFormFile("image[]", fn)
			require.NoError(t, err)
			_, err = p.Write([]byte("pngdata"))
			require.NoError(t, err)
		}
		require.NoError(t, okWriter.Close())

		wOK := httptest.NewRecorder()
		reqOK := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &okBuf)
		reqOK.Header.Set("Content-Type", okWriter.FormDataContentType())
		engine.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code, wOK.Body.String())

		var overBuf bytes.Buffer
		overWriter := multipart.NewWriter(&overBuf)
		require.NoError(t, overWriter.WriteField("model", fx.imgModel))
		require.NoError(t, overWriter.WriteField("n", "11"))
		pOver, err := overWriter.CreateFormFile("image", "a.png")
		require.NoError(t, err)
		_, err = pOver.Write([]byte("pngdata"))
		require.NoError(t, err)
		require.NoError(t, overWriter.Close())

		wOver := httptest.NewRecorder()
		reqOver := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &overBuf)
		reqOver.Header.Set("Content-Type", overWriter.FormDataContentType())
		engine.ServeHTTP(wOver, reqOver)
		assert.Equal(t, http.StatusBadRequest, wOver.Code, wOver.Body.String())
	})

	t.Run("language n multiplier, reasoning/thinking budget floor, >64KB max_tokens_to_sample, and omitted max_tokens cap", func(t *testing.T) {
		// 1. >64KB /v1/messages honors max_tokens_to_sample.
		wSample := httptest.NewRecorder()
		reqSample := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens_to_sample":3000}`, fx.chatModel, pad70K),
		))
		reqSample.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wSample, reqSample)
		require.Equal(t, http.StatusOK, wSample.Code, wSample.Body.String())
		var sampleResp map[string]any
		require.NoError(t, common.Unmarshal(wSample.Body.Bytes(), &sampleResp))
		assert.EqualValues(t, 3000, sampleResp["max_out"])
		assert.EqualValues(t, 0, sampleResp["bounded_cap"], "explicit max_tokens_to_sample must not set omitted cap")

		// 2. Language n=4 multiplies reserved max_out while keeping per_choice=1000.
		wN := httptest.NewRecorder()
		reqN := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens":1000,"n":4}`, fx.chatModel, pad70K),
		))
		reqN.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wN, reqN)
		require.Equal(t, http.StatusOK, wN.Code, wN.Body.String())
		var nResp map[string]any
		require.NoError(t, common.Unmarshal(wN.Body.Bytes(), &nResp))
		assert.EqualValues(t, 4000, nResp["max_out"])
		assert.EqualValues(t, 1000, nResp["per_choice"])

		// 3. Thinking budget_tokens=5000 with tiny max_tokens=100 and n=2 reserves (5000+1)*2=10002.
		wThink := httptest.NewRecorder()
		reqThink := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"pad":%q,"max_tokens":100,"n":2,"reasoning":{"max_tokens":4000},"thinking":{"type":"enabled","budget_tokens":5000}}`, fx.chatModel, pad70K),
		))
		reqThink.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wThink, reqThink)
		require.Equal(t, http.StatusOK, wThink.Code, wThink.Body.String())
		var thinkResp map[string]any
		require.NoError(t, common.Unmarshal(wThink.Body.Bytes(), &thinkResp))
		assert.EqualValues(t, 10002, thinkResp["max_out"])
		assert.EqualValues(t, 5001, thinkResp["per_choice"])

		// 4. Omitted max_tokens with n=1 sets MaaSBoundedMaxTokensContextKey to schema ceiling (65536),
		// and omitted max_tokens with n=3 reserves 4096*3=12288 with bounded_cap=4096.
		wOmit1 := httptest.NewRecorder()
		reqOmit1 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"input":"hi"}`, fx.chatModel),
		))
		reqOmit1.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wOmit1, reqOmit1)
		require.Equal(t, http.StatusOK, wOmit1.Code, wOmit1.Body.String())
		var omit1Resp map[string]any
		require.NoError(t, common.Unmarshal(wOmit1.Body.Bytes(), &omit1Resp))
		assert.EqualValues(t, 65536, omit1Resp["max_out"])
		assert.EqualValues(t, 65536, omit1Resp["bounded_cap"])

		wOmitN := httptest.NewRecorder()
		reqOmitN := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"n":3}`, fx.chatModel),
		))
		reqOmitN.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wOmitN, reqOmitN)
		require.Equal(t, http.StatusOK, wOmitN.Code, wOmitN.Body.String())
		var omitNResp map[string]any
		require.NoError(t, common.Unmarshal(wOmitN.Body.Bytes(), &omitNResp))
		assert.EqualValues(t, 12288, omitNResp["max_out"])
		assert.EqualValues(t, 4096, omitNResp["bounded_cap"])

		// 5. Image n=10 (maas.MaxImageCount) succeeds.
		wImg10 := httptest.NewRecorder()
		reqImg10 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"n":10}`, fx.imgModel),
		))
		reqImg10.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(wImg10, reqImg10)
		require.Equal(t, http.StatusOK, wImg10.Code, wImg10.Body.String())
	})
}

func TestExtractAudioDurationSecondsBlocksWAVSpoofingAndCompressedUnderReservation(t *testing.T) {
	const fileSize25MB = int64(25 * 1024 * 1024)
	// 16kHz, mono, 16-bit PCM => true byte rate = 32,000 B/s => ~820s for 25 MiB.
	const expected25MB16kMonoSec = int64((fileSize25MB - 44 + 32000 - 1) / 32000)

	t.Run("spoofed ByteRate=0xFFFFFFFF on 25MB WAV uses computed PCM byte rate instead of 1s", func(t *testing.T) {
		hdr := buildTestWAVHeader(1, 1, 16000, 0xFFFFFFFF, 16, uint32(fileSize25MB-44))
		got := extractAudioDurationSeconds(hdr, fileSize25MB)
		assert.Equal(t, expected25MB16kMonoSec, got)
	})

	t.Run("spoofed dataSize=1 on 25MB WAV uses actual payload bytes instead of 1s", func(t *testing.T) {
		hdr := buildTestWAVHeader(1, 1, 16000, 32000, 16, 1)
		got := extractAudioDurationSeconds(hdr, fileSize25MB)
		assert.Equal(t, expected25MB16kMonoSec, got)
	})

	t.Run("bogus zero-channel WAV header falls back to conservative 16kbps floor", func(t *testing.T) {
		hdr := buildTestWAVHeader(1, 0, 16000, 0xFFFFFFFF, 16, 1)
		got := extractAudioDurationSeconds(hdr, 200_000)
		assert.Equal(t, int64(100), got)
	})

	t.Run("non-WAV compressed 16kbps audio uses conservative 2000 B/s floor instead of 16000 B/s", func(t *testing.T) {
		webmHeader := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x01, 0x02, 0x03, 0x04}
		got := extractAudioDurationSeconds(webmHeader, 200_000)
		assert.Equal(t, int64(100), got)
	})

	t.Run("spoofed single-header M4A container reserves conservative ceiling while honest M4A settles exact probed duration", func(t *testing.T) {
		buildTestM4A := func(claimedSeconds uint32, totalSize int) []byte {
			buf := make([]byte, max(totalSize, 144))
			// ftyp box (20 bytes)
			binary.BigEndian.PutUint32(buf[0:4], 20)
			copy(buf[4:8], "ftyp")
			copy(buf[8:12], "M4A ")
			copy(buf[16:20], "M4A ")
			// moov box (116 bytes) + mvhd box (108 bytes)
			binary.BigEndian.PutUint32(buf[20:24], 116)
			copy(buf[24:28], "moov")
			binary.BigEndian.PutUint32(buf[28:32], 108)
			copy(buf[32:36], "mvhd")
			// version/flags=0 (36..40), creation=0 (40..44), modification=0 (44..48)
			binary.BigEndian.PutUint32(buf[48:52], 1000)                // timescale = 1000
			binary.BigEndian.PutUint32(buf[52:56], claimedSeconds*1000) // duration
			binary.BigEndian.PutUint32(buf[56:60], 0x00010000)          // rate 1.0
			binary.BigEndian.PutUint16(buf[60:62], 0x0100)              // volume 1.0
			binary.BigEndian.PutUint32(buf[72:76], 0x00010000)          // matrix[0]
			binary.BigEndian.PutUint32(buf[88:92], 0x00010000)          // matrix[4]
			binary.BigEndian.PutUint32(buf[104:108], 0x40000000)        // matrix[8]
			binary.BigEndian.PutUint32(buf[132:136], 1)                 // next_track_id
			// trailing free box
			if len(buf) >= 144 {
				binary.BigEndian.PutUint32(buf[136:140], uint32(len(buf)-136))
				copy(buf[140:144], "free")
			}
			return buf
		}

		// 1. Old 256kbps boundary forgery (7.2MB claiming 225s) exceeds tightened 128kbps ceiling -> rejected to 3600s for BOTH reserve & fallback.
		m4a225 := buildTestM4A(225, 256)
		res225, fb225 := probeAudioDurationBounds(context.Background(), bytes.NewReader(m4a225), m4a225, 7_200_000)
		assert.Equal(t, int64(3600), res225)
		assert.Equal(t, int64(3600), fb225)

		// 2. Plausible-bitrate spoofed M4A (480KB claiming 40s @ 96kbps, actual 240s @ 16kbps):
		// MaaSAudioAdmission reserves 240s (so upstream duration=240s settles at FULL 240s without clamping!),
		// while an honest 480KB 40s M4A omitting upstream duration settles at exact 40s fallback.
		fx := setupMaaSMiddlewareFixture(t)
		m4aPlausible := buildTestM4A(40, 480_000)

		runASR := func(reportUpstreamDuration float64) int64 {
			var settledOpID int64
			eng := gin.New()
			eng.Use(func(c *gin.Context) {
				c.Set(MaaSPrincipalContextKey, &fx.principal)
				c.Next()
			})
			eng.POST("/v1/audio/transcriptions", MaaSAudioAdmission(maas.OperationAudioTranscribe), func(c *gin.Context) {
				admitted, ok := MaaSAdmittedOperationFromContext(c)
				require.True(t, ok)
				settledOpID = admitted.Operation.ID
				if reportUpstreamDuration > 0 {
					c.Set(service.MaaSUpstreamAudioDurationContextKey, reportUpstreamDuration)
				}
				service.SettleMaaSAdmittedOperation(c, nil, nil, false)
				c.JSON(http.StatusOK, gin.H{"ok": true})
			})

			var mpBuf bytes.Buffer
			mw := multipart.NewWriter(&mpBuf)
			require.NoError(t, mw.WriteField("model", fx.audModel))
			fw, err := mw.CreateFormFile("file", "clip.m4a")
			require.NoError(t, err)
			_, err = fw.Write(m4aPlausible)
			require.NoError(t, err)
			require.NoError(t, mw.Close())

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mpBuf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			eng.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var res maas.FundReservation
			require.NoError(t, fx.db.Where("operation_id = ?", settledOpID).First(&res).Error)
			assert.Equal(t, maas.ReservationStateSettled, res.State)
			return res.CapturedQuota
		}

		// Sale expr: u("audio_seconds") * 0.001 * 500,000 = 500 quota/sec.
		// Forged 240s file where upstream reports duration=240s settles at FULL 240 * 500 = 120,000 (not clamped to 40 * 500 = 20,000!).
		assert.Equal(t, int64(120_000), runASR(240.0))
		// Honest 40s file where upstream omits duration settles at probed 40 * 500 = 20,000.
		assert.Equal(t, int64(20_000), runASR(0))
	})
}
