package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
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
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}, &model.VolcAssetCredential{}, &model.SystemTask{}))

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

	// (a1) Keyless plugin-login channel MUST fail until a real plugin credential is stored.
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

	resKeylessPlugin, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: pluginChannel.Id, UpstreamModel: "plugin-chat-v1"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resKeylessPlugin)
	assert.False(t, resKeylessPlugin.Passed)
	assert.Contains(t, resKeylessPlugin.Summary, "requires plugin login credentials")

	// (a2) Plugin-login channel WITH a valid stored credential line and matching relay route passes,
	// but fails for incompatible async video.generate OpenAI HTTP executor.
	credLine, err := (jsplugin.Credential{
		Plugin:    "contract-login-plugin",
		AccountID: "acct-1",
	}).Line()
	require.NoError(t, err)
	loggedInPluginChannel := model.Channel{
		Name:    "logged-in-plugin-channel",
		Type:    constant.ChannelTypeTaskPlugin,
		Status:  common.ChannelStatusEnabled,
		Key:     credLine,
		Models:  "plugin-chat-v1",
		Setting: &pluginSetting,
	}
	require.NoError(t, model.DB.Create(&loggedInPluginChannel).Error)

	resLoggedInPlugin, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: loggedInPluginChannel.Id, UpstreamModel: "plugin-chat-v1"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resLoggedInPlugin)
	assert.True(t, resLoggedInPlugin.Passed, resLoggedInPlugin.Summary)

	resPluginVideo, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: loggedInPluginChannel.Id, UpstreamModel: "plugin-chat-v1"},
		Operation: maas.OperationVideoGenerate,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resPluginVideo)
	assert.False(t, resPluginVideo.Passed)

	// (b) Model-mapping runtime alignment: MaaS clears ContextKeyChannelModelMapping at runtime,
	// so BOTH an unmapped target missing from ch.Models AND an alias rewritten to a different target fail,
	// while a model directly listed in ch.Models without conflicting rewrite passes.
	mappingJSON := `{"public-alias":"upstream-real-model-2026","direct-model":"direct-model"}`
	mappedChannel := model.Channel{
		Name:         "mapped-target-channel",
		Type:         constant.ChannelTypeOpenAI,
		Status:       common.ChannelStatusEnabled,
		Key:          "sk-valid",
		Models:       "public-alias,direct-model",
		ModelMapping: &mappingJSON,
	}
	require.NoError(t, model.DB.Create(&mappedChannel).Error)

	resMappedTargetMissing, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: mappedChannel.Id, UpstreamModel: "upstream-real-model-2026"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resMappedTargetMissing)
	assert.False(t, resMappedTargetMissing.Passed)

	resMappedAliasConflict, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: mappedChannel.Id, UpstreamModel: "public-alias"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resMappedAliasConflict)
	assert.False(t, resMappedAliasConflict.Passed)
	assert.Contains(t, resMappedAliasConflict.Summary, "model_mapping rewrites")

	resDirectModel, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: mappedChannel.Id, UpstreamModel: "direct-model"},
		Operation: maas.OperationChat,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resDirectModel)
	assert.True(t, resDirectModel.Passed, resDirectModel.Summary)

	// (d) Custom channel without base_url fails async video.generate probe.
	emptyBaseCustom := model.Channel{
		Name:   "custom-no-base-url",
		Type:   constant.ChannelTypeCustom,
		Status: common.ChannelStatusEnabled,
		Key:    "sk-custom",
		Models: "sora-2",
	}
	require.NoError(t, model.DB.Create(&emptyBaseCustom).Error)
	resNoBaseVideo, err := runHostBindingContractTest(context.Background(), maas.ContractTestProbeInput{
		Binding:   maas.EndpointBinding{ChannelID: emptyBaseCustom.Id, UpstreamModel: "sora-2"},
		Operation: maas.OperationVideoGenerate,
		Scenario:  maas.DefaultScenario,
	})
	require.NoError(t, err)
	require.NotNil(t, resNoBaseVideo)
	assert.False(t, resNoBaseVideo.Passed)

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

func TestMigrateLegacyBalanceRedisAtomicReserveAndBatchUpdateIsolation(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, maas.MigrateMaaS(model.DB))

	mr := miniredis.RunT(t)
	prevRedisEnabled := common.RedisEnabled
	prevRDB := common.RDB
	prevSyncFreq := common.SyncFrequency
	common.RedisEnabled = true
	common.SyncFrequency = 60
	common.RDB = redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = common.RDB.Close()
		common.RedisEnabled = prevRedisEnabled
		common.RDB = prevRDB
		common.SyncFrequency = prevSyncFreq
	})

	user := model.User{
		Username:    "legacy-migrate-redis",
		Password:    "hashed",
		Status:      common.UserStatusEnabled,
		Role:        common.RoleCommonUser,
		Group:       "default",
		Quota:       1000,
		AuthVersion: 1,
	}
	require.NoError(t, model.DB.Create(&user).Error)

	ctx := context.Background()
	tenantSvc := maas.NewTenantService(model.DB)
	org, err := tenantSvc.CreateOrganization(ctx, user.Id, maas.CreateOrganizationInput{Name: "Migrate Redis Org"})
	require.NoError(t, err)
	vrecSvc := maas.NewVendorReconciliationService(model.DB, nil)

	// Hydrate user cache (Quota=1000 in both SQL and Redis), then simulate a peer replica's
	// unflushed BatchUpdate reservation of 600 quota (so Redis=400 while SQL is still 1000).
	cached, err := model.GetUserCache(user.Id)
	require.NoError(t, err)
	require.Equal(t, 1000, cached.Quota)
	cacheKey := fmt.Sprintf("user:%d", user.Id)
	require.NoError(t, common.RDB.HIncrBy(ctx, cacheKey, "Quota", -600).Err())

	// 1. Migrating 500 (> Redis 400, even though SQL still has 1000) MUST fail with ErrInsufficientFunds
	// without double-spending peer replica's 600 reservation.
	_, err = vrecSvc.MigrateLegacyBalance(ctx, maas.MigrateLegacyBalanceInput{
		OrganizationID:   org.Organization.ID,
		LegacyUserID:     int64(user.Id),
		AmountQuota:      500,
		FundingSource:    maas.LegacyFundingSourcePaid,
		ResponsibleParty: "finance@example.com",
		ActorUserID:      int64(user.Id),
	})
	require.ErrorIs(t, err, maas.ErrInsufficientFunds)

	redisQuota, err := common.RDB.HGet(ctx, cacheKey, "Quota").Int()
	require.NoError(t, err)
	assert.Equal(t, 400, redisQuota)
	var dbUser model.User
	require.NoError(t, model.DB.First(&dbUser, user.Id).Error)
	assert.Equal(t, 1000, dbUser.Quota)

	// 2. Migrating 300 (<= Redis 400) succeeds atomically: Redis becomes 100 (preserving peer -600!)
	// and SQL becomes 700 (so when peer flushes -600 later, SQL becomes 100 == Redis!).
	migRes, err := vrecSvc.MigrateLegacyBalance(ctx, maas.MigrateLegacyBalanceInput{
		OrganizationID:   org.Organization.ID,
		LegacyUserID:     int64(user.Id),
		AmountQuota:      300,
		FundingSource:    maas.LegacyFundingSourcePaid,
		ResponsibleParty: "finance@example.com",
		ActorUserID:      int64(user.Id),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(300), migRes.AmountQuota)

	redisQuota, err = common.RDB.HGet(ctx, cacheKey, "Quota").Int()
	require.NoError(t, err)
	assert.Equal(t, 100, redisQuota)
	require.NoError(t, model.DB.First(&dbUser, user.Id).Error)
	assert.Equal(t, 700, dbUser.Quota)

	// Concurrent TryReserveUserQuota for 150 fails because Redis atomic balance is 100.
	ok, err := model.TryReserveUserQuota(user.Id, 150)
	require.NoError(t, err)
	assert.False(t, ok)

	// 3. If SQL balance is lower than stale Redis balance, SQL conditional UPDATE failure rolls back Redis reservation.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 50).Error)
	require.NoError(t, common.RDB.HSet(ctx, cacheKey, "Quota", 200).Err())
	_, err = vrecSvc.MigrateLegacyBalance(ctx, maas.MigrateLegacyBalanceInput{
		OrganizationID:   org.Organization.ID,
		LegacyUserID:     int64(user.Id),
		AmountQuota:      150,
		FundingSource:    maas.LegacyFundingSourceGrant,
		ResponsibleParty: "finance@example.com",
		ActorUserID:      int64(user.Id),
	})
	require.ErrorIs(t, err, maas.ErrInsufficientFunds)
	rolledBackQuota, err := common.RDB.HGet(ctx, cacheKey, "Quota").Int()
	require.NoError(t, err)
	assert.Equal(t, 200, rolledBackQuota, "failed SQL debit must roll back Redis reservation")
}

func TestExportedGlobalAPIRateLimitDynamicToggle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevEnable := common.GlobalApiRateLimitEnable
	prevNum := common.GlobalApiRateLimitNum
	prevDur := common.GlobalApiRateLimitDuration
	prevRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() {
		common.GlobalApiRateLimitEnable = prevEnable
		common.GlobalApiRateLimitNum = prevNum
		common.GlobalApiRateLimitDuration = prevDur
		common.RedisEnabled = prevRedis
	})

	// Mount router while GlobalApiRateLimitEnable is FALSE (proving no eager startup capture).
	common.GlobalApiRateLimitEnable = false
	common.GlobalApiRateLimitNum = 1
	common.GlobalApiRateLimitDuration = 60

	eng := gin.New()
	eng.Use(GlobalAPIRateLimit())
	eng.GET("/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

	for range 3 {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req.RemoteAddr = "10.99.0.1:4000"
		eng.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}

	// Enable at runtime without recreating router -> 1st request passes, 2nd returns 429.
	common.GlobalApiRateLimitEnable = true
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req1.RemoteAddr = "10.99.0.2:4000"
	eng.ServeHTTP(w1, req1)
	require.Equal(t, http.StatusOK, w1.Code)

	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req2.RemoteAddr = "10.99.0.2:4000"
	eng.ServeHTTP(w2, req2)
	assert.Equal(t, http.StatusTooManyRequests, w2.Code)
}

func TestPlaygroundCapabilitiesRouteSkipsDistributeAndOriginGuard(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.Channel{}))

	prevSecure := common.SessionCookieSecure
	prevCache := common.MemoryCacheEnabled
	prevUsable := setting.UserUsableGroups2JSONString()
	prevAutoGroups := setting.AutoGroups2JsonString()
	prevGroupRatios := ratio_setting.GroupRatio2JSONString()
	prevRateEnable := common.GlobalApiRateLimitEnable
	prevRateNum := common.GlobalApiRateLimitNum
	prevRateDuration := common.GlobalApiRateLimitDuration
	common.SessionCookieSecure = true
	common.MemoryCacheEnabled = false
	common.GlobalApiRateLimitEnable = false
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","video":"Video","chat":"Chat","auto":"Auto"}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["video","chat"]`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"video":1,"chat":1}`))
	t.Cleanup(func() {
		common.SessionCookieSecure = prevSecure
		common.MemoryCacheEnabled = prevCache
		common.GlobalApiRateLimitEnable = prevRateEnable
		common.GlobalApiRateLimitNum = prevRateNum
		common.GlobalApiRateLimitDuration = prevRateDuration
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(prevUsable))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(prevAutoGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(prevGroupRatios))
	})

	const autoCapPluginSrc = `export const meta = {
		apiVersion: 1, key: "auto-cap-video", name: "Auto Cap Video", version: "1.0.0", author: { name: "Test" },
		channelTypes: [35], models: ["alpha-video", "MiniMax-Hailuo-2.3"], fetchMode: "per_task",
		upstreams: ["vendor"], protocols: ["openai_video"],
	};
	export function buildSubmitRequest() { return { method: "POST", path: "/submit", body: {} }; }
	export function parseSubmitResponse() { return { taskId: "t1", taskData: {} }; }
	export function buildQueryRequest() { return { method: "GET", path: "/query" }; }
	export function parseTaskResult() { return { status: "IN_PROGRESS", taskData: {} }; }
	export function listArtifacts() { return []; }
	export function buildContentRequest() { return { method: "GET", path: "/content" }; }
	export const protocols = { openai_video: { decodeRequest() { return { model: "m", prompt: "p" }; }, render() { return { id: "t1", status: "in_progress" }; } } };`
	videoPlugin, err := jsplugin.DefaultRegistry.Register(autoCapPluginSrc, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(videoPlugin.Meta.Key) })

	user := &model.User{
		Username:    "pg-cap-user",
		Status:      common.UserStatusEnabled,
		Role:        common.RoleCommonUser,
		Group:       "default",
		Quota:       1000,
		AuthVersion: 1,
	}
	require.NoError(t, model.DB.Create(user).Error)
	session := &model.UserSession{
		SID:             "pg-cap-session",
		UserID:          user.Id,
		Version:         1,
		UserAuthVersion: 1,
		Status:          model.UserSessionStatusActive,
		RefreshHash:     "placeholder",
		LoginMethod:     "password",
		LastActiveAt:    time.Now().Unix(),
		ExpiresAt:       time.Now().Add(time.Hour).Unix(),
	}
	require.NoError(t, model.CreateUserSession(session))
	jwt, _, err := service.IssueAccessToken(service.AuthIdentity{
		UserID:          user.Id,
		SessionID:       session.SID,
		UserAuthVersion: 1,
		SessionVersion:  1,
	})
	require.NoError(t, err)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeOpenAI, Key: "sk", Status: common.ChannelStatusEnabled, Name: "gpt", Group: "default", Models: "gpt-test"}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "gpt-test", ChannelId: 1, Enabled: true}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 2, Type: constant.ChannelTypeMiniMax, Key: "sk", Status: common.ChannelStatusEnabled, Name: "video-ch", Group: "video", Models: "MiniMax-Hailuo-2.3,alpha-video"}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "video", Model: "MiniMax-Hailuo-2.3", ChannelId: 2, Enabled: true}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "video", Model: "alpha-video", ChannelId: 2, Enabled: true}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 3, Type: constant.ChannelTypeOpenAI, Key: "sk", Status: common.ChannelStatusEnabled, Name: "chat-ch", Group: "chat", Models: "minimax-hailuo-2.3,gpt-test"}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "chat", Model: "minimax-hailuo-2.3", ChannelId: 3, Enabled: true}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "chat", Model: "gpt-test", ChannelId: 3, Enabled: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	// GET /pg/capabilities succeeds with 200 without model param or Origin/Referer header.
	req := httptest.NewRequest(http.MethodGet, "https://panel.example.com/pg/capabilities?group=default", nil)
	req.Host = "panel.example.com"
	req.Header.Set("Authorization", "Bearer "+jwt)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Cache-Control"), "no-store")
	assert.Contains(t, rec.Header().Get("Cache-Control"), "private")
	var payload map[string]any
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &payload))
	assert.Equal(t, true, payload["success"])

	// GET /pg/capabilities?group=auto unions operations across GetUserAutoGroup deterministically.
	autoReq := httptest.NewRequest(http.MethodGet, "https://panel.example.com/pg/capabilities?group=auto", nil)
	autoReq.Host = "panel.example.com"
	autoReq.Header.Set("Authorization", "Bearer "+jwt)
	autoRec := httptest.NewRecorder()
	engine.ServeHTTP(autoRec, autoReq)
	require.Equal(t, http.StatusOK, autoRec.Code, autoRec.Body.String())
	var autoResp struct {
		Success bool `json:"success"`
		Data    struct {
			Models []service.GroupModelCapability `json:"models"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(autoRec.Body.Bytes(), &autoResp))
	assert.True(t, autoResp.Success)
	assert.Equal(t, []service.GroupModelCapability{
		{Model: "MiniMax-Hailuo-2.3", Operations: []string{service.VideoOperationChat, service.VideoOperationOpenAIVideo}, Available: true},
		{Model: "alpha-video", Operations: []string{service.VideoOperationOpenAIVideo}, Available: true},
		{Model: "gpt-test", Operations: []string{service.VideoOperationChat}, Available: true},
	}, autoResp.Data.Models)

	// When auto has no usable auto groups configured, return an empty models list.
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
	emptyAutoReq := httptest.NewRequest(http.MethodGet, "https://panel.example.com/pg/capabilities?group=auto", nil)
	emptyAutoReq.Host = "panel.example.com"
	emptyAutoReq.Header.Set("Authorization", "Bearer "+jwt)
	emptyAutoRec := httptest.NewRecorder()
	engine.ServeHTTP(emptyAutoRec, emptyAutoReq)
	require.Equal(t, http.StatusOK, emptyAutoRec.Code, emptyAutoRec.Body.String())
	require.NoError(t, common.Unmarshal(emptyAutoRec.Body.Bytes(), &autoResp))
	assert.Empty(t, autoResp.Data.Models)

	// POST /pg/chat/completions still enforces PlaygroundSessionOriginGuard when SessionCookieSecure is true.
	postReq := httptest.NewRequest(http.MethodPost, "https://panel.example.com/pg/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[]}`))
	postReq.Host = "panel.example.com"
	postReq.Header.Set("Authorization", "Bearer "+jwt)
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	engine.ServeHTTP(postRec, postReq)
	assert.Equal(t, http.StatusForbidden, postRec.Code, postRec.Body.String())
	assert.Contains(t, postRec.Body.String(), "AUTH_ORIGIN_FORBIDDEN")

	// GET /pg/capabilities enforces GlobalAPIRateLimit dynamically.
	common.GlobalApiRateLimitEnable = true
	common.GlobalApiRateLimitNum = 1
	common.GlobalApiRateLimitDuration = 60
	rlEngine := gin.New()
	SetRelayRouter(rlEngine)
	rlFirst := httptest.NewRequest(http.MethodGet, "https://panel.example.com/pg/capabilities?group=default", nil)
	rlFirst.Host = "panel.example.com"
	rlFirst.Header.Set("Authorization", "Bearer "+jwt)
	rlFirst.RemoteAddr = "203.0.113.77:12345"
	rlFirstRec := httptest.NewRecorder()
	rlEngine.ServeHTTP(rlFirstRec, rlFirst)
	require.Equal(t, http.StatusOK, rlFirstRec.Code, rlFirstRec.Body.String())
	rlSecond := httptest.NewRequest(http.MethodGet, "https://panel.example.com/pg/capabilities?group=default", nil)
	rlSecond.Host = "panel.example.com"
	rlSecond.Header.Set("Authorization", "Bearer "+jwt)
	rlSecond.RemoteAddr = "203.0.113.77:12345"
	rlSecondRec := httptest.NewRecorder()
	rlEngine.ServeHTTP(rlSecondRec, rlSecond)
	assert.Equal(t, http.StatusTooManyRequests, rlSecondRec.Code, rlSecondRec.Body.String())
	common.GlobalApiRateLimitEnable = false

	// DB failure on /pg/capabilities returns HTTP 500 with sanitized error message (no raw SQL text).
	require.NoError(t, model.DB.Migrator().DropTable(&model.Ability{}))
	errReq := httptest.NewRequest(http.MethodGet, "https://panel.example.com/pg/capabilities?group=default", nil)
	errReq.Host = "panel.example.com"
	errReq.Header.Set("Authorization", "Bearer "+jwt)
	errRec := httptest.NewRecorder()
	engine.ServeHTTP(errRec, errReq)
	require.Equal(t, http.StatusInternalServerError, errRec.Code, errRec.Body.String())
	assert.Contains(t, errRec.Body.String(), model.ErrDatabase.Error())
	assert.NotContains(t, strings.ToLower(errRec.Body.String()), "no such table")
}

func TestRetrieveModelSupportsNamespacedSlashes(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}))
	prevSelfUse := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = true
	t.Cleanup(func() { operation_setting.SelfUseModeEnabled = prevSelfUse })

	user := model.User{Username: "slash-model-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "slashmodelkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)
	ch := model.Channel{
		Name:   "slash-channel",
		Type:   constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled,
		Group:  "default",
		Models: "lf/gpt-5.4",
		Key:    "sk-test",
	}
	require.NoError(t, model.DB.Create(&ch).Error)
	require.NoError(t, ch.AddAbilities(model.DB))
	model.InitChannelCache()

	engine := gin.New()
	SetRelayRouter(engine)

	req := httptest.NewRequest(http.MethodGet, "/v1/models/lf/gpt-5.4", nil)
	req.Header.Set("Authorization", "Bearer slashmodelkey")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var payload map[string]any
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &payload))
	assert.Equal(t, "lf/gpt-5.4", payload["id"])
	assert.NotContains(t, payload, "error")

	// Trailing slash still lists models instead of looking up an empty model ID.
	listReq := httptest.NewRequest(http.MethodGet, "/v1/models/", nil)
	listReq.Header.Set("Authorization", "Bearer slashmodelkey")
	listRec := httptest.NewRecorder()
	engine.ServeHTTP(listRec, listReq)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listPayload map[string]any
	require.NoError(t, common.Unmarshal(listRec.Body.Bytes(), &listPayload))
	assert.Equal(t, "list", listPayload["object"])
}
