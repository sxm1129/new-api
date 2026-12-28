package billing_setting_test

import (
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGPT6AstraBuiltinBilling(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	savedOptions := common.OptionMap
	t.Cleanup(func() {
		*settings, common.OptionMap = saved, savedOptions
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	common.OptionMap = map[string]string{"billing_setting.billing_mode": `{}`, "billing_setting.billing_expr": `{}`}
	require.NoError(t, config.GlobalConfig.LoadFromDB(common.OptionMap))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("gpt-6-astra"))
	expression, ok := billing_setting.GetBillingExpr("gpt-6-astra")
	require.True(t, ok)

	for _, tc := range []struct {
		name                                       string
		input, output, cached, written, written12h int
		request                                    string
		quota                                      int
	}{
		{"standard", 1000, 100, 0, 0, 0, `{}`, 7500},
		{"client flex cannot discount standard pricing", 1000, 100, 0, 0, 0, `{"service_tier":"flex"}`, 7500},
		{"cache at context boundary", 272000, 1000, 200000, 20000, 0, `{}`, 510000},
		{"whole request above boundary", 272001, 1000, 200000, 20000, 0, `{}`, 1007510},
		// The prompt caching guide example: 4000 of the 7000 writes are 12h.
		{"12h cache writes", 12000, 0, 4000, 7000, 4000, `{}`, 75750},
		{"12h cache writes above boundary", 300000, 0, 200000, 20000, 10000, `{}`, 1375000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &dto.Usage{
				PromptTokens: tc.input, CompletionTokens: tc.output,
				PromptTokensDetails: dto.InputTokenDetails{CachedTokens: tc.cached, CacheWriteTokens: tc.written,
					CacheWriteTokensDetails: &dto.CacheWriteTokenDetails{TTL30mTokens: tc.written - tc.written12h, TTL12hTokens: tc.written12h}},
			}
			params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression))
			result, err := billingexpr.ComputeTieredQuotaWithRequest(&billingexpr.BillingSnapshot{
				ExprString: expression, GroupRatio: 1, QuotaPerUnit: 500000,
			}, params, billingexpr.RequestInput{Body: []byte(tc.request)})
			require.NoError(t, err)
			assert.Equal(t, tc.quota, result.ActualQuotaAfterGroup)
		})
	}

	t.Run("admin options expose defaults without persisting them", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		controller.GetOptions(ctx)
		var response struct {
			Success bool
			Data    []model.Option
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		require.True(t, response.Success)
		found := map[string]string{}
		for _, option := range response.Data {
			if _, ok := common.OptionMap[option.Key]; ok {
				assert.NotContains(t, found, option.Key)
				var values map[string]string
				require.NoError(t, common.UnmarshalJsonStr(option.Value, &values))
				found[option.Key] = values["gpt-6-astra"]
				assert.Equal(t, `{}`, common.OptionMap[option.Key])
			}
		}
		assert.Equal(t, map[string]string{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": expression}, found)
	})

	for _, tc := range []struct {
		name, mode, expr, ratios, prices, wantMode string
	}{
		{"custom expression overrides legacy price", "tiered_expr", "p * 7", `{"gpt-6-astra":8}`, `{}`, "tiered_expr"},
		{"explicit ratio mode", "ratio", "", `{}`, `{}`, "ratio"},
		{"existing free token price", "", "", `{"gpt-6-astra":0}`, `{}`, "ratio"},
		{"existing per-call price", "", "", `{}`, `{"gpt-6-astra":0.1}`, "ratio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
			if tc.mode != "" {
				settings.BillingMode["gpt-6-astra"] = tc.mode
			}
			if tc.expr != "" {
				settings.BillingExpr["gpt-6-astra"] = tc.expr
			}
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(tc.ratios))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(tc.prices))
			assert.Equal(t, tc.wantMode, billing_setting.GetBillingMode("gpt-6-astra"))
			actual, ok := billing_setting.GetBillingExpr("gpt-6-astra")
			assert.Equal(t, tc.expr, actual)
			assert.Equal(t, tc.expr != "", ok)
		})
	}
}

func TestImageModelBuiltinPricesAndOverrides(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	for _, name := range []string{"gpt-image-2", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare"} {
		t.Run(name, func(t *testing.T) {
			*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
			expression, ok := billing_setting.GetBillingExpr(name)
			require.True(t, ok)
			usage := &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{
				CachedTokens: 300, ImageTokens: 600, CachedTokensDetails: &dto.CachedTokenDetails{ImageTokens: common.GetPointer(200)},
			}}
			result, err := billingexpr.ComputeTieredQuota(&billingexpr.BillingSnapshot{ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000},
				service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)))
			require.NoError(t, err)
			assert.Equal(t, 4113, result.ActualQuotaAfterGroup)
			encoded, err := common.Marshal(map[string]float64{name: 0})
			require.NoError(t, err)
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(encoded)))
			assert.Equal(t, "ratio", billing_setting.GetBillingMode(name))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
			assert.Equal(t, "ratio", billing_setting.GetBillingMode(name))
			settings.BillingMode[name] = "tiered_expr"
			settings.BillingExpr[name] = `tier("custom", p * 7)`
			actual, ok := billing_setting.GetBillingExpr(name)
			require.True(t, ok)
			assert.Equal(t, settings.BillingExpr[name], actual)
		})
	}
}

// DeepSeek prices are peak/off-peak expressions in USD per 1M tokens; peak is
// twice off-peak. The same usage settles to the same quota from a Chat,
// Responses or Anthropic response, and the Search/Fetch routing names cost
// $0.75 per 1,000 requests with no token price. Which tier runs depends on the clock; both are pinned here.
func TestDeepSeekBuiltinBilling(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))

	// 1000 cache-miss + 2000 cache-hit input tokens and 500 output tokens.
	chat := &dto.Usage{PromptTokens: 3000, CompletionTokens: 500, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 2000}}
	responses := &dto.Usage{}
	service.ApplyResponsesUsage(responses, &dto.Usage{InputTokens: 3000, OutputTokens: 500, InputTokensDetails: &dto.InputTokenDetails{CachedTokens: 2000}})
	anthropic := &dto.Usage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 2000}, UsageSemantic: "anthropic"}
	quota := func(t *testing.T, expression string, usage *dto.Usage) billingexpr.TieredResult {
		t.Helper()
		params := service.BuildTieredTokenParams(usage, usage.UsageSemantic == "anthropic", billingexpr.UsedVars(expression))
		result, err := billingexpr.ComputeTieredQuota(&billingexpr.BillingSnapshot{
			ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000,
		}, params)
		require.NoError(t, err)
		return result
	}
	for model, want := range map[string]map[string]int{
		// flash: 1000*0.15 + 2000*0.003 + 500*0.6 = $0.000456 off-peak.
		"deepseek-flash":               {"off_peak": 228, "peak": 456},
		"deepseek-v4-flash":            {"off_peak": 228, "peak": 456},
		"deepseek-v4-flash-vision-exp": {"off_peak": 228, "peak": 456},
		// pro: 1000*0.66 + 2000*0.022 + 500*1.98 = $0.001694 off-peak.
		"deepseek-v4-pro": {"off_peak": 847, "peak": 1694},
	} {
		t.Run(model, func(t *testing.T) {
			assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode(model))
			expression, ok := billing_setting.GetBillingExpr(model)
			require.True(t, ok)
			for _, tc := range []struct {
				at, tier string
			}{
				{"2027-01-01T10:00:00+08:00", "off_peak"}, // Friday, New Year
				{"2027-01-02T10:00:00+08:00", "off_peak"},
				{"2027-01-04T10:00:00+08:00", "peak"},
				{"2027-01-31T10:00:00+08:00", "off_peak"}, // Sunday makeup workday
				{"2027-02-10T15:00:00+08:00", "off_peak"}, // Spring Festival break
				{"2027-02-15T14:00:00+08:00", "peak"},
				{"2027-02-15T18:00:00+08:00", "off_peak"},
			} {
				at, err := time.Parse(time.RFC3339, tc.at)
				require.NoError(t, err)
				synctest.Test(t, func(t *testing.T) {
					time.Sleep(time.Until(at))
					for name, usage := range map[string]*dto.Usage{"chat": chat, "responses": responses, "anthropic": anthropic} {
						result := quota(t, expression, usage)
						assert.Equal(t, tc.tier, result.MatchedTier, "%s at %s", name, tc.at)
						assert.Equal(t, want[tc.tier], result.ActualQuotaAfterGroup, "%s at %s", name, tc.at)
					}
				})
			}
		})
	}
	for _, model := range []string{"deepseek-search", "deepseek-fetch"} {
		expression, ok := billing_setting.GetBillingExpr(model)
		require.True(t, ok, model)
		result := quota(t, expression, &dto.Usage{})
		assert.Equal(t, billingexpr.BillingUnitRequest, result.BillingUnit, model)
		assert.Equal(t, 375, result.ActualQuotaAfterGroup, model)
	}
}

func TestOfficialCatalogBuiltinBilling(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))

	quota := func(expression string, usage *dto.Usage, claude bool) int {
		params := service.BuildTieredTokenParams(usage, claude, billingexpr.UsedVars(expression))
		result, err := billingexpr.ComputeTieredQuota(&billingexpr.BillingSnapshot{
			ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000,
		}, params)
		require.NoError(t, err)
		return result.ActualQuotaAfterGroup
	}

	for _, tc := range []struct {
		name       string
		model      string
		usage      *dto.Usage
		claude     bool
		wantQuota  int
		wantShared string
	}{
		{"gpt-5.1 cache", "gpt-5.1", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 200}}, false, 1013, "gpt-5.1-2025-11-13"},
		{"gpt-5.1-codex-mini", "gpt-5.1-codex-mini", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 225, ""},
		{"gpt-5.2", "gpt-5.2", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 1575, "gpt-5.3-codex"},
		{"gpt-5.2-pro", "gpt-5.2-pro", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 18900, "gpt-5.2-pro-2025-12-11"},
		{"gpt-5-pro", "gpt-5-pro", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 13500, ""},
		{"gpt-5.4 cache", "gpt-5.4", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 200}}, false, 1775, "gpt-5.4-2026-03-05"},
		{"gpt-5.4 long context", "gpt-5.4", &dto.Usage{PromptTokens: 300000, CompletionTokens: 0}, false, 750000, ""},
		{"gpt-5.4-pro", "gpt-5.4-pro", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 24000, ""},
		{"gpt-5.4-pro long context", "gpt-5.4-pro", &dto.Usage{PromptTokens: 300000, CompletionTokens: 0}, false, 9000000, ""},
		{"claude-sonnet-4-6 cache", "claude-sonnet-4-6", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 200, CachedCreationTokens: 100}, UsageSemantic: "anthropic"}, true, 2468, ""},
		{"claude-opus-5-6 cache", "claude-opus-5-6", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 200, CachedCreationTokens: 100}, UsageSemantic: "anthropic"}, true, 3270, "claude-opus-5-5"},
		{"claude-haiku-5-5", "claude-haiku-5-5", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, true, 75, ""},
		{"claude-haiku-5-5 long context", "claude-haiku-5-5", &dto.Usage{PromptTokens: 100001, CompletionTokens: 0}, true, 25000, ""},
		{"claude-sonnet-5-6", "claude-sonnet-5-6", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, true, 1500, "claude-sonnet-5-5"},
		{"kimi-k3", "kimi-k3", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 2250, ""},
		{"grok-4.7", "grok-4.7", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 1300, "grok-4.6"},
		{"glm-5.4", "glm-5.4", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 920, "glm-5.3"},
		{"mistral-large-latest", "mistral-large-latest", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 455, "mistral-large-4"},
		{"qwen3.8-flash", "qwen3.8-flash", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 99, ""},
		{"qwen3.7-plus", "qwen3.7-plus", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 280, ""},
		{"qwen3.7-plus long context", "qwen3.7-plus", &dto.Usage{PromptTokens: 256001, CompletionTokens: 0}, false, 153601, ""},
		{"jina-embeddings-v5.1-omni-small", "jina-embeddings-v5.1-omni-small", &dto.Usage{PromptTokens: 1000, CompletionTokens: 0}, false, 25, ""},
		{"360gpt-pro", "360gpt-pro", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 171, ""},
		{"gemini-2.5-flash-lite audio", "gemini-2.5-flash-lite", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 200, AudioTokens: 100}}, false, 71, ""},
		{"gemini-3-flash-preview", "gemini-3-flash-preview", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 400, ""},
		{"gemini-3.1-flash-lite", "gemini-3.1-flash-lite", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 200, ""},
		{"gemini-3.1-pro-preview", "gemini-3.1-pro-preview", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 1600, "gemini-3.1-pro-preview-customtools"},
		{"gemini-3.1-pro-preview long context", "gemini-3.1-pro-preview", &dto.Usage{PromptTokens: 200001, CompletionTokens: 0}, false, 400002, ""},
		{"gpt-realtime audio", "gpt-realtime", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{AudioTokens: 400}, CompletionTokenDetails: dto.OutputTokenDetails{AudioTokens: 50}}, false, 9600, "gpt-realtime-1.5"},
		{"gpt-audio", "gpt-audio", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{AudioTokens: 400}, CompletionTokenDetails: dto.OutputTokenDetails{AudioTokens: 50}}, false, 9000, "gpt-audio-1.5"},
		{"omni-moderation-latest", "omni-moderation-latest", &dto.Usage{PromptTokens: 1000, CompletionTokens: 100}, false, 0, "omni-moderation-2024-09-26"},
		{"gemini-3-pro-image", "gemini-3-pro-image", &dto.Usage{PromptTokens: 1000, CompletionTokens: 1120, CompletionTokenDetails: dto.OutputTokenDetails{ImageTokens: 1120}}, false, 68200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode(tc.model))
			expression, ok := billing_setting.GetBillingExpr(tc.model)
			require.True(t, ok)
			assert.Equal(t, tc.wantQuota, quota(expression, tc.usage, tc.claude))
			if tc.wantShared != "" {
				shared, sharedOK := billing_setting.GetBillingExpr(tc.wantShared)
				require.True(t, sharedOK)
				assert.Equal(t, expression, shared)
			}
		})
	}

	encoded, err := common.Marshal(map[string]float64{"gpt-5.4": 0})
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(encoded)))
	assert.Equal(t, "ratio", billing_setting.GetBillingMode("gpt-5.4"))
}

func TestDefaultModelRatioDoesNotShadowBuiltinExpr(t *testing.T) {
	ratio_setting.InitRatioSettings()
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("gpt-5.6-luna"))
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("gpt-5.6-terra"))
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("openai/gpt-oss-120b"))

	encoded, err := common.Marshal(map[string]float64{"gpt-5.6-luna": 1.75})
	require.NoError(t, err)
	saved := ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(saved))
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(encoded)))
	assert.Equal(t, billing_setting.BillingModeRatio, billing_setting.GetBillingMode("gpt-5.6-luna"))
}

func TestBillingSettingConcurrentReadWriteAndFoldedPluginExpr(t *testing.T) {
	saved := config.GlobalConfig.ExportAllConfigs()
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":        `{"MiniMax-H3":"tiered_expr"}`,
		"billing_setting.billing_expr":        `{"MiniMax-H3":"u(\"seconds\") * 0.1"}`,
		"billing_setting.plugin_billing_expr": `{"qihu360-media::MiniMax-H3":"u(\"seconds\") * 0.2"}`,
	}))

	expr, ok := billing_setting.GetPluginBillingExpr("qihu360-media", "minimax-h3")
	require.True(t, ok)
	assert.Equal(t, `u("seconds") * 0.2`, expr)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				_ = billing_setting.GetBillingMode("minimax-h3")
				_, _ = billing_setting.GetBillingExpr("minimax-h3")
				_, _ = billing_setting.GetPluginBillingExpr("qihu360-media", "minimax-h3")
				_ = billing_setting.GetPluginBillingExprCopy()
			}
		})
	}
	wg.Go(func() {
		for i := range 50 {
			val := `{"qihu360-media::MiniMax-H3":"u(\"seconds\") * 0.2"}`
			if i%2 == 1 {
				val = `{"qihu360-media::MiniMax-H3":"u(\"seconds\") * 0.25"}`
			}
			_ = config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode":        `{"MiniMax-H3":"tiered_expr"}`,
				"billing_setting.billing_expr":        `{"MiniMax-H3":"u(\"seconds\") * 0.1"}`,
				"billing_setting.plugin_billing_expr": val,
			})
		}
	})
	wg.Wait()
}
