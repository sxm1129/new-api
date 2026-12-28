package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupChannelSelectAutoGroupsTest(t *testing.T) *gorm.DB {
	t.Helper()

	originalDB := model.DB
	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	originalRetryTimes := common.RetryTimes
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalGroupRatios := ratio_setting.GroupRatio2JSONString()
	originalMaxTokenAutoGroups := setting.GetMaxTokenAutoGroups()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	model.DB = db
	common.MemoryCacheEnabled = true
	common.RetryTimes = 0

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))

	t.Cleanup(func() {
		model.DB = originalDB
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		common.RetryTimes = originalRetryTimes
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalGroupRatios))
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", originalMaxTokenAutoGroups)))

		if originalMemoryCacheEnabled && originalDB != nil &&
			originalDB.Migrator().HasTable(&model.Channel{}) && originalDB.Migrator().HasTable(&model.Ability{}) {
			model.InitChannelCache()
		}
		sqlDB, err := db.DB()
		if err == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	return db
}

func createChannelSelectAutoGroupsChannel(t *testing.T, db *gorm.DB, id int, group, modelName string) {
	t.Helper()
	priority := int64(0)
	weight := uint(100)
	require.NoError(t, db.Create(&model.Channel{
		Id:       id,
		Type:     constant.ChannelTypeOpenAI,
		Key:      fmt.Sprintf("key-%d", id),
		Status:   common.ChannelStatusEnabled,
		Name:     fmt.Sprintf("channel-%d", id),
		Weight:   &weight,
		Models:   modelName,
		Group:    group,
		Priority: &priority,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     group,
		Model:     modelName,
		ChannelId: id,
		Enabled:   true,
		Priority:  &priority,
		Weight:    weight,
	}).Error)
}

func TestCacheGetRandomSatisfiedChannelUsesTokenAutoGroupsWhenGlobalAutoIsEmpty(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	const modelName = "auto-groups-runtime-model"
	createChannelSelectAutoGroupsChannel(t, db, 2101, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2102, "default", modelName)
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

	retry := 0
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   modelName,
		RequestPath: "/v1/chat/completions",
		Retry:       &retry,
	}

	first, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, 2101, first.Id)
	assert.Equal(t, "vip", selectedGroup)
	assert.Equal(t, "vip", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
	assert.Empty(t, setting.GetAutoGroups(), "the selection must not depend on the global Auto list")

	param.IncreaseRetry()
	second, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, 2102, second.Id)
	assert.Equal(t, "default", selectedGroup)
	assert.Equal(t, "default", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
}

func TestCacheGetRandomSatisfiedChannelKeepsAutoGroupWhenCrossGroupRetryDisabled(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	common.RetryTimes = 1
	const modelName = "auto-groups-retry-model"
	createChannelSelectAutoGroupsChannel(t, db, 2201, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2202, "default", modelName)
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, false)

	retry := 0
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   modelName,
		RequestPath: "/v1/chat/completions",
		Retry:       &retry,
	}

	first, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, 2201, first.Id)
	assert.Equal(t, "vip", selectedGroup)

	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 2201).Update("status", common.ChannelStatusAutoDisabled).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 2201).Update("enabled", false).Error)
	model.InitChannelCache()

	param.IncreaseRetry()
	second, _, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	assert.Nil(t, second)
}

func TestSelectChannelAffinityKeepsLaterAutoGroupWhenCrossGroupRetryDisabled(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	common.RetryTimes = 1
	const modelName = "auto-groups-affinity-retry-model"
	createChannelSelectAutoGroupsChannel(t, db, 2401, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2402, "default", modelName)
	model.InitChannelCache()

	affinitySetting := operation_setting.GetChannelAffinitySetting()
	previousAffinity := *affinitySetting
	affinitySetting.Enabled = true
	affinitySetting.Rules = []operation_setting.ChannelAffinityRule{{
		Name:       "auto-later-group-affinity",
		ModelRegex: []string{"^" + modelName + "$"},
		PathRegex:  []string{"/chat/completions"},
		KeySources: []operation_setting.ChannelAffinityKeySource{{Type: "request_header", Key: "X-Affinity-Key"}},
	}}
	t.Cleanup(func() { *affinitySetting = previousAffinity })

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Affinity-Key", "later-group")
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, false)
	_, found := GetPreferredChannelByAffinity(ctx, modelName, "auto")
	require.False(t, found)
	RecordChannelAffinity(ctx, 2402)

	retry := 0
	first, selectedGroup, selectErr := SelectChannelForRequest(ctx, modelName, &RetryParam{
		Ctx: ctx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &retry,
	})
	require.Nil(t, selectErr)
	require.NotNil(t, first)
	assert.Equal(t, 2402, first.Id)
	assert.Equal(t, "default", selectedGroup)
	assert.Equal(t, 1, common.GetContextKeyInt(ctx, constant.ContextKeyAutoGroupIndex))

	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 2402).Update("status", common.ChannelStatusAutoDisabled).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 2402).Update("enabled", false).Error)
	model.InitChannelCache()

	retry = 1
	second, _, selectErr := SelectChannelForRequest(ctx, modelName, &RetryParam{
		Ctx: ctx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &retry,
	})
	require.NotNil(t, selectErr)
	assert.Nil(t, second)
}

func TestSelectChannelMixedGroupExcludesVideoOnlyChannelAndAffinity(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	registry := jsplugin.NewRegistry()
	_, err := registry.Register(`export const meta = {
		apiVersion: 1, key: "mixed-select-video", name: "Mixed Select Video", version: "1.0.0", author: { name: "Test" },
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
	smartSetting := operation_setting.GetSmartRoutingSetting()
	prevExcludeFailed := smartSetting.ExcludeFailedChannels
	affinitySetting := operation_setting.GetChannelAffinitySetting()
	prevAffinity := *affinitySetting
	jsplugin.DefaultRegistry = registry
	smartSetting.ExcludeFailedChannels = true
	t.Cleanup(func() {
		jsplugin.DefaultRegistry = prevRegistry
		smartSetting.ExcludeFailedChannels = prevExcludeFailed
		*affinitySetting = prevAffinity
	})

	const modelName = "MiniMax-Hailuo-2.3"
	videoPrio := int64(10)
	chatPrio := int64(0)
	weight := uint(100)
	require.NoError(t, db.Create(&model.Channel{
		Id: 2201, Type: constant.ChannelTypeMiniMax, Key: "video-key", Status: common.ChannelStatusEnabled,
		Name: "mixed-video", Weight: &weight, Models: modelName, Group: "default", Priority: &videoPrio,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group: "default", Model: modelName, ChannelId: 2201, Enabled: true, Priority: &videoPrio, Weight: weight,
	}).Error)
	require.NoError(t, db.Create(&model.Channel{
		Id: 2202, Type: constant.ChannelTypeOpenAI, Key: "chat-key", Status: common.ChannelStatusEnabled,
		Name: "mixed-chat", Weight: &weight, Models: modelName, Group: "default", Priority: &chatPrio,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group: "default", Model: modelName, ChannelId: 2202, Enabled: true, Priority: &chatPrio, Weight: weight,
	}).Error)
	createChannelSelectAutoGroupsChannel(t, db, 2203, "vip", modelName)

	rule := operation_setting.ChannelAffinityRule{
		Name:             "mixed-video-affinity",
		ModelRegex:       []string{"^MiniMax-Hailuo-2\\.3$"},
		PathRegex:        []string{"/chat/completions"},
		KeySources:       []operation_setting.ChannelAffinityKeySource{{Type: "request_header", Key: "X-Affinity-Key"}},
		IncludeRuleName:  true,
		IncludeModelName: true,
	}
	affinitySetting.Enabled = true
	affinitySetting.Rules = append([]operation_setting.ChannelAffinityRule{rule}, prevAffinity.Rules...)

	for _, cacheEnabled := range []bool{false, true} {
		mode := "db"
		if cacheEnabled {
			mode = "cache"
			common.MemoryCacheEnabled = true
			require.NoError(t, model.ReloadChannelCache())
		} else {
			common.MemoryCacheEnabled = false
		}

		t.Run(mode, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			for _, path := range []string{"/v1/chat/completions", "/pg/chat/completions"} {
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest(http.MethodPost, path, nil)
				retry := 0
				ch, group, selectErr := SelectChannelForRequest(ctx, modelName, &RetryParam{
					Ctx: ctx, TokenGroup: "default", ModelName: modelName, RequestPath: path, Retry: &retry,
				})
				require.Nil(t, selectErr, path)
				require.NotNil(t, ch, path)
				assert.Equal(t, 2202, ch.Id, path)
				assert.Equal(t, "default", group, path)
			}

			// When the sole chat channel in a non-auto mixed group was already tried,
			// retry must never fall back to the video-only channel.
			retryCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			retryCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			retryCtx.Set("use_channel", []string{"2202"})
			retryNum := 1
			retryCh, retryGroup, retryErr := SelectChannelForRequest(retryCtx, modelName, &RetryParam{
				Ctx: retryCtx, TokenGroup: "default", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &retryNum,
			})
			require.Nil(t, retryErr)
			require.NotNil(t, retryCh)
			assert.Equal(t, 2202, retryCh.Id)
			assert.Equal(t, "default", retryGroup)

			// Auto group selects chat channel from mixed first group, and advances
			// to the next group rather than picking video-only once chat failed.
			autoCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			autoCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			common.SetContextKey(autoCtx, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(autoCtx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
			autoRetry := 0
			autoCh, autoGroup, autoErr := SelectChannelForRequest(autoCtx, modelName, &RetryParam{
				Ctx: autoCtx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &autoRetry,
			})
			require.Nil(t, autoErr)
			require.NotNil(t, autoCh)
			assert.Equal(t, 2202, autoCh.Id)
			assert.Equal(t, "default", autoGroup)

			autoRetryCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			autoRetryCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			autoRetryCtx.Set("use_channel", []string{"2202"})
			common.SetContextKey(autoRetryCtx, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(autoRetryCtx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
			autoRetryNum := 1
			autoRetryCh, autoRetryGroup, autoRetryErr := SelectChannelForRequest(autoRetryCtx, modelName, &RetryParam{
				Ctx: autoRetryCtx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &autoRetryNum,
			})
			require.Nil(t, autoRetryErr)
			require.NotNil(t, autoRetryCh)
			assert.Equal(t, 2203, autoRetryCh.Id)
			assert.Equal(t, "vip", autoRetryGroup)

			// Sticky affinity pointing to the video-only channel must be ignored
			// for both non-auto and auto chat requests.
			for _, tokenGroup := range []string{"default", "auto"} {
				affinityValue := fmt.Sprintf("mixed-%s-%s-%d", mode, tokenGroup, time.Now().UnixNano())
				cacheKeySuffix := buildChannelAffinityCacheKeySuffix(rule, modelName, tokenGroup, affinityValue)
				affinityCache := getChannelAffinityCache()
				require.NoError(t, affinityCache.SetWithTTL(cacheKeySuffix, 2201, time.Minute))
				t.Cleanup(func() {
					_, _ = affinityCache.DeleteMany([]string{cacheKeySuffix})
				})

				affCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				affCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				affCtx.Request.Header.Set("X-Affinity-Key", affinityValue)
				common.SetContextKey(affCtx, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(affCtx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
				affRetry := 0
				affCh, affGroup, affErr := SelectChannelForRequest(affCtx, modelName, &RetryParam{
					Ctx: affCtx, TokenGroup: tokenGroup, ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &affRetry,
				})
				require.Nil(t, affErr, tokenGroup)
				require.NotNil(t, affCh, tokenGroup)
				assert.Equal(t, 2202, affCh.Id, tokenGroup)
				assert.Equal(t, "default", affGroup, tokenGroup)
			}

			// Single mixed auto group retry when chat channel already failed:
			// must preserve Retry (avoid 0->1->0 loop) and still fall back to chat
			// even when wrap-around selects the higher-priority video-only channel
			// (e.g. affinity retry offset resets priorityRetry to 0).
			singleAutoCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			singleAutoCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			singleAutoCtx.Set("use_channel", []string{"2202"})
			singleAutoCtx.Set(ginKeyChannelAffinityRetryOffset, 1)
			common.SetContextKey(singleAutoCtx, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(singleAutoCtx, constant.ContextKeyTokenAutoGroups, []string{"default"})
			singleRetryNum := 1
			singleRetryParam := &RetryParam{
				Ctx: singleAutoCtx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &singleRetryNum,
			}
			singleCh, singleGroup, singleErr := SelectChannelForRequest(singleAutoCtx, modelName, singleRetryParam)
			require.Nil(t, singleErr)
			require.NotNil(t, singleCh)
			assert.Equal(t, 2202, singleCh.Id)
			assert.Equal(t, "default", singleGroup)
			assert.Equal(t, 1, singleRetryParam.GetRetry(), "fallback into mixed auto group must preserve retry count")
		})
	}

	// IsChatCapabilityPath covers Claude /v1/messages and non-embedding Gemini generation paths.
	chatPaths := []struct {
		path string
		want bool
	}{
		{"/v1/chat/completions", true},
		{"/v1/completions", true},
		{"/pg/chat/completions", true},
		{"/v1/messages", true},
		{"/v1/messages/count_tokens", false},
		{"/v1beta/models/MiniMax-Hailuo-2.3:generateContent", true},
		{"/v1beta/models/MiniMax-Hailuo-2.3:streamGenerateContent?alt=sse", true},
		{"/v1beta/models/MiniMax-Hailuo-2.3:embedContent", false},
		{"/v1beta/models/MiniMax-Hailuo-2.3:batchEmbedContents", false},
		{"/v1/engines/MiniMax-Hailuo-2.3/embeddings", false},
		{"/v1beta/models/MiniMax-Hailuo-2.3:predictLongRunning?alt=sse", false},
		{"/v1beta/models/imagen-3:predict", false},
	}
	for _, tc := range chatPaths {
		assert.Equal(t, tc.want, IsChatCapabilityPath(tc.path), tc.path)
	}
}

func TestCacheGetRandomSatisfiedChannelCapsCrossGroupRetryAttempts(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	common.RetryTimes = 3
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"g1":"G1","g2":"G2","g3":"G3","g4":"G4","g5":"G5","auto":"Auto"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"g1":1,"g2":1,"g3":1,"g4":1,"g5":1}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("5"))

	const modelName = "cross-group-cap-model"
	groups := []string{"g1", "g2", "g3", "g4", "g5"}
	for idx, grp := range groups {
		createChannelSelectAutoGroupsChannel(t, db, 3101+idx, grp, modelName)
	}
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "g1")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, groups)
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

	retry := 0
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   modelName,
		RequestPath: "/v1/chat/completions",
		Retry:       &retry,
	}

	// Simulate Relay/RelayTask outer loop: 5 groups x (RetryTimes+1=4) would be 20 attempts
	// without the cross-group cap; with the cap it must terminate cleanly at MaxCrossGroupAttempts(3)=8.
	attempts := 0
	for ; param.GetRetry() <= common.RetryTimes; param.IncreaseRetry() {
		ch, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, ch)
		RequestPolicy(ctx).BeginAttempt(ch, selectedGroup)
		attempts++
		if attempts > 25 {
			t.Fatal("cross-group retry loop did not terminate")
		}
	}

	assert.Equal(t, MaxCrossGroupAttempts(common.RetryTimes), attempts)
	assert.Equal(t, DefaultMaxCrossGroupAttempts, attempts)
	assert.True(t, RequestPolicy(ctx).CrossGroupCapReached)

	// No premature stop event should have been recorded before the final attempt failed.
	for _, ev := range RequestPolicy(ctx).Events() {
		assert.NotEqual(t, "stop", ev.Decision.Action, "must not record stop before final attempt fails")
	}

	// If the final attempt fails with a retryable 503, DecideRelayRetry stops with cross_group_attempt_cap_reached.
	decision := DecideRelayRetry(ctx, types.NewErrorWithStatusCode(fmt.Errorf("upstream 503"), types.ErrorCodeBadResponseStatusCode, http.StatusServiceUnavailable), 0)
	assert.Equal(t, "stop", decision.Action)
	assert.Equal(t, "cross_group_attempt_cap_reached", decision.Reason)

	// One extra call after reaching the cap must also stop immediately with nil channel.
	extraCh, _, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	assert.Nil(t, extraCh)

	events := RequestPolicy(ctx).Events()
	sawCapEvent := false
	for _, ev := range events {
		if ev.Decision.Reason == "cross_group_attempt_cap_reached" {
			sawCapEvent = true
			break
		}
	}
	assert.True(t, sawCapEvent, "expected cross_group_attempt_cap_reached policy event on post-cap guard")

	// High RetryTimes (>= 7) must still allow failover into the next group instead of starving group 2.
	common.RetryTimes = 7
	highCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(highCtx, constant.ContextKeyUserGroup, "g1")
	common.SetContextKey(highCtx, constant.ContextKeyTokenAutoGroups, groups)
	common.SetContextKey(highCtx, constant.ContextKeyTokenCrossGroupRetry, true)

	highRetry := 0
	highParam := &RetryParam{
		Ctx:         highCtx,
		TokenGroup:  "auto",
		ModelName:   modelName,
		RequestPath: "/v1/chat/completions",
		Retry:       &highRetry,
	}
	visitedGroups := make(map[string]int)
	highAttempts := 0
	for ; highParam.GetRetry() <= common.RetryTimes; highParam.IncreaseRetry() {
		ch, selectedGroup, err := CacheGetRandomSatisfiedChannel(highParam)
		require.NoError(t, err)
		require.NotNil(t, ch)
		RequestPolicy(highCtx).BeginAttempt(ch, selectedGroup)
		visitedGroups[selectedGroup]++
		highAttempts++
		if highAttempts > 30 {
			t.Fatal("high RetryTimes cross-group retry loop did not terminate")
		}
	}
	assert.Equal(t, MaxCrossGroupAttempts(7), highAttempts)
	assert.Equal(t, 16, highAttempts)
	assert.Equal(t, 8, visitedGroups["g1"])
	assert.Equal(t, 8, visitedGroups["g2"])
	assert.Zero(t, visitedGroups["g3"])
}

func TestCacheGetRandomSatisfiedChannelCrossGroupRetrySkipsExcludedNonVideoChannel(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	common.RetryTimes = 2
	smartSetting := operation_setting.GetSmartRoutingSetting()
	prevExcludeFailed := smartSetting.ExcludeFailedChannels
	smartSetting.ExcludeFailedChannels = true
	t.Cleanup(func() {
		smartSetting.ExcludeFailedChannels = prevExcludeFailed
	})

	const modelName = "gpt-4o-nonvideo"
	createChannelSelectAutoGroupsChannel(t, db, 4101, "default", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 4102, "vip", modelName)
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)

	t.Run("skips already-failed non-video channel in group A and picks healthy group B", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Set("use_channel", []string{"4101"})
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 1
		param := &RetryParam{
			Ctx:         ctx,
			TokenGroup:  "auto",
			ModelName:   modelName,
			RequestPath: "/v1/chat/completions",
			Retry:       &retry,
		}
		ch, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, ch)
		assert.Equal(t, 4102, ch.Id)
		assert.Equal(t, "vip", selectedGroup)
	})

	t.Run("falls back to first failed group when all auto groups only have excluded channels", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Set("use_channel", []string{"4101", "4102"})
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 1
		param := &RetryParam{
			Ctx:         ctx,
			TokenGroup:  "auto",
			ModelName:   modelName,
			RequestPath: "/v1/chat/completions",
			Retry:       &retry,
		}
		ch, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, ch)
		assert.Equal(t, 4101, ch.Id)
		assert.Equal(t, "default", selectedGroup)
		assert.Equal(t, 1, param.GetRetry())
	})

	t.Run("stays locked to current group when CrossGroupRetry is disabled", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Set("use_channel", []string{"4101"})
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, false)
		common.SetContextKey(ctx, constant.ContextKeyAutoGroup, "default")

		retry := 1
		param := &RetryParam{
			Ctx:         ctx,
			TokenGroup:  "auto",
			ModelName:   modelName,
			RequestPath: "/v1/chat/completions",
			Retry:       &retry,
		}
		ch, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, ch)
		assert.Equal(t, 4101, ch.Id)
		assert.Equal(t, "default", selectedGroup)
	})
}
