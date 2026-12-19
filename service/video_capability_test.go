package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const capabilityTaskHooks = `
export function buildSubmitRequest() { return { method: "POST", path: "/submit", body: {} }; }
export function parseSubmitResponse() { return { taskId: "t1", taskData: {} }; }
export function buildQueryRequest() { return { method: "GET", path: "/query" }; }
export function parseTaskResult() { return { status: "IN_PROGRESS", taskData: {} }; }
export function listArtifacts() { return []; }
export function buildContentRequest() { return { method: "GET", path: "/content" }; }
export const protocols = {
  openai_video: {
    decodeRequest() { return { model: "m", prompt: "p" }; },
    render() { return { id: "t1", status: "in_progress" }; },
  },
};
`

func newCapabilityTestRegistry(t *testing.T) *jsplugin.Registry {
	t.Helper()
	registry := jsplugin.NewRegistry()
	specs := []string{
		// Native vendor video-only plugin (channel type 35) with new_api support.
		`export const meta = {
			apiVersion: 1, key: "hailuo-cap", name: "Hailuo Cap", version: "1.0.0", author: { name: "Test" },
			channelTypes: [35], models: ["MiniMax-Hailuo-2.3"], fetchMode: "per_task",
			upstreams: ["vendor", "new_api"],
			protocols: ["openai_video"],
		};` + capabilityTaskHooks,
		// Native vendor type 1 plugin with scoped openai_video model subset.
		`export const meta = {
			apiVersion: 1, key: "sora-cap", name: "Sora Cap", version: "1.0.0", author: { name: "Test" },
			channelTypes: [55, 1], models: ["sora-2", "sora-nonvideo"], fetchMode: "per_task",
			protocols: [{ name: "openai_video", models: ["sora-2"] }],
		};` + capabilityTaskHooks,
		// Type-61 vendor-only video plugin (no new_api upstream, no relay).
		`export const meta = {
			apiVersion: 1, key: "vendor-video-cap", name: "Vendor Video", version: "1.0.0", author: { name: "Test" },
			models: ["vendor-only-video"], fetchMode: "per_task",
			protocols: ["openai_video"],
		};` + capabilityTaskHooks,
		// Type-61 hybrid plugin (both openai_video and relay chat on its model).
		`export const meta = {
			apiVersion: 1, key: "hybrid-cap", name: "Hybrid", version: "1.0.0", author: { name: "Test" },
			models: ["hybrid-video"], fetchMode: "per_task",
			upstreams: ["vendor", "new_api"],
			protocols: ["openai_video"],
			relay: [{ incoming_path: "/v1/chat/completions", upstream_path: "/chat", models: ["hybrid-video"] }],
		};` + capabilityTaskHooks,
		// Pure-chat provider plugin (no task part).
		`export const meta = {
			apiVersion: 1, key: "chat-only-cap", name: "Chat Only", version: "1.0.0", author: { name: "Test" },
			models: ["provider-chat"],
			relay: [{ incoming_path: "/v1/chat/completions", upstream_path: "/chat" }],
		};`,
	}
	for _, src := range specs {
		_, err := registry.Register(src, jsplugin.Options{})
		require.NoError(t, err)
	}
	return registry
}

func TestCapabilityProjectionAndAutoGroups(t *testing.T) {
	registry := newCapabilityTestRegistry(t)
	prevRegistry := jsplugin.DefaultRegistry
	prevDB := model.DB
	prevCache := common.MemoryCacheEnabled
	prevAutoGroups := setting.AutoGroups2JsonString()
	prevUsableGroups := setting.UserUsableGroups2JSONString()
	prevGroupRatios := ratio_setting.GroupRatio2JSONString()
	prevMaxTokenAutoGroups := setting.GetMaxTokenAutoGroups()

	database := openCapabilityDB(t)
	jsplugin.DefaultRegistry = registry
	model.DB = database
	common.MemoryCacheEnabled = false
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","video":"Video","chat":"Chat","empty":"Empty"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"video":1,"chat":1,"empty":1}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("4"))
	t.Cleanup(func() {
		jsplugin.DefaultRegistry = prevRegistry
		model.DB = prevDB
		common.MemoryCacheEnabled = prevCache
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(prevAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(prevUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(prevGroupRatios))
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", prevMaxTokenAutoGroups)))
		if prevCache && prevDB != nil &&
			prevDB.Migrator().HasTable(&model.Channel{}) && prevDB.Migrator().HasTable(&model.Ability{}) {
			model.InitChannelCache()
		}
		if sqlDB, err := database.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	// Native vendor routes.
	insertCapabilityRoute(t, database, 1, constant.ChannelTypeMiniMax, "default", "MiniMax-Hailuo-2.3", "")
	insertCapabilityRoute(t, database, 2, constant.ChannelTypeOpenAI, "default", "gpt-test", "")
	insertCapabilityRoute(t, database, 3, constant.ChannelTypeOpenAI, "default", "sora-2", "")
	insertCapabilityRoute(t, database, 4, constant.ChannelTypeOpenAI, "default", "sora-nonvideo", "")

	// Type-61 plugin binding routes.
	insertCapabilityRoute(t, database, 5, constant.ChannelTypeTaskPlugin, "default", "hybrid-video", `{"task_plugin_key":"hybrid-cap"}`)
	insertCapabilityRoute(t, database, 6, constant.ChannelTypeTaskPlugin, "default", "provider-chat", `{"task_plugin_key":"chat-only-cap"}`)
	// Unrelated type-61 binding must not inherit video capability from hailuo-cap or vendor-video-cap.
	insertCapabilityRoute(t, database, 7, constant.ChannelTypeTaskPlugin, "default", "isolated-chat", `{"task_plugin_key":"chat-only-cap"}`)
	insertCapabilityRoute(t, database, 8, constant.ChannelTypeTaskPlugin, "default", "vendor-only-video", `{"task_plugin_key":"hybrid-cap"}`)
	insertCapabilityRoute(t, database, 9, constant.ChannelTypeTaskPlugin, "default", "unbound-plugin-model", "")
	insertCapabilityRoute(t, database, 10, constant.ChannelTypeTaskPlugin, "default", "malformed-type61", `{bad`)
	// Mixed/isolation route: type-61 bound to vendor-video-cap with an undeclared model returns empty ops.
	insertCapabilityRoute(t, database, 11, constant.ChannelTypeTaskPlugin, "default", "vendor-video-isolated", `{"task_plugin_key":"vendor-video-cap"}`)

	// Type-60 New API binding routes.
	insertCapabilityRoute(t, database, 20, constant.ChannelTypeNewAPI, "newapi", "MiniMax-Hailuo-2.3", `{"task_extend_plugin_keys":["hailuo-cap"]}`)
	insertCapabilityRoute(t, database, 21, constant.ChannelTypeNewAPI, "newapi", "gpt-test", `{"task_extend_plugin_keys":["hailuo-cap"]}`)
	insertCapabilityRoute(t, database, 22, constant.ChannelTypeNewAPI, "newapi", "vendor-only-video", `{"task_extend_plugin_keys":["vendor-video-cap"]}`)
	insertCapabilityRoute(t, database, 23, constant.ChannelTypeNewAPI, "newapi", "hybrid-video", `{"task_plugin_key":"hybrid-cap"}`)
	insertCapabilityRoute(t, database, 24, constant.ChannelTypeNewAPI, "newapi", "unbound-newapi-video", "")
	insertCapabilityRoute(t, database, 25, constant.ChannelTypeNewAPI, "newapi", "malformed-type60", `{bad`)

	// Auto-group test routes: video-only in "video", chat in "chat".
	insertCapabilityRoute(t, database, 30, constant.ChannelTypeMiniMax, "video", "MiniMax-Hailuo-2.3", "")
	insertCapabilityRoute(t, database, 31, constant.ChannelTypeOpenAI, "chat", "MiniMax-Hailuo-2.3", "")
	insertCapabilityRoute(t, database, 32, constant.ChannelTypeTaskPlugin, "video", "vendor-only-video", `{"task_plugin_key":"vendor-video-cap"}`)
	insertCapabilityRoute(t, database, 33, constant.ChannelTypeTaskPlugin, "video", "unbound-mixed", "")
	insertCapabilityRoute(t, database, 34, constant.ChannelTypeOpenAI, "chat", "hybrid-video", "")
	insertCapabilityRoute(t, database, 35, constant.ChannelTypeTaskPlugin, "mixed", "MiniMax-Hailuo-2.3", `{"task_plugin_key":"chat-only-cap"}`)
	insertCapabilityRoute(t, database, 36, constant.ChannelTypeMiniMax, "mixed", "MiniMax-Hailuo-2.3", "")
	// Unconfigured type-61 + native video-only for same model.
	insertCapabilityRoute(t, database, 37, constant.ChannelTypeMiniMax, "video-partial", "MiniMax-Hailuo-2.3", "")
	insertCapabilityRoute(t, database, 38, constant.ChannelTypeTaskPlugin, "video-partial", "MiniMax-Hailuo-2.3", "")

	// Case-insensitive DB route & hybrid route.
	insertCapabilityRoute(t, database, 40, constant.ChannelTypeMiniMax, "fold", "minimax-hailuo-2.3", "")
	insertCapabilityRoute(t, database, 41, constant.ChannelTypeTaskPlugin, "fold", "Hybrid-Video", `{"task_plugin_key":"hybrid-cap"}`)

	verifyAssertions := func(t *testing.T, mode string) {
		t.Helper()
		caps, err := GroupModelCapabilities("default")
		require.NoError(t, err)
		byModel := capabilitiesByModel(caps)

		assert.Equal(t, []string{VideoOperationOpenAIVideo}, byModel["MiniMax-Hailuo-2.3"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, byModel["gpt-test"].Operations, mode)
		assert.Equal(t, []string{VideoOperationOpenAIVideo}, byModel["sora-2"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, byModel["sora-nonvideo"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat, VideoOperationOpenAIVideo}, byModel["hybrid-video"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, byModel["provider-chat"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, byModel["isolated-chat"].Operations, mode)
		assert.Empty(t, byModel["vendor-only-video"].Operations, mode)
		assert.False(t, byModel["vendor-only-video"].Available, mode)
		assert.Equal(t, "no_supported_operation", byModel["vendor-only-video"].ReasonCode, mode)
		assert.Empty(t, byModel["unbound-plugin-model"].Operations, mode)
		assert.Empty(t, byModel["malformed-type61"].Operations, mode)
		assert.Empty(t, byModel["vendor-video-isolated"].Operations, mode)

		newapiCaps, err := GroupModelCapabilities("newapi")
		require.NoError(t, err)
		newapiByModel := capabilitiesByModel(newapiCaps)
		assert.Equal(t, []string{VideoOperationOpenAIVideo}, newapiByModel["MiniMax-Hailuo-2.3"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, newapiByModel["gpt-test"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, newapiByModel["vendor-only-video"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat, VideoOperationOpenAIVideo}, newapiByModel["hybrid-video"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, newapiByModel["unbound-newapi-video"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat}, newapiByModel["malformed-type60"].Operations, mode)

		// Single-group chat availability checks (exact, case-fold, @modifier, mixed, missing).
		checks := []struct {
			group string
			model string
			want  bool
		}{
			{"default", "MiniMax-Hailuo-2.3", false},
			{"default", "minimax-hailuo-2.3", false},
			{"default", "minimax-hailuo-2.3@thinking:off", false},
			{"default", "gpt-test", true},
			{"default", "sora-2", false},
			{"default", "sora-nonvideo", true},
			{"default", "hybrid-video", true},
			{"default", "provider-chat", true},
			{"default", "missing-model", true},
			{"default", "unbound-plugin-model", true},
			{"newapi", "MiniMax-Hailuo-2.3", false},
			{"newapi", "vendor-only-video", true},
			{"newapi", "hybrid-video", true},
			{"mixed", "MiniMax-Hailuo-2.3", true},
			{"video-partial", "MiniMax-Hailuo-2.3", false},
			{"fold", "MiniMax-Hailuo-2.3", false},
			{"fold", "Hybrid-Video", true},
			{"auto", "MiniMax-Hailuo-2.3", true},
		}
		for _, tc := range checks {
			got, err := ChatOperationAvailable(tc.group, tc.model)
			require.NoError(t, err, "%s %s/%s", mode, tc.group, tc.model)
			assert.Equal(t, tc.want, got, "%s %s/%s", mode, tc.group, tc.model)
		}

		// Folded capability projection.
		foldCaps, err := GroupModelCapabilities("fold")
		require.NoError(t, err)
		foldByModel := capabilitiesByModel(foldCaps)
		assert.Equal(t, []string{VideoOperationOpenAIVideo}, foldByModel["minimax-hailuo-2.3"].Operations, mode)
		assert.Equal(t, []string{VideoOperationChat, VideoOperationOpenAIVideo}, foldByModel["Hybrid-Video"].Operations, mode)

		// "auto" group resolution via ContextKeyAutoGroup and GetRequestAutoGroups.
		t.Run(mode+"/auto", func(t *testing.T) {
			gin.SetMode(gin.TestMode)

			// Selected ContextKeyAutoGroup takes precedence (video-only rejects even if "chat" exists).
			ctxSelected, _ := gin.CreateTestContext(nil)
			common.SetContextKey(ctxSelected, constant.ContextKeyAutoGroup, "video")
			common.SetContextKey(ctxSelected, constant.ContextKeyTokenAutoGroups, []string{"video", "chat"})
			got, err := ChatOperationAvailableForRequest(ctxSelected, "auto", "default", "MiniMax-Hailuo-2.3")
			require.NoError(t, err)
			assert.False(t, got)

			// Auto groups all video-only (or missing) -> rejected.
			ctxVideoOnly, _ := gin.CreateTestContext(nil)
			common.SetContextKey(ctxVideoOnly, constant.ContextKeyTokenAutoGroups, []string{"video", "empty"})
			got, err = ChatOperationAvailableForRequest(ctxVideoOnly, "auto", "default", "MiniMax-Hailuo-2.3")
			require.NoError(t, err)
			assert.False(t, got)

			// Auto groups contain at least one chat route -> allowed.
			ctxWithChat, _ := gin.CreateTestContext(nil)
			common.SetContextKey(ctxWithChat, constant.ContextKeyTokenAutoGroups, []string{"video", "chat"})
			got, err = ChatOperationAvailableForRequest(ctxWithChat, "auto", "default", "MiniMax-Hailuo-2.3")
			require.NoError(t, err)
			assert.True(t, got)

			// Auto groups with no matching routes or empty snapshot -> fail open.
			ctxEmpty, _ := gin.CreateTestContext(nil)
			common.SetContextKey(ctxEmpty, constant.ContextKeyTokenAutoGroups, []string{"empty"})
			got, err = ChatOperationAvailableForRequest(ctxEmpty, "auto", "default", "MiniMax-Hailuo-2.3")
			require.NoError(t, err)
			assert.True(t, got)

			ctxNone, _ := gin.CreateTestContext(nil)
			common.SetContextKey(ctxNone, constant.ContextKeyTokenAutoGroups, []string{})
			got, err = ChatOperationAvailableForRequest(ctxNone, "auto", "default", "MiniMax-Hailuo-2.3")
			require.NoError(t, err)
			assert.True(t, got)
		})

		t.Run(mode+"/auto_select_channel", func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			for _, path := range []string{"/v1/chat/completions", "/pg/chat/completions", "/v1/completions"} {
				ctx, _ := gin.CreateTestContext(nil)
				common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"video", "chat"})
				retry := 0
				ch, selectedGroup, selectErr := SelectChannelForRequest(ctx, "MiniMax-Hailuo-2.3", &RetryParam{
					Ctx:         ctx,
					TokenGroup:  "auto",
					ModelName:   "MiniMax-Hailuo-2.3",
					RequestPath: path,
					Retry:       &retry,
				})
				require.Nil(t, selectErr, path)
				require.NotNil(t, ch, path)
				assert.Equal(t, 31, ch.Id, path)
				assert.Equal(t, "chat", selectedGroup, path)
				assert.Equal(t, "chat", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup), path)
				available, capErr := ChatOperationAvailableForRequest(ctx, "auto", "default", "MiniMax-Hailuo-2.3")
				require.NoError(t, capErr, path)
				assert.True(t, available, path)
			}

			// Non-chat requests keep selecting the first matching auto group ("video").
			videoCtx, _ := gin.CreateTestContext(nil)
			common.SetContextKey(videoCtx, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(videoCtx, constant.ContextKeyTokenAutoGroups, []string{"video", "chat"})
			videoRetry := 0
			videoCh, videoGroup, videoErr := SelectChannelForRequest(videoCtx, "MiniMax-Hailuo-2.3", &RetryParam{
				Ctx:         videoCtx,
				TokenGroup:  "auto",
				ModelName:   "MiniMax-Hailuo-2.3",
				RequestPath: "/v1/videos",
				Retry:       &videoRetry,
			})
			require.Nil(t, videoErr)
			require.NotNil(t, videoCh)
			assert.Equal(t, 30, videoCh.Id)
			assert.Equal(t, "video", videoGroup)

			// When no auto group has chat, fall back to the video-only group so
			// PrepareRequestBilling rejects cleanly with 400.
			fallbackCtx, _ := gin.CreateTestContext(nil)
			common.SetContextKey(fallbackCtx, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(fallbackCtx, constant.ContextKeyTokenAutoGroups, []string{"video", "empty"})
			fallbackRetry := 0
			fallbackCh, fallbackGroup, fallbackErr := SelectChannelForRequest(fallbackCtx, "MiniMax-Hailuo-2.3", &RetryParam{
				Ctx:         fallbackCtx,
				TokenGroup:  "auto",
				ModelName:   "MiniMax-Hailuo-2.3",
				RequestPath: "/v1/chat/completions",
				Retry:       &fallbackRetry,
			})
			require.Nil(t, fallbackErr)
			require.NotNil(t, fallbackCh)
			assert.Equal(t, 30, fallbackCh.Id)
			assert.Equal(t, "video", fallbackGroup)
			assert.Equal(t, "video", common.GetContextKeyString(fallbackCtx, constant.ContextKeyAutoGroup))
			available, capErr := ChatOperationAvailableForRequest(fallbackCtx, "auto", "default", "MiniMax-Hailuo-2.3")
			require.NoError(t, capErr)
			assert.False(t, available)

			// On cross-group retry after a chat group fails, auto must not fall back
			// into a trailing video-only group.
			retryCtx, _ := gin.CreateTestContext(nil)
			common.SetContextKey(retryCtx, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(retryCtx, constant.ContextKeyTokenAutoGroups, []string{"chat", "video"})
			common.SetContextKey(retryCtx, constant.ContextKeyAutoGroupIndex, 1)
			retryCount := 1
			retryCh, _, retryErr := SelectChannelForRequest(retryCtx, "MiniMax-Hailuo-2.3", &RetryParam{
				Ctx:         retryCtx,
				TokenGroup:  "auto",
				ModelName:   "MiniMax-Hailuo-2.3",
				RequestPath: "/v1/chat/completions",
				Retry:       &retryCount,
			})
			assert.Nil(t, retryCh)
			require.NotNil(t, retryErr)
			assert.Equal(t, 1, retryCount)
		})
	}

	verifyAssertions(t, "db")

	common.MemoryCacheEnabled = true
	require.NoError(t, model.ReloadChannelCache())
	verifyAssertions(t, "cache")

	// Malformed setting JSON must not be mutated/cleared in the database by read paths.
	var ch61, ch60 model.Channel
	require.NoError(t, database.First(&ch61, 10).Error)
	require.NotNil(t, ch61.Setting)
	assert.Equal(t, `{bad`, *ch61.Setting)
	require.NoError(t, database.First(&ch60, 25).Error)
	require.NotNil(t, ch60.Setting)
	assert.Equal(t, `{bad`, *ch60.Setting)

	// Database errors are sanitized to model.ErrDatabase (no raw SQL/driver text).
	common.MemoryCacheEnabled = false
	require.NoError(t, database.Migrator().DropTable(&model.Ability{}))
	_, err := GroupModelCapabilities("default")
	require.ErrorIs(t, err, model.ErrDatabase)
	assert.Equal(t, model.ErrDatabase.Error(), err.Error())
	// Unclaimed chat model skips the DB lookup completely.
	allowed, err := ChatOperationAvailable("default", "gpt-test")
	require.NoError(t, err)
	assert.True(t, allowed)
	// Video-claimed model still queries DB, and errors are sanitized to model.ErrDatabase (no raw SQL/driver text).
	_, err = ChatOperationAvailable("default", "MiniMax-Hailuo-2.3")
	require.ErrorIs(t, err, model.ErrDatabase)
	assert.Equal(t, model.ErrDatabase.Error(), err.Error())
}

func capabilitiesByModel(caps []GroupModelCapability) map[string]GroupModelCapability {
	byModel := make(map[string]GroupModelCapability, len(caps))
	for _, capability := range caps {
		byModel[capability.Model] = capability
	}
	return byModel
}

func openCapabilityDB(t *testing.T) *gorm.DB {
	t.Helper()
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	database, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.AutoMigrate(&model.Ability{}, &model.Channel{}))
	return database
}

func insertCapabilityRoute(t *testing.T, database *gorm.DB, channelID, channelType int, group, modelName, settingJSON string) {
	t.Helper()
	var settingPtr *string
	if settingJSON != "" {
		settingCopy := settingJSON
		settingPtr = &settingCopy
	}
	require.NoError(t, database.Create(&model.Channel{
		Id:      channelID,
		Type:    channelType,
		Key:     "test-key",
		Status:  common.ChannelStatusEnabled,
		Name:    modelName,
		Group:   group,
		Models:  modelName,
		Setting: settingPtr,
	}).Error)
	require.NoError(t, database.Create(&model.Ability{
		Group:     group,
		Model:     modelName,
		ChannelId: channelID,
		Enabled:   true,
	}).Error)
}
