package relay

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupRelayChannelDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB := model.DB
	previousType := common.MainDatabaseType()
	previousCache := common.MemoryCacheEnabled
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.VolcAssetCredential{}))
	model.DB = database
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled = previousCache
		require.NoError(t, sqlDB.Close())
	})
	return database
}

func TestRealtimeFetchAppliesChannelHeaderOverrides(t *testing.T) {
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Task{}))
	service.InitHttpClient()
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(r.Context())
		_, _ = w.Write([]byte(`{"name":"operations/task-1","done":false}`))
	}))
	t.Cleanup(server.Close)
	headerOverride := `{"X-API-Key":"{api_key}"}`
	channel := &model.Channel{
		Name: "realtime-header-override", Type: constant.ChannelTypeGemini,
		Key: "channel-key\nsaved-key", BaseURL: &server.URL, HeaderOverride: &headerOverride,
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2},
	}
	require.NoError(t, database.Create(channel).Error)
	task := &model.Task{
		TaskID: "public-task", ChannelId: channel.Id,
		Status: model.TaskStatusInProgress, Progress: "50%",
		PrivateData: model.TaskPrivateData{
			Key: "saved-key", UpstreamTaskID: base64.RawURLEncoding.EncodeToString([]byte("operations/task-1")),
		},
	}

	require.NoError(t, database.Create(task).Error)
	tryRealtimeFetch(task, true)

	require.Len(t, requests, 1)
	request := <-requests
	assert.Equal(t, "/v1beta/operations/task-1", request.URL.Path)
	assert.Equal(t, "saved-key", request.Header.Get("X-API-Key"))
	assert.Equal(t, "saved-key", request.Header.Get("X-Goog-Api-Key"))
	duplicate := *task
	duplicate.ID, duplicate.UserId, duplicate.TaskID = 0, 42, "another-task"
	require.NoError(t, database.Create(&duplicate).Error)
	tryRealtimeFetch(task, true)
	require.Empty(t, requests, "ambiguous operations cannot be queried using the synchronous path")
	require.NoError(t, database.Delete(&duplicate).Error)
	task.PrivateData.PollRetry = nil
	task.Status = model.TaskStatusFailure
	assert.Contains(t, string(tryRealtimeFetch(task, false)), `"status":"failed"`)
	require.Empty(t, requests, "an already refunded task cannot deliver a late upstream result")
	task.Status = model.TaskStatusSuccess
	task.PrivateData.ResultURL = "https://cdn.example.com/confirmed"
	assert.Contains(t, string(tryRealtimeFetch(task, false)), task.PrivateData.ResultURL)
	require.Empty(t, requests)
	task.Status = model.TaskStatusInProgress
	require.NoError(t, database.Model(channel).Update("key", "channel-key").Error)
	tryRealtimeFetch(task, true)
	assert.Empty(t, requests, "the removed key must never be used")
}

func TestVideoPluginPollingUsesSubmittedKeyAndVendorUsage(t *testing.T) {
	previousLogDB, previousFactory := model.LOG_DB, service.GetTaskAdaptorFunc
	oldRedis, oldBatch := common.RedisEnabled, common.BatchUpdateEnabled
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	t.Cleanup(func() {
		model.LOG_DB, service.GetTaskAdaptorFunc = previousLogDB, previousFactory
		common.RedisEnabled, common.BatchUpdateEnabled = oldRedis, oldBatch
	})
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor {
		return GetTaskAdaptor(platform)
	}
	service.InitHttpClient()
	for _, tc := range []struct {
		name, status string
		channelType  int
	}{
		{"vendor", "succeeded", constant.ChannelTypeTaskPlugin},
		{"vendor uppercase", "SUCCESS", constant.ChannelTypeTaskPlugin},
		{"gateway", "succeeded", constant.ChannelTypeNewAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRelayChannelDB(t)
			model.LOG_DB = db
			require.NoError(t, db.AutoMigrate(&model.Task{}, &model.Log{}, &model.User{}))
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, "Bearer preferred", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				body := `{"code":"success","data":{"status":"` + tc.status + `","url":"https://example.test/result.mp4","extra_data":{"input_video_duration":0,"output_video_duration":5,"SR":720}}}`
				if tc.channelType == constant.ChannelTypeNewAPI {
					body = `{"code":"success","data":{"id":42,"platform":"qihu360-media","task_id":"job","status":"SUCCESS","result_url":"https://example.test/gateway.mp4","data":` + body + `}}`
				}
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(server.Close)
			channel := model.Channel{Name: "video", Type: tc.channelType, BaseURL: &server.URL,
				Key: "fallback\npreferred", Status: common.ChannelStatusEnabled, UsedQuota: 600,
				ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
			channel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: "qihu360-media"})
			require.NoError(t, db.Create(&channel).Error)
			user := model.User{Username: "video-owner", Quota: 400, UsedQuota: 600}
			require.NoError(t, db.Create(&user).Error)
			task := model.InitTask("qihu360-media", &relaycommon.RelayInfo{
				UserId: user.Id, OriginModelName: "wan3.0-video",
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: channel.Type, ChannelId: channel.Id, ApiKey: "preferred"},
			})
			task.Quota = 600
			task.PrivateData.UpstreamTaskID = "job"
			const expression = `u("resolution") == "720P" ? tier("720P",u("seconds")*0.1) : tier("1080P",u("seconds")*0.2)`
			task.PrivateData.BillingContext = &model.TaskBillingContext{TieredSnapshot: &billingexpr.BillingSnapshot{
				ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), ExprVersion: 1, QuotaPerUnit: 100, GroupRatio: 1,
				TaskUsageBilling: true, UsageFacts: map[string]any{"seconds": 30.0, "resolution": "1080P"},
			}}
			require.NoError(t, task.Insert())
			var loaded model.Task
			require.NoError(t, db.First(&loaded, task.ID).Error)
			expectedURL := "https://example.test/result.mp4"
			if tc.channelType == constant.ChannelTypeTaskPlugin {
				private, err := loaded.PrivateData.Value()
				require.NoError(t, err)
				assert.NotContains(t, private, "preferred")
			} else {
				expectedURL = "https://example.test/gateway.mp4"
			}
			require.NoError(t, service.UpdateVideoTasks(t.Context(), loaded.Platform, map[int][]string{channel.Id: {"job"}}, map[string]*model.Task{"job": &loaded}))
			var stored model.Task
			require.NoError(t, db.First(&stored, task.ID).Error)
			assert.Equal(t, int32(1), requests.Load())
			assert.EqualValues(t, model.TaskStatusSuccess, stored.Status)
			assert.Equal(t, expectedURL, stored.GetResultURL())
			assert.Equal(t, 50, stored.Quota)
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 950, user.Quota)
		})
	}
}

func TestRealtimeVideoSuccessUsesFirstObservation(t *testing.T) {
	db := setupRelayChannelDB(t)
	require.NoError(t, db.AutoMigrate(&model.Task{}, &model.User{}, &model.Log{}))
	oldLogs, oldRedis := model.LOG_DB, common.RedisEnabled
	model.LOG_DB, common.RedisEnabled = db, false
	t.Cleanup(func() { model.LOG_DB, common.RedisEnabled = oldLogs, oldRedis })
	service.InitHttpClient()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"name":"operations/test","done":true,"response":{"generateVideoResponse":{"generatedSamples":[{"video":{"uri":"https://example.test/video.mp4"}}]}}}`))
	}))
	t.Cleanup(server.Close)
	ch := model.Channel{Name: "realtime", Type: constant.ChannelTypeGemini, Key: "key", BaseURL: &server.URL}
	require.NoError(t, db.Create(&ch).Error)
	user := model.User{Username: "realtime-owner", Quota: 400, UsedQuota: 600}
	require.NoError(t, db.Create(&user).Error)
	task := model.InitTask("google", &relaycommon.RelayInfo{UserId: user.Id,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: ch.Type, ChannelId: ch.Id, ApiKey: ch.Key}})
	task.Quota = 600
	task.Status = model.TaskStatusInProgress
	task.PrivateData.UpstreamTaskID = base64.RawURLEncoding.EncodeToString([]byte("operations/test"))
	require.NoError(t, task.Insert())
	for range 2 {
		var stored model.Task
		require.NoError(t, db.First(&stored, task.ID).Error)
		var response dto.TaskResponse[struct {
			Status string `json:"status"`
		}]
		require.NoError(t, common.Unmarshal(tryRealtimeFetch(&stored, false), &response))
		assert.Equal(t, "succeeded", response.Data.Status)
		assert.Equal(t, 600, stored.Quota)
	}
	assert.Equal(t, int32(1), requests.Load())
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 400, user.Quota)
}

func TestRealtimeVideoOnlyPresentsCommittedResult(t *testing.T) {
	service.InitHttpClient()
	for _, scenario := range []string{"late conflict", "write failed", "lost progress update"} {
		t.Run(scenario, func(t *testing.T) {
			db := setupRelayChannelDB(t)
			require.NoError(t, db.AutoMigrate(&model.Task{}))
			upstream := base64.RawURLEncoding.EncodeToString([]byte("operations/test"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch scenario {
				case "late conflict":
					peer := model.Task{TaskID: "other", UserId: 2, ChannelId: 71, Platform: "google", Status: model.TaskStatusInProgress,
						PrivateData: model.TaskPrivateData{UpstreamTaskID: upstream, Key: "key"}}
					assert.NoError(t, peer.Insert())
				case "lost progress update":
					assert.NoError(t, db.Model(&model.Task{}).Where("task_id = ?", "public").Update("status", model.TaskStatusFailure).Error)
					_, _ = w.Write([]byte(`{"name":"operations/test","done":false}`))
					return
				}
				_, _ = w.Write([]byte(`{"name":"operations/test","done":true,"response":{"generateVideoResponse":{"generatedSamples":[{"video":{"uri":"https://example.test/private.mp4"}}]}}}`))
			}))
			t.Cleanup(server.Close)
			ch := model.Channel{Id: 71, Type: constant.ChannelTypeGemini, Key: "key", BaseURL: &server.URL}
			require.NoError(t, db.Create(&ch).Error)
			task := model.Task{TaskID: "public", UserId: 1, ChannelId: ch.Id, Platform: "google", Status: model.TaskStatusInProgress,
				PrivateData: model.TaskPrivateData{UpstreamTaskID: upstream, Key: ch.Key}}
			require.NoError(t, task.Insert())
			if scenario == "write failed" {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:deny_task_write", func(tx *gorm.DB) {
					tx.AddError(gorm.ErrInvalidTransaction)
				}))
			}
			var response dto.TaskResponse[map[string]any]
			require.NoError(t, common.Unmarshal(tryRealtimeFetch(&task, false), &response))
			expected := "processing"
			if scenario == "lost progress update" {
				expected = "failed"
			}
			assert.Equal(t, expected, response.Data["status"])
			assert.Empty(t, response.Data["url"])
			assert.Empty(t, task.GetResultURL())
			assert.Empty(t, task.Data)
			assert.Equal(t, scenario == "late conflict", task.PollingQuarantined())
		})
	}
}

func TestRealtimeVideoTerminalResponseContract(t *testing.T) {
	db := setupRelayChannelDB(t)
	require.NoError(t, db.AutoMigrate(&model.Task{}))
	for platform, kind := range map[constant.TaskPlatform]int{
		constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeGemini)):   constant.ChannelTypeGemini,
		constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeVertexAi)): constant.ChannelTypeVertexAi,
		"google": constant.ChannelTypeGemini, "vertex-ai": constant.ChannelTypeVertexAi,
	} {
		channel := model.Channel{Name: "video", Type: kind, Status: common.ChannelStatusEnabled}
		require.NoError(t, db.Create(&channel).Error)
		task := model.Task{Platform: platform, TaskID: "v" + string(platform), ChannelId: channel.Id, UserId: 8,
			Status: model.TaskStatusSuccess, PrivateData: model.TaskPrivateData{ResultURL: "https://example.test/v.mp4", FinalBilling: &model.TaskFinalBilling{State: "settled"}}}
		require.NoError(t, db.Create(&task).Error)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set("id", task.UserId)
		c.Set("task_id", task.TaskID)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/video/generations/"+task.TaskID, nil)
		for _, want := range []string{"succeeded", "failed", "processing"} {
			url := task.PrivateData.ResultURL
			if want == "failed" {
				task.Status, task.FailReason, task.PrivateData.ResultURL, url = model.TaskStatusFailure, "render failed", "", ""
				task.PrivateData.FinalBilling = nil
				require.NoError(t, db.Save(&task).Error)
			}
			if want == "processing" {
				require.NoError(t, db.Delete(&channel).Error)
				task.Status = model.TaskStatusInProgress
				require.NoError(t, db.Save(&task).Error)
			}
			for attempt := range 2 {
				if attempt == 1 && want == "succeeded" {
					require.NoError(t, db.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
				}
				body, taskErr := videoFetchByIDRespBodyBuilder(c)
				require.Nil(t, taskErr)
				var response struct {
					Data map[string]any `json:"data"`
				}
				require.NoError(t, common.Unmarshal(body, &response))
				assert.Equal(t, want, response.Data["status"])
				assert.Equal(t, url, response.Data["url"])
				assert.Equal(t, "mp4", response.Data["format"])
				assert.NotContains(t, response.Data, "result_url")
			}
		}
	}
}

func TestRealtimeFetchRefundsTaskItFindsFailed(t *testing.T) {
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Task{}, &model.User{}, &model.Log{}))
	previousLogDB := model.LOG_DB
	previousFactory := service.GetTaskAdaptorFunc
	previousRedis := common.RedisEnabled
	model.LOG_DB = database
	common.RedisEnabled = false
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor {
		if adaptor := GetTaskAdaptor(platform); adaptor != nil {
			return adaptor
		}
		return nil
	}
	t.Cleanup(func() {
		model.LOG_DB = previousLogDB
		service.GetTaskAdaptorFunc = previousFactory
		common.RedisEnabled = previousRedis
	})
	service.InitHttpClient()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"name":"operations/task-1","done":true,"error":{"code":3,"message":"blocked by safety"}}`))
	}))
	t.Cleanup(server.Close)
	channel := &model.Channel{Name: "realtime-refund", Type: constant.ChannelTypeGemini, Key: "channel-key", BaseURL: &server.URL}
	require.NoError(t, database.Create(channel).Error)
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "realtime-owner", Quota: 100}).Error)
	task := &model.Task{
		TaskID: "public-task", Platform: constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeGemini)),
		UserId: 7, ChannelId: channel.Id, Quota: 1000,
		Status: model.TaskStatusInProgress, Progress: "50%",
		PrivateData: model.TaskPrivateData{
			Key: "channel-key", UpstreamTaskID: base64.RawURLEncoding.EncodeToString([]byte("operations/task-1")),
		},
	}
	require.NoError(t, database.Create(task).Error)

	tryRealtimeFetch(task, true)

	var stored model.Task
	require.NoError(t, database.First(&stored, task.ID).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), stored.Status)
	assert.Equal(t, "blocked by safety", stored.FailReason)
	assert.Zero(t, stored.Quota, "the failed task is refunded")
	var user model.User
	require.NoError(t, database.First(&user, 7).Error)
	assert.Equal(t, 1100, user.Quota)
}

func TestApplyChannelPinPreservesOriginTasksAndRetryMode(t *testing.T) {
	database := setupRelayChannelDB(t)
	channel := &model.Channel{Name: "origin-channel", Key: "sk-test", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeDoubaoVideo}
	require.NoError(t, database.Create(channel).Error)
	originTask := &model.Task{
		TaskID: "task-lock", ChannelId: channel.Id, Action: "text_to_video", Status: model.TaskStatusSuccess,
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "upstream-task-lock"},
		Data:        []byte(`{"id":"upstream-task-lock"}`),
	}

	for _, tc := range []struct {
		name     string
		tokenPin bool
		apply    func(*gin.Context, *relaycommon.RelayInfo) *dto.TaskError
	}{
		{name: "origin affinity", apply: ApplyOriginTaskAffinity},
		{name: "same channel retry", apply: ApplyChannelPin},
		{name: "token pin suppresses channel lock", tokenPin: true, apply: ApplyChannelPin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			common.SetContextKey(c, constant.ContextKeyOriginTasks, []*model.Task{originTask})
			constraints := service.GetChannelConstraints(c)
			constraints.AddPin(dto.ChannelPin{ChannelId: channel.Id, Source: dto.PinSourceOriginTask, Rank: dto.PinRankOriginTask, RetryMode: dto.PinRetrySameChannel})
			if tc.tokenPin {
				constraints.AddPin(dto.ChannelPin{ChannelId: channel.Id, Source: dto.PinSourceToken, Rank: dto.PinRankToken, RetryMode: dto.PinRetrySingleAttempt})
			}
			info := &relaycommon.RelayInfo{TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
			require.Nil(t, tc.apply(c, info))
			if tc.tokenPin {
				assert.Nil(t, info.LockedChannel)
			} else {
				locked, ok := info.LockedChannel.(*model.Channel)
				require.True(t, ok)
				require.NotNil(t, locked)
				assert.Equal(t, channel.Id, locked.Id)
			}
			require.Len(t, info.OriginTasks, 1)
			assert.Equal(t, "task-lock", info.OriginTasks[0].TaskID)
			assert.Equal(t, "upstream-task-lock", info.OriginTasks[0].UpstreamTaskID)
			assert.Equal(t, "text_to_video", info.OriginTasks[0].Action)
			assert.Equal(t, string(model.TaskStatusSuccess), info.OriginTasks[0].Status)
			assert.Equal(t, []byte(originTask.Data), info.OriginTasks[0].Data)
		})
	}
}

func TestTaskModel2DtoNormalizesLegacyAction(t *testing.T) {
	task := &model.Task{Action: "firstTailGenerate"}

	dtoTask := TaskModel2Dto(task)

	assert.Equal(t, constant.TaskActionFirstTailToVideo, dtoTask.Action)
	assert.Equal(t, "firstTailGenerate", task.Action)
}

const mappingOrderSubmitPlugin = `
export const meta = {apiVersion:1,key:"maporder",name:"Map Order",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl+"/submit", method:"POST", body:{upstreamModel: ctx.upstreamModel, model: ctx.model}, action:"text_to_video"};
}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://provider.example"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`

const mappingOrderRewritePlugin = `
export const meta = {apiVersion:1,key:"maporder-rw",name:"Map Order RW",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl+"/submit", method:"POST", body:{upstreamModel: ctx.upstreamModel}, rewriteModel:"rewritten"};
}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://provider.example"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`

func pinMappingOrderPlugin(t *testing.T, c *gin.Context, source string) {
	t.Helper()
	plugin, err := pluginruntime.NewRegistry().Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
}

func newTaskSubmitContext(t *testing.T, originalModel, mapping string) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	require.NoError(t, i18n.Init())
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, originalModel)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.example")
	if mapping != "" {
		c.Set("model_mapping", mapping)
	}
	c.Set("task_request", map[string]any{"prompt": "p"})
	return c, &relaycommon.RelayInfo{TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
}

func TestRelayTaskSubmitMapsBeforeValidateWhenOriginSet(t *testing.T) {
	const mapping = `{"alias-model":"mid-model","mid-model":"declared-model"}`

	c, info := newTaskSubmitContext(t, "alias-model", mapping)
	pinMappingOrderPlugin(t, c, mappingOrderSubmitPlugin)
	info.OriginModelName = "alias-model"

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, "alias-model", info.OriginModelName)
	assert.Equal(t, "declared-model", info.UpstreamModelName)
	assert.True(t, info.IsModelMapped)
}

func TestRelayTaskSubmitDeclaredNameWithoutMappingIsUnchanged(t *testing.T) {
	c, info := newTaskSubmitContext(t, "declared-model", "")
	pinMappingOrderPlugin(t, c, mappingOrderSubmitPlugin)
	info.OriginModelName = "declared-model"

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, "declared-model", info.OriginModelName)
	assert.Equal(t, "declared-model", info.UpstreamModelName)
	assert.False(t, info.IsModelMapped)
}

func TestRelayTaskSubmitDoesNotApplyMappingTwice(t *testing.T) {
	c, info := newTaskSubmitContext(t, "alias-model", `{"alias-model":"declared-model"}`)
	pinMappingOrderPlugin(t, c, mappingOrderRewritePlugin)
	info.OriginModelName = "alias-model"

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, "rewritten", info.UpstreamModelName, "late mapping would overwrite rewriteModel with the chain tail")
	assert.Equal(t, "alias-model", info.OriginModelName)
}

func TestRelayTaskSubmitEmptyOriginKeepsLateMapping(t *testing.T) {
	plugin, err := pluginruntime.NewRegistry().Register(mappingOrderSubmitPlugin, pluginruntime.Options{})
	require.NoError(t, err)
	synthesized := service.CoverTaskActionToModelName(constant.TaskPlatform(plugin.Meta.Key), "text_to_video")
	c, info := newTaskSubmitContext(t, "pre-validate-upstream",
		`{"pre-validate-upstream":"should-not-apply-early","`+synthesized+`":"legacy-tail"}`)
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
	info.OriginModelName = ""

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, synthesized, info.OriginModelName)
	assert.Equal(t, "legacy-tail", info.UpstreamModelName)
	assert.True(t, info.IsModelMapped)
}

const billingFallbackPlugin = `
export const meta = {apiVersion:1,key:"bill-fallback",name:"Bill Fallback",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl+"/submit", method:"POST", body:{upstreamModel: ctx.upstreamModel, model: ctx.model}, action:"text_to_video"};
}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://provider.example"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`

func saveBillingConfig(t *testing.T) {
	t.Helper()
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
}

func TestRelayTaskSubmitAliasBillingIdentityAndExprFallback(t *testing.T) {
	const mapping = `{"alias-model":"declared-model"}`
	const aliasExpr = `tier("alias", 2)`
	const tailExpr = `tier("tail", 3)`
	const legacyExpr = `tier("legacy", u("old_units") * 2)`

	tests := []struct {
		name       string
		modes      map[string]string
		exprs      map[string]string
		wantTiered bool
		wantExpr   string
		source     string
	}{
		{
			name:       "alias own tiered wins",
			modes:      map[string]string{"alias-model": "tiered_expr", "declared-model": "tiered_expr"},
			exprs:      map[string]string{"alias-model": aliasExpr, "declared-model": tailExpr},
			wantTiered: true,
			wantExpr:   aliasExpr,
		},
		{
			name:       "fallback uses tail expr",
			modes:      map[string]string{"declared-model": "tiered_expr"},
			exprs:      map[string]string{"declared-model": tailExpr},
			wantTiered: true,
			wantExpr:   tailExpr,
		},
		{
			name:       "stored expression keeps running after schema narrows",
			modes:      map[string]string{"declared-model": "tiered_expr"},
			exprs:      map[string]string{"declared-model": legacyExpr},
			wantTiered: true,
			wantExpr:   legacyExpr,
			source: strings.Replace(billingFallbackPlugin, `fetchMode:"per_task"`, `fetchMode:"per_task", usageSchema:{old_units:{type:"number",unit:"count"}}, usageProfiles:[{models:["declared-model"],schema:{seconds:{type:"number",unit:"second"}}}]`, 1) + `
export function extractUsage(){return {old_units:2};}
`,
		},
		{
			name:       "neither tiered uses ordinary pricing",
			wantTiered: false,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			saveBillingConfig(t)
			if len(testCase.modes) > 0 {
				modeJSON, marshalErr := common.Marshal(testCase.modes)
				require.NoError(t, marshalErr)
				exprJSON, marshalErr := common.Marshal(testCase.exprs)
				require.NoError(t, marshalErr)
				require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
					"billing_setting.billing_mode": string(modeJSON),
					"billing_setting.billing_expr": string(exprJSON),
				}))
				if testCase.wantExpr == aliasExpr {
					require.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("alias-model"))
				} else {
					require.Equal(t, billing_setting.BillingModeRatio, billing_setting.GetBillingMode("alias-model"))
					require.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("declared-model"))
				}
			}

			c, info := newTaskSubmitContext(t, "alias-model", mapping)
			c.Set("group", "default")
			info.UserGroup = "default"
			info.UsingGroup = "default"
			source := testCase.source
			if source == "" {
				source = billingFallbackPlugin
			}
			pinMappingOrderPlugin(t, c, source)
			info.OriginModelName = "alias-model"

			_, taskErr := RelayTaskSubmit(c, info)
			require.NotNil(t, taskErr)
			assert.Equal(t, "alias-model", info.OriginModelName)
			assert.Equal(t, "declared-model", info.UpstreamModelName)
			assert.True(t, info.IsModelMapped)

			task := model.InitTask(constant.TaskPlatform("bill-fallback"), info)
			assert.Equal(t, "alias-model", task.Properties.OriginModelName)
			assert.Equal(t, "declared-model", task.Properties.UpstreamModelName)

			if testCase.wantTiered {
				require.NotNil(t, info.TieredBillingSnapshot, "submission error: %+v", taskErr)
				assert.Equal(t, "alias-model", info.TieredBillingSnapshot.ModelName)
				assert.Equal(t, testCase.wantExpr, info.TieredBillingSnapshot.ExprString)
				assert.Equal(t, billingexpr.ExprHashString(testCase.wantExpr), info.TieredBillingSnapshot.ExprHash)
				assert.NotEqual(t, "model_price_error", taskErr.Code)
				if testCase.wantExpr == legacyExpr {
					assert.Equal(t, 4*common.QuotaPerUnit, info.TieredBillingSnapshot.EstimatedQuotaBeforeGroup)
				}
			} else {
				assert.Nil(t, info.TieredBillingSnapshot)
				assert.Equal(t, "model_price_error", taskErr.Code)
			}
		})
	}
}

func TestSharedTaskBillingExpressionSelectionAndFrozenSettlement(t *testing.T) {
	const baseExpr = `tier("base", u("seconds") * 2)`
	const alphaExpr = `tier("alpha", u("seconds") * 3)`
	const betaExpr = `tier("beta", u("credits") * 5)`
	const aliasExpr = `tier("alias", u("credits") * 7)`
	for _, tc := range []struct {
		name, plugin, model, mapping, modelExpr, mode, wantExpr string
		variants                                                map[string]string
		wantPriceError, profiled                                bool
	}{
		{name: "executing plugin override", plugin: "billing-beta", model: "declared-model", modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-alpha::declared-model": alphaExpr, "billing-beta::declared-model": betaExpr}, wantExpr: betaExpr},
		{name: "override ignores model mode", plugin: "billing-beta", model: "declared-model", modelExpr: baseExpr, mode: "ratio", variants: map[string]string{"billing-beta::declared-model": betaExpr}, wantExpr: betaExpr},
		{name: "model expression fallback", plugin: "billing-alpha", model: "declared-model", modelExpr: baseExpr, mode: "tiered_expr", wantExpr: baseExpr},
		{name: "alias override precedes mapped override", plugin: "billing-beta", model: "alias-model", mapping: `{"alias-model":"declared-model"}`, modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-beta::declared-model": betaExpr, "billing-beta::alias-model": aliasExpr}, wantExpr: aliasExpr},
		{name: "mapped override precedes model fallback", plugin: "billing-beta", model: "alias-model", mapping: `{"alias-model":"declared-model"}`, modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-beta::declared-model": betaExpr}, wantExpr: betaExpr},
		{name: "unconfigured plugin cannot use another schema", plugin: "billing-beta", model: "declared-model", modelExpr: baseExpr, mode: "tiered_expr", wantPriceError: true},
		{name: "missing usage in skipped branch remains incompatible", plugin: "billing-beta", model: "declared-model", modelExpr: `true ? tier("free", 0) : tier("missing", u("seconds"))`, mode: "tiered_expr", wantPriceError: true},
		{name: "fixed pricing is still rejected", plugin: "billing-beta", model: "declared-model", variants: map[string]string{"billing-beta::declared-model": `tier("fixed", fixed(1))`}, wantPriceError: true},
		{name: "endpoint mapping keeps the declared profile", plugin: "billing-beta", model: "declared-model", mapping: `{"declared-model":"ep-endpoint"}`, modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-beta::declared-model": betaExpr}, wantExpr: betaExpr, profiled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			registry := pluginruntime.NewRegistry()
			for _, spec := range []struct{ key, field, unit string }{{"billing-alpha", "seconds", "second"}, {"billing-beta", "credits", "credit"}} {
				source := strings.ReplaceAll(billingFallbackPlugin, "bill-fallback", spec.key)
				schema := `usageSchema:{` + spec.field + `:{type:"number",unit:"` + spec.unit + `"}}`
				if tc.profiled && spec.key == "billing-beta" {
					// The endpoint ID is undeclared, so only the declared model's profile carries this schema.
					schema = `usageSchema:{seconds:{type:"number",unit:"second"}},usageProfiles:[{models:["declared-model"],schema:{` + spec.field + `:{type:"number",unit:"` + spec.unit + `"}}}]`
				}
				source = strings.Replace(source, `fetchMode:"per_task"`, `fetchMode:"per_task",`+schema, 1)
				source += `export function extractUsage(){return {` + spec.field + `:2};}`
				_, err := registry.Register(source, pluginruntime.Options{})
				require.NoError(t, err)
			}
			variants := tc.variants
			if variants == nil {
				variants = map[string]string{}
			}
			rawVariants, err := common.Marshal(variants)
			require.NoError(t, err)
			modes, err := common.Marshal(map[string]string{"declared-model": tc.mode})
			require.NoError(t, err)
			expressions, err := common.Marshal(map[string]string{"declared-model": tc.modelExpr})
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				billing_setting.PluginBillingExprOption: string(rawVariants), "billing_setting.billing_mode": string(modes), "billing_setting.billing_expr": string(expressions),
			}))
			c, info := newTaskSubmitContext(t, tc.model, tc.mapping)
			c.Set("group", "default")
			c.Set("task_plugin_key", tc.plugin)
			info.UserGroup = "default"
			info.UsingGroup = "default"
			info.OriginModelName = tc.model
			plugin, ok := registry.Generation().Get(tc.plugin)
			require.True(t, ok)
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			_, taskErr := RelayTaskSubmit(c, info)
			require.NotNil(t, taskErr) // This fixture stops at reservation, before upstream submission.
			if tc.wantPriceError {
				assert.Equal(t, "model_price_error", taskErr.Code)
				assert.Nil(t, info.TieredBillingSnapshot)
				return
			}
			require.NotNil(t, info.TieredBillingSnapshot, "submission error: %+v", taskErr)
			assert.Equal(t, tc.wantExpr, info.TieredBillingSnapshot.ExprString)
			assert.NotEqual(t, "model_price_error", taskErr.Code)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{billing_setting.PluginBillingExprOption: `{}`, "billing_setting.billing_expr": `{}`}))
			field := "seconds"
			if tc.plugin == "billing-beta" {
				field = "credits"
			}
			result, usage, err := service.EvaluateTaskCompletionUsage(info.TieredBillingSnapshot, map[string]any{field: float64(4)})
			require.NoError(t, err)
			assert.Equal(t, float64(4), usage[field])
			assert.Equal(t, float64(2), info.TieredBillingSnapshot.UsageFacts[field])
			assert.Equal(t, 2*info.TieredBillingSnapshot.EstimatedQuotaAfterGroup, result.ActualQuotaAfterGroup)
			assert.Equal(t, tc.wantExpr, info.TieredBillingSnapshot.ExprString)
		})
	}
}

func TestSharedEndpointBillingKeepsOrdinaryAndPluginPricesSeparate(t *testing.T) {
	require.NoError(t, i18n.Init())
	const taskExpr = `tier("images", u("image_count") * 0.05)`
	const ordinaryExpr = `tier("images", fixed(0.04)) * image_count`
	savedPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices)) })
	for _, tc := range []struct {
		name, expression, override          string
		ordinaryQuota, taskQuota, taskFinal int
		wantError                           string
		alias, shared, legacy               bool
	}{
		{name: "task usage price is rejected by ordinary relay", expression: taskExpr, taskQuota: 50000, taskFinal: 75000, wantError: "task usage expression"},
		{name: "enum fallback cannot silently bill zero", expression: `u("output_image_type") == "2k" ? tier("2k", u("image_count") * 0.08) : tier("1k", 0.04)`, taskQuota: 20000, taskFinal: 20000, wantError: "task usage expression"},
		{name: "unselected usage branch is rejected", expression: `true ? tier("flat", 0.04) : tier("images", u("image_count"))`, taskQuota: 20000, taskFinal: 20000, wantError: "task usage expression"},
		{name: "dynamic usage key is rejected", expression: `tier("images", u(u("unit")) * 0.05)`, taskQuota: 50000, taskFinal: 75000, wantError: "task usage expression"},
		{name: "plain task USD price is ambiguous", expression: `tier("flat", 0.04)`, taskQuota: 20000, taskFinal: 20000, wantError: "shares its billing expression"},
		{name: "alias retains task USD price", expression: `tier("flat", 0.04)`, taskQuota: 20000, taskFinal: 20000, wantError: "shares its billing expression", alias: true},
		{name: "per image relay and plugin overrides", expression: ordinaryExpr, override: taskExpr, ordinaryQuota: 40000, taskQuota: 50000, taskFinal: 75000},
		{name: "mapped plugin override", expression: ordinaryExpr, override: taskExpr, ordinaryQuota: 40000, taskQuota: 50000, taskFinal: 75000, alias: true},
		{name: "token relay and plugin overrides", expression: `tier("tokens", p * 2)`, override: taskExpr, ordinaryQuota: 1000, taskQuota: 50000, taskFinal: 75000},
		{name: "ordinary constant has ordinary units with plugin override", expression: `tier("flat", 80000)`, override: taskExpr, ordinaryQuota: 40000, taskQuota: 50000, taskFinal: 75000},
		{name: "another plugin still inherits task USD units", expression: `tier("flat", 0.04)`, override: taskExpr, taskQuota: 50000, taskFinal: 75000, wantError: "shares its billing expression", shared: true},
		{name: "legacy per image pricing stays shared", ordinaryQuota: 40000, taskQuota: 40000, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			name, mapping, mappedModel := "declared-model", "", ""
			if tc.alias {
				name, mapping, mappedModel = "alias-model", `{"alias-model":"declared-model"}`, "declared-model"
			}
			mode := billing_setting.BillingModeTieredExpr
			if tc.legacy {
				mode = billing_setting.BillingModeRatio
			}
			variants := map[string]string{}
			if tc.override != "" {
				variants["bill-fallback::declared-model"] = tc.override
			}
			modes, err := common.Marshal(map[string]string{name: mode})
			require.NoError(t, err)
			expressions, err := common.Marshal(map[string]string{name: tc.expression})
			require.NoError(t, err)
			overrides, err := common.Marshal(variants)
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode": string(modes), "billing_setting.billing_expr": string(expressions),
				billing_setting.PluginBillingExprOption: string(overrides), "group_ratio_setting.group_ratio": `{"default":1}`,
			}))
			prices, err := common.Marshal(map[string]float64{name: 0.04})
			require.NoError(t, err)
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(prices)))
			registry := pluginruntime.NewRegistry()
			source := strings.Replace(billingFallbackPlugin, `fetchMode:"per_task"`, `fetchMode:"per_task",usageSchema:{image_count:{type:"number",unit:"count",description:"Image generation unit price"},output_image_type:{enum:["1k","2k"]},unit:{enum:["image_count"]}}`, 1)
			source += `export function extractUsage(){return {image_count:2,output_image_type:"1k",unit:"image_count"};}`
			plugin, err := registry.Register(source, pluginruntime.Options{})
			require.NoError(t, err)
			candidates := []pluginruntime.ProtocolBinding{{Plugin: plugin}}
			if tc.shared {
				other, err := registry.Register(strings.ReplaceAll(source, "bill-fallback", "other-images"), pluginruntime.Options{})
				require.NoError(t, err)
				candidates = append(candidates, pluginruntime.ProtocolBinding{Plugin: other})
			}
			ordinaryContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			ordinaryContext.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
			ordinaryContext.Request.Header.Set("Accept-Language", "en")
			ordinaryContext.Set(pluginruntime.ContextKeyRelayEndpoint, pluginruntime.PinnedEndpoint{Generation: registry.Generation(), Model: name, MappedModel: mappedModel, Candidates: candidates})
			ordinary := &relaycommon.RelayInfo{
				OriginModelName: name, UserGroup: "default", UsingGroup: "default", RelayFormat: kittypes.RelayFormatOpenAIImage,
				Request: &kitdto.ImageRequest{Model: name, N: common.GetPointer(uint(2))}, BillingRequestInput: &billingexpr.RequestInput{},
			}
			ordinaryPrice, err := helper.ModelPriceHelper(ordinaryContext, ordinary, 1000, &kittypes.TokenCountMeta{})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Nil(t, ordinary.TieredBillingSnapshot)
				assert.Nil(t, ordinary.Billing, "pricing must fail before reservation")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.ordinaryQuota, ordinaryPrice.QuotaToPreConsume)
			}

			pluginContext, task := newTaskSubmitContext(t, name, mapping)
			pluginContext.Set("group", "default")
			pluginContext.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			task.OriginModelName, task.UserGroup, task.UsingGroup = name, "default", "default"
			_, taskErr := RelayTaskSubmit(pluginContext, task)
			require.NotNil(t, taskErr) // This fixture stops at reservation, before upstream submission.
			assert.NotEqual(t, "model_price_error", taskErr.Code)
			assert.Equal(t, tc.taskQuota, task.PriceData.Quota)
			if tc.legacy {
				assert.Nil(t, task.TieredBillingSnapshot)
				assert.Nil(t, ordinary.TieredBillingSnapshot)
				return
			}
			require.NotNil(t, task.TieredBillingSnapshot)
			assert.True(t, task.TieredBillingSnapshot.TaskUsageBilling)
			// Updating live prices must not change either in-flight meter.
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_expr": `{}`, billing_setting.PluginBillingExprOption: `{}`,
			}))
			settlement, _, err := service.EvaluateTaskCompletionUsage(task.TieredBillingSnapshot, map[string]any{"image_count": float64(3)})
			require.NoError(t, err)
			assert.Equal(t, tc.taskFinal, settlement.ActualQuotaAfterGroup)
			if tc.wantError != "" {
				return
			}
			require.NotNil(t, ordinary.TieredBillingSnapshot)
			assert.False(t, ordinary.TieredBillingSnapshot.TaskUsageBilling)
			settlement, err = billingexpr.ComputeTieredQuotaWithRequest(ordinary.TieredBillingSnapshot, billingexpr.TokenParams{P: 1000, Len: 1000}, *ordinary.BillingRequestInput)
			require.NoError(t, err)
			assert.Equal(t, tc.ordinaryQuota, settlement.ActualQuotaAfterGroup)
		})
	}
}

// One plugin serves a model on chat paths and as a task. The model-level price
// prices both only when it is per call or reads usage facts; otherwise tasks
// need the plugin's own price. Chat request quantities (token counts, bare
// image_count) never price a task, for any model.
func TestRelayTaskSubmitPricesModelsAPluginAlsoRelays(t *testing.T) {
	require.NoError(t, i18n.Init())
	const chatRoute = `[{incoming_path:"/v1/chat/completions",upstream_path:"/v1/chat/completions"}]`
	const tokenExpr = `tier("tokens", p * 2 + c * 8)`
	const usageExpr = `tier("seconds", u("seconds") * 0.3)`
	const notConfigured = "Model declared-model has no task price for plugin bill-fallback"
	savedPrices, savedRatios := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
	})
	for _, tc := range []struct {
		name, relay, price, ratio, expr, override string
		// The chat side is checked when chatQuota or chatErr is set.
		chatQuota         int
		chatErr           string
		taskErr, taskExpr string
		taskQuota         int
	}{
		{name: "per-call price prices chat and tasks", relay: chatRoute, price: "0.04", chatQuota: 20000, taskQuota: 40000},
		{name: "token ratio alone leaves tasks unpriced", relay: chatRoute, ratio: "10", chatQuota: 10000, taskErr: notConfigured},
		{name: "token expression is the chat price", relay: chatRoute, expr: tokenExpr, chatQuota: 1000, taskErr: notConfigured},
		{name: "constant expression is the chat price", relay: chatRoute, expr: `tier("flat", 0.04)`, taskErr: notConfigured},
		{name: "usage expression prices tasks only", relay: chatRoute, expr: usageExpr, chatErr: "task usage expression", taskExpr: usageExpr, taskQuota: 300000},
		{name: "plugin price splits a chat price", relay: chatRoute, expr: tokenExpr, override: usageExpr, chatQuota: 1000, taskExpr: usageExpr, taskQuota: 300000},
		{name: "plugin price splits a token ratio", relay: chatRoute, ratio: "10", override: usageExpr, taskExpr: usageExpr, taskQuota: 300000},
		{name: "plugin price reading token counts is rejected", expr: usageExpr, override: `tier("tokens", p * 2 + u("seconds"))`, taskErr: notConfigured},
		{name: "task model token expression no longer bills zero", expr: tokenExpr, taskErr: notConfigured},
		// image_count is the chat request's image count: a task would read 1.
		{name: "task model image count expression no longer bills one image", expr: `tier("images", image_count * 0.04)`, taskErr: notConfigured},
		{name: "plugin price reading image count is rejected", expr: usageExpr, override: `tier("images", image_count * 0.04 + u("seconds"))`, taskErr: notConfigured},
		{name: "task model token ratio keeps the legacy per-call price", ratio: "10", taskQuota: 5000000},
		{name: "task model constant expression is a task price", expr: `tier("flat", 0.04)`, taskExpr: `tier("flat", 0.04)`, taskQuota: 20000},
		{name: "model list route does not relay the model", relay: `[{incoming_path:"/v1/models",upstream_path:"/v1/models"}]`, ratio: "10", taskQuota: 5000000},
		{name: "route for other models does not relay this one", relay: `[{incoming_path:"/v1/chat/completions",upstream_path:"/v1/chat/completions",models:["other-model"]}]`, expr: `tier("flat", 0.04)`, taskExpr: `tier("flat", 0.04)`, taskQuota: 20000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			modes, expressions, overrides := map[string]string{}, map[string]string{}, map[string]string{}
			if tc.expr != "" {
				modes["declared-model"], expressions["declared-model"] = billing_setting.BillingModeTieredExpr, tc.expr
			}
			if tc.override != "" {
				overrides["bill-fallback::declared-model"] = tc.override
			}
			options := map[string]string{"group_ratio_setting.group_ratio": `{"default":1}`}
			for key, value := range map[string]map[string]string{"billing_setting.billing_mode": modes, "billing_setting.billing_expr": expressions, billing_setting.PluginBillingExprOption: overrides} {
				encoded, err := common.Marshal(value)
				require.NoError(t, err)
				options[key] = string(encoded)
			}
			require.NoError(t, config.GlobalConfig.LoadFromDB(options))
			prices, ratios := `{}`, `{}`
			if tc.price != "" {
				prices = `{"declared-model":` + tc.price + `}`
			}
			if tc.ratio != "" {
				ratios = `{"declared-model":` + tc.ratio + `}`
			}
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratios))
			meta := `fetchMode:"per_task",usageSchema:{seconds:{type:"number",unit:"second"}}`
			if tc.relay != "" {
				meta += `,relay:` + tc.relay
			}
			source := strings.Replace(billingFallbackPlugin, `fetchMode:"per_task"`, meta, 1) + `export function extractUsage(){return {seconds:2};}`
			registry := pluginruntime.NewRegistry()
			plugin, err := registry.Register(source, pluginruntime.Options{})
			require.NoError(t, err)

			if tc.chatQuota != 0 || tc.chatErr != "" {
				chatContext, _ := gin.CreateTestContext(httptest.NewRecorder())
				chatContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				chatContext.Request.Header.Set("Accept-Language", "en")
				chat := &relaycommon.RelayInfo{
					OriginModelName: "declared-model", UserGroup: "default", UsingGroup: "default", RelayFormat: kittypes.RelayFormatOpenAI,
					Request: &kitdto.GeneralOpenAIRequest{Model: "declared-model"}, BillingRequestInput: &billingexpr.RequestInput{},
				}
				chatPrice, err := helper.ModelPriceHelper(chatContext, chat, 1000, &kittypes.TokenCountMeta{})
				if tc.chatErr != "" {
					require.ErrorContains(t, err, tc.chatErr)
				} else {
					require.NoError(t, err)
					assert.Equal(t, tc.chatQuota, chatPrice.QuotaToPreConsume)
				}
			}

			c, info := newTaskSubmitContext(t, "declared-model", "")
			c.Request.Header.Set("Accept-Language", "en")
			c.Set("group", "default")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			info.OriginModelName, info.UserGroup, info.UsingGroup = "declared-model", "default", "default"
			_, taskErr := RelayTaskSubmit(c, info)
			require.NotNil(t, taskErr) // This fixture stops at reservation, before upstream submission.
			if tc.taskErr != "" {
				assert.Equal(t, "model_price_error", taskErr.Code)
				assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
				assert.Contains(t, taskErr.Message, tc.taskErr)
				assert.Nil(t, info.TieredBillingSnapshot)
				return
			}
			assert.NotEqual(t, "model_price_error", taskErr.Code, "submission error: %+v", taskErr)
			assert.Equal(t, tc.taskQuota, info.PriceData.Quota)
			if tc.taskExpr == "" {
				assert.Nil(t, info.TieredBillingSnapshot)
				return
			}
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, tc.taskExpr, info.TieredBillingSnapshot.ExprString)
		})
	}
}

// Issue #7478: task APIs answer 201 Created or 202 Accepted on submission.
// Every 2xx must reach parseSubmitResponse; only other statuses are upstream
// failures that keep the upstream status and body.
func TestRelayTaskSubmitAcceptsAnySuccessfulUpstreamStatus(t *testing.T) {
	service.InitHttpClient()
	const source = `
export const meta = {apiVersion:1,key:"status-echo",name:"Status Echo",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) { return {url: ctx.baseUrl+"/submit", method:"POST", body:{model: ctx.model}, action:"text_to_video"}; }
export function parseSubmitResponse(ctx, response) { return {taskId: response.body.id, taskData: {status: response.statusCode}}; }
export function buildQueryRequest(ctx) { return {url: ctx.baseUrl+"/query"}; }
export function parseTaskResult() { return {status:"SUCCESS"}; }
`
	for _, tc := range []struct {
		status   int
		wantCode string
	}{
		{status: http.StatusOK},
		{status: http.StatusCreated},
		{status: http.StatusAccepted},
		{status: http.StatusBadRequest, wantCode: "fail_to_fetch_task"},
		{status: http.StatusBadGateway, wantCode: "fail_to_fetch_task"},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			saveBillingConfig(t)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode": `{"declared-model":"tiered_expr"}`,
				"billing_setting.billing_expr": `{"declared-model":"tier(\"flat\", 3)"}`,
			}))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"id":"job-42","message":"upstream body"}`))
			}))
			defer server.Close()

			c, info := newTaskSubmitContext(t, "declared-model", "")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			c.Set("group", "default")
			info.UserGroup, info.UsingGroup = "default", "default"
			info.OriginModelName = "declared-model"
			// An existing reservation stands in for the wallet so the fixture reaches the upstream call.
			info.Billing = &imageReservation{limit: 1 << 30}
			pinMappingOrderPlugin(t, c, source)

			result, taskErr := RelayTaskSubmit(c, info)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Equal(t, tc.status, taskErr.StatusCode)
				assert.Contains(t, taskErr.Message, "upstream body")
				assert.Nil(t, taskErr.Upstream)
				assert.Nil(t, result)
				return
			}
			require.Nil(t, taskErr, "submission error: %+v", taskErr)
			require.NotNil(t, result)
			assert.Equal(t, "job-42", result.UpstreamTaskID)
			assert.JSONEq(t, `{"status":`+strconv.Itoa(tc.status)+`}`, string(result.TaskData))
		})
	}
}

func TestStructuredTaskUpstreamError(t *testing.T) {
	const date = "Sun, 06 Nov 1994 08:49:37 GMT"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		header []string
		code   any
		retry  string
	}{
		{"integer", 400, `{"code": 2101 ,"message":"private"}`, []string{"005"}, int32(2101), "5"},
		{"negative integer", 422, `{"code":-1}`, nil, int32(-1), ""},
		{"zero", 422, `{"error":{"code":0}}`, []string{date}, int32(0), date},
		{"public name", 400, `{"error":{"code":"invalid_value"}}`, []string{"0"}, "invalid_value", "0"},
		{"private name", 400, `{"code":"credential123"}`, []string{"-1"}, nil, ""},
		{"fraction", 400, `{"code":1.00000000000000001}`, []string{"+3"}, nil, ""},
		{"overflow", 422, `{"code":2147483648}`, []string{"4294967296"}, nil, ""},
		{"exact key", 400, `{"Code":7}`, []string{"1", "2"}, nil, ""},
		{"invalid", 400, `{"code":1} trailing`, []string{"secret"}, nil, ""},
		{"object", 400, `{"code":{"secret":"private"}}`, nil, nil, ""},
		{"null", 400, `{"code":null}`, nil, nil, ""},
		{"auth", 401, `{"code":1}`, nil, nil, ""},
		{"forbidden", 403, `{"code":2}`, nil, nil, ""},
		{"server", 503, `{"code":3}`, []string{"5"}, nil, "5"},
		{"oversize", 400, `{"code":7}` + strings.Repeat(" ", pluginruntime.MaxRejectedBodyBytes), []string{"2"}, nil, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.NewReader(tc.body)
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": tc.header}, Body: io.NopCloser(body)}
			got := structuredTaskUpstreamError(resp)
			assert.Equal(t, &dto.TaskUpstreamError{Status: tc.status, Code: tc.code, RetryAfter: tc.retry}, got)
			assert.LessOrEqual(t, len(tc.body)-body.Len(), pluginruntime.MaxRejectedBodyBytes+1)
		})
	}
	broken := io.MultiReader(strings.NewReader(`{"code":7}`), iotest.ErrReader(io.ErrUnexpectedEOF))
	got := structuredTaskUpstreamError(&http.Response{StatusCode: 400, Body: io.NopCloser(broken)})
	assert.Equal(t, &dto.TaskUpstreamError{Status: 400}, got)
	assert.Equal(t, &dto.TaskUpstreamError{Status: 400}, structuredTaskUpstreamError(&http.Response{StatusCode: 400}))
	assert.Nil(t, structuredTaskUpstreamError(nil))
}

// A retry prices the plugin it lands on from scratch and holds that price
// before the upstream sees the request. Plugin A fails upstream on the first
// attempt; the retry runs on plugin B, pinned the way
// SetupContextForSelectedChannel pins another candidate plugin's channel.
func TestRelayTaskSubmitRetryRepricesAndReservesBeforeUpstream(t *testing.T) {
	service.InitHttpClient()
	const source = `
export const meta = {apiVersion:1,key:"KEY",name:"KEY",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task",usageSchema:{seconds:{type:"number",unit:"second",description:"Video generation unit price"}}};
export function buildSubmitRequest(ctx) { return {url: ctx.baseUrl+"/submit", method:"POST", body:{model: ctx.model}, action:"text_to_video"}; }
export function parseSubmitResponse(ctx, response) { return {taskId: response.body.id}; }
export function buildQueryRequest(ctx) { return {url: ctx.baseUrl+"/query"}; }
export function parseTaskResult() { return {status:"SUCCESS"}; }
export function extractUsage() { return {seconds:2}; }
`
	pricier := map[string]string{"retry-a::declared-model": `tier("a", u("seconds") * 0.05)`, "retry-b::declared-model": `tier("b", u("seconds") * 0.4)`}
	for _, tc := range []struct {
		name, perCallPrice, wantCode string
		expressions                  map[string]string
		wallet, wantQuota            int
		wantSubmitted                []string
	}{
		{name: "per-call plugin drops the previous expression", expressions: map[string]string{"retry-a::declared-model": `tier("a", u("seconds") * 0.02)`}, perCallPrice: `{"declared-model":0.04}`, wallet: 1 << 30, wantQuota: 40000, wantSubmitted: []string{"a", "b"}},
		{name: "pricier plugin is held before submission", expressions: pricier, perCallPrice: `{}`, wallet: 1 << 30, wantQuota: 400000, wantSubmitted: []string{"a", "b"}},
		{name: "unaffordable plugin is never submitted", expressions: pricier, perCallPrice: `{}`, wallet: 100000, wantCode: "insufficient_user_quota", wantSubmitted: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			savedPrices := ratio_setting.ModelPrice2JSONString()
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices)) })
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(tc.perCallPrice))
			expressions, err := common.Marshal(tc.expressions)
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				billing_setting.PluginBillingExprOption: string(expressions),
				"billing_setting.billing_mode":          `{}`,
				"billing_setting.billing_expr":          `{}`,
				"group_ratio_setting.group_ratio":       `{"default":1}`,
			}))
			registry := pluginruntime.NewRegistry()
			for _, key := range []string{"retry-a", "retry-b"} {
				_, err := registry.Register(strings.ReplaceAll(source, "KEY", key), pluginruntime.Options{})
				require.NoError(t, err)
			}
			// The fake stands in for the session the first attempt created; its
			// limit is the most the wallet can hold.
			billing := &imageReservation{limit: tc.wallet}
			var submitted []string
			var heldAtSubmit []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
				submitted = append(submitted, attempt)
				heldAtSubmit = append(heldAtSubmit, billing.held)
				w.Header().Set("Content-Type", "application/json")
				if attempt == "a" {
					w.WriteHeader(http.StatusInternalServerError)
				}
				_, _ = w.Write([]byte(`{"id":"job-` + attempt + `"}`))
			}))
			defer server.Close()

			c, info := newTaskSubmitContext(t, "declared-model", "")
			c.Set("group", "default")
			info.UserGroup, info.UsingGroup, info.OriginModelName = "default", "default", "declared-model"
			info.Billing = billing
			var result *TaskSubmitResult
			var taskErr *dto.TaskError
			for _, attempt := range []string{"a", "b"} {
				plugin, ok := registry.Generation().Get("retry-" + attempt)
				require.True(t, ok)
				c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
				c.Set("task_plugin_key", plugin.Meta.Key)
				common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL+"/"+attempt)
				result, taskErr = RelayTaskSubmit(c, info)
				if attempt == "a" {
					require.NotNil(t, taskErr)
					require.Equal(t, http.StatusInternalServerError, taskErr.StatusCode, "the first attempt fails upstream and is retried")
				}
			}

			require.Equal(t, tc.wantSubmitted, submitted)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
				return
			}
			require.Nil(t, taskErr, "submission error: %+v", taskErr)
			assert.Equal(t, tc.wantQuota, result.Quota)
			assert.Equal(t, tc.wantQuota, heldAtSubmit[1], "plugin B must not see the request before its price is held")
			if tc.perCallPrice != `{}` {
				assert.Nil(t, info.TieredBillingSnapshot, "a per-call plugin must not settle with the previous plugin's expression")
				return
			}
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, tc.expressions["retry-b::declared-model"], info.TieredBillingSnapshot.ExprString)
		})
	}
}

func TestRelayMidjourneyImageRejectsUnsafeContentTypesAndSetsSecurityHeaders(t *testing.T) {
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Midjourney{}))

	originalFetch := *system_setting.GetFetchSetting()
	fetchSetting := system_setting.GetFetchSetting()
	fetchSetting.EnableSSRFProtection = true
	fetchSetting.AllowPrivateIp = true
	fetchSetting.DomainFilterMode = false
	fetchSetting.DomainList = nil
	fetchSetting.IpFilterMode = false
	fetchSetting.IpList = nil
	fetchSetting.AllowedPorts = []string{"1-65535"}
	fetchSetting.ApplyIPFilterForDomain = false
	service.InitHttpClient()
	t.Cleanup(func() {
		*system_setting.GetFetchSetting() = originalFetch
		service.InitHttpClient()
	})

	pngBytes := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	}

	for _, tc := range []struct {
		name            string
		upstreamType    string
		upstreamBody    []byte
		wantStatus      int
		wantContentType string
	}{
		{
			name:         "rejects svg",
			upstreamType: "image/svg+xml",
			upstreamBody: []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
			wantStatus:   http.StatusUnsupportedMediaType,
		},
		{
			name:         "rejects html",
			upstreamType: "text/html; charset=utf-8",
			upstreamBody: []byte(`<html><script>alert(1)</script></html>`),
			wantStatus:   http.StatusUnsupportedMediaType,
		},
		{
			name:         "rejects sniffed html when header missing",
			upstreamType: "",
			upstreamBody: []byte(`<!doctype html><script>alert(1)</script>`),
			wantStatus:   http.StatusUnsupportedMediaType,
		},
		{
			name:            "allows sniffed png when header missing",
			upstreamType:    "",
			upstreamBody:    pngBytes,
			wantStatus:      http.StatusOK,
			wantContentType: "image/png",
		},
		{
			name:            "allows jpeg and normalizes header",
			upstreamType:    "image/jpeg; charset=binary",
			upstreamBody:    []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10},
			wantStatus:      http.StatusOK,
			wantContentType: "image/jpeg",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.upstreamType != "" {
					w.Header().Set("Content-Type", tc.upstreamType)
				} else {
					w.Header()["Content-Type"] = nil
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tc.upstreamBody)
			}))
			defer upstream.Close()

			mjID := "mj-" + strings.ReplaceAll(tc.name, " ", "-")
			require.NoError(t, database.Create(&model.Midjourney{
				MjId:     mjID,
				ImageUrl: upstream.URL + "/asset",
			}).Error)

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Params = gin.Params{{Key: "id", Value: mjID}}
			c.Request = httptest.NewRequest(http.MethodGet, "/mj/image/"+mjID, nil)

			RelayMidjourneyImage(c)

			require.Equal(t, tc.wantStatus, recorder.Code)
			if tc.wantStatus != http.StatusOK {
				assert.Contains(t, recorder.Body.String(), "unsupported_image_content_type")
				assert.NotContains(t, recorder.Body.String(), "<script>")
				assert.NotContains(t, recorder.Body.String(), "<svg")
				return
			}
			assert.Equal(t, tc.wantContentType, recorder.Header().Get("Content-Type"))
			assert.Equal(t, "default-src 'none'; sandbox", recorder.Header().Get("Content-Security-Policy"))
			assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
			assert.Equal(t, "attachment", recorder.Header().Get("Content-Disposition"))
			assert.Equal(t, tc.upstreamBody, recorder.Body.Bytes())
		})
	}
}

func TestRelayTaskSubmitRemixPreservesOtherRatiosAndTieredFacts(t *testing.T) {
	service.InitHttpClient()
	const remixPluginSource = `
export const meta = {
  apiVersion: 1,
  key: "remix-billing-test",
  name: "Remix Billing Test",
  version: "1.0.0",
  author: { name: "Test" },
  models: ["sora-2-pro"],
  fetchMode: "per_task",
  usageSchema: {
    seconds: { type: "number", unit: "second", description: "Video generation unit price" },
    size: { enum: ["720x1280", "1792x1024"], description: "Output video dimensions" }
  }
};
export function buildSubmitRequest(ctx) {
  if (ctx.action === "remix") {
    return { url: ctx.baseUrl + "/v1/videos/" + (ctx.originTaskId || "orig") + "/remix", method: "POST", body: { model: ctx.upstreamModel, prompt: "remix" }, action: "remix" };
  }
  return { url: ctx.baseUrl + "/v1/videos", method: "POST", body: { model: ctx.upstreamModel, prompt: "video" }, action: "image_to_video" };
}
export function parseSubmitResponse(ctx, response) { return { taskId: response.body.id }; }
export function buildQueryRequest(ctx) { return { url: ctx.baseUrl + "/query" }; }
export function parseTaskResult() { return { status: "SUCCESS" }; }
export function extractUsage(ctx) {
  if (ctx.action === "remix") return {};
  return { seconds: 4, size: "720x1280" };
}
`
	registry := pluginruntime.NewRegistry()
	plugin, err := registry.Register(remixPluginSource, pluginruntime.Options{})
	require.NoError(t, err)

	t.Run("per-call remix retains seconds and size ratios across ValidateBasicTaskRequest, ModelPriceHelperPerCall, and retries", func(t *testing.T) {
		saveBillingConfig(t)
		savedPrices := ratio_setting.ModelPrice2JSONString()
		t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices)) })
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"sora-2-pro":0.5}`))
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			billing_setting.PluginBillingExprOption: `{}`,
			"billing_setting.billing_mode":          `{}`,
			"billing_setting.billing_expr":          `{}`,
			"group_ratio_setting.group_ratio":       `{"default":1}`,
		}))

		database := setupRelayChannelDB(t)
		require.NoError(t, database.AutoMigrate(&model.Task{}, &model.Ability{}))
		pluginSetting := `{"task_plugin_key":"remix-billing-test"}`
		ch := &model.Channel{Id: 8801, Name: "remix-ch", Key: "sk-remix", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeTaskPlugin, Group: "default", Models: "sora-2-pro", Setting: &pluginSetting}
		require.NoError(t, database.Create(ch).Error)
		require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "sora-2-pro", ChannelId: ch.Id, Enabled: true}).Error)
		originTask := &model.Task{
			TaskID: "vid_origin_remix_1", UserId: 42, ChannelId: ch.Id, Platform: "remix-billing-test",
			Properties: model.Properties{OriginModelName: "sora-2-pro"},
			PrivateData: model.TaskPrivateData{
				UpstreamTaskID: "upstream_origin_1",
				BillingContext: &model.TaskBillingContext{
					OtherRatios: map[string]float64{"seconds": 8, "size": 1.666667},
				},
			},
		}
		require.NoError(t, database.Create(originTask).Error)

		attempt := 0
		billing := &imageReservation{limit: 1 << 30}
		var heldAtSubmit []int
		var paths []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempt++
			heldAtSubmit = append(heldAtSubmit, billing.held)
			paths = append(paths, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			if attempt == 1 {
				w.WriteHeader(http.StatusInternalServerError)
			}
			_, _ = w.Write([]byte(`{"id":"remix-job-1"}`))
		}))
		defer server.Close()

		c, info := newTaskSubmitContext(t, "sora-2-pro", "")
		// Remove pre-populated task_request so ValidateRequestAndSetAction runs ValidateBasicTaskRequest
		// and must preserve info.Action == "remix" rather than overwriting it to "image_to_video".
		delete(c.Keys, "task_request")
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_origin_remix_1/remix", strings.NewReader(`{"prompt":"remix"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "video_id", Value: "vid_origin_remix_1"}}
		c.Set("id", 42)
		c.Set("group", "default")
		c.Set("token_id", 1)
		info.UserId = 42
		info.UserGroup, info.UsingGroup = "default", "default"
		info.ChannelMeta = &relaycommon.ChannelMeta{}
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix}
		info.Billing = billing

		require.Nil(t, ResolveOriginTask(c, info))
		assert.Equal(t, map[string]float64{"seconds": 8, "size": 1.666667}, info.PriceData.OtherRatios())

		c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
		c.Set("task_plugin_key", plugin.Meta.Key)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)

		// Attempt 1 fails upstream; attempt 2 retries on the same context and must hold the exact same multiplied quota.
		_, taskErr := RelayTaskSubmit(c, info)
		require.NotNil(t, taskErr)
		assert.Equal(t, http.StatusInternalServerError, taskErr.StatusCode)
		assert.Equal(t, constant.TaskActionRemix, info.Action)

		result, taskErr := RelayTaskSubmit(c, info)
		require.Nil(t, taskErr, "retry submission failed: %+v", taskErr)

		wantQuota := common.QuotaFromFloat(0.5 * common.QuotaPerUnit * 8 * 1.666667)
		assert.Equal(t, constant.TaskActionRemix, info.Action)
		assert.Equal(t, []string{"/v1/videos/vid_origin_remix_1/remix", "/v1/videos/vid_origin_remix_1/remix"}, paths)
		assert.Equal(t, wantQuota, result.Quota)
		assert.Equal(t, map[string]float64{"seconds": 8, "size": 1.666667}, info.PriceData.OtherRatios())
		assert.Equal(t, []int{wantQuota, wantQuota}, heldAtSubmit)
	})

	t.Run("tiered remix populates fallback seconds and size facts when plugin returns empty facts", func(t *testing.T) {
		saveBillingConfig(t)
		exprs, err := common.Marshal(map[string]string{
			"remix-billing-test::sora-2-pro": `tier("hd", u("size") == "1792x1024" ? u("seconds") * 0.5 : u("seconds") * 0.3)`,
		})
		require.NoError(t, err)
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			billing_setting.PluginBillingExprOption: string(exprs),
			"billing_setting.billing_mode":          `{}`,
			"billing_setting.billing_expr":          `{}`,
			"group_ratio_setting.group_ratio":       `{"default":1}`,
		}))

		billing := &imageReservation{limit: 1 << 30}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"remix-tiered-1"}`))
		}))
		defer server.Close()

		c, info := newTaskSubmitContext(t, "sora-2-pro", "")
		delete(c.Keys, "task_request")
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/orig_1/remix", strings.NewReader(`{"prompt":"remix"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("group", "default")
		c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
		c.Set("task_plugin_key", plugin.Meta.Key)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
		info.UserGroup, info.UsingGroup, info.OriginModelName = "default", "default", "sora-2-pro"
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix, OriginTaskID: "orig_1"}
		info.PriceData.AddOtherRatio("seconds", 8)
		info.PriceData.AddOtherRatio("size", 1.666667)
		info.Billing = billing

		result, taskErr := RelayTaskSubmit(c, info)
		require.Nil(t, taskErr, "tiered remix submission failed: %+v", taskErr)

		wantQuota := common.QuotaRound(8 * 0.5 * common.QuotaPerUnit)
		assert.Equal(t, constant.TaskActionRemix, info.Action)
		assert.Equal(t, wantQuota, result.Quota)
		assert.Equal(t, wantQuota, billing.held)
		require.NotNil(t, info.TieredBillingSnapshot)
		assert.Equal(t, float64(8), info.TieredBillingSnapshot.UsageFacts["seconds"])
		assert.Equal(t, "1792x1024", info.TieredBillingSnapshot.UsageFacts["size"])
	})

	t.Run("extreme seconds float clamps before int cast and cross-mode remix derives missing ratios and facts", func(t *testing.T) {
		database := setupRelayChannelDB(t)
		require.NoError(t, database.AutoMigrate(&model.Task{}, &model.Ability{}))
		pluginSetting := `{"task_plugin_key":"remix-billing-test"}`
		ch := &model.Channel{Id: 8802, Name: "remix-ch-2", Key: "sk-remix-2", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeTaskPlugin, Group: "default", Models: "sora-2-pro", Setting: &pluginSetting}
		require.NoError(t, database.Create(ch).Error)
		require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "sora-2-pro", ChannelId: ch.Id, Enabled: true}).Error)

		// 1) Legacy task with huge float seconds=1e20 must clamp to MaxTaskDurationSeconds without int overflow.
		require.NoError(t, database.Create(&model.Task{
			TaskID: "vid_extreme_seconds", UserId: 42, ChannelId: ch.Id, Platform: "remix-billing-test",
			Properties:  model.Properties{OriginModelName: "sora-2-pro"},
			Data:        []byte(`{"seconds":1e20,"size":"1792x1024"}`),
			PrivateData: model.TaskPrivateData{UpstreamTaskID: "upstream_extreme"},
		}).Error)
		cExtreme, infoExtreme := newTaskSubmitContext(t, "sora-2-pro", "")
		cExtreme.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_extreme_seconds/remix", strings.NewReader(`{"prompt":"remix"}`))
		cExtreme.Params = gin.Params{{Key: "video_id", Value: "vid_extreme_seconds"}}
		cExtreme.Set("id", 42)
		cExtreme.Set("group", "default")
		cExtreme.Set("token_id", 1)
		infoExtreme.UserId = 42
		infoExtreme.UserGroup, infoExtreme.UsingGroup = "default", "default"
		infoExtreme.ChannelMeta = &relaycommon.ChannelMeta{}
		infoExtreme.TaskRelayInfo = &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix}
		require.Nil(t, ResolveOriginTask(cExtreme, infoExtreme))
		assert.Equal(t, float64(relaycommon.MaxTaskDurationSeconds), infoExtreme.PriceData.OtherRatios()["seconds"])

		// 2) Cross-mode: tiered origin task (TieredSnapshot.UsageFacts, no OtherRatios) -> per-call remix derives OtherRatios.
		require.NoError(t, database.Create(&model.Task{
			TaskID: "vid_tiered_origin", UserId: 42, ChannelId: ch.Id, Platform: "remix-billing-test",
			Properties: model.Properties{OriginModelName: "sora-2-pro"},
			PrivateData: model.TaskPrivateData{
				UpstreamTaskID: "upstream_tiered",
				BillingContext: &model.TaskBillingContext{
					TieredSnapshot: &billingexpr.BillingSnapshot{
						UsageFacts: map[string]any{"seconds": float64(10), "size": "1792x1024"},
					},
				},
			},
		}).Error)
		saveBillingConfig(t)
		savedPrices := ratio_setting.ModelPrice2JSONString()
		t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices)) })
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"sora-2-pro":0.5}`))
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			billing_setting.PluginBillingExprOption: `{}`,
			"billing_setting.billing_mode":          `{}`,
			"billing_setting.billing_expr":          `{}`,
			"group_ratio_setting.group_ratio":       `{"default":1}`,
		}))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"remix-cross-1"}`))
		}))
		defer server.Close()

		cCross1, infoCross1 := newTaskSubmitContext(t, "sora-2-pro", "")
		delete(cCross1.Keys, "task_request")
		cCross1.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_tiered_origin/remix", strings.NewReader(`{"prompt":"remix"}`))
		cCross1.Request.Header.Set("Content-Type", "application/json")
		cCross1.Params = gin.Params{{Key: "video_id", Value: "vid_tiered_origin"}}
		cCross1.Set("id", 42)
		cCross1.Set("group", "default")
		cCross1.Set("token_id", 1)
		infoCross1.UserId = 42
		infoCross1.UserGroup, infoCross1.UsingGroup = "default", "default"
		infoCross1.ChannelMeta = &relaycommon.ChannelMeta{}
		infoCross1.TaskRelayInfo = &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix}
		infoCross1.Billing = &imageReservation{limit: 1 << 30}
		require.Nil(t, ResolveOriginTask(cCross1, infoCross1))
		cCross1.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
		cCross1.Set("task_plugin_key", plugin.Meta.Key)
		common.SetContextKey(cCross1, constant.ContextKeyChannelBaseUrl, server.URL)
		res1, taskErr1 := RelayTaskSubmit(cCross1, infoCross1)
		require.Nil(t, taskErr1)
		assert.Equal(t, common.QuotaFromFloat(0.5*common.QuotaPerUnit*10*1.666667), res1.Quota)

		// 3) Cross-mode: per-call origin task with size in originTask.Data (BillingContext != nil, TieredSnapshot == nil) -> tiered remix preserves exact size from Data.
		require.NoError(t, database.Create(&model.Task{
			TaskID: "vid_percall_origin", UserId: 42, ChannelId: ch.Id, Platform: "remix-billing-test",
			Properties: model.Properties{OriginModelName: "sora-2-pro"},
			Data:       []byte(`{"seconds":"6","size":"1792x1024"}`),
			PrivateData: model.TaskPrivateData{
				UpstreamTaskID: "upstream_percall",
				BillingContext: &model.TaskBillingContext{
					OtherRatios: map[string]float64{"seconds": 6},
				},
			},
		}).Error)
		exprs, err := common.Marshal(map[string]string{
			"remix-billing-test::sora-2-pro": `tier("hd", u("size") == "1792x1024" ? u("seconds") * 0.5 : u("seconds") * 0.3)`,
		})
		require.NoError(t, err)
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			billing_setting.PluginBillingExprOption: string(exprs),
			"billing_setting.billing_mode":          `{}`,
			"billing_setting.billing_expr":          `{}`,
			"group_ratio_setting.group_ratio":       `{"default":1}`,
		}))
		cCross2, infoCross2 := newTaskSubmitContext(t, "sora-2-pro", "")
		delete(cCross2.Keys, "task_request")
		cCross2.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/vid_percall_origin/remix", strings.NewReader(`{"prompt":"remix"}`))
		cCross2.Request.Header.Set("Content-Type", "application/json")
		cCross2.Params = gin.Params{{Key: "video_id", Value: "vid_percall_origin"}}
		cCross2.Set("id", 42)
		cCross2.Set("group", "default")
		cCross2.Set("token_id", 1)
		infoCross2.UserId = 42
		infoCross2.UserGroup, infoCross2.UsingGroup = "default", "default"
		infoCross2.ChannelMeta = &relaycommon.ChannelMeta{}
		infoCross2.TaskRelayInfo = &relaycommon.TaskRelayInfo{Action: constant.TaskActionRemix}
		infoCross2.Billing = &imageReservation{limit: 1 << 30}
		require.Nil(t, ResolveOriginTask(cCross2, infoCross2))
		cCross2.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
		cCross2.Set("task_plugin_key", plugin.Meta.Key)
		common.SetContextKey(cCross2, constant.ContextKeyChannelBaseUrl, server.URL)
		res2, taskErr2 := RelayTaskSubmit(cCross2, infoCross2)
		require.Nil(t, taskErr2)
		assert.Equal(t, common.QuotaRound(6*0.5*common.QuotaPerUnit), res2.Quota)
		require.NotNil(t, infoCross2.TieredBillingSnapshot)
		assert.Equal(t, float64(6), infoCross2.TieredBillingSnapshot.UsageFacts["seconds"])
		assert.Equal(t, "1792x1024", infoCross2.TieredBillingSnapshot.UsageFacts["size"])
	})
}
