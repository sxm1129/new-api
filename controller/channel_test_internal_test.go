package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestChannelTestFailureKeepsUpstreamDetailsPrivate(t *testing.T) {
	var logs bytes.Buffer
	oldDebug := common.DebugEnabled
	common.DebugEnabled = true
	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.DebugEnabled = oldDebug
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})
	t.Run("adapter debug logs", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		logger.SuppressChannelTestLogs(c)
		body := `{"error":{"type":"upstream_error","message":"private-marker"}}`
		info := &relaycommon.RelayInfo{IsChannelTest: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI}}
		_, err := openai.OpenaiHandler(c, info, &http.Response{
			StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)),
		})
		require.ErrorContains(t, err, "private-marker")
		logger.LogError(c.Request.Context(), err.Error())
		logger.LogError(t.Context(), service.ChannelTestFailure(err).Error())
		assert.NotContains(t, logs.String(), "private-marker")
		assert.Contains(t, logs.String(), "Failed to test channel")
	})
	for _, tc := range []struct {
		name, body string
		status     int
		code       relaytypes.ErrorCode
	}{
		{"plain", "private-marker", 401, relaytypes.ErrorCodeBadResponseStatusCode},
		{"unrecognized JSON", `{"note":"private-marker"}`, 403, relaytypes.ErrorCodeBadResponseStatusCode},
		{"untrusted error code", `{"error":{"message":"private-marker","code":"private-marker"}}`, 503, relaytypes.ErrorCodeBadResponse},
		{"JSON", `{"error":{"message":"private-marker"}}`, 200, relaytypes.ErrorCodeBadResponseBody},
		{"SSE", "data: " + `{"error":{"message":"private-marker"}}` + "\n\n", 200, relaytypes.ErrorCodeBadResponseBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			var err *relaytypes.NewAPIError
			if tc.status == http.StatusOK {
				bodyErr := validateTestResponseBody([]byte(tc.body), tc.name == "SSE")
				require.Error(t, bodyErr)
				err = relaytypes.NewOpenAIError(bodyErr, relaytypes.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			} else {
				err = service.RelayErrorHandler(t.Context(), &http.Response{
					StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)),
				}, true)
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set(common.RequestIdKey, "request-1")
			writeChannelTestFailure(c, err, 1.25)
			assert.ErrorContains(t, err, "private-marker", "health rules still see the original error")
			assert.NotContains(t, logs.String(), "private-marker")
			assert.JSONEq(t, fmt.Sprintf(`{"success":false,"message":"Failed to test channel","message_key":"Failed to test channel","time":1.25,"error_code":%q,"request_id":"request-1"}`, tc.code), recorder.Body.String())
		})
	}
}

func TestChannelTagPagination(t *testing.T) {
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			channels := []model.Channel{
				{Id: 1, Tag: new("b"), Name: "hit-b", Models: "target", Group: "vip", Type: 1},
				{Id: 2, Tag: new("a"), Name: "hit-a", Models: "target", Group: "default,vip", Type: 1},
				{Id: 3, Tag: new("a"), Name: "sibling", Models: "other", Group: "vip", Type: 1},
				{Id: 4, Tag: new("a"), Name: "another type", Group: "vip", Type: 2},
				{Id: 5, Tag: new("a"), Name: "another group", Group: "default", Type: 1},
				{Id: 6, Tag: new("0-disabled"), Name: "hit-disabled", Models: "target", Group: "vip", Type: 1, Status: common.ChannelStatusAutoDisabled},
				{Id: 7, Tag: new("0-other"), Name: "hit-other", Models: "target", Group: "vip", Type: 2},
				{Id: 8, Tag: new("c"), Name: "hit-c", Models: "other", Group: "vip", Type: 1},
				{Id: 9, Tag: new(""), Name: "hit-empty", Models: "target", Group: "vip", Type: 1},
				{Id: 10, Name: "hit-untagged", Models: "target", Group: "vip", Type: 1},
			}
			require.NoError(t, db.Create(&channels).Error)

			const filters = "group=vip&status=enabled&type=1&sort_by=id"
			const search = "/api/channel/search?model=target&" + filters
			const tags = search + "&tag_mode=true&page_size=1"
			tagCounts := map[int]int{1: 3, 2: 2}
			for _, tc := range []struct {
				name    string
				handler gin.HandlerFunc
				method  string
				path    string
				body    any
				total   int
				ids     []int
				counts  map[int]int
			}{
				{"list", GetAllChannels, http.MethodGet, "/api/channel/?" + filters + "&tag_mode=true&page_size=1", nil, 3, []int{3, 2}, map[int]int{1: 6, 2: 2}},
				{"first tag", SearchChannels, http.MethodPost, tags + "&p=1", map[string]string{"keyword": "hit"}, 2, []int{3, 2}, tagCounts},
				{"second tag", SearchChannels, http.MethodPost, tags + "&p=2", map[string]string{"keyword": "hit"}, 2, []int{1}, tagCounts},
				{"past last tag", SearchChannels, http.MethodPost, tags + "&p=3", map[string]string{"keyword": "hit"}, 2, []int{}, tagCounts},
				{"overflowing offset", SearchChannels, http.MethodPost, fmt.Sprintf("%s&tag_mode=true&page_size=2&p=%d", search, math.MaxInt), map[string]string{"keyword": "hit"}, 2, []int{}, tagCounts},
				{"no matches", SearchChannels, http.MethodPost, "/api/channel/search?tag_mode=true", map[string]string{"keyword": "missing"}, 0, []int{}, map[int]int{}},
				{"sort within tags", SearchChannels, http.MethodPost, search + "&tag_mode=true&page_size=2&sort_order=asc", map[string]string{"keyword": "hit"}, 2, []int{2, 3, 1}, tagCounts},
				{"individual channels", SearchChannels, http.MethodPost, search + "&page_size=1&p=2", map[string]string{"keyword": "hit"}, 4, []int{9}, map[int]int{1: 4, 2: 1}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var result struct {
						Success bool
						Data    struct {
							Total      int
							Items      []model.Channel
							TypeCounts map[int]int `json:"type_counts"`
						}
					}
					recorder := modelManagementRequest(t, tc.handler, tc.method, tc.path, tc.body, &result)
					require.True(t, result.Success, recorder.Body.String())
					assert.Equal(t, tc.total, result.Data.Total)
					ids := make([]int, len(result.Data.Items))
					for i, item := range result.Data.Items {
						ids[i] = item.Id
					}
					assert.Equal(t, tc.ids, ids)
					assert.Equal(t, tc.counts, result.Data.TypeCounts)
				})
			}
		})
	}
}

func TestChannelTestCountsLocalFailure(t *testing.T) {
	origRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = origRedis })
	ch := &model.Channel{Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Models: "gpt-4o-mini"}
	db := setupChannelRoutingTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.User{}))
	require.NoError(t, db.Create(ch).Error)
	// A missing test user triggers a real local error (GetUserCache failure) on a testable channel.
	summary := testChannelForHealthCheck(t.Context(), ch, 999999, false, 60000)
	assert.Equal(t, channelTestSummary{Tested: 1, Failed: 1}, summary)
}

func TestChannelTestUnsupportedChannelsAreSkippedAndReportNotSupported(t *testing.T) {
	origRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = origRedis })
	db := setupChannelRoutingTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.User{}))
	rootUser := &model.User{Username: "root", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default"}
	require.NoError(t, db.Create(rootUser).Error)

	// Register minimal synthetic plugins mirroring qihu360-media (task-only),
	// dashscope-extra (audio-only relay), and h100-cluster (hybrid task + image relay).
	taskOnlySrc := `
export const meta = {
  apiVersion: 1,
  key: "test-task-only",
  name: "Task Only",
  version: "1.0.0",
  author: { name: "Test" },
  baseUrl: "https://example.invalid",
  models: ["wan3.0-video"],
  fetchMode: "per_task",
};
export function buildSubmitRequest() { return { method: "POST", url: "https://example.invalid/v1/videos" }; }
export function parseSubmitResponse() { return { taskId: "t1" }; }
export function buildQueryRequest() { return { method: "GET", url: "https://example.invalid/v1/videos/t1" }; }
export function parseTaskResult() { return { status: "SUCCESS" }; }
export function extractError() { return null; }
`
	audioRelaySrc := `
export const meta = {
  apiVersion: 1,
  key: "test-audio-relay",
  name: "Audio Relay",
  version: "1.0.0",
  author: { name: "Test" },
  baseUrl: "https://example.invalid",
  models: ["qwen3-tts-flash"],
  relay: [
    { incoming_path: "/v1/audio/speech", upstream_path: "/speech", converter: "none", models: ["qwen3-tts-flash"] },
    { incoming_path: "/v1/audio/transcriptions", upstream_path: "/asr", converter: "none", models: ["qwen3-asr-flash"] },
  ],
};
`
	hybridSrc := `
export const meta = {
  apiVersion: 1,
  key: "test-hybrid-media",
  name: "Hybrid Media",
  version: "1.0.0",
  author: { name: "Test" },
  baseUrl: "https://example.invalid",
  models: ["ltx-2.3"],
  fetchMode: "per_task",
  relay: [
    { incoming_path: "/v1/images/generations", upstream_path: "/images", converter: "none", models: ["flux3"] },
  ],
};
export function buildSubmitRequest() { return { method: "POST", url: "https://example.invalid/v1/videos" }; }
export function parseSubmitResponse() { return { taskId: "t1" }; }
export function buildQueryRequest() { return { method: "GET", url: "https://example.invalid/v1/videos/t1" }; }
export function parseTaskResult() { return { status: "SUCCESS" }; }
export function extractError() { return null; }
`
	aliTaskSrc := `
export const meta = {
  apiVersion: 1,
  key: "test-ali-task",
  name: "Ali Task",
  version: "1.0.0",
  author: { name: "Test" },
  baseUrl: "https://example.invalid",
  channelTypes: [17],
  models: ["wan3.0-video", "wan2.7-videoedit"],
  fetchMode: "per_task",
};
export function buildSubmitRequest() { return { method: "POST", url: "https://example.invalid/v1/videos" }; }
export function parseSubmitResponse() { return { taskId: "t1" }; }
export function buildQueryRequest() { return { method: "GET", url: "https://example.invalid/v1/videos/t1" }; }
export function parseTaskResult() { return { status: "SUCCESS" }; }
export function extractError() { return null; }
`
	hailuoTaskSrc := `
export const meta = {
  apiVersion: 1,
  key: "test-hailuo-task",
  name: "Hailuo Task",
  version: "1.0.0",
  author: { name: "Test" },
  baseUrl: "https://example.invalid",
  channelTypes: [35],
  models: ["MiniMax-H3", "MiniMax-H3-Max"],
  fetchMode: "per_task",
};
export function buildSubmitRequest() { return { method: "POST", url: "https://example.invalid/v2/video_generation" }; }
export function parseSubmitResponse() { return { taskId: "t1" }; }
export function buildQueryRequest() { return { method: "GET", url: "https://example.invalid/v2/video_generation/t1" }; }
export function parseTaskResult() { return { status: "SUCCESS" }; }
export function extractError() { return null; }
`
	doubaoTaskSrc := `
export const meta = {
  apiVersion: 1,
  key: "test-doubao-task",
  name: "Doubao Task",
  version: "1.0.0",
  author: { name: "Test" },
  baseUrl: "https://example.invalid",
  channelTypes: [54, 45],
  models: ["doubao-seedance-2.0-mini", "doubao-seedream-4.0"],
  fetchMode: "per_task",
};
export function buildSubmitRequest() { return { method: "POST", url: "https://example.invalid/api/v3/contents/generations/tasks" }; }
export function parseSubmitResponse() { return { taskId: "t1" }; }
export function buildQueryRequest() { return { method: "GET", url: "https://example.invalid/api/v3/contents/generations/tasks/t1" }; }
export function parseTaskResult() { return { status: "SUCCESS" }; }
export function extractError() { return null; }
`
	origReg := pluginruntime.DefaultRegistry
	reg := pluginruntime.NewRegistry()
	for _, src := range []string{taskOnlySrc, audioRelaySrc, hybridSrc, aliTaskSrc, hailuoTaskSrc, doubaoTaskSrc} {
		_, err := reg.Register(src, pluginruntime.Options{})
		require.NoError(t, err)
	}
	pluginruntime.DefaultRegistry = reg
	t.Cleanup(func() { pluginruntime.DefaultRegistry = origReg })

	origAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = origAutoDisable })

	settingFor := func(key string) *string {
		raw := fmt.Sprintf(`{"task_plugin_key":%q}`, key)
		return &raw
	}

	unsupportedCases := []struct {
		name    string
		channel model.Channel
	}{
		{name: "SunoAPI", channel: model.Channel{Name: "suno", Type: constant.ChannelTypeSunoAPI, Status: common.ChannelStatusEnabled, Models: "chirp-v3"}},
		{name: "DoubaoVideo", channel: model.Channel{Name: "seedance", Type: constant.ChannelTypeDoubaoVideo, Status: common.ChannelStatusEnabled, Models: "doubao-seedance-2.0"}},
		{name: "Sora", channel: model.Channel{Name: "sora", Type: constant.ChannelTypeSora, Status: common.ChannelStatusEnabled, Models: "sora-2"}},
		{name: "AliTaskOnlyChannel", channel: model.Channel{Name: "ali-wan3", Type: constant.ChannelTypeAli, Status: common.ChannelStatusEnabled, Models: "wan3.0-video"}},
		{name: "MiniMaxTaskOnlyChannel", channel: model.Channel{Name: "minimax-video", Type: constant.ChannelTypeMiniMax, Status: common.ChannelStatusEnabled, Models: "MiniMax-H3,MiniMax-H3-Max"}},
		{name: "UnboundTaskPlugin", channel: model.Channel{Name: "unbound", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Models: "wan3.0-video"}},
		{name: "TaskOnlyPlugin", channel: model.Channel{Name: "360-media", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Models: "wan3.0-video", Setting: settingFor("test-task-only")}},
		{name: "AudioOnlyRelayPlugin", channel: model.Channel{Name: "dashscope-asr", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Models: "qwen3-tts-flash", Setting: settingFor("test-audio-relay")}},
		{name: "RelayRouteToggledOff", channel: model.Channel{Name: "hybrid-off", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Models: "flux3", Setting: settingFor("test-hybrid-media"), OtherSettings: `{"plugin_routes":{"/v1/images/generations|flux3":false}}`}},
		{name: "HybridOnlyTaskModelsConfigured", channel: model.Channel{Name: "hybrid-task-only", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Models: "ltx-2.3", Setting: settingFor("test-hybrid-media")}},
	}

	for _, tc := range unsupportedCases {
		t.Run(tc.name, func(t *testing.T) {
			ch := tc.channel
			require.NoError(t, db.Create(&ch).Error)

			assert.False(t, channelSupportsTest(&ch))

			res := testChannel(t.Context(), &ch, rootUser.Id, "", "", false)
			require.Error(t, res.localErr)
			require.NotNil(t, res.newAPIError)
			assert.Equal(t, relaytypes.ErrorCodeChannelTestNotSupported, res.newAPIError.GetErrorCode())
			assert.False(t, service.ShouldDisableChannel(res.newAPIError))

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/channel/test/%d", ch.Id), nil)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", ch.Id)}}
			c.Set("id", rootUser.Id)
			c.Set(common.RequestIdKey, "req-unsupported")
			TestChannel(c)
			assert.JSONEq(t, `{"success":false,"message":"Channel test is not supported","message_key":"Channel test is not supported","time":0,"error_code":"channel_test_not_supported","request_id":"req-unsupported"}`, recorder.Body.String())

			summary := testChannelForHealthCheck(t.Context(), &ch, rootUser.Id, true, 60000)
			assert.Equal(t, channelTestSummary{Skipped: 1}, summary)
			var persisted model.Channel
			require.NoError(t, db.First(&persisted, ch.Id).Error)
			assert.Equal(t, common.ChannelStatusEnabled, persisted.Status)
			assert.Equal(t, 0, persisted.ResponseTime)
			assert.Equal(t, int64(0), persisted.TestTime)
		})
	}

	t.Run("HybridPluginSupportsRelayModelAndRejectsTaskOnlyModel", func(t *testing.T) {
		hybridCh := model.Channel{
			Name:    "h100-hybrid",
			Type:    constant.ChannelTypeTaskPlugin,
			Status:  common.ChannelStatusEnabled,
			Models:  "ltx-2.3,flux3",
			Setting: settingFor("test-hybrid-media"),
		}
		assert.True(t, channelSupportsTest(&hybridCh))

		// Explicit test of the task-only model on a hybrid channel reports not supported.
		res := testChannel(t.Context(), &hybridCh, rootUser.Id, "ltx-2.3", "", false)
		require.Error(t, res.localErr)
		require.NotNil(t, res.newAPIError)
		assert.Equal(t, relaytypes.ErrorCodeChannelTestNotSupported, res.newAPIError.GetErrorCode())

		// Empty Models on a model-restricted plugin route falls back to gpt-4o-mini -> unsupported.
		emptyModelsCh := model.Channel{
			Name:    "h100-empty",
			Type:    constant.ChannelTypeTaskPlugin,
			Status:  common.ChannelStatusEnabled,
			Models:  "",
			Setting: settingFor("test-hybrid-media"),
		}
		assert.False(t, channelSupportsTest(&emptyModelsCh))
	})

	t.Run("UpstreamSpoofedNotSupportedCodeIsNotTreatedAsLocalSkip", func(t *testing.T) {
		spoofed := service.RelayErrorHandler(t.Context(), &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"invalid key","code":"channel_test_not_supported"}}`)),
		}, true)
		require.Equal(t, relaytypes.ErrorTypeOpenAIError, spoofed.GetErrorType())
		failure := service.ChannelTestFailure(spoofed)
		assert.Equal(t, relaytypes.ErrorCodeBadResponse, failure.GetErrorCode())
		assert.Equal(t, "Failed to test channel", failure.Error())
		assert.True(t, service.ShouldDisableChannel(spoofed))
	})

	t.Run("CompactOnlyRelayPluginIsAutoDetected", func(t *testing.T) {
		compactMeta := pluginruntime.Meta{
			Relay: []dto.AdvancedCustomRoute{
				{IncomingPath: "/v1/responses/compact", UpstreamPath: "/compact", Models: []string{"gpt-5"}},
			},
		}
		ep, ok := providerTestEndpoint(compactMeta, nil, "/v1/chat/completions", "gpt-5")
		require.True(t, ok)
		assert.Equal(t, constant.EndpointTypeOpenAIResponseCompact, ep)
	})

	t.Run("BuiltInHybridChannelsRejectTaskOnlyModelsAndKeepSyncModelsTestable", func(t *testing.T) {
		aliHybrid := model.Channel{
			Name:   "ali-hybrid",
			Type:   constant.ChannelTypeAli,
			Status: common.ChannelStatusEnabled,
			Models: "wan3.0-video,qwen-max",
		}
		assert.True(t, channelSupportsTest(&aliHybrid))
		res := testChannel(t.Context(), &aliHybrid, rootUser.Id, "wan3.0-video", "", false)
		require.NotNil(t, res.newAPIError)
		assert.Equal(t, relaytypes.ErrorCodeChannelTestNotSupported, res.newAPIError.GetErrorCode())

		minimaxHybrid := model.Channel{
			Name:   "minimax-media",
			Type:   constant.ChannelTypeMiniMax,
			Status: common.ChannelStatusEnabled,
			Models: "MiniMax-H3,minimax-h3-image",
		}
		assert.True(t, channelSupportsTest(&minimaxHybrid))
		assert.True(t, isBuiltInSyncImageTestModel(constant.ChannelTypeMiniMax, "minimax-h3-image"))
		res = testChannel(t.Context(), &minimaxHybrid, rootUser.Id, "MiniMax-H3", "", false)
		require.NotNil(t, res.newAPIError)
		assert.Equal(t, relaytypes.ErrorCodeChannelTestNotSupported, res.newAPIError.GetErrorCode())

		volcHybrid := model.Channel{
			Name:   "volc-low",
			Type:   constant.ChannelTypeVolcEngine,
			Status: common.ChannelStatusEnabled,
			Models: "doubao-seedream-4.0,doubao-seedance-2.0-mini",
		}
		assert.True(t, channelSupportsTest(&volcHybrid))
		assert.False(t, builtinModelIsTaskPluginOnly(&volcHybrid, "doubao-seedream-4.0"))
		assert.True(t, builtinModelIsTaskPluginOnly(&volcHybrid, "doubao-seedance-2.0-mini"))
		res = testChannel(t.Context(), &volcHybrid, rootUser.Id, "doubao-seedance-2.0-mini", "", false)
		require.NotNil(t, res.newAPIError)
		assert.Equal(t, relaytypes.ErrorCodeChannelTestNotSupported, res.newAPIError.GetErrorCode())
	})

	t.Run("RunChannelTestTaskSkipsUnsupportedChannels", func(t *testing.T) {
		summary, err := runChannelTestTask(t.Context(), operation_setting.ChannelTestModeScheduledAll, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 0, summary.Tested)
		assert.Equal(t, 0, summary.Failed)
		assert.Equal(t, len(unsupportedCases), summary.Skipped)
	})
}

func TestGetChannelDefaultBaseURLsUsesBuiltInDefaults(t *testing.T) {
	originalBaseURLs := constant.ChannelBaseURLs
	constant.ChannelBaseURLs = append([]string(nil), originalBaseURLs...)
	constant.ChannelBaseURLs[constant.ChannelTypeDeepSeek] = "https://deepseek.server.example"
	t.Cleanup(func() {
		constant.ChannelBaseURLs = originalBaseURLs
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/channel/default_base_urls", nil)
	GetChannelDefaultBaseURLs(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool           `json:"success"`
		Data    map[int]string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.Equal(t, "https://deepseek.server.example", response.Data[constant.ChannelTypeDeepSeek])
	assert.Equal(t, "https://api.openai.com", response.Data[constant.ChannelTypeOpenAI])
	assert.NotContains(t, response.Data, constant.ChannelTypeAzure)
	assert.NotContains(t, response.Data, constant.ChannelTypeNewAPI)
	assert.NotContains(t, response.Data, constant.ChannelTypeTaskPlugin)
	assert.NotContains(t, response.Data, constant.ChannelTypeMidjourney)
	assert.NotContains(t, response.Data, constant.ChannelTypeMidjourneyPlus)
	assert.Equal(t, "https://opencode.ai/inference/openai", response.Data[constant.ChannelTypeOpenCode])
}

func TestValidateChannelProxy(t *testing.T) {
	tests := []struct {
		name    string
		proxy   string
		wantErr bool
	}{
		{name: "empty"},
		{name: "http", proxy: "http://proxy.example:8080"},
		{name: "https", proxy: "https://proxy.example:8443"},
		{name: "socks5", proxy: "socks5://proxy.example"},
		{name: "socks5h", proxy: "socks5h://proxy.example:1080/"},
		{name: "unsupported", proxy: "ftp://proxy.example", wantErr: true},
		{name: "path", proxy: "socks5://proxy.example:1080/path", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setting, err := common.Marshal(dto.ChannelSettings{Proxy: test.proxy})
			require.NoError(t, err)
			channel := &model.Channel{
				Type:    constant.ChannelTypeOpenAI,
				Setting: common.GetPointer(string(setting)),
			}

			err = validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "invalid channel proxy")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateChannelRequiresHostBaseURLWithoutDefault(t *testing.T) {
	tests := []struct {
		channelType int
		wantErr     string
	}{
		{constant.ChannelTypeAzure, "Azure channel base URL cannot be empty"},
		{constant.ChannelTypeCustom, "Custom channel base URL cannot be empty"},
		{constant.ChannelTypeSunoAPI, "SunoAPI channel base URL cannot be empty"},
		{constant.ChannelTypeXinference, "Xinference channel base URL cannot be empty"},
		{constant.ChannelTypeSub2API, "Sub2API channel base URL cannot be empty"},
	}
	for _, test := range tests {
		channel := &model.Channel{Type: test.channelType}
		require.ErrorContains(t, validateChannel(channel, false), test.wantErr)

		channel.BaseURL = common.GetPointer("https://upstream.example")
		require.NoError(t, validateChannel(channel, false))
	}
}

func TestValidateChannelRequiresMidjourneyBaseURL(t *testing.T) {
	for _, channelType := range []int{constant.ChannelTypeMidjourney, constant.ChannelTypeMidjourneyPlus} {
		channel := &model.Channel{Type: channelType}
		err := validateChannel(channel, false)
		require.ErrorContains(t, err, "Midjourney channel base URL cannot be empty")

		channel.BaseURL = common.GetPointer("https://mj-proxy.example")
		require.NoError(t, validateChannel(channel, false))
	}
}

func TestValidateChannelRequiresNewAPIBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL *string
		wantErr bool
	}{
		{name: "missing", wantErr: true},
		{name: "blank", baseURL: common.GetPointer("  "), wantErr: true},
		{name: "configured", baseURL: common.GetPointer("https://new-api.example")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			channel := &model.Channel{
				Type:    constant.ChannelTypeNewAPI,
				BaseURL: test.baseURL,
			}

			err := validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "New API channel base URL cannot be empty")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNewAPIChannelRegistration(t *testing.T) {
	apiType, ok := common.ChannelType2APIType(constant.ChannelTypeNewAPI)

	require.True(t, ok)
	assert.Equal(t, constant.APITypeNewAPI, apiType)
	assert.Equal(t, "New API", constant.GetChannelTypeName(constant.ChannelTypeNewAPI))
	require.Greater(t, len(constant.ChannelBaseURLs), constant.ChannelTypeNewAPI)
	assert.Empty(t, constant.ChannelBaseURLs[constant.ChannelTypeNewAPI])
}

func TestOpenCodeChannelRegistration(t *testing.T) {
	apiType, ok := common.ChannelType2APIType(constant.ChannelTypeOpenCode)

	require.True(t, ok)
	assert.Equal(t, constant.APITypeOpenCode, apiType)
	assert.Equal(t, "OpenCode", constant.GetChannelTypeName(constant.ChannelTypeOpenCode))
	assert.Equal(t, "https://opencode.ai/inference/openai", constant.GetChannelBaseURL(constant.ChannelTypeOpenCode))
	assert.Equal(t, "opencode", channelOwnerName(constant.ChannelTypeOpenCode))
	assert.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
	}, common.GetEndpointTypesByChannelType(constant.ChannelTypeOpenCode, "deepseek-v4.1-flash"))
	assert.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAIResponse,
	}, common.GetEndpointTypesByChannelType(constant.ChannelTypeOpenCode, "o3-pro"))
	assert.Equal(t, []constant.EndpointType{
		constant.EndpointTypeImageGeneration,
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
	}, common.GetEndpointTypesByChannelType(constant.ChannelTypeOpenCode, "gpt-image-2.5-sunburst"))
}

func TestResponsesCompactChannelSupport(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		apiType     int
		want        bool
	}{
		{name: "OpenAI", channelType: constant.ChannelTypeOpenAI, apiType: constant.APITypeOpenAI, want: true},
		{name: "Azure", channelType: constant.ChannelTypeAzure, apiType: constant.APITypeOpenAI, want: true},
		{name: "Codex", channelType: constant.ChannelTypeCodex, apiType: constant.APITypeCodex, want: true},
		{name: "Advanced Custom", channelType: constant.ChannelTypeAdvancedCustom, apiType: constant.APITypeAdvancedCustom, want: true},
		{name: "Sub2API", channelType: constant.ChannelTypeSub2API, apiType: constant.APITypeSub2API, want: true},
		{name: "New API", channelType: constant.ChannelTypeNewAPI, apiType: constant.APITypeNewAPI, want: true},
		{name: "OpenCode", channelType: constant.ChannelTypeOpenCode, apiType: constant.APITypeOpenCode, want: false},
		{name: "Anthropic", channelType: constant.ChannelTypeAnthropic, apiType: constant.APITypeAnthropic, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, common.SupportsResponsesCompact(test.channelType, test.apiType))
		})
	}
}

func TestMultiprotocolGatewayEndpointTypes(t *testing.T) {
	want := []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
		constant.EndpointTypeOpenAIResponseCompact,
		constant.EndpointTypeAnthropic,
		constant.EndpointTypeGemini,
		constant.EndpointTypeOpenAIAlphaSearch,
	}

	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeNewAPI, "gpt-5"))
	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeSub2API, "gpt-5"))
}

func TestCopyChannelRejectsInvalidLegacyProxySettings(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	settingBytes, err := common.Marshal(dto.ChannelSettings{
		Proxy: "socks5://proxy.example/legacy-path",
	})
	require.NoError(t, err)
	setting := string(settingBytes)
	origin := &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		Name:    "legacy proxy channel",
		Key:     "test-key",
		Models:  "gpt-test",
		Group:   "default",
		Setting: &setting,
	}
	require.NoError(t, db.Create(origin).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", origin.Id)}}
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/copy", nil)

	CopyChannel(ctx)

	assert.Contains(t, recorder.Body.String(), "invalid channel settings")
	var channelCount int64
	require.NoError(t, db.Model(&model.Channel{}).Count(&channelCount).Error)
	assert.Equal(t, int64(1), channelCount)
}

func TestDeleteChannelResetsProxyCacheWhenPreReadFails(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	service.ResetProxyClientCache()
	t.Cleanup(service.ResetProxyClientCache)

	proxyURL := "http://proxy.example:8080"
	beforeDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: "999999"}}
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/api/channel/999999", nil)

	DeleteChannel(ctx)

	assert.Contains(t, recorder.Body.String(), `"success":true`)
	afterDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)
	assert.NotSame(t, beforeDelete, afterDelete)
}

func TestDeleteChannelBatchReportsAndAuditsActualDeletedCount(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	channel := &model.Channel{Name: "existing", Key: "test-key"}
	require.NoError(t, db.Create(channel).Error)

	requestBody, err := common.Marshal(ChannelBatch{Ids: []int{channel.Id, 999999}})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/api/channel/batch", bytes.NewReader(requestBody))
	ctx.Request.Header.Set("Content-Type", "application/json")

	DeleteChannelBatch(ctx)

	var response struct {
		Success bool  `json:"success"`
		Data    int64 `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Equal(t, int64(1), response.Data)

	var auditLog model.AuditLog
	require.NoError(t, db.Order("id desc").First(&auditLog).Error)
	var auditData struct {
		Operation struct {
			Params map[string]any `json:"params"`
		} `json:"op"`
	}
	encodedAudit, err := common.Marshal(auditLog.Other)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(encodedAudit, &auditData))
	assert.Equal(t, float64(1), auditData.Operation.Params["count"])
}

func TestSettleTestQuotaUsesTieredBilling(t *testing.T) {
	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode:   "tiered_expr",
			ExprString:    `param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`,
			ExprHash:      billingexpr.ExprHashString(`param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`),
			GroupRatio:    1,
			EstimatedTier: "stream",
			QuotaPerUnit:  common.QuotaPerUnit,
			ExprVersion:   1,
		},
		BillingRequestInput: &billingexpr.RequestInput{
			Body: []byte(`{"stream":true}`),
		},
	}

	quota, result := settleTestQuota(info, types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 2,
	}, &dto.Usage{
		PromptTokens: 1000,
	})

	require.Equal(t, 1500, quota)
	require.NotNil(t, result)
	require.Equal(t, "stream", result.MatchedTier)
}

func TestBuildTestLogOtherInjectsTieredInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode: "tiered_expr",
			ExprString:  `tier("base", p * 2)`,
		},
		ChannelMeta: &relaycommon.ChannelMeta{},
	}
	priceData := types.PriceData{
		GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1},
	}
	usage := &dto.Usage{
		PromptTokensDetails: dto.InputTokenDetails{
			CachedTokens: 12,
		},
	}

	requestRules := []billingexpr.RequestRuleTrace{{
		Cond:       `param("service_tier") == "fast"`,
		Multiplier: 2,
		Matched:    true,
	}}
	other := buildTestLogOther(ctx, info, priceData, usage, &billingexpr.TieredResult{
		MatchedTier:  "base",
		RequestRules: requestRules,
	})

	fields := other.Snapshot()
	require.Equal(t, "tiered_expr", fields["billing_mode"])
	require.Equal(t, "base", fields["matched_tier"])
	require.Equal(t, requestRules, fields["request_rules"])
	require.NotEmpty(t, fields["expr_b64"])
}

func TestResolveChannelTestUserIDUsesRequestUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("id", 2)

	userID, err := resolveChannelTestUserID(ctx)

	require.NoError(t, err)
	require.Equal(t, 2, userID)
}

func TestSelectChannelsForAutomaticTestPassiveRecoveryOnlyUsesAutoDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModePassiveRecovery)

	require.Len(t, selected, 1)
	require.Equal(t, 2, selected[0].Id)
}

func TestSelectChannelsForAutomaticTestScheduledSkipsManualDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeScheduledAll)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 2, selected[1].Id)
}

func TestSelectChannelsForAutomaticTestAutoBanOnlyUsesEligibleChannels(t *testing.T) {
	autoBanEnabled := 1
	autoBanDisabled := 0
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled, AutoBan: &autoBanEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled, AutoBan: &autoBanDisabled},
		{Id: 3, Status: common.ChannelStatusAutoDisabled, AutoBan: &autoBanEnabled},
		{Id: 4, Status: common.ChannelStatusManuallyDisabled, AutoBan: &autoBanEnabled},
		{Id: 5, Status: common.ChannelStatusEnabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeAutoBanOnly)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 3, selected[1].Id)
}

func TestRunChannelTestWorkersHonorsConfiguredConcurrency(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	progress := make([]int, 0, len(channels)+1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			context.Background(),
			channels,
			2,
			func(_ context.Context, _ *model.Channel) channelTestSummary {
				current := active.Add(1)
				defer active.Add(-1)
				for {
					observed := maxActive.Load()
					if current <= observed || maxActive.CompareAndSwap(observed, current) {
						break
					}
				}
				started <- struct{}{}
				<-release
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	select {
	case <-started:
		t.Fatal("started more channel tests than the configured concurrency")
	default:
	}
	close(release)

	summary := <-summaryResult

	assert.Equal(t, int32(2), maxActive.Load())
	assert.Equal(t, channelTestSummary{Tested: 4, Succeeded: 4}, summary)
	assert.Equal(t, []int{0, 1, 2, 3, 4}, progress)
}

func TestRunChannelTestWorkersStopsAfterCancellation(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	ctx, cancel := context.WithCancel(context.Background())
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	progress := make([]int, 0, 1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			ctx,
			channels,
			2,
			func(ctx context.Context, _ *model.Channel) channelTestSummary {
				started <- struct{}{}
				<-ctx.Done()
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	cancel()

	summary := <-summaryResult

	select {
	case <-started:
		t.Fatal("started another channel test after cancellation")
	default:
	}
	assert.Equal(t, channelTestSummary{Tested: 2, Succeeded: 2}, summary)
	assert.Equal(t, []int{0}, progress)
}

func TestTestAllChannelsRejectsExistingActiveTask(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))

	existing, err := model.CreateSystemTask(model.SystemTaskTypeChannelTest, nil, nil)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/test", nil)

	TestAllChannels(ctx)

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), existing.TaskID)
	require.Contains(t, recorder.Body.String(), "A channel test task is already running or queued")
}

func setupManagedChannel(t *testing.T) (*gorm.DB, *model.Channel) {
	t.Helper()
	db, _ := openTaskDialectDatabase(t, &model.Channel{}, &model.Ability{}, &model.User{}, &model.SystemTask{})
	// The audit writer uses its own fixed table name, separate from the
	// prefixed main-database fixture.
	logDB, _ := newAuditTestDatabase(t, "sqlite", "")
	conn, err := logDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, logDB.AutoMigrate(&model.AuditLog{}))
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	originalDB, originalLog := model.DB, model.LOG_DB
	redis, memory := common.RedisEnabled, common.MemoryCacheEnabled
	model.DB, model.LOG_DB = db, logDB
	common.RedisEnabled, common.MemoryCacheEnabled = false, true
	t.Cleanup(func() {
		model.DB, model.LOG_DB = originalDB, originalLog
		common.RedisEnabled, common.MemoryCacheEnabled = redis, memory
		if memory && originalDB != nil {
			model.InitChannelCache()
		}
	})
	ch := &model.Channel{Name: "managed", Type: constant.ChannelTypeOpenAI, Key: "first\nsecond",
		Status: common.ChannelStatusEnabled, Group: "default", Models: "chat",
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	require.NoError(t, ch.Insert())
	require.NoError(t, model.ReloadChannelCache())
	return db, ch
}

func TestChannelEditPreservesDisabledKey(t *testing.T) {
	db, ch := setupManagedChannel(t)
	disabled := false
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:disable_before_edit", func(tx *gorm.DB) {
		if disabled || !strings.HasSuffix(tx.Statement.Table, "channels") {
			return
		}
		disabled = true
		require.True(t, model.UpdateChannelStatus(ch.Id, "first", common.ChannelStatusAutoDisabled, "failed"))
	}))
	for _, tc := range []struct {
		fields       string
		index, count int
		mode         constant.MultiKeyMode
	}{
		{`"weight":42,"priority":7`, 0, 2, constant.MultiKeyModePolling},
		{`"multi_key_mode":"random","key_mode":"append","key":"third"`, 0, 3, constant.MultiKeyModeRandom},
		{`"key":"second\nfirst"`, 1, 2, constant.MultiKeyModeRandom},
	} {
		response, raw := callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,%s}`, ch.Id, tc.fields))
		require.True(t, response.Success, raw)
		require.True(t, disabled)
		stored, err := model.GetChannelById(ch.Id, true)
		require.NoError(t, err)
		assert.Equal(t, 42, stored.GetWeight())
		assert.Equal(t, int64(7), stored.GetPriority())
		assert.Equal(t, tc.mode, stored.ChannelInfo.MultiKeyMode)
		assert.Equal(t, tc.count, stored.ChannelInfo.MultiKeySize)
		assert.Equal(t, map[int]int{tc.index: common.ChannelStatusAutoDisabled}, stored.ChannelInfo.MultiKeyStatusList)
		assert.Equal(t, "failed", stored.ChannelInfo.MultiKeyDisabledReason[tc.index])
		key, _, keyErr := stored.GetNextEnabledKey()
		require.Nil(t, keyErr)
		assert.NotEqual(t, "first", key)
	}

	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:reject_new_routes", func(tx *gorm.DB) {
		if strings.HasSuffix(tx.Statement.Table, "abilities") {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}))
	response, raw := callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,"key":"new","weight":5}`, ch.Id))
	require.False(t, response.Success, raw)
	stored, err := model.GetChannelById(ch.Id, true)
	require.NoError(t, err)
	assert.Equal(t, 42, stored.GetWeight())
	assert.Equal(t, "second\nfirst", stored.Key)
	assert.Equal(t, common.ChannelStatusAutoDisabled, stored.ChannelInfo.MultiKeyStatusList[1])

	require.NoError(t, db.Callback().Create().Remove("test:reject_new_routes"))
	response, raw = callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,"weight":0,"priority":0}`, ch.Id))
	require.True(t, response.Success, raw)
	stored, err = model.GetChannelById(ch.Id, true)
	require.NoError(t, err)
	require.NotNil(t, stored.Priority)
	require.NotNil(t, stored.Weight)
	assert.Zero(t, stored.GetPriority())
	assert.Zero(t, stored.GetWeight())

	// Removing the last usable key suspends routing. A replacement can
	// recover exhaustion, but must respect a separate manual disable.
	response, raw = callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,"key":"first"}`, ch.Id))
	require.True(t, response.Success, raw)
	stored, err = model.GetChannelById(ch.Id, true)
	require.NoError(t, err)
	assert.Equal(t, model.ChannelStatusReasonAllKeysDisabled, stored.GetOtherInfo()["status_reason"])
	assert.False(t, model.IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	response, raw = callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,"key_mode":"append","key":"usable"}`, ch.Id))
	require.True(t, response.Success, raw)
	assert.True(t, model.IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	require.True(t, model.UpdateChannelStatus(ch.Id, "", common.ChannelStatusManuallyDisabled, "manual operation"))

	// A combined route and key change must not expose the new credential
	// through the old endpoint, even while a cache reload is failing.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:reload_failure", func(tx *gorm.DB) {
		if _, reloading := tx.Statement.Dest.(*[]*model.Channel); reloading {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}))
	response, raw = callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,"base_url":"https://updated.example","key":"replaced"}`, ch.Id))
	require.True(t, response.Success, raw)
	if cached, err := model.CacheGetChannel(ch.Id); err == nil {
		assert.Equal(t, "https://updated.example", cached.GetBaseURL())
		assert.Equal(t, "replaced", cached.Key)
	}
	require.NoError(t, db.Callback().Query().Remove("test:reload_failure"))
	require.NoError(t, model.ReloadChannelCache())
	cached, err := model.ChannelForRelay(ch.Id)
	require.NoError(t, err)
	assert.Equal(t, "https://updated.example", cached.GetBaseURL())
	assert.Equal(t, "replaced", cached.Key)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, cached.Status)
	assert.False(t, model.IsChannelEnabledForGroupModel("default", "chat", ch.Id))
}

func TestChannelStatusReportsRollback(t *testing.T) {
	db, ch := setupManagedChannel(t)
	reject := true
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:status_failure", func(tx *gorm.DB) {
		if reject && strings.HasSuffix(tx.Statement.Table, "abilities") {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}))
	for _, tc := range []struct {
		code    int
		changed bool
	}{
		{http.StatusServiceUnavailable, false},
		{http.StatusOK, true},
		{http.StatusOK, false},
	} {
		if tc.code == http.StatusOK && !tc.changed {
			// The database already has the intended status, but this node
			// may have missed a previous cache notification.
			model.CacheUpdateChannel(ch)
		}
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("id", 1)
		c.Set("role", common.RoleRootUser)
		c.Params = gin.Params{idParam(ch.Id)}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/1/status", strings.NewReader(`{"status":2}`))
		UpdateChannelStatus(c)
		require.Equal(t, tc.code, recorder.Code)
		var response struct {
			Success bool `json:"success"`
			Changed bool `json:"data"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		assert.Equal(t, !reject, response.Success)
		assert.Equal(t, tc.changed, response.Changed)
		assert.NotContains(t, recorder.Body.String(), gorm.ErrInvalidTransaction.Error())
		var event model.AuditLog
		require.NoError(t, model.LOG_DB.Last(&event).Error)
		assert.Equal(t, "channel.status_update", event.Action)
		assert.Equal(t, tc.code, event.Status)
		assert.Equal(t, !reject, event.Success)
		stored, err := model.GetChannelById(ch.Id, true)
		require.NoError(t, err)
		assert.Equal(t, reject, stored.Status == common.ChannelStatusEnabled)
		cached, err := model.CacheGetChannel(ch.Id)
		require.NoError(t, err)
		assert.Equal(t, stored.Status, cached.Status)
		assert.Equal(t, reject, model.IsChannelEnabledForGroupModel("default", "chat", ch.Id))
		reject = false
	}
}

func TestChannelTagEditReportsRollbackAndRefreshesCacheOnRetry(t *testing.T) {
	db, ch := setupManagedChannel(t)
	tag, weight := "bulk", uint(100)
	require.NoError(t, model.BatchSetChannelTag([]int{ch.Id}, &tag))
	require.NoError(t, model.EditChannelByTag(tag, nil, nil, nil, nil, nil, &weight, nil, nil))
	require.NoError(t, model.ReloadChannelCache())

	reject := true
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:tag_failure", func(tx *gorm.DB) {
		if reject && strings.HasSuffix(tx.Statement.Table, "abilities") {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}))
	for _, want := range []struct {
		code, weight int
		success      bool
	}{
		{http.StatusServiceUnavailable, 100, false},
		{http.StatusOK, 0, true},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("id", 1)
		c.Set("role", common.RoleRootUser)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/channel/tag", strings.NewReader(`{"tag":"bulk","weight":0}`))
		EditTagChannels(c)
		require.Equal(t, want.code, rec.Code)
		var response struct {
			Success bool `json:"success"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &response))
		assert.Equal(t, want.success, response.Success)
		assert.NotContains(t, rec.Body.String(), gorm.ErrInvalidTransaction.Error())
		cached, err := model.CacheGetChannel(ch.Id)
		require.NoError(t, err)
		assert.Equal(t, want.weight, cached.GetWeight())
		var event model.AuditLog
		require.NoError(t, model.LOG_DB.Last(&event).Error)
		assert.Equal(t, "channel.tag_edit", event.Action)
		assert.Equal(t, want.success, event.Success)
		assert.Equal(t, want.code, event.Status)
		reject = false
	}
}

func TestChannelManualRoutingLimits(t *testing.T) {
	db, ch := setupManagedChannel(t)
	require.NoError(t, model.BatchSetChannelTag([]int{ch.Id}, new("bulk")))
	for _, tc := range []struct{ field, value string }{
		{"priority", "-1000"}, {"priority", "1000000"}, {"priority", "2.5"},
		{"weight", "-1"}, {"weight", "1000000"}, {"weight", "0.5"}, {"weight", "18446744073709551616"},
	} {
		for _, route := range []string{"create", "edit", "tag"} {
			field := fmt.Sprintf(`"%s":%s`, tc.field, tc.value)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Set("id", 1)
			c.Set("role", common.RoleRootUser)
			switch route {
			case "create":
				c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/", strings.NewReader(`{"mode":"batch","channel":{"type":1,"name":"bad","key":"first\nsecond","models":"chat","group":"default",`+field+`}}`))
				AddChannel(c)
			case "edit":
				c.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(fmt.Sprintf(`{"id":%d,"name":"bad",%s}`, ch.Id, field)))
				UpdateChannel(c)
			case "tag":
				c.Request = httptest.NewRequest(http.MethodPut, "/api/channel/tag", strings.NewReader(`{"tag":"bulk","new_tag":"bad",`+field+`}`))
				EditTagChannels(c)
			}
			var result struct {
				Success bool
				Message string
			}
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
			assert.False(t, result.Success, route+" "+field)
			assert.Contains(t, strings.ToLower(result.Message), tc.field+" must be an integer", route+" "+field)
		}
	}
	var rows []model.Channel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, ch.Name, rows[0].Name)
	assert.Equal(t, "bulk", rows[0].GetTag())
}

func TestChannelManualRoutingLegacyEdits(t *testing.T) {
	db, ch := setupManagedChannel(t)
	require.NoError(t, db.Model(ch).Updates(map[string]any{"priority": 1000009, "weight": 1000001, "tag": "legacy"}).Error)
	for _, tc := range []struct {
		handler            gin.HandlerFunc
		method, path, body string
		ok                 bool
		priority           int64
		weight             uint
	}{
		{UpdateChannel, http.MethodPut, "/", `{"id":%d,"name":"renamed","priority":1000009,"weight":1000001}`, true, 1000009, 1000001},
		{UpdateChannel, http.MethodPut, "/", `{"id":%d,"priority":null,"weight":null}`, true, 1000009, 1000001},
		{EditTagChannels, http.MethodPut, "/tag", `{"tag":"legacy","new_tag":"retained","priority":1000009,"weight":1000001}`, true, 1000009, 1000001},
		{CopyChannel, http.MethodPost, "/copy", "", false, 1000009, 1000001},
		{UpdateChannel, http.MethodPut, "/", `{"id":%d,"priority":-999,"weight":0}`, true, -999, 0},
		{EditTagChannels, http.MethodPut, "/tag", `{"tag":"retained","priority":999999,"weight":999999}`, true, 999999, 999999},
	} {
		body := tc.body
		if strings.Contains(body, "%d") {
			body = fmt.Sprintf(body, ch.Id)
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("id", 1)
		c.Set("role", common.RoleRootUser)
		c.Params = gin.Params{idParam(ch.Id)}
		c.Request = httptest.NewRequest(tc.method, "/api/channel"+tc.path, strings.NewReader(body))
		tc.handler(c)
		var response struct {
			Success bool
			Message string
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &response))
		require.Equal(t, tc.ok, response.Success, response.Message)
		if !tc.ok {
			assert.Equal(t, model.PriorityRangeMessage, response.Message)
		}
		var channels []model.Channel
		require.NoError(t, db.Find(&channels).Error)
		require.Len(t, channels, 1)
		assert.Equal(t, "renamed", channels[0].Name)
		assert.Equal(t, ch.Key, channels[0].Key)
		assert.Equal(t, new(tc.priority), channels[0].Priority)
		assert.Equal(t, new(tc.weight), channels[0].Weight)
		var ability model.Ability
		require.NoError(t, db.First(&ability, "channel_id = ?", ch.Id).Error)
		assert.Equal(t, new(tc.priority), ability.Priority)
		assert.EqualValues(t, tc.weight, ability.Weight)
	}
}

func TestChannelManualUndoUsesAuthenticatedActor(t *testing.T) {
	_, ch := setupManagedChannel(t)
	peer := model.Channel{Name: "peer", Key: "test", Type: ch.Type, Models: ch.Models, Group: ch.Group, Status: ch.Status, Priority: new(int64(999999))}
	require.NoError(t, peer.Insert())
	order, err := model.GetChannelPriorityOrder()
	require.NoError(t, err)
	post := func(actor int, body gin.H, success bool) model.ChannelPriorityOrder {
		raw, err := common.Marshal(body)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("id", actor)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/priority/reorder", strings.NewReader(string(raw)))
		ReorderChannelPriority(c)
		require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		var response struct {
			Success bool
			Data    model.ChannelPriorityOrder
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &response))
		require.Equal(t, success, response.Success)
		return response.Data
	}
	applied := post(7, gin.H{"revision": order.Revision, "id": ch.Id, "target_id": peer.Id, "position": "before"}, true)
	require.NotEmpty(t, applied.UndoToken)
	require.Len(t, applied.Changes, 1)
	change := applied.Changes[0]
	undo := gin.H{"revision": applied.Revision, "undo_token": applied.UndoToken, "ActorID": 7, "actor_id": 7, "restore": []model.ChannelPriorityChange{{ID: ch.Id, Previous: change.Priority, Priority: change.Previous}}}
	post(8, undo, false)
	restored := post(7, undo, true)
	assert.Equal(t, order.Items, restored.Items)
	assert.Empty(t, restored.UndoToken)
	post(7, undo, false)
}

func TestGetTagModelsHidesDriverErrors(t *testing.T) {
	db, ch := setupManagedChannel(t)
	tag := "tagged"
	require.NoError(t, db.Model(ch).Update("tag", tag).Error)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("tag_models_driver_error", func(tx *gorm.DB) {
		if strings.HasSuffix(tx.Statement.Table, "channels") {
			tx.AddError(errors.New("private driver: dial tcp secret-db-host:5432"))
		}
	}))
	t.Cleanup(func() {
		require.NoError(t, db.Callback().Query().Remove("tag_models_driver_error"))
	})
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/channel/tag/models?tag="+tag, nil)
	GetTagModels(ctx)
	body := recorder.Body.String()
	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.Contains(t, body, "Failed to fetch channels with this tag. Please try again later")
	assert.NotContains(t, body, "secret-db-host")
	assert.NotContains(t, body, "dial tcp")
	assert.NotContains(t, body, "private driver")
}

func TestUpdateChannelClearsOtherAndReportsFieldConflicts(t *testing.T) {
	db, ch := setupManagedChannel(t)
	require.NoError(t, db.Model(ch).Updates(map[string]any{
		"other":    "east",
		"base_url": "https://saved.example",
		"settings": `{"skip_balance_sync":true}`,
	}).Error)

	put := func(t *testing.T, body string) (int, string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", 1)
		ctx.Set("role", common.RoleRootUser)
		ctx.Set("session_id", "browser-session")
		ctx.Set("auth_version", int64(1))
		ctx.Set("session_version", int64(1))
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		UpdateChannel(ctx)
		return recorder.Code, recorder.Body.String()
	}
	stored := func(t *testing.T) *model.Channel {
		t.Helper()
		row, err := model.GetChannelById(ch.Id, true)
		require.NoError(t, err)
		return row
	}

	status, raw := put(t, fmt.Sprintf(`{"id":%d,"name":"renamed","models":"next","expected":{"models":"chat"}}`, ch.Id))
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, "next", stored(t).Models)
	assert.Equal(t, "renamed", stored(t).Name)
	assert.Equal(t, "east", stored(t).Other)

	status, raw = put(t, fmt.Sprintf(`{"id":%d,"name":"stolen","models":"stolen","base_url":"https://stolen.example","expected":{"models":"chat","base_url":"https://saved.example"}}`, ch.Id))
	assert.Equal(t, http.StatusConflict, status, raw)
	assert.Contains(t, raw, `"code":"version_conflict"`)
	assert.Contains(t, raw, "This channel changed while you were editing. Refresh and try again.")
	assert.Contains(t, raw, `"models"`)
	assert.NotContains(t, raw, `"base_url"`)
	row := stored(t)
	assert.Equal(t, "next", row.Models)
	assert.Equal(t, "renamed", row.Name)
	assert.Equal(t, "https://saved.example", row.GetBaseURL())

	status, raw = put(t, fmt.Sprintf(`{"id":%d,"name":"only-name"}`, ch.Id))
	require.Equal(t, http.StatusOK, status, raw)
	row = stored(t)
	assert.Equal(t, "only-name", row.Name)
	assert.Equal(t, "next", row.Models)
	assert.Equal(t, "east", row.Other)

	status, raw = put(t, fmt.Sprintf(`{"id":%d,"other":""}`, ch.Id))
	require.Equal(t, http.StatusOK, status, raw)
	assert.Empty(t, stored(t).Other)

	status, raw = put(t, fmt.Sprintf(`{"id":%d,"name":"kept-other"}`, ch.Id))
	require.Equal(t, http.StatusOK, status, raw)
	assert.Empty(t, stored(t).Other)

	status, raw = put(t, fmt.Sprintf(`{"id":%d,"other":"west"}`, ch.Id))
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, "west", stored(t).Other)

	status, raw = put(t, fmt.Sprintf(`{"id":%d,"models":"direct"}`, ch.Id))
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, "direct", stored(t).Models)
}

func TestUpdateChannelRejectsEmptyNewAPIBaseURLWhenTypeOmitted(t *testing.T) {
	setupManagedChannel(t)
	baseURL := "https://new-api.example"
	ch := &model.Channel{
		Name:    "gateway",
		Type:    constant.ChannelTypeNewAPI,
		Key:     "sk-test",
		Status:  common.ChannelStatusEnabled,
		Group:   "default",
		Models:  "chat",
		BaseURL: &baseURL,
	}
	require.NoError(t, ch.Insert())

	response, raw := callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/", fmt.Sprintf(`{"id":%d,"base_url":""}`, ch.Id))
	require.False(t, response.Success, raw)
	assert.Contains(t, response.Message, "New API channel base URL cannot be empty")

	stored, err := model.GetChannelById(ch.Id, true)
	require.NoError(t, err)
	assert.Equal(t, constant.ChannelTypeNewAPI, stored.Type)
	assert.Equal(t, baseURL, stored.GetBaseURL())
}

func TestChannelTestAutoDetectsSeedreamAndEmbedRequestTypes(t *testing.T) {
	// Verify endpoint resolution drives buildTestRequest cleanly for VolcEngine seedream and short embed models.
	volc := &model.Channel{Type: constant.ChannelTypeVolcEngine}
	reqImg := buildTestRequest("doubao-seedream-5.5", string(constant.EndpointTypeImageGeneration), volc, false)
	assert.IsType(t, &dto.ImageRequest{}, reqImg)

	openaiCh := &model.Channel{Type: constant.ChannelTypeOpenAI}
	reqEmb := buildTestRequest("nomic-embed-text", string(constant.EndpointTypeEmbeddings), openaiCh, false)
	assert.IsType(t, &dto.EmbeddingRequest{}, reqEmb)

	// Provider-plugin endpoint detection must check declared non-chat routes for testModel before
	// falling back to model_mapping (e.g. claude-sonnet-4-6 -> ep-prod-01), while still resolving
	// unrouted aliases (lf/qwen-tts -> qwen3-tts-flash) via model_mapping.
	meta := pluginruntime.Meta{
		Relay: []dto.AdvancedCustomRoute{
			{IncomingPath: "/v1/messages", UpstreamPath: "/messages", Models: []string{"claude-sonnet-4-6"}},
			{IncomingPath: "/v1/images/generations", UpstreamPath: "/images", Models: []string{"qwen-image-max"}},
		},
	}
	ep, ok := providerTestEndpoint(meta, nil, "/v1/chat/completions", "claude-sonnet-4-6")
	require.True(t, ok)
	assert.Equal(t, constant.EndpointTypeAnthropic, ep)

	_, ok = providerTestEndpoint(meta, nil, "/v1/chat/completions", "lf/qwen-image-max")
	assert.False(t, ok)
	mapped := model.FollowChannelModelMapping(`{"lf/qwen-image-max":"qwen-image-max"}`, "lf/qwen-image-max")
	ep, ok = providerTestEndpoint(meta, nil, "/v1/chat/completions", mapped)
	require.True(t, ok)
	assert.Equal(t, constant.EndpointTypeImageGeneration, ep)
}
