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
				"max_out":    admitted.Estimate.BoundedMaxOutTokens,
				"max_charge": admitted.Estimate.MaxChargeQuota,
				"body_valid": bodyValid,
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
}
