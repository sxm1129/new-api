package relay

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func TestPrepareResponsesRequestDeepSeekEffectiveReasoning(t *testing.T) {
	disableGlobalPassThrough(t)
	settings := model_setting.GetGlobalSettings()
	const input = `[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]`
	for _, tc := range []struct {
		name, effort, override, endpoint         string
		passthrough, replaceInput, wantReasoning bool
		globalPassthrough                        bool
	}{
		{name: "override enables thinking", effort: "none", override: "high", wantReasoning: true},
		{name: "override disables thinking", effort: "high", override: "none"},
		{name: "override replaces history", effort: "high", override: "high", replaceInput: true, wantReasoning: true},
		{name: "no override", effort: "high", wantReasoning: true},
		{name: "thinking disabled", effort: "none"},
		{name: "third party endpoint", effort: "none", override: "high", endpoint: "https://other.example"},
		{name: "passthrough bypasses overrides and normalization", effort: "none", override: "high", passthrough: true},
		{name: "global passthrough bypasses normalization", effort: "high", globalPassthrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings.PassThroughRequestEnabled = tc.globalPassthrough
			endpoint := tc.endpoint
			if endpoint == "" {
				endpoint = "https://API.DEEPSEEK.COM:443/v1"
			}
			raw := `{"model":"deepseek-flash","reasoning":{"effort":"` + tc.effort + `"},"input":` + input + `}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "deepseek-flash")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
			if tc.override != "" {
				ops := []any{map[string]any{"path": "reasoning.effort", "mode": "set", "value": tc.override}, map[string]any{"path": "vendor_extension", "mode": "set", "value": "preserved"}}
				if tc.replaceInput {
					var replacement any
					require.NoError(t, common.Unmarshal([]byte(input), &replacement))
					ops = append(ops, map[string]any{"path": "input", "mode": "set", "value": replacement})
				}
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": ops})
			}
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			t.Cleanup(func() { require.NoError(t, closer.Close()) })
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			if tc.passthrough || tc.globalPassthrough {
				assert.JSONEq(t, raw, string(wire))
				return
			}
			wantEffort := tc.effort
			if tc.override != "" {
				wantEffort = tc.override
				assert.Equal(t, "preserved", gjson.GetBytes(wire, "vendor_extension").String())
			}
			assert.Equal(t, wantEffort, gjson.GetBytes(wire, "reasoning.effort").String())
			if tc.wantReasoning {
				assert.Equal(t, "reasoning", gjson.GetBytes(wire, "input.0.type").String())
				assert.Equal(t, " ", gjson.GetBytes(wire, "input.0.content.0.text").String())
				assert.Equal(t, "function_call", gjson.GetBytes(wire, "input.1.type").String())
			} else {
				assert.JSONEq(t, input, gjson.GetBytes(wire, "input").Raw)
			}
		})
	}
}

// finalizedEgressPlugin rejects a body whose first input item is reasoning,
// which only the DeepSeek finalizer adds to the test request.
const finalizedEgressPlugin = `export const meta = {apiVersion: 1, key: "rp-finalized-egress", name: "Finalized egress", version: "1.0.0", author: {name: "Test"}};
export function egress(ctx, req) {
  const input = req.body && req.body.input;
  if (Array.isArray(input) && input.length && input[0].type === "reasoning") {
    return {action: "reject", code: "finalized.seen", message: "Egress saw the finalized body"};
  }
  return {action: "continue"};
}`

func TestPrepareResponsesRequestEgressReadsTheFinalizedBody(t *testing.T) {
	disableGlobalPassThrough(t)
	require.NoError(t, i18n.Init())
	plugin, err := jsplugin.DefaultRegistry.Register(finalizedEgressPlugin, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: `[{"id":"fe","name":"Finalized","plugin":"rp-finalized-egress","enabled":true,"global":true}]`}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: "[]"}))
	})

	raw := `{"model":"deepseek-flash","reasoning":{"effort":"high"},"input":[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "deepseek-flash")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://api.deepseek.com")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	_, _, apiErr := requestplugin.Ingress(c, types.RelayFormatOpenAIResponses)
	require.Nil(t, apiErr)
	var req dto.OpenAIResponsesRequest
	require.NoError(t, common.Unmarshal([]byte(raw), &req))
	info := relaycommon.GenRelayInfoResponses(c, &req)
	_, _, closer, apiErr := PrepareResponsesRequest(c, info, &req)
	if closer != nil {
		t.Cleanup(func() { _ = closer.Close() })
	}
	require.NotNil(t, apiErr, "egress must read the reasoning item the finalizer added")
	assert.Equal(t, types.ErrorCodeRequestRejected, apiErr.GetErrorCode())
}

func TestPrepareResponsesRequestFiltersDisabledFieldsOnMaaSEvenWhenPassThroughConfigured(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	settings.PassThroughRequestEnabled = true
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })

	raw := `{"model":"gpt-4o","service_tier":"flex","safety_identifier":"user-123","input":"hello"}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	c.Set("maas_admitted_operation", &maas.AdmittedLanguageOperation{})
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-4o")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://api.openai.com")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: true})

	var req dto.OpenAIResponsesRequest
	require.NoError(t, common.Unmarshal([]byte(raw), &req))
	info := relaycommon.GenRelayInfoResponses(c, &req)
	_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
	require.Nil(t, apiErr)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	wire, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(wire, "service_tier").Exists())
	assert.False(t, gjson.GetBytes(wire, "safety_identifier").Exists())
}

func TestResponsesHelperHandlesNilUsageWithoutPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = originalTimeout })
	service.InitHttpClient()
	fetchSettings := system_setting.GetFetchSetting()
	previousFetchSettings := *fetchSettings
	fetchSettings.AllowPrivateIp = true
	fetchSettings.AllowedPorts = []string{"1-65535"}
	t.Cleanup(func() { *fetchSettings = previousFetchSettings })

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedisEnabled := common.RedisEnabled
	previousMainDB := common.MainDatabaseType()
	previousLogDBType := common.LogDatabaseType()
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Channel{}, &model.Token{}, &model.Log{}, &model.VolcAssetCredential{}))
	model.DB, model.LOG_DB = database, database
	common.RedisEnabled = false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled = previousRedisEnabled
		common.SetDatabaseTypes(previousMainDB, previousLogDBType)
		_ = sqlDB.Close()
	})
	require.NoError(t, database.Create(&model.User{Id: 1, Username: "resp-nil-usage", Group: "default", Quota: 100000}).Error)

	const pluginSrc = `export const meta = {
		apiVersion: 1,
		key: "responses-nil-usage-test",
		name: "Responses Nil Usage",
		version: "1.0.0",
		author: {name: "Test"},
		relay: [{incoming_path: "/v1/responses", upstream_path: "/responses", converter: "plugin"}]
	};
	export function convertRequest(ctx, req) { return {body: req.body}; }
	export function convertResponse(ctx, resp) { return {body: resp.body}; }
	export function convertStreamEvent(ctx, ev) { return {body: {id: "resp_1", object: "response", status: "completed"}}; }`

	plugin, err := jsplugin.DefaultRegistry.Register(pluginSrc, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key) })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"ok\":true}\n\n"))
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	raw := `{"model":"gpt-4o","input":"hi"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	common.SetContextKey(c, constant.ContextKeyUserId, 1)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-4o")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeTaskPlugin)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
	common.SetContextKey(c, constant.ContextKeyChannelKey, "secret")
	common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{
		AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil),
	})
	common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{
		Generation: jsplugin.DefaultRegistry.Generation(),
		Plugin:     plugin,
	})

	var req dto.OpenAIResponsesRequest
	require.NoError(t, common.Unmarshal([]byte(raw), &req))
	info := relaycommon.GenRelayInfoResponses(c, &req)

	require.NotPanics(t, func() {
		apiErr := ResponsesHelper(c, info)
		require.Nil(t, apiErr)
	})
}

type failOnReadReader struct {
	reads int
}

func (r *failOnReadReader) Read([]byte) (int, error) {
	r.reads++
	return 0, errors.New("unexpected body read")
}

func TestValidateRelayOutboundVolcAssetsNilChannelMetaAndCredentialLookup(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("nil ChannelMeta does not panic", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{OriginModelName: "gpt-4o"}

		require.NotPanics(t, func() {
			assert.False(t, shouldValidateOutboundVolcAssets(c, info))
			_, apiErr := validateRelayOutboundVolcAssets(c, info, strings.NewReader(`{"image":"asset://unverified"}`))
			assert.Nil(t, apiErr)
		})
	})

	previousDB := model.DB
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.VolcAssetCredential{}))
	model.DB = database
	model.InvalidateVolcAssetCredentialCache()
	t.Cleanup(func() {
		model.DB = previousDB
		model.InvalidateVolcAssetCredentialCache()
		_ = sqlDB.Close()
	})
	require.NoError(t, database.Create(&model.VolcAssetCredential{
		ChannelId:   402,
		BaseURL:     "https://ark.cn-beijing.volces.com",
		AccessKeyID: "ak-test",
		SecretKey:   "sk-test",
	}).Error)
	model.InvalidateVolcAssetCredentialCache()

	t.Run("normal OpenAI channel without VolcAssetCredential returns in O(1) without reading body", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType: constant.ChannelTypeOpenAI,
				ChannelId:   401,
			},
		}

		unread := &failOnReadReader{}
		gotBody, apiErr := validateRelayOutboundVolcAssets(c, info, unread)
		assert.Nil(t, apiErr)
		assert.Same(t, unread, gotBody)
		assert.Zero(t, unread.reads, "non-VolcEngine channel without VolcAssetCredential must not read or scan body")

		// Task platforms without VolcAssetCredential and without PinSourceVolcAsset are also skipped.
		taskInfo := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType: constant.ChannelTypeTaskPlugin,
				ChannelId:   401,
			},
		}
		needScan, scanErr := requiresOutboundVolcAssetValidation(c, taskInfo)
		require.NoError(t, scanErr)
		assert.False(t, needScan)

		// VolcEngine / DoubaoVideo / PinSourceVolcAsset still require validation.
		doubaoInfo := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType: constant.ChannelTypeDoubaoVideo,
				ChannelId:   401,
			},
		}
		needScan, scanErr = requiresOutboundVolcAssetValidation(c, doubaoInfo)
		require.NoError(t, scanErr)
		assert.True(t, needScan)

		cPinned, _ := gin.CreateTestContext(httptest.NewRecorder())
		cPinned.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
		service.GetChannelConstraints(cPinned).AddPin(taskdto.ChannelPin{
			ChannelId: 401,
			Source:    taskdto.PinSourceVolcAsset,
			Rank:      taskdto.PinRankVolcAsset,
			RetryMode: taskdto.PinRetrySameChannel,
		})
		needScan, scanErr = requiresOutboundVolcAssetValidation(cPinned, taskInfo)
		require.NoError(t, scanErr)
		assert.True(t, needScan)
	})

	t.Run("non-VolcEngine channel holding VolcAssetCredential blocks unverified asset URIs including escapes", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType: constant.ChannelTypeOpenAI,
				ChannelId:   402,
			},
		}

		for _, payload := range []string{
			`{"input":[{"type":"image_url","image_url":"asset://unverified-1"}]}`,
			`{"custom":"\u0061sset:\/\/unverified-2"}`,
		} {
			_, apiErr := validateRelayOutboundVolcAssets(c, info, strings.NewReader(payload))
			require.NotNil(t, apiErr, payload)
			assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
			assert.Equal(t, types.ErrorCode("volc_asset_unverified"), apiErr.GetErrorCode())
		}

		// Clean payloads without asset:// pass without error.
		_, apiErr := validateRelayOutboundVolcAssets(c, info, strings.NewReader(`{"input":"hello"}`))
		assert.Nil(t, apiErr)
	})

	t.Run("DB lookup error fails closed with 403 volc_asset_unverified before reading body", func(t *testing.T) {
		rawDB, err := database.DB()
		require.NoError(t, err)
		require.NoError(t, rawDB.Close())
		model.InvalidateVolcAssetCredentialCache()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType: constant.ChannelTypeOpenAI,
				ChannelId:   403,
			},
		}

		unread := &failOnReadReader{}
		_, blockedErr := validateRelayOutboundVolcAssets(c, info, unread)
		require.NotNil(t, blockedErr)
		assert.Equal(t, http.StatusForbidden, blockedErr.StatusCode)
		assert.Equal(t, types.ErrorCode("volc_asset_unverified"), blockedErr.GetErrorCode())
		assert.Zero(t, unread.reads)
	})
}

func TestResolveOriginTaskVolcAssetPinConflictAndProbeRelease(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousDB := model.DB
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.Task{}))
	model.DB = database
	prevCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		model.DB = previousDB
		common.MemoryCacheEnabled = prevCache
		_ = sqlDB.Close()
	})

	chInitial := &model.Channel{Id: 501, Name: "ch-initial", Key: "sk-501", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: "sora-2"}
	chOrigin := &model.Channel{Id: 502, Name: "ch-origin", Key: "sk-502", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: "sora-2"}
	require.NoError(t, database.Create(chInitial).Error)
	require.NoError(t, database.Create(chOrigin).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "sora-2", ChannelId: 501, Enabled: true}).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "sora-2", ChannelId: 502, Enabled: true}).Error)
	require.NoError(t, database.Create(&model.Task{
		TaskID:    "vid_origin_502",
		UserId:    7,
		ChannelId: 502,
		Properties: model.Properties{
			OriginModelName: "sora-2",
		},
	}).Error)

	t.Run("rejects remix when PinSourceVolcAsset conflicts with origin task channel", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_origin_502/remix", nil)
		c.Params = gin.Params{{Key: "video_id", Value: "vid_origin_502"}}
		service.GetChannelConstraints(c).AddPin(taskdto.ChannelPin{
			ChannelId: 501,
			Source:    taskdto.PinSourceVolcAsset,
			Rank:      taskdto.PinRankVolcAsset,
			RetryMode: taskdto.PinRetrySameChannel,
		})

		info := &relaycommon.RelayInfo{
			UserId:          7,
			OriginModelName: "sora-2",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelId:   501,
				ChannelType: constant.ChannelTypeOpenAI,
			},
			TaskRelayInfo: &relaycommon.TaskRelayInfo{},
		}
		taskErr := ResolveOriginTask(c, info)
		require.NotNil(t, taskErr)
		assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
		assert.Equal(t, "volc_asset_channel_conflict", taskErr.Code)
		assert.True(t, taskErr.LocalError)
		assert.Nil(t, info.LockedChannel)
		assert.Equal(t, 501, info.ChannelId)
	})

	t.Run("releases initial channel half-open probe before switching to origin task channel", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_origin_502/remix", nil)
		c.Params = gin.Params{{Key: "video_id", Value: "vid_origin_502"}}
		c.Set("smart_route_decision", "half_open_probe")
		c.Set("smart_route_probe_id", uint64(99))
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "sora-2")

		info := &relaycommon.RelayInfo{
			UserId:          7,
			OriginModelName: "sora-2",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelId:   501,
				ChannelType: constant.ChannelTypeOpenAI,
			},
			TaskRelayInfo: &relaycommon.TaskRelayInfo{},
		}
		taskErr := ResolveOriginTask(c, info)
		require.Nil(t, taskErr)
		assert.Equal(t, 502, info.ChannelId)
		assert.Equal(t, 502, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
		require.NotNil(t, info.LockedChannel)
		probeVal, exists := c.Get("smart_route_probe_id")
		require.True(t, exists)
		assert.Equal(t, uint64(0), probeVal, "initial channel half-open probe must be released before overwriting ChannelId")
	})

	t.Run("rejects remix when PinSourceToken conflicts with origin task channel unconditionally", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_origin_502/remix", nil)
		c.Params = gin.Params{{Key: "video_id", Value: "vid_origin_502"}}
		service.GetChannelConstraints(c).AddPin(taskdto.ChannelPin{
			ChannelId: 501,
			Source:    taskdto.PinSourceToken,
			Rank:      taskdto.PinRankToken,
			RetryMode: taskdto.PinRetrySingleAttempt,
		})
		info := &relaycommon.RelayInfo{
			UserId:          7,
			OriginModelName: "sora-2",
			ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: 501, ChannelType: constant.ChannelTypeOpenAI},
			TaskRelayInfo:   &relaycommon.TaskRelayInfo{},
		}
		taskErr := ResolveOriginTask(c, info)
		require.NotNil(t, taskErr)
		assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
		assert.Equal(t, "channel_pin_conflict", taskErr.Code)
	})

	t.Run("enforces group/model check and propagates auto group + Type-61/60 plugin context", func(t *testing.T) {
		// Register a minimal task plugin for Type-61 / Type-60 remix restoration.
		const remixPluginSrc = `
export const meta = {apiVersion:1,key:"remix-test-plugin",name:"Remix Test",version:"1.0.0",author:{name:"Test"},models:["remix-video"],fetchMode:"per_task"};
export function buildSubmitRequest(){return {url:"https://example.com",method:"POST",body:{}};}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://example.com"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
		loaded, regErr := jsplugin.DefaultRegistry.Register(remixPluginSrc, jsplugin.Options{})
		require.NoError(t, regErr)
		t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(loaded.Meta.Key) })

		pluginSetting := `{"task_plugin_key":"remix-test-plugin"}`
		ch61 := &model.Channel{Id: 503, Name: "ch-61", Key: "sk-503", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeTaskPlugin, Group: "vip", Models: "remix-video", Setting: &pluginSetting}
		ch60 := &model.Channel{Id: 504, Name: "ch-60", Key: "sk-504", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeNewAPI, Group: "vip", Models: "remix-video"}
		require.NoError(t, database.Create(ch61).Error)
		require.NoError(t, database.Create(ch60).Error)
		require.NoError(t, database.Create(&model.Ability{Group: "vip", Model: "remix-video", ChannelId: 503, Enabled: true}).Error)
		require.NoError(t, database.Create(&model.Ability{Group: "vip", Model: "remix-video", ChannelId: 504, Enabled: true}).Error)
		require.NoError(t, database.Create(&model.Task{
			TaskID: "vid_origin_503", UserId: 7, ChannelId: 503, Platform: "remix-test-plugin",
			Properties: model.Properties{OriginModelName: "remix-video"},
		}).Error)
		require.NoError(t, database.Create(&model.Task{
			TaskID: "vid_origin_504", UserId: 7, ChannelId: 504, Platform: "remix-test-plugin",
			Properties: model.Properties{OriginModelName: "remix-video"},
		}).Error)

		// Forbidden group ("default") is rejected unconditionally even without VolcAsset pin.
		cForbid, _ := gin.CreateTestContext(httptest.NewRecorder())
		cForbid.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_origin_503/remix", nil)
		cForbid.Params = gin.Params{{Key: "video_id", Value: "vid_origin_503"}}
		common.SetContextKey(cForbid, constant.ContextKeyUsingGroup, "default")
		infoForbid := &relaycommon.RelayInfo{UserId: 7, UsingGroup: "default", ChannelMeta: &relaycommon.ChannelMeta{}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
		forbidErr := ResolveOriginTask(cForbid, infoForbid)
		require.NotNil(t, forbidErr)
		assert.Equal(t, http.StatusForbidden, forbidErr.StatusCode)
		assert.Equal(t, "origin_task_channel_forbidden", forbidErr.Code)

		// Auto group resolves to "vip" and restores Type-61 and Type-60 plugin context so getTaskAdaptorForRequest succeeds.
		for _, tc := range []struct {
			name      string
			videoID   string
			channelID int
		}{
			{name: "type-61 task plugin", videoID: "vid_origin_503", channelID: 503},
			{name: "type-60 newapi", videoID: "vid_origin_504", channelID: 504},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cAuto, _ := gin.CreateTestContext(httptest.NewRecorder())
				cAuto.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/"+tc.videoID+"/remix", nil)
				cAuto.Params = gin.Params{{Key: "video_id", Value: tc.videoID}}
				common.SetContextKey(cAuto, constant.ContextKeyUsingGroup, "auto")
				common.SetContextKey(cAuto, constant.ContextKeyUserGroup, "vip")
				common.SetContextKey(cAuto, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
				infoAuto := &relaycommon.RelayInfo{UserId: 7, UsingGroup: "auto", ChannelMeta: &relaycommon.ChannelMeta{}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
				require.Nil(t, ResolveOriginTask(cAuto, infoAuto))
				assert.Equal(t, tc.channelID, infoAuto.ChannelId)
				assert.Equal(t, "vip", infoAuto.UsingGroup)
				assert.Equal(t, "vip", common.GetContextKeyString(cAuto, constant.ContextKeyAutoGroup))
				assert.Equal(t, "remix-test-plugin", cAuto.GetString("platform"))
				assert.Equal(t, "remix-test-plugin", cAuto.GetString("task_plugin_key"))
				plat, adaptor := getTaskAdaptorForRequest(cAuto, constant.TaskPlatform(cAuto.GetString("platform")))
				assert.Equal(t, constant.TaskPlatform("remix-test-plugin"), plat)
				assert.NotNil(t, adaptor)
			})
		}
	})
}

func TestRemixWithOwnedVolcAssetEndToEndAndDeferredChecks(t *testing.T) {
	require.NoError(t, i18n.Init())
	gin.SetMode(gin.TestMode)

	previousDB := model.DB
	previousCache := common.MemoryCacheEnabled
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(
		&model.User{},
		&model.Channel{},
		&model.Ability{},
		&model.Task{},
		&model.VolcAssetCredential{},
		&model.VolcAssetBinding{},
	))
	model.DB = database
	common.MemoryCacheEnabled = false
	model.InvalidateVolcAssetCredentialCache()
	t.Cleanup(func() {
		model.DB = previousDB
		common.MemoryCacheEnabled = previousCache
		model.InvalidateVolcAssetCredentialCache()
		_ = sqlDB.Close()
	})

	base501 := "https://ch501.example"
	base502 := "https://ch502.example"
	weight := uint(100)
	priority := int64(10)
	require.NoError(t, database.Create(&model.Channel{
		Id: 501, Name: "ch-501", Key: "sk-501", Status: common.ChannelStatusEnabled,
		Type: constant.ChannelTypeOpenAI, Group: "default", Models: "sora-2",
		BaseURL: &base501, Weight: &weight, Priority: &priority,
	}).Error)
	require.NoError(t, database.Create(&model.Channel{
		Id: 502, Name: "ch-502", Key: "sk-502", Status: common.ChannelStatusEnabled,
		Type: constant.ChannelTypeOpenAI, Group: "default", Models: "sora-2",
		BaseURL: &base502, Weight: &weight, Priority: &priority,
	}).Error)
	require.NoError(t, database.Create(&model.Ability{
		Group: "default", Model: "sora-2", ChannelId: 501, Enabled: true, Priority: &priority, Weight: weight,
	}).Error)
	require.NoError(t, database.Create(&model.Ability{
		Group: "default", Model: "sora-2", ChannelId: 502, Enabled: true, Priority: &priority, Weight: weight,
	}).Error)
	for _, cid := range []int{501, 502} {
		require.NoError(t, database.Create(&model.VolcAssetCredential{
			ChannelId: cid, BaseURL: "https://ark.cn-beijing.volces.com", AccessKeyID: "ak", SecretKey: "sk",
		}).Error)
	}
	require.NoError(t, database.Create(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-501", ChannelId: 501, UserId: 7, Status: "Active",
	}).Error)
	require.NoError(t, database.Create(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-502", ChannelId: 502, UserId: 7, Status: "Active",
	}).Error)
	require.NoError(t, database.Create(&model.Task{
		TaskID: "vid_origin_502", UserId: 7, ChannelId: 502,
		Properties: model.Properties{OriginModelName: "sora-2"},
	}).Error)
	require.NoError(t, database.Create(&model.Task{
		TaskID: "vid_origin_502_unlisted_model", UserId: 7, ChannelId: 502,
		Properties: model.Properties{OriginModelName: "sora-2-unlisted"},
	}).Error)

	runMiddleware := func(t *testing.T, videoID, rawBody string, modelLimit map[string]bool) (*gin.Context, *httptest.ResponseRecorder) {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/"+videoID+"/remix", strings.NewReader(rawBody))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "video_id", Value: videoID}}
		t.Cleanup(func() { common.CleanupBodyStorage(c) })
		c.Set("id", 7)
		common.SetContextKey(c, constant.ContextKeyUserId, 7)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		if modelLimit != nil {
			common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
			common.SetContextKey(c, constant.ContextKeyTokenModelLimit, modelLimit)
		}
		middleware.ResolveVolcAssetAffinity()(c)
		require.False(t, c.IsAborted(), "ResolveVolcAssetAffinity should pass: %s", rec.Body.String())
		middleware.Distribute()(c)
		require.False(t, c.IsAborted(), "Distribute must defer empty-model remix checks: %s", rec.Body.String())
		return c, rec
	}

	t.Run("same-channel remix with owned asset and allowed token model limit succeeds", func(t *testing.T) {
		c, _ := runMiddleware(t, "vid_origin_502", `{"image":"asset://asset-502","prompt":"remix"}`, map[string]bool{"sora-2": true})
		info := &relaycommon.RelayInfo{
			UserId:        7,
			UsingGroup:    "default",
			ChannelMeta:   &relaycommon.ChannelMeta{},
			TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix},
		}
		taskErr := ResolveOriginTask(c, info)
		require.Nil(t, taskErr)
		assert.Equal(t, "sora-2", info.OriginModelName)
		assert.Equal(t, 502, info.ChannelId)
		assert.Equal(t, 502, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
		assert.Equal(t, base502, info.ChannelBaseUrl)
		assert.Equal(t, "sk-502", info.ApiKey)
		require.NotNil(t, info.LockedChannel)
	})

	t.Run("cross-channel remix with owned asset returns 400 volc_asset_channel_conflict", func(t *testing.T) {
		c, _ := runMiddleware(t, "vid_origin_502", `{"image":"asset://asset-501","prompt":"remix"}`, nil)
		info := &relaycommon.RelayInfo{
			UserId:        7,
			UsingGroup:    "default",
			ChannelMeta:   &relaycommon.ChannelMeta{},
			TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix},
		}
		taskErr := ResolveOriginTask(c, info)
		require.NotNil(t, taskErr)
		assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
		assert.Equal(t, "volc_asset_channel_conflict", taskErr.Code)
	})

	t.Run("same-channel remix where origin model is not permitted on channel returns 403 volc_asset_channel_forbidden", func(t *testing.T) {
		c, _ := runMiddleware(t, "vid_origin_502_unlisted_model", `{"image":"asset://asset-502","prompt":"remix"}`, nil)
		info := &relaycommon.RelayInfo{
			UserId:        7,
			UsingGroup:    "default",
			ChannelMeta:   &relaycommon.ChannelMeta{},
			TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix},
		}
		taskErr := ResolveOriginTask(c, info)
		require.NotNil(t, taskErr)
		assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
		assert.Equal(t, "volc_asset_channel_forbidden", taskErr.Code)
	})

	t.Run("deferred TokenModelLimitEnabled rejects forbidden origin model on remix", func(t *testing.T) {
		c, _ := runMiddleware(t, "vid_origin_502", `{"image":"asset://asset-502","prompt":"remix"}`, map[string]bool{"other-model": true})
		info := &relaycommon.RelayInfo{
			UserId:        7,
			UsingGroup:    "default",
			ChannelMeta:   &relaycommon.ChannelMeta{},
			TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix},
		}
		taskErr := ResolveOriginTask(c, info)
		require.NotNil(t, taskErr)
		assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
		assert.Equal(t, "token_model_forbidden", taskErr.Code)
	})
}

func TestGeminiAudioEmbeddingRerankValidateOutboundVolcAssets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()

	settings := model_setting.GetGlobalSettings()
	prevPassthrough := settings.PassThroughRequestEnabled
	settings.PassThroughRequestEnabled = false
	t.Cleanup(func() { settings.PassThroughRequestEnabled = prevPassthrough })

	previousDB := model.DB
	previousCache := common.MemoryCacheEnabled
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.VolcAssetCredential{}))
	model.DB = database
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		model.DB = previousDB
		common.MemoryCacheEnabled = previousCache
		model.InvalidateVolcAssetCredentialCache()
		_ = sqlDB.Close()
	})

	require.NoError(t, database.Create(&model.VolcAssetCredential{
		ChannelId:   601,
		BaseURL:     "https://ark.cn-beijing.volces.com",
		AccessKeyID: "ak-601",
		SecretKey:   "sk-601",
	}).Error)

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	newCtx := func(t *testing.T, path, rawBody string, channelType int, modelName string) *gin.Context {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(rawBody))
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })
		common.SetContextKey(c, constant.ContextKeyChannelId, 601)
		common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
		common.SetContextKey(c, constant.ContextKeyChannelKey, "sk-test")
		common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
		return c
	}

	t.Run("GeminiHelper blocks unverified asset:// before DoRequest", func(t *testing.T) {
		raw := `{"contents":[{"parts":[{"fileData":{"mimeType":"video/mp4","fileUri":"asset://unverified-gemini"}}]}]}`
		c := newCtx(t, "/v1beta/models/gemini-2.5-flash:generateContent", raw, constant.ChannelTypeGemini, "gemini-2.5-flash")
		var req dto.GeminiChatRequest
		require.NoError(t, common.Unmarshal([]byte(raw), &req))
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeGemini,
			OriginModelName: "gemini-2.5-flash",
			Request:         &req,
		}
		apiErr := GeminiHelper(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCode("volc_asset_unverified"), apiErr.GetErrorCode())
		assert.Zero(t, upstreamHits.Load())
	})

	t.Run("GeminiEmbeddingHandler blocks unverified asset:// before DoRequest", func(t *testing.T) {
		raw := `{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"asset://unverified-gem-emb"}}]}}`
		c := newCtx(t, "/v1beta/models/gemini-embedding-001:embedContent", raw, constant.ChannelTypeGemini, "gemini-embedding-001")
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeGemini,
			OriginModelName: "gemini-embedding-001",
		}
		apiErr := GeminiEmbeddingHandler(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCode("volc_asset_unverified"), apiErr.GetErrorCode())
		assert.Zero(t, upstreamHits.Load())
	})

	t.Run("AudioHelper blocks unverified asset:// before DoRequest", func(t *testing.T) {
		raw := `{"model":"tts-1","input":"hello","voice":"asset://unverified-audio"}`
		c := newCtx(t, "/v1/audio/speech", raw, constant.ChannelTypeOpenAI, "tts-1")
		req := &dto.AudioRequest{Model: "tts-1", Input: "hello", Voice: "asset://unverified-audio"}
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeAudioSpeech,
			OriginModelName: "tts-1",
			Request:         req,
		}
		apiErr := AudioHelper(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCode("volc_asset_unverified"), apiErr.GetErrorCode())
		assert.Zero(t, upstreamHits.Load())
	})

	t.Run("EmbeddingHelper blocks unverified asset:// before DoRequest", func(t *testing.T) {
		raw := `{"model":"text-embedding-3-small","input":"hello","user":"asset://unverified-embedding"}`
		c := newCtx(t, "/v1/embeddings", raw, constant.ChannelTypeOpenAI, "text-embedding-3-small")
		req := &dto.EmbeddingRequest{Model: "text-embedding-3-small", Input: "hello", User: "asset://unverified-embedding"}
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeEmbeddings,
			OriginModelName: "text-embedding-3-small",
			Request:         req,
		}
		apiErr := EmbeddingHelper(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCode("volc_asset_unverified"), apiErr.GetErrorCode())
		assert.Zero(t, upstreamHits.Load())
	})

	t.Run("RerankHelper blocks unverified asset:// before DoRequest", func(t *testing.T) {
		raw := `{"model":"jina-reranker-v2","query":"hello","documents":[{"image_url":"asset://unverified-rerank"}]}`
		c := newCtx(t, "/v1/rerank", raw, constant.ChannelTypeJina, "jina-reranker-v2")
		req := &dto.RerankRequest{Model: "jina-reranker-v2", Query: "hello", Documents: []any{map[string]any{"image_url": "asset://unverified-rerank"}}}
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeRerank,
			OriginModelName: "jina-reranker-v2",
			Request:         req,
		}
		apiErr := RerankHelper(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCode("volc_asset_unverified"), apiErr.GetErrorCode())
		assert.Zero(t, upstreamHits.Load())
	})
}

func TestCappedCompletionBoundsGeminiCandidatesAndCompaction(t *testing.T) {
	candidates := 4
	maxOut := uint(100)
	geminiInfo := &relaycommon.RelayInfo{
		BillingSource:           "subscription",
		SubscriptionAmountTotal: 100,
		RelayFormat:             types.RelayFormatGemini,
		Request: &dto.GeminiChatRequest{GenerationConfig: dto.GeminiChatGenerationConfig{
			MaxOutputTokens: &maxOut,
			CandidateCount:  &candidates,
		}},
	}
	assert.Equal(t, 400, cappedCompletionTokens(geminiInfo))

	compactInfo := &relaycommon.RelayInfo{
		BillingSource:           "subscription",
		SubscriptionAmountTotal: 100,
		RelayFormat:             types.RelayFormatOpenAIResponsesCompaction,
		Request:                 &dto.OpenAIResponsesCompactionRequest{Model: "gpt-4o"},
	}
	assert.Equal(t, omittedCappedCompletionTokens, cappedCompletionTokens(compactInfo))
	assert.Equal(t, omittedCappedCompletionTokens, compactInfo.GatewayCompletionCeiling)
	assert.Equal(t, omittedCappedCompletionTokens, cappedCompactionCeiling(compactInfo))

	plain := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAIResponsesCompaction,
		Request:     &dto.OpenAIResponsesCompactionRequest{Model: "gpt-4o"},
	}
	assert.Equal(t, 0, cappedCompletionTokens(plain))
}

func TestPrepareRequestBillingVideoModelGuard(t *testing.T) {
	require.NoError(t, i18n.Init())
	gin.SetMode(gin.TestMode)

	registry := jsplugin.NewRegistry()
	_, err := registry.Register(`export const meta = {
		apiVersion: 1, key: "billing-guard-video", name: "Billing Guard Video", version: "1.0.0", author: { name: "Test" },
		channelTypes: [35], models: ["MiniMax-Hailuo-2.3"], fetchMode: "per_task",
		protocols: ["openai_video"],
	};
	export function buildSubmitRequest() { return { method: "POST", path: "/submit", body: {} }; }
	export function parseSubmitResponse() { return { taskId: "t1", taskData: {} }; }
	export function buildQueryRequest() { return { method: "GET", path: "/query" }; }
	export function parseTaskResult() { return { status: "IN_PROGRESS", taskData: {} }; }
	export function listArtifacts() { return []; }
	export function buildContentRequest() { return { method: "GET", path: "/content" }; }
	export const protocols = {
		openai_video: {
			decodeRequest() { return { model: "MiniMax-Hailuo-2.3", prompt: "p" }; },
			render() { return { id: "t1", status: "in_progress" }; },
		},
	};`, jsplugin.Options{})
	require.NoError(t, err)

	prevRegistry := jsplugin.DefaultRegistry
	prevDB := model.DB
	prevCache := common.MemoryCacheEnabled
	prevCountToken := constant.CountToken
	prevGroupRatios := ratio_setting.GroupRatio2JSONString()
	quotaSetting := operation_setting.GetQuotaSetting()
	prevFreePreConsume := quotaSetting.EnableFreeModelPreConsume
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	require.NoError(t, db.Create(&model.Channel{
		Id: 1, Type: constant.ChannelTypeMiniMax, Key: "sk", Status: common.ChannelStatusEnabled,
		Name: "hailuo", Group: "video", Models: "MiniMax-Hailuo-2.3",
	}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "video", Model: "MiniMax-Hailuo-2.3", ChannelId: 1, Enabled: true}).Error)
	require.NoError(t, db.Create(&model.Channel{
		Id: 2, Type: constant.ChannelTypeOpenAI, Key: "sk-chat", Status: common.ChannelStatusEnabled,
		Name: "chat", Group: "default", Models: "MiniMax-Hailuo-2.3",
	}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "MiniMax-Hailuo-2.3", ChannelId: 2, Enabled: true}).Error)

	jsplugin.DefaultRegistry = registry
	model.DB = db
	common.MemoryCacheEnabled = false
	constant.CountToken = false
	quotaSetting.EnableFreeModelPreConsume = false
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"video":0,"default":0}`))
	t.Cleanup(func() {
		jsplugin.DefaultRegistry = prevRegistry
		model.DB = prevDB
		common.MemoryCacheEnabled = prevCache
		constant.CountToken = prevCountToken
		quotaSetting.EnableFreeModelPreConsume = prevFreePreConsume
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(prevGroupRatios))
		if sqlDB, closeErr := db.DB(); closeErr == nil {
			_ = sqlDB.Close()
		}
	})

	newCtx := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		return c
	}

	// Non-chat RelayModeResponses must bypass the chat-only guard.
	respCtx := newCtx()
	respInfo := &relaycommon.RelayInfo{
		UsingGroup:      "video",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeResponses,
	}
	respInfo.UserSetting.AcceptUnsetRatioModel = true
	assert.Nil(t, PrepareRequestBilling(respCtx, respInfo))

	// MaaS-admitted chat already passed capability validation and must bypass the group video-only guard.
	maasCtx := newCtx()
	maasCtx.Set("maas_admitted_operation", &maas.AdmittedLanguageOperation{})
	maasCtx.Set("maas_estimated_prompt_tokens", int64(42))
	maasInfo := &relaycommon.RelayInfo{
		UsingGroup:      "video",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeChatCompletions,
	}
	assert.Nil(t, PrepareRequestBilling(maasCtx, maasInfo))
	assert.Equal(t, 42, maasInfo.GetEstimatePromptTokens())

	// Pinned chat channel bypasses a video-only UsingGroup guard.
	pinnedChatCtx := newCtx()
	service.GetChannelConstraints(pinnedChatCtx).AddPin(taskdto.ChannelPin{
		ChannelId: 2,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	pinnedChatInfo := &relaycommon.RelayInfo{
		UsingGroup:      "video",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeChatCompletions,
	}
	pinnedChatInfo.UserSetting.AcceptUnsetRatioModel = true
	assert.Nil(t, PrepareRequestBilling(pinnedChatCtx, pinnedChatInfo))

	// Pinned video-only channel still rejects chat with HTTP 400 and SkipRetry.
	pinnedVideoCtx := newCtx()
	service.GetChannelConstraints(pinnedVideoCtx).AddPin(taskdto.ChannelPin{
		ChannelId: 1,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	pinnedVideoErr := PrepareRequestBilling(pinnedVideoCtx, &relaycommon.RelayInfo{
		UsingGroup:      "default",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeChatCompletions,
	})
	require.NotNil(t, pinnedVideoErr)
	assert.Equal(t, http.StatusBadRequest, pinnedVideoErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInvalidRequest, pinnedVideoErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(pinnedVideoErr))

	// Pinned channel lookup failure returns sanitized database error.
	pinnedMissingCtx := newCtx()
	service.GetChannelConstraints(pinnedMissingCtx).AddPin(taskdto.ChannelPin{
		ChannelId: 999,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	pinnedMissingErr := PrepareRequestBilling(pinnedMissingCtx, &relaycommon.RelayInfo{
		UsingGroup:      "default",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeChatCompletions,
	})
	require.NotNil(t, pinnedMissingErr)
	assert.Equal(t, types.ErrorCodeQueryDataError, pinnedMissingErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(pinnedMissingErr))
	assert.Equal(t, i18n.T(pinnedMissingCtx, i18n.MsgDatabaseError), pinnedMissingErr.Error())

	// Chat mode rejects video-only model with HTTP 400 and SkipRetry.
	chatCtx := newCtx()
	chatErr := PrepareRequestBilling(chatCtx, &relaycommon.RelayInfo{
		UsingGroup:      "video",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeChatCompletions,
	})
	require.NotNil(t, chatErr)
	assert.Equal(t, http.StatusBadRequest, chatErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInvalidRequest, chatErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(chatErr))

	// "auto" token with selected ContextKeyAutoGroup rejects video-only model with HTTP 400.
	autoCtx := newCtx()
	common.SetContextKey(autoCtx, constant.ContextKeyAutoGroup, "video")
	autoErr := PrepareRequestBilling(autoCtx, &relaycommon.RelayInfo{
		UsingGroup:      "auto",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeCompletions,
	})
	require.NotNil(t, autoErr)
	assert.Equal(t, http.StatusBadRequest, autoErr.StatusCode)
	assert.True(t, types.IsSkipRetryError(autoErr))

	// Claude /v1/messages and non-embedding Gemini generation endpoints also reject video-only models with HTTP 400.
	claudeCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	claudeCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	claudeErr := PrepareRequestBilling(claudeCtx, &relaycommon.RelayInfo{
		UsingGroup:      "video",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayFormat:     types.RelayFormatClaude,
		RelayMode:       relayconstant.RelayModeUnknown,
		RequestURLPath:  "/v1/messages",
	})
	require.NotNil(t, claudeErr)
	assert.Equal(t, http.StatusBadRequest, claudeErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInvalidRequest, claudeErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(claudeErr))

	for _, geminiPath := range []string{
		"/v1beta/models/MiniMax-Hailuo-2.3:generateContent",
		"/v1beta/models/MiniMax-Hailuo-2.3:streamGenerateContent?alt=sse",
	} {
		gCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gCtx.Request = httptest.NewRequest(http.MethodPost, geminiPath, nil)
		gErr := PrepareRequestBilling(gCtx, &relaycommon.RelayInfo{
			UsingGroup:      "video",
			OriginModelName: "MiniMax-Hailuo-2.3",
			RelayFormat:     types.RelayFormatGemini,
			RelayMode:       relayconstant.RelayModeGemini,
			RequestURLPath:  geminiPath,
		})
		require.NotNil(t, gErr, geminiPath)
		assert.Equal(t, http.StatusBadRequest, gErr.StatusCode, geminiPath)
		assert.Equal(t, types.ErrorCodeInvalidRequest, gErr.GetErrorCode(), geminiPath)
		assert.True(t, types.IsSkipRetryError(gErr), geminiPath)
	}

	// Gemini embedding and predict endpoints bypass the chat-only video guard.
	for _, nonChatGeminiPath := range []string{
		"/v1beta/models/MiniMax-Hailuo-2.3:embedContent",
		"/v1beta/models/MiniMax-Hailuo-2.3:EmbedContent",
		"/v1beta/models/MiniMax-Hailuo-2.3:batchEmbedContents",
		"/v1/engines/MiniMax-Hailuo-2.3/embeddings",
		"/v1beta/models/MiniMax-Hailuo-2.3:predictLongRunning?alt=sse",
		"/v1beta/models/MiniMax-Hailuo-2.3:PREDICT",
	} {
		gCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gCtx.Request = httptest.NewRequest(http.MethodPost, nonChatGeminiPath, nil)
		gInfo := &relaycommon.RelayInfo{
			UsingGroup:      "video",
			OriginModelName: "MiniMax-Hailuo-2.3",
			RelayFormat:     types.RelayFormatGemini,
			RelayMode:       relayconstant.RelayModeGemini,
			RequestURLPath:  nonChatGeminiPath,
		}
		gInfo.UserSetting.AcceptUnsetRatioModel = true
		assert.Nil(t, PrepareRequestBilling(gCtx, gInfo), nonChatGeminiPath)
	}

	// DB error returns sanitized database error message (no raw SQL/driver text).
	require.NoError(t, db.Migrator().DropTable(&model.Ability{}))
	dbErrCtx := newCtx()
	dbErr := PrepareRequestBilling(dbErrCtx, &relaycommon.RelayInfo{
		UsingGroup:      "video",
		OriginModelName: "MiniMax-Hailuo-2.3",
		RelayMode:       relayconstant.RelayModeChatCompletions,
	})
	require.NotNil(t, dbErr)
	assert.Equal(t, types.ErrorCodeQueryDataError, dbErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(dbErr))
	assert.Equal(t, i18n.T(dbErrCtx, i18n.MsgDatabaseError), dbErr.Error())
	assert.NotContains(t, strings.ToLower(dbErr.Error()), "no such table")
}

func TestPrepareResponsesClaudeCacheBreakpoints(t *testing.T) {
	disableGlobalPassThrough(t)
	const marked = `[{"role":"developer","content":[{"type":"input_text","text":"rules","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}]},
	{"role":"user","content":"run"},{"type":"function_call","call_id":"fc","name":"read","arguments":"{}"},
	{"type":"function_call_output","call_id":"fc","output":[{"type":"input_text","text":"result","prompt_cache_breakpoint":{"mode":"explicit"}}]}]`
	const plain = `[{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"again"}]`
	const five = `[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"b","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"c","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"d","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"e","prompt_cache_breakpoint":{"mode":"explicit"}}]}]`
	native := constant.GetChannelBaseURL(constant.ChannelTypeAnthropic)
	for _, tc := range []struct {
		name, endpoint, input, extra string
		count                        int
		pass                         bool
	}{
		{"active boundary", native + "/", marked, `,"prompt_cache_options":{"mode":"explicit"}`, 2, false},
		{"no inferred writes", native, plain, `,"prompt_cache_key":"shared"`, 0, false},
		{"no extra boundary", native, marked, "", 2, false},
		{"limit", native, five, "", 4, false},
		{"custom endpoint", "https://other.example", marked, "", 0, false},
		{"passthrough", native, marked, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"model":"claude-sonnet-4","input":` + tc.input + tc.extra + "}"
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAnthropic)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.pass})
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			if tc.pass {
				assert.JSONEq(t, raw, string(wire))
				return
			}
			assert.False(t, gjson.GetBytes(wire, "cache_control").Exists())
			assert.NotContains(t, string(wire), "prompt_cache_")
			assert.Equal(t, tc.count, strings.Count(string(wire), `"cache_control"`))
			if tc.count == 2 {
				for _, path := range []string{"system.0", "messages.2.content.0"} {
					assert.JSONEq(t, `{"type":"ephemeral"}`, gjson.GetBytes(wire, path+".cache_control").Raw)
				}
				assert.False(t, gjson.GetBytes(wire, "messages.2.content.0.content.0.cache_control").Exists())
			}
		})
	}
}

func disableGlobalPassThrough(t *testing.T) {
	t.Helper()
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
}

func TestResponsesPromptCacheByDestination(t *testing.T) {
	disableGlobalPassThrough(t)
	const marked = `{"mode":"explicit"}`
	const input = `[{"role":"user","content":[{"type":"input_text","text":"prefix","prompt_cache_breakpoint":` + marked + `}]},
		{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"result","prompt_cache_breakpoint":` + marked + `}]},
		{"type":"function_call_output","call_id":"d","output":[{"prompt_cache_breakpoint":"customer data","id":9007199254740993}]},
		{"type":"message","role":"user","content":"tail","prompt_cache_\u0062reakpoint":` + marked + `}]`
	const old, current = "gpt-5.5", "gpt-5.6-sol"
	for _, tc := range []struct {
		name                                           string
		channel                                        int
		model, mapped, override, base, options, policy string
		drop, pass                                     bool
		reject                                         string
	}{
		{name: "old snapshot", model: "gpt-4o-2024-08-06", drop: true},
		{name: "short snapshot", model: "gpt-4-0613", drop: true},
		{name: "preview snapshot", model: "gpt-4-1106-preview", drop: true},
		{name: "mapped down", model: current, mapped: old, drop: true, policy: "safe"},
		{name: "mapped up", model: old, mapped: current},
		{name: "override wins", model: old, override: current},
		{name: "override drops", model: current, override: "gpt-5.4-mini", drop: true},
		{name: "unknown variant", model: "gpt-5.5-vendor"},
		{name: "future version", model: "gpt-5.10"},
		{name: "custom endpoint", model: old, base: "https://api.openai.com.example"},
		{name: "azure deployment", model: old, channel: constant.ChannelTypeAzure, base: "https://test.openai.azure.com"},
		{name: "OpenRouter", model: old, channel: constant.ChannelTypeOpenRouter},
		{name: "Codex", model: current, channel: constant.ChannelTypeCodex, drop: true},
		{name: "Codex custom upstream", model: old, channel: constant.ChannelTypeCodex, base: "https://compatible.example"},
		{name: "Codex passthrough", model: old, channel: constant.ChannelTypeCodex, pass: true},
		{name: "strict", model: old, policy: "strict", reject: "prompt_cache"},
		{name: "prewarm", model: current, channel: constant.ChannelTypeCodex, options: `{"prewarm":true}`, reject: "prewarm"},
		{name: "last prewarm true", model: old, options: `{"prewarm":false,"prewarm":true}`, reject: "prewarm"},
		{name: "last prewarm false", model: old, options: `{"prewarm":true,"prewarm":false}`, drop: true},
		{name: "unknown option stays upstream", model: old, options: `{"action":"future"}`},
		{name: "native prewarm", model: current, options: `{"prewarm":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channel := tc.channel
			if channel == 0 {
				channel = constant.ChannelTypeOpenAI
			}
			base := tc.base
			if base == "" {
				base = constant.GetChannelBaseURL(channel)
			}
			options := tc.options
			if options == "" {
				options = marked
			}
			raw := `{"model":"` + tc.model + `","input":` + input + `,"prompt_cache_options":` + options + `,"prompt_cache_key":"group","prompt_cache_retention":"24h","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"prompt_cache_breakpoint":{"type":"string"}}}}]}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, tc.model)
			common.SetContextKey(c, constant.ContextKeyChannelType, channel)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, base)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.pass})
			common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{ToolLossPolicy: tc.policy})
			if tc.mapped != "" {
				c.Set("model_mapping", `{"`+tc.model+`":"`+tc.mapped+`"}`)
			}
			if tc.override != "" {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"model": tc.override})
			}
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			if tc.reject != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.ErrorContains(t, apiErr, tc.reject)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Nil(t, body)
				return
			}
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			for _, path := range []string{"input.0.content.0.prompt_cache_breakpoint", "input.1.output.0.prompt_cache_breakpoint", "input.3.prompt_cache_breakpoint", "prompt_cache_options"} {
				assert.Equal(t, !tc.drop, gjson.GetBytes(wire, path).Exists(), path)
			}
			assert.Equal(t, tc.drop, len(info.ConversionDiagnostics()) > 0)
			assert.Equal(t, "group", gjson.GetBytes(wire, "prompt_cache_key").String())
			assert.Equal(t, "24h", gjson.GetBytes(wire, "prompt_cache_retention").String())
			assert.Equal(t, "string", gjson.GetBytes(wire, "tools.0.parameters.properties.prompt_cache_breakpoint.type").String())
			assert.Equal(t, `[{"prompt_cache_breakpoint":"customer data","id":9007199254740993}]`, gjson.GetBytes(wire, "input.2.output").Raw)
			assert.Equal(t, "result", gjson.GetBytes(wire, "input.1.output.0.text").String())
		})
	}
}

func TestChatPromptCachePreservesToolData(t *testing.T) {
	const toolData = `[{"prompt_cache_breakpoint":"application value","count":9007199254740993}]`
	const body = `{"model":"gpt-5.3-codex","messages":[
		{"role":"tool","tool_call_id":"c","content":` + toolData + `},
		{"role":"user","content":[{"type":"text","text":"question","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"},"cache_control":{"type":"ephemeral"}}]}
	]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI, RequestURLPath: c.Request.URL.Path,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelBaseUrl: constant.GetChannelBaseURL(constant.ChannelTypeOpenAI),
		},
	}
	wire, apiErr := finalizeTextRequest(c, info, &openai.Adaptor{}, []byte(body))
	require.Nil(t, apiErr)
	assert.Equal(t, toolData, gjson.GetBytes(wire, "messages.0.content").Raw)
	assert.JSONEq(t, `{"type":"text","text":"question","cache_control":{"type":"ephemeral"}}`, gjson.GetBytes(wire, "messages.1.content.0").Raw)

	// An unknown marker can depend on the root options. Keep the pair intact.
	extended := strings.Replace(body, `"ttl":"12h"`, `"vendor":true`, 1)
	extended = strings.Replace(extended, `"messages":`, `"prompt_cache_options":{"mode":"explicit"},"messages":`, 1)
	wire, apiErr = finalizeTextRequest(c, info, &openai.Adaptor{}, []byte(extended))
	require.Nil(t, apiErr)
	assert.Equal(t, extended, string(wire))
}

// Inspect the wire body through a private test proxy client. Stop at the
// transport boundary so these cases cannot run inference or settlement.
type cacheProbeTransport struct {
	body []byte
}

func (p *cacheProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	p.body = data
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"end of capture"}}`)),
	}, nil
}

func TestExplicitCacheOnConvertedRequests(t *testing.T) {
	disableGlobalPassThrough(t)
	const chat = `{"model":"gpt-5.5","messages":[{"role":"user","content":[{"type":"text","text":"hello","prompt_cache_breakpoint":{"mode":"explicit"}}]}]}`
	const messages = `{"model":"gpt-5.6-sol","max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`
	settings := model_setting.GetGlobalSettings()
	saved := settings.ChatCompletionsToResponsesPolicy
	t.Cleanup(func() { settings.ChatCompletionsToResponsesPolicy = saved })
	channelSettings := dto.ChannelSettings{Proxy: "http://cache-probe.invalid:8080"}
	client, err := service.GetHttpClientWithProxySettings(channelSettings.Proxy, channelSettings)
	require.NoError(t, err)
	t.Cleanup(func() { service.InvalidateProxyClient(channelSettings.Proxy) })
	native := constant.GetChannelBaseURL(constant.ChannelTypeOpenAI)
	for _, tc := range []struct {
		name, endpoint, path, raw, model, override, field string
		keep                                              bool
	}{
		{"chat via responses", native, "/v1/chat/completions", chat, "gpt-5.5", "", "input", false},
		{"compatible proxy", "https://compatible.example", "/v1/chat/completions", chat, "gpt-5.5", "", "input", true},
		{"messages native", native, "/v1/messages", messages, "gpt-5.6-sol", "", "messages", true},
		{"messages late downgrade", native, "/v1/messages", messages, "gpt-5.6-sol", "gpt-5.5", "messages", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &cacheProbeTransport{}
			client.Transport = probe
			settings.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{
				Enabled: tc.field == "input", AllChannels: true, ModelPatterns: []string{".*"},
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.raw))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, tc.model)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, channelSettings)
			if tc.override != "" {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"model": tc.override})
			}
			var apiErr *types.NewAPIError
			if tc.path == "/v1/messages" {
				var req dto.ClaudeRequest
				require.NoError(t, common.Unmarshal([]byte(tc.raw), &req))
				apiErr = ClaudeHelper(c, relaycommon.GenRelayInfoClaude(c, &req))
			} else {
				var req dto.GeneralOpenAIRequest
				require.NoError(t, common.Unmarshal([]byte(tc.raw), &req))
				apiErr = TextHelper(c, relaycommon.GenRelayInfoOpenAI(c, &req))
			}
			require.ErrorContains(t, apiErr, "end of capture")
			if tc.override != "" {
				assert.Equal(t, tc.override, gjson.GetBytes(probe.body, "model").String())
			}
			assert.Equal(t, "hello", gjson.GetBytes(probe.body, tc.field+".0.content.0.text").String())
			assert.Equal(t, tc.keep, gjson.GetBytes(probe.body, tc.field+".0.content.0.prompt_cache_breakpoint").Exists())
		})
	}
}

func TestResponsesPromptCacheUsesResolvedChatRoute(t *testing.T) {
	disableGlobalPassThrough(t)
	const raw = `{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_text","text":"question","prompt_cache_breakpoint":{"mode":"explicit"}}]}]}`
	for _, tc := range []struct {
		base, route string
		keep        bool
	}{
		{"https://compatible.example", "https://api.openai.com/v1/chat/completions", false},
		{"https://api.openai.com", "https://compatible.example/v1/chat/completions", true},
	} {
		t.Run(tc.route, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			common.SetContextKey(c, constant.ContextKeyOriginalModel, req.Model)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAdvancedCustom)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.base)
			common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
				IncomingPath: "/v1/responses", UpstreamPath: tc.route, Converter: relayconvert.ConverterOpenAIResponsesToOpenAIChat,
			}}}})
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			assert.Equal(t, "question", gjson.GetBytes(wire, "messages.0.content.0.text").String())
			assert.Equal(t, tc.keep, gjson.GetBytes(wire, "messages.0.content.0.prompt_cache_breakpoint").Exists())
		})
	}
}
