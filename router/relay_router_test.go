package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	// The plugin route authenticates as in production, then names itself.
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			// The relay looks for a Gemini channel serving the model; there is none.
			assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}

func TestRunHostBindingContractTestLoadsChannelColumnsAndChecksKeysAndMappings(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}))

	const loginPluginSrc = `export const meta = {
		apiVersion: 1,
		key: "contract-login-plugin",
		name: "Contract Login Plugin",
		version: "1.0.0",
		author: {name: "Test"},
		relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}]
	};
	export function login() { return {type: "complete", credential: {token: "ok"}}; }`
	loginPlugin, err := jsplugin.DefaultRegistry.Register(loginPluginSrc, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(loginPlugin.Meta.Key) })

	// (a) Keyless plugin-login channel passes because ch.Setting is loaded.
	pluginSetting := `{"task_plugin_key":"contract-login-plugin"}`
	pluginChannel := model.Channel{
		Name:    "keyless-plugin-login",
		Type:    constant.ChannelTypeTaskPlugin,
		Status:  common.ChannelStatusEnabled,
		Key:     "",
		Models:  "plugin-chat-v1",
		Setting: &pluginSetting,
	}
	require.NoError(t, model.DB.Create(&pluginChannel).Error)

	resPlugin, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: pluginChannel.Id, UpstreamModel: "plugin-chat-v1"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resPlugin)
	assert.True(t, resPlugin.Passed, resPlugin.Summary)

	// (b) Model-mapping target value passes even when ch.Models only lists the alias.
	mappingJSON := `{"public-alias":"upstream-real-model-2026"}`
	mappedChannel := model.Channel{
		Name:         "mapped-target-channel",
		Type:         constant.ChannelTypeOpenAI,
		Status:       common.ChannelStatusEnabled,
		Key:          "sk-valid",
		Models:       "public-alias",
		ModelMapping: &mappingJSON,
	}
	require.NoError(t, model.DB.Create(&mappedChannel).Error)

	resMapped, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: mappedChannel.Id, UpstreamModel: "upstream-real-model-2026"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resMapped)
	assert.True(t, resMapped.Passed, resMapped.Summary)

	// (c) Multi-key channel with all keys disabled fails because ch.ChannelInfo is loaded.
	disabledMultiKey := model.Channel{
		Name:   "all-disabled-multikey",
		Type:   constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled,
		Key:    "sk-key-0\nsk-key-1",
		Models: "gpt-4o",
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
			MultiKeyStatusList: map[int]int{
				0: common.ChannelStatusAutoDisabled,
				1: common.ChannelStatusManuallyDisabled,
			},
		},
	}
	require.NoError(t, model.DB.Create(&disabledMultiKey).Error)

	resDisabledKeys, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: disabledMultiKey.Id, UpstreamModel: "gpt-4o"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resDisabledKeys)
	assert.False(t, resDisabledKeys.Passed)
	assert.Contains(t, resDisabledKeys.Summary, "no enabled keys")
}

func TestMaaSModelsAndVideoRoutesEnforceRateLimitsBeforeAdmission(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Task{}))
	require.NoError(t, maas.MigrateMaaS(model.DB))
	middleware.SetMaaSSchemaReady(true)
	t.Cleanup(func() { middleware.SetMaaSSchemaReady(false) })

	prevGlobalEnable := common.GlobalApiRateLimitEnable
	prevGlobalNum := common.GlobalApiRateLimitNum
	prevGlobalDur := common.GlobalApiRateLimitDuration
	prevModelEnable := setting.ModelRequestRateLimitEnabled
	prevModelCount := setting.ModelRequestRateLimitCount
	prevModelSuccess := setting.ModelRequestRateLimitSuccessCount
	prevModelDur := setting.ModelRequestRateLimitDurationMinutes
	t.Cleanup(func() {
		common.GlobalApiRateLimitEnable = prevGlobalEnable
		common.GlobalApiRateLimitNum = prevGlobalNum
		common.GlobalApiRateLimitDuration = prevGlobalDur
		setting.ModelRequestRateLimitEnabled = prevModelEnable
		setting.ModelRequestRateLimitCount = prevModelCount
		setting.ModelRequestRateLimitSuccessCount = prevModelSuccess
		setting.ModelRequestRateLimitDurationMinutes = prevModelDur
	})

	owner := model.User{Username: "maas-rate-owner", Status: common.UserStatusEnabled, Group: "default", Quota: 1000}
	require.NoError(t, model.DB.Create(&owner).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId: owner.Id, Key: "legacyratetoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true,
	}).Error)

	ctx := context.Background()
	tenantSvc := maas.NewTenantService(model.DB)
	keySvc := maas.NewKeyService(model.DB)
	org, err := tenantSvc.CreateOrganization(ctx, owner.Id, maas.CreateOrganizationInput{Name: "Rate Limit Org"})
	require.NoError(t, err)
	proj, err := tenantSvc.CreateProject(ctx, owner.Id, org.Organization.PublicID, maas.CreateProjectInput{Name: "Rate Limit Proj"})
	require.NoError(t, err)
	projectKey, err := keySvc.CreateProjectKey(ctx, owner.Id, proj.Project.PublicID, maas.CreateProjectKeyInput{Name: "rate-key"})
	require.NoError(t, err)

	engine := gin.New()
	SetRelayRouter(engine)
	SetTaskPluginProtocolRouter(engine)

	t.Run("POST /v1/videos hits ModelRequestRateLimit before MaaSVideoAdmission", func(t *testing.T) {
		common.GlobalApiRateLimitEnable = false
		setting.ModelRequestRateLimitEnabled = true
		setting.ModelRequestRateLimitCount = 1
		setting.ModelRequestRateLimitSuccessCount = 0
		setting.ModelRequestRateLimitDurationMinutes = 1

		// 1st request passes ModelRequestRateLimit and reaches MaaSVideoAdmission (rejected with 400/403/404 because model is unpublished).
		req1 := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"model":"unpublished-video","prompt":"hi"}`))
		req1.Header.Set("Authorization", "Bearer "+projectKey.RawKey)
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		engine.ServeHTTP(rec1, req1)
		require.NotEqual(t, http.StatusTooManyRequests, rec1.Code)

		// 2nd request is throttled with 429 by ModelRequestRateLimit BEFORE MaaSVideoAdmission runs.
		req2 := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"model":"unpublished-video","prompt":"hi"}`))
		req2.Header.Set("Authorization", "Bearer "+projectKey.RawKey)
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		engine.ServeHTTP(rec2, req2)
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	})

	t.Run("GET /v1/models and GET /v1/videos/:task_id throttle bursts while legacy routes work cleanly", func(t *testing.T) {
		setting.ModelRequestRateLimitEnabled = false
		common.GlobalApiRateLimitEnable = true
		common.GlobalApiRateLimitNum = 2
		common.GlobalApiRateLimitDuration = 60

		// Non-MaaS legacy /v1/models works cleanly within limit from IP 10.1.1.1.
		legacyReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		legacyReq.RemoteAddr = "10.1.1.1:12345"
		legacyReq.Header.Set("Authorization", "Bearer sk-legacyratetoken")
		legacyRec := httptest.NewRecorder()
		engine.ServeHTTP(legacyRec, legacyReq)
		require.Equal(t, http.StatusOK, legacyRec.Code, legacyRec.Body.String())

		// MaaS /v1/models from IP 10.1.1.2 allows 2 requests then throttles with 429 on 3rd.
		for i := range 3 {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.RemoteAddr = "10.1.1.2:12345"
			req.Header.Set("Authorization", "Bearer "+projectKey.RawKey)
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if i < 2 {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			} else {
				assert.Equal(t, http.StatusTooManyRequests, rec.Code)
				assert.NotEmpty(t, rec.Header().Get("Retry-After"))
			}
		}

		// MaaS GET /v1/videos/:task_id from IP 10.1.1.3 allows 2 requests then throttles with 429 on 3rd.
		for i := range 3 {
			req := httptest.NewRequest(http.MethodGet, "/v1/videos/job_missing", nil)
			req.RemoteAddr = "10.1.1.3:12345"
			req.Header.Set("Authorization", "Bearer "+projectKey.RawKey)
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if i < 2 {
				require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			} else {
				assert.Equal(t, http.StatusTooManyRequests, rec.Code)
				assert.NotEmpty(t, rec.Header().Get("Retry-After"))
			}
		}
	})
}
