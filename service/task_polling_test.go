package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type taskPollingFetchAdaptor struct {
	mu           sync.Mutex
	onFetch      func()
	initInfo     *relaycommon.RelayInfo
	taskIDs      []string
	fetched      chan string
	blockTaskID  string
	blockStarted chan struct{}
	releaseBlock chan struct{}
	blockOnce    sync.Once
}

type batchPollingAdaptor struct {
	taskPollingFetchAdaptor
	batchCalls int
	batchIDs   []string
	batchKeys  []string
	results    map[string]*BatchTaskResult
}

func (a *batchPollingAdaptor) FetchMode() string { return "batch" }
func (a *batchPollingAdaptor) FetchBatchTasks(_ string, key string, tasks []*model.Task, _ string) (*http.Response, error) {
	a.batchKeys = append(a.batchKeys, key)
	if a.onFetch != nil {
		a.onFetch()
	}
	a.batchCalls++
	a.batchIDs = a.batchIDs[:0]
	for _, task := range tasks {
		a.batchIDs = append(a.batchIDs, task.GetUpstreamTaskID())
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte(`{}`)))}, nil
}
func (a *batchPollingAdaptor) ParseBatchResult(_ []*model.Task, _ *http.Response, _ []byte) (map[string]*BatchTaskResult, error) {
	if a.results != nil {
		return a.results, nil
	}
	results := make(map[string]*BatchTaskResult, len(a.batchIDs))
	for _, taskID := range a.batchIDs {
		results[taskID] = &BatchTaskResult{TaskInfo: relaycommon.TaskInfo{TaskID: taskID, Status: model.TaskStatusInProgress, Url: "https://example.com/result"}}
	}
	return results, nil
}

func (a *taskPollingFetchAdaptor) Init(info *relaycommon.RelayInfo) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initInfo = info
}
func (a *taskPollingFetchAdaptor) initChannelMeta() *relaycommon.ChannelMeta {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initInfo == nil {
		return nil
	}
	return a.initInfo.ChannelMeta
}

func (a *taskPollingFetchAdaptor) FetchTask(_ string, _ string, task *model.Task, _ string) (*http.Response, error) {
	if a.onFetch != nil {
		a.onFetch()
	}
	taskID := ""
	if task != nil {
		taskID = task.GetUpstreamTaskID()
	}
	if taskID == a.blockTaskID && a.releaseBlock != nil {
		a.blockOnce.Do(func() {
			if a.blockStarted != nil {
				close(a.blockStarted)
			}
		})
		<-a.releaseBlock
	}

	a.mu.Lock()
	a.taskIDs = append(a.taskIDs, taskID)
	a.mu.Unlock()
	if a.fetched != nil {
		select {
		case a.fetched <- taskID:
		default:
		}
	}

	response := taskdto.TaskResponse[model.Task]{
		Code: taskdto.TaskSuccessCode,
		Data: model.Task{
			TaskID:   taskID,
			Status:   model.TaskStatusInProgress,
			Progress: "30%",
		},
	}
	responseBody, err := common.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(responseBody)),
	}, nil
}

func (a *taskPollingFetchAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	return &relaycommon.TaskInfo{Status: model.TaskStatusInProgress}, nil
}

func (a *taskPollingFetchAdaptor) AdjustBillingOnComplete(_ *model.Task, _ *relaycommon.TaskInfo) int {
	return 0
}

func (a *taskPollingFetchAdaptor) fetchCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.taskIDs)
}

func (a *taskPollingFetchAdaptor) fetchedTaskIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.taskIDs...)
}

func TestRedactVideoResponseBodyPreservesPollingPayloadShape(t *testing.T) {
	rawVideo := strings.Repeat("a", 300)
	body, err := common.Marshal(map[string]any{
		"done": true,
		"name": "operations/provider-task",
		"response": map[string]any{
			"bytesBase64Encoded": "secret-bytes",
			"video":              rawVideo,
			"videos": []any{
				map[string]any{
					"bytesBase64Encoded": "other-secret-bytes",
					"mimeType":           "video/mp4",
					"uri":                "https://media.example/video.mp4",
				},
			},
		},
	})
	require.NoError(t, err)

	var stored map[string]any
	require.NoError(t, common.Unmarshal(redactVideoResponseBody(body), &stored))
	assert.Equal(t, true, stored["done"])
	assert.Equal(t, "operations/provider-task", stored["name"])
	response, ok := stored["response"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, response, "bytesBase64Encoded")
	assert.Equal(t, strings.Repeat("a", 256)+"...", response["video"])
	videos, ok := response["videos"].([]any)
	require.True(t, ok)
	require.Len(t, videos, 1)
	video, ok := videos[0].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, video, "bytesBase64Encoded")
	assert.Equal(t, "video/mp4", video["mimeType"])
	assert.Equal(t, "https://media.example/video.mp4", video["uri"])
}

func TestRedactVideoResponseBodyDropsInteractionInlineVideo(t *testing.T) {
	body := []byte(`{"id":"int_1","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","data":"` + strings.Repeat("a", 1024) + `"},{"type":"text","text":"done"}]}]}`)

	var stored map[string]any
	require.NoError(t, common.Unmarshal(redactVideoResponseBody(body), &stored))
	content := stored["steps"].([]any)[0].(map[string]any)["content"].([]any)
	assert.Equal(t, map[string]any{"type": "video", "mime_type": "video/mp4"}, content[0])
	assert.Equal(t, "done", content[1].(map[string]any)["text"])
}

func TestRedactVideoResponseBodyKeepsUntouchedBytes(t *testing.T) {
	body := []byte(`{"name":"op","response":{"videos":[{"uri":"u","bytesBase64Encoded":"x"}],"durationSeconds":8.0,"bytesBase64Encoded":"y"},"done":true}`)

	assert.Equal(t, `{"name":"op","response":{"videos":[{"uri":"u"}],"durationSeconds":8.0},"done":true}`, string(redactVideoResponseBody(body)))
}

func seedTaskPollingChannel(t *testing.T, id int, disableSleep bool) {
	t.Helper()
	ch := &model.Channel{
		Id:     id,
		Type:   constant.ChannelTypeKling,
		Name:   "polling_channel",
		Key:    "sk-test",
		Status: common.ChannelStatusEnabled,
	}
	if disableSleep {
		ch.SetOtherSettings(dto.ChannelOtherSettings{DisableTaskPollingSleep: true})
	}
	require.NoError(t, model.DB.Create(ch).Error)
}

func seedPollingTask(t *testing.T, channelID int, publicID string, upstreamID string) *model.Task {
	t.Helper()
	task := &model.Task{
		TaskID:    publicID,
		Platform:  constant.TaskPlatform("kling"),
		UserId:    1,
		ChannelId: channelID,
		Action:    constant.TaskActionImageToVideo,
		Status:    model.TaskStatusInProgress,
		Progress:  "30%",
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: upstreamID,
		},
	}
	require.NoError(t, model.DB.Create(task).Error)
	return task
}

func TestUpdateVideoTasksDefaultSleepWaitsBetweenTasks(t *testing.T) {
	truncate(t)

	const channelID = 101
	seedTaskPollingChannel(t, channelID, false)
	first := seedPollingTask(t, channelID, "task_public_1", "upstream_1")
	second := seedPollingTask(t, channelID, "task_public_2", "upstream_2")

	adaptor := &taskPollingFetchAdaptor{}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := UpdateVideoTasks(ctx, constant.TaskPlatform("kling"), map[int][]string{
		channelID: {
			first.GetUpstreamTaskID(),
			second.GetUpstreamTaskID(),
		},
	}, map[string]*model.Task{
		first.GetUpstreamTaskID():  first,
		second.GetUpstreamTaskID(): second,
	})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 1, adaptor.fetchCount())
}

func TestPollingPassesExecutingChannelTypeToAdaptor(t *testing.T) {
	truncate(t)
	const channelID = 112
	baseURL := "https://gateway.example"
	gateway := &model.Channel{Id: channelID, Type: constant.ChannelTypeNewAPI, Name: "gateway", Key: "sk-gateway", Status: common.ChannelStatusEnabled, BaseURL: &baseURL}
	gateway.HeaderOverride = common.GetPointer(`{"X-API-Key":"{api_key}"}`)
	gateway.SetOtherSettings(dto.ChannelOtherSettings{DisableTaskPollingSleep: true})
	require.NoError(t, model.DB.Create(gateway).Error)
	task := seedPollingTask(t, channelID, "task_gateway", "upstream_gateway")
	taskChannels := map[int][]string{channelID: {task.GetUpstreamTaskID()}}
	tasks := map[string]*model.Task{task.GetUpstreamTaskID(): task}

	perTask := &taskPollingFetchAdaptor{}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return perTask }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })
	require.NoError(t, UpdateVideoTasks(context.Background(), constant.TaskPlatform("kling"), taskChannels, tasks))
	meta := perTask.initChannelMeta()
	require.NotNil(t, meta, "per-task polling initializes the adaptor with channel metadata")
	assert.Equal(t, constant.ChannelTypeNewAPI, meta.ChannelType, "the adaptor derives the upstream kind from the channel type")
	assert.Equal(t, channelID, meta.ChannelId)
	assert.Equal(t, baseURL, meta.ChannelBaseUrl)
	assert.Equal(t, map[string]any{"X-API-Key": "{api_key}"}, meta.HeadersOverride)

	batch := &batchPollingAdaptor{}
	require.NoError(t, UpdateBatchTasks(context.Background(), batch, taskChannels, tasks))
	meta = batch.initChannelMeta()
	require.NotNil(t, meta, "batch polling initializes the adaptor with channel metadata")
	assert.Equal(t, constant.ChannelTypeNewAPI, meta.ChannelType)
	assert.Equal(t, channelID, meta.ChannelId)
	assert.Equal(t, baseURL, meta.ChannelBaseUrl)
	assert.Equal(t, map[string]any{"X-API-Key": "{api_key}"}, meta.HeadersOverride)
}

func TestDispatchPlatformUpdateUsesFetchMode(t *testing.T) {
	truncate(t)
	const channelID = 109
	seedTaskPollingChannel(t, channelID, true)
	task := seedPollingTask(t, channelID, "task_batch", "upstream_batch")
	taskChannels := map[int][]string{channelID: {task.GetUpstreamTaskID()}}
	tasks := map[string]*model.Task{task.GetUpstreamTaskID(): task}

	batch := &batchPollingAdaptor{}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return batch }
	DispatchPlatformUpdate(context.Background(), "batch-plugin", taskChannels, tasks)
	assert.Equal(t, 1, batch.batchCalls)
	assert.Equal(t, 0, batch.fetchCount())
	var persisted model.Task
	require.NoError(t, model.DB.First(&persisted, task.ID).Error)
	assert.Equal(t, "https://example.com/result", persisted.GetResultURL())

	perTask := &taskPollingFetchAdaptor{}
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return perTask }
	DispatchPlatformUpdate(context.Background(), "per-task-plugin", taskChannels, tasks)
	assert.Equal(t, 1, perTask.fetchCount())

	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return nil }
	assert.NotPanics(t, func() { DispatchPlatformUpdate(context.Background(), "missing-plugin", taskChannels, tasks) })
	GetTaskAdaptorFunc = previousFactory
}

func TestUpdateBatchTasksSettlesTieredUsageForTerminalStates(t *testing.T) {
	testCases := []struct {
		name        string
		status      model.TaskStatus
		units       float64
		actualQuota int
	}{
		{name: "success with usage", status: model.TaskStatusSuccess, units: 3, actualQuota: 3_000},
		{name: "failure with usage", status: model.TaskStatusFailure, units: 3, actualQuota: 0},
		{name: "success with zero usage", status: model.TaskStatusSuccess, units: 0, actualQuota: 0},
		{name: "failure with zero usage", status: model.TaskStatusFailure, units: 0, actualQuota: 0},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			truncate(t)

			const userID, tokenID, channelID = 41, 41, 141
			const initialQuota, preConsumedQuota = 10_000, 5_000
			const tokenRemain = 8_000
			seedUser(t, userID, initialQuota)
			seedToken(t, tokenID, userID, "sk-batch-tiered", tokenRemain)
			seedTaskPollingChannel(t, channelID, true)

			expression := `tier("actual", u("units"))`
			task := makeTask(userID, channelID, preConsumedQuota, tokenID, BillingSourceWallet, 0)
			task.TaskID = "task_batch_tiered_" + string(testCase.status)
			task.Platform = "batch-plugin"
			task.PrivateData.UpstreamTaskID = "upstream_batch_tiered_" + string(testCase.status)
			task.SetData(map[string]any{"provider_payload": "must-be-preserved"})
			task.PrivateData.BillingContext.TieredSnapshot = &billingexpr.BillingSnapshot{
				ExprString:       expression,
				ExprHash:         billingexpr.ExprHashString(expression),
				GroupRatio:       1,
				QuotaPerUnit:     1_000,
				ExprVersion:      1,
				TaskUsageBilling: true,
			}
			require.NoError(t, model.DB.Create(task).Error)

			upstreamID := task.GetUpstreamTaskID()
			reason := ""
			if testCase.status == model.TaskStatusFailure {
				reason = "upstream failed"
			}
			result := &BatchTaskResult{TaskInfo: relaycommon.TaskInfo{
				TaskID:     upstreamID,
				Status:     string(testCase.status),
				Reason:     reason,
				UsageFacts: map[string]any{"units": testCase.units},
			}}
			adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{upstreamID: result}}
			taskIDs := []string{upstreamID}
			taskMap := map[string]*model.Task{upstreamID: task}

			require.NoError(t, UpdateBatchTasks(context.Background(), adaptor, map[int][]string{channelID: taskIDs}, taskMap))

			var persisted model.Task
			require.NoError(t, model.DB.First(&persisted, task.ID).Error)
			assert.Equal(t, testCase.status, persisted.Status)
			assert.Equal(t, testCase.actualQuota, persisted.Quota)
			var persistedData map[string]any
			require.NoError(t, common.Unmarshal(persisted.Data, &persistedData))
			assert.Equal(t, "must-be-preserved", persistedData["provider_payload"])
			assert.Equal(t, initialQuota+(preConsumedQuota-testCase.actualQuota), getUserQuota(t, userID))
			assert.Equal(t, tokenRemain+(preConsumedQuota-testCase.actualQuota), getTokenRemainQuota(t, tokenID))
			assert.Equal(t, int64(1), countLogs(t))
			if testCase.status == model.TaskStatusFailure {
				log := getLastLog(t)
				require.NotNil(t, log)
				assert.Equal(t, model.LogTypeRefund, log.Type)
			}

			// A duplicate terminal response must not settle the same task twice.
			require.NoError(t, UpdateBatchTasks(context.Background(), adaptor, map[int][]string{channelID: taskIDs}, taskMap))
			assert.Equal(t, initialQuota+(preConsumedQuota-testCase.actualQuota), getUserQuota(t, userID))
			assert.Equal(t, int64(1), countLogs(t))
		})
	}
}

func TestUpdateBatchTasksRefundsFailedTieredTask(t *testing.T) {
	truncate(t)

	const userID, tokenID, channelID = 43, 43, 143
	const initialQuota, preConsumedQuota, tokenRemain = 10_000, 5_000, 8_000
	seedUser(t, userID, initialQuota)
	seedToken(t, tokenID, userID, "sk-batch-tiered-refund", tokenRemain)
	seedTaskPollingChannel(t, channelID, true)

	expression := `tier("actual", u("units"))`
	task := makeTask(userID, channelID, preConsumedQuota, tokenID, BillingSourceWallet, 0)
	task.TaskID = "task_batch_tiered_refund"
	task.Platform = "batch-plugin"
	task.PrivateData.UpstreamTaskID = "upstream_batch_tiered_refund"
	task.PrivateData.BillingContext.TieredSnapshot = &billingexpr.BillingSnapshot{
		ExprString:       expression,
		ExprHash:         billingexpr.ExprHashString(expression),
		GroupRatio:       1,
		QuotaPerUnit:     1_000,
		ExprVersion:      1,
		TaskUsageBilling: true,
		UsageFacts:       map[string]any{"units": float64(5)},
		EstimatedTier:    "actual",
	}
	require.NoError(t, model.DB.Create(task).Error)

	upstreamID := task.GetUpstreamTaskID()
	adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		upstreamID: {TaskInfo: relaycommon.TaskInfo{
			TaskID:     upstreamID,
			Status:     model.TaskStatusFailure,
			Reason:     "upstream failed",
			UsageFacts: map[string]any{"units": float64(5)},
		}},
	}}
	require.NoError(t, UpdateBatchTasks(context.Background(), adaptor, map[int][]string{channelID: {upstreamID}}, map[string]*model.Task{upstreamID: task}))

	var persisted model.Task
	require.NoError(t, model.DB.First(&persisted, task.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, persisted.Status)
	assert.Zero(t, persisted.Quota)
	assert.Equal(t, initialQuota+preConsumedQuota, getUserQuota(t, userID))
	assert.Equal(t, tokenRemain+preConsumedQuota, getTokenRemainQuota(t, tokenID))

	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, model.LogTypeRefund, log.Type)
	assert.Equal(t, preConsumedQuota, log.Quota)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
	assert.Equal(t, "tiered_expr", other["billing_mode"])
	assert.Equal(t, "actual", other["matched_tier"])
	facts, ok := other["usage_facts"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"units": float64(5)}, facts)
}

func TestUpdateBatchTasksRefundsFailedTaskWithoutUsageSettlement(t *testing.T) {
	truncate(t)

	const userID, tokenID, channelID = 42, 42, 142
	const initialQuota, preConsumedQuota, tokenRemain = 10_000, 4_000, 7_000
	seedUser(t, userID, initialQuota)
	seedToken(t, tokenID, userID, "sk-batch-refund", tokenRemain)
	seedTaskPollingChannel(t, channelID, true)

	task := makeTask(userID, channelID, preConsumedQuota, tokenID, BillingSourceWallet, 0)
	task.TaskID = "task_batch_refund"
	task.Platform = "batch-plugin"
	task.Properties.OriginModelName = "missing-batch-token-price"
	task.PrivateData.UpstreamTaskID = "upstream_batch_refund"
	task.PrivateData.BillingContext.OriginModelName = "missing-batch-token-price"
	require.NoError(t, model.DB.Create(task).Error)

	upstreamID := task.GetUpstreamTaskID()
	adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		upstreamID: {TaskInfo: relaycommon.TaskInfo{TaskID: upstreamID, Status: model.TaskStatusFailure, Reason: "upstream failed", TotalTokens: 123}},
	}}
	require.NoError(t, UpdateBatchTasks(context.Background(), adaptor, map[int][]string{channelID: {upstreamID}}, map[string]*model.Task{upstreamID: task}))

	assert.Equal(t, initialQuota+preConsumedQuota, getUserQuota(t, userID))
	assert.Equal(t, tokenRemain+preConsumedQuota, getTokenRemainQuota(t, tokenID))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, model.LogTypeRefund, log.Type)
}

func TestUpdateVideoTasksCanSkipPollingSleepPerChannel(t *testing.T) {
	truncate(t)

	const channelID = 102
	seedTaskPollingChannel(t, channelID, true)
	first := seedPollingTask(t, channelID, "task_public_3", "upstream_3")
	second := seedPollingTask(t, channelID, "task_public_4", "upstream_4")

	adaptor := &taskPollingFetchAdaptor{}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	err := UpdateVideoTasks(ctx, constant.TaskPlatform("kling"), map[int][]string{
		channelID: {
			first.GetUpstreamTaskID(),
			second.GetUpstreamTaskID(),
		},
	}, map[string]*model.Task{
		first.GetUpstreamTaskID():  first,
		second.GetUpstreamTaskID(): second,
	})

	require.NoError(t, err)
	assert.Equal(t, 2, adaptor.fetchCount())
}

func TestUpdateVideoTasksDefaultSleepDoesNotBlockOtherChannels(t *testing.T) {
	truncate(t)

	const firstChannelID = 201
	const secondChannelID = 202
	seedTaskPollingChannel(t, firstChannelID, false)
	seedTaskPollingChannel(t, secondChannelID, false)
	firstChannelFirst := seedPollingTask(t, firstChannelID, "task_public_5", "upstream_a_1")
	firstChannelSecond := seedPollingTask(t, firstChannelID, "task_public_6", "upstream_a_2")
	secondChannelFirst := seedPollingTask(t, secondChannelID, "task_public_7", "upstream_b_1")
	secondChannelSecond := seedPollingTask(t, secondChannelID, "task_public_8", "upstream_b_2")

	adaptor := &taskPollingFetchAdaptor{}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := UpdateVideoTasks(ctx, constant.TaskPlatform("kling"), map[int][]string{
		firstChannelID: {
			firstChannelFirst.GetUpstreamTaskID(),
			firstChannelSecond.GetUpstreamTaskID(),
		},
		secondChannelID: {
			secondChannelFirst.GetUpstreamTaskID(),
			secondChannelSecond.GetUpstreamTaskID(),
		},
	}, map[string]*model.Task{
		firstChannelFirst.GetUpstreamTaskID():   firstChannelFirst,
		firstChannelSecond.GetUpstreamTaskID():  firstChannelSecond,
		secondChannelFirst.GetUpstreamTaskID():  secondChannelFirst,
		secondChannelSecond.GetUpstreamTaskID(): secondChannelSecond,
	})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ElementsMatch(t, []string{"upstream_a_1", "upstream_b_1"}, adaptor.fetchedTaskIDs())
}

func TestUpdateVideoTasksSlowChannelDoesNotBlockOtherChannels(t *testing.T) {
	truncate(t)

	const slowChannelID = 251
	const fastChannelID = 252
	seedTaskPollingChannel(t, slowChannelID, false)
	seedTaskPollingChannel(t, fastChannelID, true)
	slowTask := seedPollingTask(t, slowChannelID, "task_public_slow", "upstream_slow_1")
	fastFirst := seedPollingTask(t, fastChannelID, "task_public_fast_1", "upstream_fast_parallel_1")
	fastSecond := seedPollingTask(t, fastChannelID, "task_public_fast_2", "upstream_fast_parallel_2")
	slowID := slowTask.GetUpstreamTaskID()
	firstID, secondID := fastFirst.GetUpstreamTaskID(), fastSecond.GetUpstreamTaskID()

	adaptor := &taskPollingFetchAdaptor{
		fetched:      make(chan string, 4),
		blockTaskID:  slowID,
		blockStarted: make(chan struct{}),
		releaseBlock: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseBlockedTask := func() {
		releaseOnce.Do(func() {
			close(adaptor.releaseBlock)
		})
	}
	t.Cleanup(releaseBlockedTask)
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	errCh := make(chan error, 1)
	gopool.Go(func() {
		errCh <- UpdateVideoTasks(context.Background(), constant.TaskPlatform("kling"), map[int][]string{
			slowChannelID: {
				slowID,
			},
			fastChannelID: {
				firstID,
				secondID,
			},
		}, map[string]*model.Task{
			slowID:   slowTask,
			firstID:  fastFirst,
			secondID: fastSecond,
		})
	})

	select {
	case <-adaptor.blockStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("slow channel did not start blocking")
	}

	require.Eventually(t, func() bool {
		fetchedTaskIDs := adaptor.fetchedTaskIDs()
		return len(fetchedTaskIDs) == 2 &&
			fetchedTaskIDs[0] == firstID &&
			fetchedTaskIDs[1] == secondID
	}, 500*time.Millisecond, 10*time.Millisecond)

	releaseBlockedTask()
	require.NoError(t, <-errCh)
	assert.ElementsMatch(t, []string{
		slowID,
		firstID,
		secondID,
	}, adaptor.fetchedTaskIDs())
}

func TestUpdateVideoTasksMixedChannelSleepSettings(t *testing.T) {
	truncate(t)

	const sleepyChannelID = 301
	const fastChannelID = 302
	seedTaskPollingChannel(t, sleepyChannelID, false)
	seedTaskPollingChannel(t, fastChannelID, true)
	sleepyFirst := seedPollingTask(t, sleepyChannelID, "task_public_9", "upstream_sleepy_1")
	sleepySecond := seedPollingTask(t, sleepyChannelID, "task_public_10", "upstream_sleepy_2")
	fastFirst := seedPollingTask(t, fastChannelID, "task_public_11", "upstream_fast_1")
	fastSecond := seedPollingTask(t, fastChannelID, "task_public_12", "upstream_fast_2")

	adaptor := &taskPollingFetchAdaptor{}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := UpdateVideoTasks(ctx, constant.TaskPlatform("kling"), map[int][]string{
		sleepyChannelID: {
			sleepyFirst.GetUpstreamTaskID(),
			sleepySecond.GetUpstreamTaskID(),
		},
		fastChannelID: {
			fastFirst.GetUpstreamTaskID(),
			fastSecond.GetUpstreamTaskID(),
		},
	}, map[string]*model.Task{
		sleepyFirst.GetUpstreamTaskID():  sleepyFirst,
		sleepySecond.GetUpstreamTaskID(): sleepySecond,
		fastFirst.GetUpstreamTaskID():    fastFirst,
		fastSecond.GetUpstreamTaskID():   fastSecond,
	})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ElementsMatch(t, []string{"upstream_sleepy_1", "upstream_fast_1", "upstream_fast_2"}, adaptor.fetchedTaskIDs())
}

func TestUpdateSunoTasksStalePollsRefundExactlyOnce(t *testing.T) {
	truncate(t)

	const userID, tokenID, channelID = 401, 401, 401
	const initialUserQuota, initialTokenQuota, taskQuota = 10_000, 6_000, 2_500
	const publicTaskID, upstreamTaskID = "suno_public_refund_once", "suno_upstream_refund_once"

	seedUser(t, userID, initialUserQuota)
	seedToken(t, tokenID, userID, "sk-suno-refund-once", initialTokenQuota)
	baseURL := "https://suno.invalid"
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:      channelID,
		Type:    constant.ChannelTypeSunoAPI,
		Name:    "suno_refund_once",
		Key:     "sk-suno-channel",
		Status:  common.ChannelStatusEnabled,
		BaseURL: &baseURL,
	}).Error)

	task := makeTask(userID, channelID, taskQuota, tokenID, BillingSourceWallet, 0)
	task.TaskID = publicTaskID
	task.Platform = constant.TaskPlatformSuno
	task.Status = model.TaskStatusInProgress
	task.Progress = "50%"
	task.SubmitTime = time.Now().Unix()
	task.PrivateData.UpstreamTaskID = upstreamTaskID
	require.NoError(t, model.DB.Create(task).Error)

	var firstPollTask model.Task
	var staleSecondPollTask model.Task
	require.NoError(t, model.DB.First(&firstPollTask, task.ID).Error)
	require.NoError(t, model.DB.First(&staleSecondPollTask, task.ID).Error)

	adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		upstreamTaskID: {TaskInfo: relaycommon.TaskInfo{
			TaskID: upstreamTaskID,
			Status: model.TaskStatusFailure,
			Reason: "upstream failed",
		}},
	}}
	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	require.NoError(t, updateBatchTasks(context.Background(), adaptor, channelID, []string{upstreamTaskID}, map[string]*model.Task{
		upstreamTaskID: &firstPollTask,
	}))
	require.NoError(t, updateBatchTasks(context.Background(), adaptor, channelID, []string{upstreamTaskID}, map[string]*model.Task{
		upstreamTaskID: &staleSecondPollTask,
	}))

	var reloaded model.Task
	require.NoError(t, model.DB.First(&reloaded, task.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, reloaded.Status)
	assert.Zero(t, reloaded.Quota)
	assert.Equal(t, initialUserQuota+taskQuota, getUserQuota(t, userID))
	assert.Equal(t, initialTokenQuota+taskQuota, getTokenRemainQuota(t, tokenID))
	assert.Equal(t, int64(1), countLogs(t))
}

func useTaskPollingDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db := useProviderPluginDatabase(t)
	tables := []any{&model.Task{}, &model.Token{}, &model.UserSubscription{}}
	require.NoError(t, db.AutoMigrate(tables...))
	t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(tables...)) })
	// Optional separate log database of the same dialect and test-only prefix.
	if dsn := os.Getenv("TEST_TASK_LOG_DSN"); dsn != "" {
		var driver gorm.Dialector
		switch common.MainDatabaseType() {
		case common.DatabaseTypeMySQL:
			driver = mysql.Open(dsn)
		case common.DatabaseTypePostgreSQL:
			driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
		case common.DatabaseTypeSQLite:
			driver = sqlite.Open(dsn)
		}
		logDB, err := gorm.Open(driver, &gorm.Config{NamingStrategy: db.NamingStrategy})
		require.NoError(t, err)
		conn, err := logDB.DB()
		require.NoError(t, err)
		conn.SetMaxOpenConns(1)
		t.Cleanup(func() { assert.NoError(t, conn.Close()) })
		model.LOG_DB = logDB
		t.Log("using separate log database")
	}
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	t.Cleanup(func() { require.NoError(t, model.LOG_DB.Migrator().DropTable(&model.Log{})) })
	return db
}

func TestRunTaskPollingOnceLocalFailures(t *testing.T) {
	db := useTaskPollingDatabase(t)
	factory, report := GetTaskAdaptorFunc, ReportTaskFunc
	oldTimeout, oldLimit := constant.TaskTimeoutMinutes, constant.TaskQueryLimit
	constant.TaskTimeoutMinutes, constant.TaskQueryLimit = 0, 100
	t.Cleanup(func() {
		GetTaskAdaptorFunc, ReportTaskFunc = factory, report
		constant.TaskTimeoutMinutes, constant.TaskQueryLimit = oldTimeout, oldLimit
	})
	seedUser(t, 1, 900)
	seedTaskPollingChannel(t, 71, true)
	seedChargedAccounting(t, 1, 71, 0, 100, 1)
	var reports []int64
	ReportTaskFunc = func(task *model.Task) { reports = append(reports, task.ID) }
	batch := &batchPollingAdaptor{}
	video := &taskPollingFetchAdaptor{}
	GetTaskAdaptorFunc = func(platform constant.TaskPlatform) TaskPollingAdaptor {
		if platform == "batch" {
			return batch
		}
		return video
	}
	missing := makeTask(1, 71, 100, 0, BillingSourceWallet, 0)
	missing.TaskID, missing.Platform = "", "batch"
	missing.PrivateData.RequestPlugins = &model.TaskRequestPlugins{Instances: []string{"audit"}}
	require.NoError(t, db.Create(missing).Error)
	var waiting []*model.Task
	for _, platform := range []constant.TaskPlatform{"batch", "video"} {
		task := makeTask(1, 72, 25, 0, BillingSourceWallet, 0)
		task.TaskID, task.Platform = "waiting_"+string(platform), platform
		task.PrivateData.RequestPlugins = missing.PrivateData.RequestPlugins
		require.NoError(t, db.Create(task).Error)
		waiting = append(waiting, task)
	}
	ctx := context.Background()
	assert.Equal(t, 1, RunTaskPollingOnce(ctx, nil).NullTasksFailed)
	assert.Equal(t, 0, RunTaskPollingOnce(ctx, nil).NullTasksFailed)
	for _, task := range waiting {
		var stored model.Task
		require.NoError(t, db.First(&stored, task.ID).Error)
		assert.EqualValues(t, model.TaskStatusInProgress, stored.Status)
		assert.Zero(t, stored.FinishTime)
		assert.Zero(t, stored.PrivateData.PollFailures)
		assert.Equal(t, 25, stored.Quota)
		require.NotNil(t, stored.PrivateData.PollRetry)
		assert.Equal(t, "channel_missing", stored.PrivateData.PollRetry.Class)
		assert.Equal(t, 1, stored.PrivateData.PollRetry.Count)
		assert.Positive(t, stored.PrivateData.PollRetry.NextAt)
		// Move the deadline into the past without sleeping.
		stored.PrivateData.PollRetry.NextAt = 1
		require.NoError(t, stored.UpdatePrivateData())
	}
	assert.Equal(t, []int64{missing.ID}, reports)
	assert.Equal(t, 1000, getUserQuota(t, 1))
	assert.Zero(t, getTaskQuota(t, missing.ID))
	assert.EqualValues(t, 1, countLogs(t))
	seedTaskPollingChannel(t, 72, true)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 72).Update("status", common.ChannelStatusManuallyDisabled).Error)
	RunTaskPollingOnce(ctx, nil)
	assert.Zero(t, batch.batchCalls)
	assert.Zero(t, video.fetchCount())
	for _, task := range waiting {
		var stored model.Task
		require.NoError(t, db.First(&stored, task.ID).Error)
		require.NotNil(t, stored.PrivateData.PollRetry)
		assert.Equal(t, "channel_disabled", stored.PrivateData.PollRetry.Class)
		stored.PrivateData.PollRetry.NextAt = 1
		require.NoError(t, stored.UpdatePrivateData())
	}
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 72).Update("status", common.ChannelStatusEnabled).Error)
	RunTaskPollingOnce(ctx, nil)
	for _, task := range waiting {
		var stored model.Task
		require.NoError(t, db.First(&stored, task.ID).Error)
		assert.Nil(t, stored.PrivateData.PollRetry)
	}
	assert.Equal(t, 1, batch.batchCalls)
	assert.Equal(t, 1, video.fetchCount())
	assert.Equal(t, []int64{missing.ID}, reports)
}

func seedAccountPollingChannel(t *testing.T, id int) {
	t.Helper()
	ch := model.Channel{Id: id, Type: constant.ChannelTypeTaskPlugin, Name: "account polling", Status: common.ChannelStatusEnabled,
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2},
		Key: `{"type":"plugin_credential","plugin":"fixture","account_id":"first"}
{"type":"plugin_credential","plugin":"fixture","account_id":"second"}`}
	ch.SetSetting(dto.ChannelSettings{TaskPluginKey: "fixture"})
	ch.SetOtherSettings(dto.ChannelOtherSettings{DisableTaskPollingSleep: true})
	require.NoError(t, model.DB.Create(&ch).Error)
}

func TestRunTaskPollingOnceScopesUpstreamIDs(t *testing.T) {
	useTaskPollingDatabase(t)
	previousFactory, previousLimit, previousTimeout := GetTaskAdaptorFunc, constant.TaskQueryLimit, constant.TaskTimeoutMinutes
	constant.TaskQueryLimit, constant.TaskTimeoutMinutes = 1, 0
	t.Cleanup(func() {
		GetTaskAdaptorFunc, constant.TaskQueryLimit, constant.TaskTimeoutMinutes = previousFactory, previousLimit, previousTimeout
	})
	seedAccountPollingChannel(t, 81)
	seedAccountPollingChannel(t, 82)
	batch := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		"shared":   {TaskInfo: relaycommon.TaskInfo{Status: model.TaskStatusSuccess}},
		"conflict": {TaskInfo: relaycommon.TaskInfo{Status: model.TaskStatusSuccess}},
	}}
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return batch }
	for _, tc := range []struct {
		channel                   int
		account, public, upstream string
	}{
		{82, "first", "four", "conflict"}, {82, "first", "five", "conflict"},
		{81, "first", "one", "shared"}, {81, "second", "two", "shared"},
		{82, "first", "three", "shared"},
	} {
		task := seedPollingTask(t, tc.channel, tc.public, tc.upstream)
		task.PrivateData.CredentialAccount = tc.account
		require.NoError(t, task.UpdatePrivateData())
	}
	// A conflict crossing a page boundary must not settle either row or
	// starve the unrelated accounts that follow them.
	for range 5 {
		RunTaskPollingOnce(context.Background(), nil)
	}
	assert.Equal(t, 3, batch.batchCalls)
	var tasks []model.Task
	require.NoError(t, model.DB.Order("id").Find(&tasks).Error)
	require.Len(t, tasks, 5)
	for _, task := range tasks {
		if task.GetUpstreamTaskID() == "shared" {
			assert.EqualValues(t, model.TaskStatusSuccess, task.Status, task.TaskID)
		} else {
			assert.EqualValues(t, model.TaskStatusInProgress, task.Status, task.TaskID)
		}
	}
}

func TestTaskPollingPinnedBatchIdentities(t *testing.T) {
	db := useTaskPollingDatabase(t)
	ch := model.Channel{Type: constant.ChannelTypeNewAPI, Name: "gateway", Key: "first\nsecond", Status: common.ChannelStatusEnabled,
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
	require.NoError(t, db.Create(&ch).Error)
	first := seedPollingTask(t, ch.Id, "task-a", "shared")
	second := seedPollingTask(t, ch.Id, "task-b", "shared")
	first.PrivateData.Key, second.PrivateData.Key = "first", "second"
	require.NoError(t, first.UpdatePrivateData())
	require.NoError(t, second.UpdatePrivateData())
	adapter := &batchPollingAdaptor{}
	require.NoError(t, updateBatchTasks(t.Context(), adapter, ch.Id, []string{"a", "b"}, map[string]*model.Task{"a": first, "b": second}))
	assert.Equal(t, []string{"first", "second"}, adapter.batchKeys)
	assert.True(t, CanPollTaskNow(t.Context(), first))
	assert.True(t, CanPollTaskNow(t.Context(), second))

	// A legacy row without a saved token can resolve to the same single
	// credential as a new task. It is not an independent identity.
	single := model.Channel{Type: constant.ChannelTypeNewAPI, Name: "single", Key: "current", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&single).Error)
	pinned := seedPollingTask(t, single.Id, "pinned", "reused")
	pinned.PrivateData.Key = single.Key
	require.NoError(t, pinned.UpdatePrivateData())
	legacy := seedPollingTask(t, single.Id, "legacy", "reused")
	assert.False(t, CanPollTaskNow(t.Context(), pinned))
	assert.False(t, CanPollTaskNow(t.Context(), legacy))
}

func TestTaskPollingLateIdentityConflict(t *testing.T) {
	db := useTaskPollingDatabase(t)
	seedTaskPollingChannel(t, 89, true)
	first := seedPollingTask(t, 89, "first", "reused")
	require.True(t, CanPollTaskNow(t.Context(), first))
	// A second submission arrives while the first query awaits its upstream.
	peer := *first
	peer.ID, peer.UserId, peer.TaskID = 0, 2, "second"
	require.NoError(t, peer.InsertWithContext(t.Context()))
	stale := *first
	progress := &relaycommon.TaskInfo{Status: model.TaskStatusInProgress, Progress: "90%"}
	require.NoError(t, ApplyVideoTaskResult(t.Context(), &scriptedPollingAdaptor{}, &stale, progress, []byte(`{"preview":"private"}`)))
	assert.True(t, stale.PollingQuarantined())
	assert.Empty(t, stale.Data)
	result := &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Url: "https://example.test/private.mp4"}
	require.NoError(t, ApplyVideoTaskResult(t.Context(), &scriptedPollingAdaptor{}, first, result, []byte(`{"status":"SUCCESS"}`)))
	assert.True(t, first.PollingQuarantined())
	assert.Empty(t, first.GetResultURL())
	for _, id := range []int64{first.ID, peer.ID} {
		var stored model.Task
		require.NoError(t, db.First(&stored, id).Error)
		assert.True(t, stored.PollingQuarantined())
		assert.EqualValues(t, model.TaskStatusInProgress, stored.Status)
		assert.Empty(t, stored.GetResultURL())
		assert.Empty(t, stored.Data)
		assert.Nil(t, stored.PrivateData.FinalBilling)
		assert.False(t, CanPollTaskNow(t.Context(), &stored))
	}
}

func TestTaskPollingStaticPluginKeyIdentity(t *testing.T) {
	db := useTaskPollingDatabase(t)
	ch := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "static", Key: "one\ntwo", Status: common.ChannelStatusEnabled,
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
	require.NoError(t, db.Create(&ch).Error)
	var tasks []*model.Task
	for _, key := range []string{"one", "two"} {
		task := model.InitTask("vendor", &relaycommon.RelayInfo{UserId: 1, ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: ch.Type, ChannelId: ch.Id, ApiKey: key,
		}})
		task.PrivateData.UpstreamTaskID = "shared"
		require.NoError(t, task.InsertWithContext(t.Context()))
		tasks = append(tasks, task)
	}
	// Reordering cannot change the selected identity or merge two distinct accounts.
	require.NoError(t, db.Model(&ch).Update("key", "two\none").Error)
	adapter := &batchPollingAdaptor{}
	require.NoError(t, updateBatchTasks(t.Context(), adapter, ch.Id, []string{"a", "b"}, map[string]*model.Task{"a": tasks[0], "b": tasks[1]}))
	assert.Equal(t, []string{"one", "two"}, adapter.batchKeys)
	assert.True(t, CanPollTaskNow(t.Context(), tasks[0]))
	assert.True(t, CanPollTaskNow(t.Context(), tasks[1]))

	pinned := tasks[0]
	for _, keys := range []string{"two\none", "two\nthree", "one\none"} {
		ch.Key = keys
		ch.ChannelInfo.MultiKeyStatusList = map[int]int{1: common.ChannelStatusManuallyDisabled}
		if keys == "one\none" {
			ch.ChannelInfo.MultiKeyStatusList = nil
		}
		key, err := ch.TaskPollingKey(pinned)
		require.ErrorIs(t, err, model.ErrPollingKeyRevoked)
		assert.Empty(t, key)
	}

	legacy := seedPollingTask(t, ch.Id, "unbound", "legacy")
	require.NoError(t, updateBatchTasks(t.Context(), adapter, ch.Id, []string{"legacy"}, map[string]*model.Task{"legacy": legacy}))
	assert.Equal(t, 2, adapter.batchCalls)
	require.NoError(t, db.First(legacy, legacy.ID).Error)
	require.NotNil(t, legacy.PrivateData.PollRetry)
	assert.Equal(t, "credential_revoked", legacy.PrivateData.PollRetry.Class)
	assert.Zero(t, legacy.PrivateData.PollFailures)
	assert.EqualValues(t, model.TaskStatusInProgress, legacy.Status)
}

func TestTaskPollingGatewayResponseIdentity(t *testing.T) {
	db := useTaskPollingDatabase(t)
	ch := model.Channel{Type: constant.ChannelTypeNewAPI, Name: "gateway", Key: "current", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&ch).Error)
	task := seedPollingTask(t, ch.Id, "public", "upstream")
	tasks := map[string]*model.Task{"upstream": task}
	adaptor := &scriptedPollingAdaptor{body: []byte(`{"code":"success","data":{"id":1,"platform":"kling","task_id":"other","status":"SUCCESS","result_url":"https://example.test/other"}}`)}
	require.NoError(t, updateVideoSingleTask(t.Context(), adaptor, &ch, "upstream", tasks))
	assert.EqualValues(t, model.TaskStatusInProgress, task.Status)
	assert.Empty(t, task.GetResultURL())
	assert.Equal(t, 1, task.PrivateData.PollFailures)
	// A legacy gateway can omit its internal row ID, platform and result_url.
	adaptor.body = []byte(`{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","fail_reason":"https://example.test/video"}}`)
	require.NoError(t, updateVideoSingleTask(t.Context(), adaptor, &ch, "upstream", tasks))
	assert.EqualValues(t, model.TaskStatusSuccess, task.Status)
	assert.Equal(t, "https://example.test/video", task.GetResultURL())
}

func TestTaskPollingGatewaySuccessHonorsPluginFailureOnEmptyArtifact(t *testing.T) {
	testCases := []struct {
		name             string
		body             string
		parsed           *relaycommon.TaskInfo
		wantStatus       model.TaskStatus
		wantURL          string
		wantReason       string
		wantRefund       bool
		wantPollFailures int
	}{
		{
			name:       "empty result_url with plugin FAILURE marks failed and refunds",
			body:       `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","data":{"name":"op","done":true,"response":{"videos":[]}}}}`,
			parsed:     &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "video operation completed without a video"},
			wantStatus: model.TaskStatusFailure,
			wantReason: "video operation completed without a video",
			wantRefund: true,
		},
		{
			name:             "empty result_url with non-empty data and plugin UNKNOWN records poll failure instead of settling",
			body:             `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","data":{"status":"Success","file_id":""}}}`,
			parsed:           &relaycommon.TaskInfo{Status: model.TaskStatusUnknown, Reason: "upstream reported success without output url"},
			wantStatus:       model.TaskStatusInProgress,
			wantPollFailures: 1,
		},
		{
			name:             "empty result_url with non-empty data and empty plugin status records poll failure instead of settling",
			body:             `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","data":[{"id":"song-1"}]}}`,
			parsed:           &relaycommon.TaskInfo{Status: "", Reason: "missing inner status"},
			wantStatus:       model.TaskStatusInProgress,
			wantPollFailures: 1,
		},
		{
			name:             "empty result_url with non-empty data and unrecognized plugin status records poll failure instead of settling",
			body:             `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","data":{"status":"BOGUS"}}}`,
			parsed:           &relaycommon.TaskInfo{Status: "BOGUS", Reason: "unrecognized inner status"},
			wantStatus:       model.TaskStatusInProgress,
			wantPollFailures: 1,
		},
		{
			name:       "empty result_url with omitted data ignores plugin UNKNOWN for legacy inline responses",
			body:       `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS"}}`,
			parsed:     &relaycommon.TaskInfo{Status: model.TaskStatusUnknown, Reason: "unrecognized operation state"},
			wantStatus: model.TaskStatusSuccess,
		},
		{
			name:       "non-empty result_url ignores plugin FAILURE on redacted payload",
			body:       `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","result_url":"https://gateway.example/video.mp4","data":{"name":"op","done":true,"response":{"videos":[{"mimeType":"video/mp4"}]}}}}`,
			parsed:     &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "video operation completed without a video"},
			wantStatus: model.TaskStatusSuccess,
			wantURL:    "https://gateway.example/video.mp4",
		},
		{
			name:       "non-empty result_url ignores plugin UNKNOWN when data is omitted",
			body:       `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","result_url":"https://gateway.example/video.mp4"}}`,
			parsed:     &relaycommon.TaskInfo{Status: model.TaskStatusUnknown, Reason: "unrecognized operation state"},
			wantStatus: model.TaskStatusSuccess,
			wantURL:    "https://gateway.example/video.mp4",
		},
		{
			name:       "empty result_url with legacy fail_reason URL ignores plugin FAILURE",
			body:       `{"code":"success","data":{"task_id":"upstream","status":"SUCCESS","fail_reason":"https://example.test/legacy.mp4"}}`,
			parsed:     &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "unrecognized"},
			wantStatus: model.TaskStatusSuccess,
			wantURL:    "https://example.test/legacy.mp4",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			truncate(t)
			const userID, tokenID = 620, 620
			const initialQuota, preConsumed, tokenRemain = 10_000, 4_000, 7_000
			seedUser(t, userID, initialQuota)
			seedToken(t, tokenID, userID, "sk-gw-unwrap", tokenRemain)
			ch := model.Channel{Type: constant.ChannelTypeNewAPI, Name: "gateway", Key: "current", Status: common.ChannelStatusEnabled}
			require.NoError(t, model.DB.Create(&ch).Error)

			task := makeTask(userID, ch.Id, preConsumed, tokenID, BillingSourceWallet, 0)
			task.TaskID = "public_gw"
			task.PrivateData.UpstreamTaskID = "upstream"
			require.NoError(t, model.DB.Create(task).Error)

			adaptor := &scriptedPollingAdaptor{
				statusCode: http.StatusOK,
				body:       []byte(tc.body),
				parse:      tc.parsed,
			}
			require.NoError(t, updateVideoSingleTask(t.Context(), adaptor, &ch, "upstream", map[string]*model.Task{"upstream": task}))

			var persisted model.Task
			require.NoError(t, model.DB.First(&persisted, task.ID).Error)
			assert.EqualValues(t, tc.wantStatus, persisted.Status)
			assert.Equal(t, tc.wantPollFailures, persisted.PrivateData.PollFailures)
			if tc.wantURL != "" {
				assert.Equal(t, tc.wantURL, persisted.GetResultURL())
			} else if tc.wantStatus != model.TaskStatusSuccess {
				assert.Empty(t, persisted.PrivateData.ResultURL)
			}
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, persisted.FailReason)
			}
			if tc.wantRefund {
				assert.Equal(t, initialQuota+preConsumed, getUserQuota(t, userID))
				assert.Equal(t, tokenRemain+preConsumed, getTokenRemainQuota(t, tokenID))
				assert.Zero(t, persisted.Quota)
				log := getLastLog(t)
				require.NotNil(t, log)
				assert.Equal(t, model.LogTypeRefund, log.Type)
			} else {
				assert.Equal(t, initialQuota, getUserQuota(t, userID))
				assert.Equal(t, tokenRemain, getTokenRemainQuota(t, tokenID))
			}
		})
	}
}

func TestTaskPollingIdentityConflictSurvivesTimeout(t *testing.T) {
	db := useTaskPollingDatabase(t)
	oldTimeout, oldFactory, oldLimit := constant.TaskTimeoutMinutes, GetTaskAdaptorFunc, constant.TaskQueryLimit
	t.Cleanup(func() {
		constant.TaskTimeoutMinutes, GetTaskAdaptorFunc, constant.TaskQueryLimit = oldTimeout, oldFactory, oldLimit
	})
	constant.TaskTimeoutMinutes, constant.TaskQueryLimit = 60, 1
	adapter := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		"reused": {TaskInfo: relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Url: "https://example.test/other"}},
	}}
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adapter }
	seedTaskPollingChannel(t, 88, true)
	older := seedPollingTask(t, 88, "older", "reused")
	newer := seedPollingTask(t, 88, "newer", "reused")
	require.NoError(t, db.Model(older).Update("submit_time", common.GetTimestamp()-7200).Error)
	require.NoError(t, db.Model(newer).Updates(map[string]any{"submit_time": common.GetTimestamp(), "user_id": 2}).Error)
	RunTaskPollingOnce(t.Context(), nil)
	RunTaskPollingOnce(t.Context(), nil)
	var expired, remaining model.Task
	require.NoError(t, db.First(&expired, older.ID).Error)
	require.NoError(t, db.First(&remaining, newer.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, expired.Status)
	assert.EqualValues(t, model.TaskStatusInProgress, remaining.Status)
	assert.False(t, CanPollTaskNow(t.Context(), &remaining))
	assert.Zero(t, adapter.batchCalls)
	// A worker started before the conflict was discovered cannot publish a stale result.
	newer.Status = model.TaskStatusSuccess
	won, err := newer.UpdateWithStatus(model.TaskStatusInProgress)
	require.NoError(t, err)
	assert.False(t, won)
	assert.False(t, model.HasUnfinishedSyncTasks(), "an isolated task must not trigger repeated upstream polls")
	require.NoError(t, db.Model(newer).Update("submit_time", common.GetTimestamp()-7200).Error)
	require.True(t, model.HasUnfinishedSyncTasks(), "the scheduler must still wake up to expire the last isolated task")
	RunTaskPollingOnce(t.Context(), nil)
	require.NoError(t, db.First(&remaining, newer.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, remaining.Status)
	assert.False(t, model.HasUnfinishedSyncTasks())
	assert.Zero(t, adapter.batchCalls)
}

func TestUpdateBatchTasksPreservesFailedSettlementForReview(t *testing.T) {
	db := useTaskPollingDatabase(t)
	seedTaskPollingChannel(t, 75, true)
	seedUser(t, 1, 900)
	for _, tc := range []struct {
		stage                         string
		status                        string
		target, wantQuota, wantWallet int
	}{
		{"funding", model.TaskStatusSuccess, 140, 100, 900},
		{"missing_subscription", model.TaskStatusFailure, 0, 100, 900},
		{"unconfirmed_submit", model.TaskStatusFailure, 0, 100, 900},
		{"user_usage", model.TaskStatusFailure, 0, 0, 1000},
		{"channel_usage", model.TaskStatusFailure, 0, 0, 1000},
		{"token", model.TaskStatusFailure, 0, 0, 1000},
		{"log", model.TaskStatusSuccess, 60, 60, 940},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("quota", 900).Error)
			task := makeTask(1, 75, 100, 0, BillingSourceWallet, 0)
			task.TaskID = tc.stage
			seedChargedAccounting(t, 1, 75, 0, 100, 1)
			wantError := tc.stage + "_error"
			switch tc.stage {
			case "missing_subscription":
				task.PrivateData.BillingSource = BillingSourceSubscription
				wantError = "funding_error"
			case "unconfirmed_submit":
				task.PrivateData.SubmitBilling = &model.TaskSubmitBilling{State: model.TaskSubmitQueued, TargetQuota: 100}
			case "user_usage", "channel_usage":
				task.PrivateData.SubmitBilling = &model.TaskSubmitBilling{State: model.TaskSubmitSettled, TargetQuota: 100, ConfirmedQuota: new(100), AccountingErrors: []string{tc.stage}}
				if tc.stage == "user_usage" {
					require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("used_quota", 0).Error)
				} else {
					require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 75).Update("used_quota", 0).Error)
				}
			case "funding":
				// Subscription overrun now caps AmountUsed to AmountTotal (covered by
				// TestRecalculateTaskQuota_SubscriptionOverrunCapsPlan); inject a DB
				// failure on UserSubscription to keep funding_error review covered.
				seedSubscription(t, 12, 1, 1000, 985)
				seedToken(t, 13, 1, "test-subscription", 500)
				task.PrivateData.BillingSource, task.PrivateData.SubscriptionId = BillingSourceSubscription, 12
				task.PrivateData.TokenId = 13
				const callback = "test:fail-subscription-funding"
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "UserSubscription" {
						tx.AddError(errors.New("injected subscription funding error"))
					}
				}))
				t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove(callback)) })
			case "token":
				task.PrivateData.TokenId = 9999
			case "log":
				prev := model.LogSink
				model.LogSink = func(*model.Log) error { return io.ErrClosedPipe }
				t.Cleanup(func() { model.LogSink = prev })
			}
			expr := `tier("meter", u("seconds"))`
			task.PrivateData.BillingContext.TieredSnapshot = &billingexpr.BillingSnapshot{
				ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: 1,
				GroupRatio: 1, QuotaPerUnit: 1, TaskUsageBilling: true, UsageFacts: map[string]any{"seconds": float64(100)},
			}
			require.NoError(t, db.Create(task).Error)
			var stale model.Task
			require.NoError(t, db.First(&stale, task.ID).Error)
			adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
				task.TaskID: {TaskInfo: relaycommon.TaskInfo{Status: tc.status, UsageFacts: map[string]any{"seconds": float64(tc.target)}}},
			}}
			for _, attempt := range []*model.Task{task, &stale} {
				require.NoError(t, updateBatchTasks(context.Background(), adaptor, 75, []string{task.TaskID}, map[string]*model.Task{task.TaskID: attempt}))
			}
			var got model.Task
			require.NoError(t, db.First(&got, task.ID).Error)
			assert.EqualValues(t, tc.status, got.Status)
			assert.Equal(t, tc.wantQuota, got.Quota)
			assert.Equal(t, tc.wantWallet, getUserQuota(t, 1))
			require.NotNil(t, got.PrivateData.FinalBilling)
			assert.Equal(t, wantError, got.PrivateData.FinalBilling.State)
			if tc.stage == "user_usage" || tc.stage == "channel_usage" {
				usage, _ := getUserUsageAccounting(t, 1)
				assert.Zero(t, usage)
				assert.Zero(t, getChannelUsedQuota(t, 75))
			}
			if tc.stage == "funding" {
				assert.Equal(t, float64(100), got.PrivateData.BillingContext.TieredSnapshot.UsageFacts["seconds"])
				var sub model.UserSubscription
				require.NoError(t, db.First(&sub, 12).Error)
				assert.EqualValues(t, 985, sub.AmountUsed)
				assert.Equal(t, 500, getTokenRemainQuota(t, 13))
				assert.EqualValues(t, 100, getChannelUsedQuota(t, 75))
				usage, count := getUserUsageAccounting(t, 1)
				assert.Equal(t, 100, usage)
				assert.Equal(t, 1, count)
				assert.Zero(t, countLogs(t))
			}
			assert.False(t, RefundTaskQuota(context.Background(), &got, "manual retry"))
			assert.Equal(t, tc.wantWallet, getUserQuota(t, 1))
			assert.Equal(t, 100, got.PrivateData.FinalBilling.PreConsumedQuota)
			assert.Equal(t, &tc.target, got.PrivateData.FinalBilling.TargetQuota)
			assert.False(t, model.HasUnfinishedSyncTasks())
		})
	}
}

func TestTaskPollingRevocationBetweenRequests(t *testing.T) {
	db := useTaskPollingDatabase(t)
	for i, mode := range []string{"batch", "single"} {
		t.Run(mode, func(t *testing.T) {
			channelID := 90 + i
			seedAccountPollingChannel(t, channelID)
			first := seedPollingTask(t, channelID, mode+"_a", "a")
			second := seedPollingTask(t, channelID, mode+"_b", "b")
			first.PrivateData.CredentialAccount = "first"
			require.NoError(t, first.UpdatePrivateData())
			second.PrivateData.CredentialAccount = "second"
			require.NoError(t, second.UpdatePrivateData())
			// The retry writer must preserve plugin state updated by a different worker.
			latest := *second
			latest.PrivateData.PluginState = []byte(`{"updated":true}`)
			require.NoError(t, latest.UpdatePrivateData())
			adaptor := &batchPollingAdaptor{}
			adaptor.onFetch = func() {
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channelID).Update("status", common.ChannelStatusManuallyDisabled).Error)
			}
			tasks := map[string]*model.Task{"a": first, "b": second}
			ids := []string{"a", "b"}
			if mode == "batch" {
				_ = updateBatchTasks(context.Background(), adaptor, channelID, ids, tasks)
				assert.Equal(t, 1, adaptor.batchCalls)
			} else {
				prev := GetTaskAdaptorFunc
				GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
				t.Cleanup(func() { GetTaskAdaptorFunc = prev })
				_ = updateVideoTasks(context.Background(), first.Platform, channelID, ids, tasks)
				assert.Equal(t, 1, adaptor.fetchCount())
			}
			var deferred model.Task
			require.NoError(t, db.First(&deferred, second.ID).Error)
			require.NotNil(t, deferred.PrivateData.PollRetry)
			assert.Equal(t, "channel_disabled", deferred.PrivateData.PollRetry.Class)
			assert.JSONEq(t, string(latest.PrivateData.PluginState), string(deferred.PrivateData.PluginState))
		})
	}
}

func TestTaskPollingSnapshotWriteFailure(t *testing.T) {
	db := useTaskPollingDatabase(t)
	seedUser(t, 1, 900)
	seedTaskPollingChannel(t, 77, true)
	seedChargedAccounting(t, 1, 77, 0, 100, 1)
	task := makeTask(1, 77, 100, 0, BillingSourceWallet, 0)
	require.NoError(t, db.Create(task).Error)
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:reject_settled_snapshot", func(tx *gorm.DB) {
		if row, ok := tx.Statement.Model.(*model.Task); ok && row.ID == task.ID && row.Quota == 0 {
			tx.AddError(io.ErrClosedPipe)
		}
	}))
	require.True(t, failUnpollableTask(context.Background(), task, "Task timed out", false))
	var stored model.Task
	require.NoError(t, db.First(&stored, task.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, stored.Status)
	assert.Equal(t, 100, stored.Quota)
	require.NotNil(t, stored.PrivateData.FinalBilling)
	assert.Equal(t, "pending", stored.PrivateData.FinalBilling.State)
	assert.False(t, RefundTaskQuota(context.Background(), &stored, "unconfirmed write"))
	assert.Equal(t, 1000, getUserQuota(t, 1))
	assert.EqualValues(t, 1, countLogs(t))
}

func TestTaskPollingConcurrentTerminalClaims(t *testing.T) {
	db := useTaskPollingDatabase(t)
	seedTaskPollingChannel(t, 76, true)
	seedUser(t, 1, 900)
	seedToken(t, 2, 1, "test-poll-token", 400)
	seedChargedAccounting(t, 1, 76, 2, 100, 1)
	task := makeTask(1, 76, 100, 2, BillingSourceWallet, 0)
	task.PrivateData.RequestPlugins = &model.TaskRequestPlugins{Instances: []string{"audit"}}
	require.NoError(t, db.Create(task).Error)

	oldReport := ReportTaskFunc
	t.Cleanup(func() { ReportTaskFunc = oldReport })
	var reports atomic.Int32
	ReportTaskFunc = func(*model.Task) { reports.Add(1) }
	var batch, timeout model.Task
	require.NoError(t, db.First(&batch, task.ID).Error)
	require.NoError(t, db.First(&timeout, task.ID).Error)
	adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		task.TaskID: {TaskInfo: relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "upstream failure"}},
	}}
	// Both contenders start with the same stale snapshot. Synchronize before
	// the row lock (SQLite shares one connection, so gate outside the transaction).
	var ready sync.WaitGroup
	ready.Add(2)
	sqlite := common.UsingMainDatabase(common.DatabaseTypeSQLite)
	if !sqlite {
		var reads atomic.Int32
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:parallel_terminal", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Model.(*model.Task); ok && reads.Add(1) <= 2 {
				ready.Done()
				ready.Wait()
			}
		}))
	}
	var wg sync.WaitGroup
	var batchErr error
	wg.Go(func() {
		if sqlite {
			ready.Done()
			ready.Wait()
		}
		batchErr = updateBatchTasks(context.Background(), adaptor, 76, []string{task.TaskID}, map[string]*model.Task{task.TaskID: &batch})
	})
	wg.Go(func() {
		if sqlite {
			ready.Done()
			ready.Wait()
		}
		failUnpollableTask(context.Background(), &timeout, "Task timed out", false)
	})
	wg.Wait()
	require.NoError(t, batchErr)
	var stored model.Task
	require.NoError(t, db.First(&stored, task.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, stored.Status)
	assert.Zero(t, stored.Quota)
	assert.Nil(t, stored.PrivateData.FinalBilling)
	assert.Equal(t, 1000, getUserQuota(t, 1))
	assert.Equal(t, 500, getTokenRemainQuota(t, 2))
	assert.EqualValues(t, 1, countLogs(t))
	assert.EqualValues(t, 1, reports.Load())
	assert.Equal(t, stored.FailReason, batch.FailReason)
	assert.Equal(t, stored.FailReason, timeout.FailReason)
}

func TestRunTaskPollingOnceDoesNotRefundHistoricalFailedTask(t *testing.T) {
	truncate(t)

	const userID, initialQuota, taskQuota = 402, 10_000, 1_200
	seedUser(t, userID, initialQuota)

	task := makeTask(userID, 0, taskQuota, 0, BillingSourceWallet, 0)
	task.TaskID = "historical_failed_already_refunded"
	task.Status = model.TaskStatusFailure
	task.Progress = "100%"
	task.SubmitTime = time.Now().Add(-90 * 24 * time.Hour).Unix()
	task.UpdatedAt = time.Now().Add(-time.Minute).Unix()
	require.NoError(t, model.DB.Create(task).Error)

	previousFactory := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor {
		return &taskPollingFetchAdaptor{}
	}
	t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

	summary := RunTaskPollingOnce(context.Background(), nil)

	assert.Zero(t, summary.UnfinishedTasks)
	assert.Equal(t, initialQuota, getUserQuota(t, userID))
	assert.Equal(t, taskQuota, getTaskQuota(t, task.ID))
	assert.Equal(t, int64(0), countLogs(t))
}

func TestRunTaskPollingOnceContinuesAtFullProgress(t *testing.T) {
	previousLimit := constant.TaskQueryLimit
	constant.TaskQueryLimit = 100
	t.Cleanup(func() { constant.TaskQueryLimit = previousLimit })
	for _, action := range []string{constant.TaskActionTextToVideo, constant.TaskActionImageToVideo} {
		for _, progress := range []string{"99%", "100%"} {
			for _, terminal := range []string{model.TaskStatusSuccess, model.TaskStatusFailure} {
				t.Run(action+"/"+progress+"/"+terminal, func(t *testing.T) {
					truncate(t)
					const channelID, userID, initialQuota, taskQuota = 405, 405, 10_000, 1_200
					seedUser(t, userID, initialQuota)
					seedTaskPollingChannel(t, channelID, true)
					task := seedPollingTask(t, channelID, "task_progress", "upstream_progress")
					task.Action = action
					task.UserId = userID
					task.Quota = taskQuota
					task.SubmitTime = time.Now().Unix()
					require.NoError(t, model.DB.Save(task).Error)
					adaptor := &scriptedPollingAdaptor{parse: &relaycommon.TaskInfo{
						TaskID: task.GetUpstreamTaskID(), Status: model.TaskStatusInProgress, Progress: progress,
					}}
					previousFactory := GetTaskAdaptorFunc
					GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
					t.Cleanup(func() { GetTaskAdaptorFunc = previousFactory })

					assert.Equal(t, 1, RunTaskPollingOnce(context.Background(), nil).UnfinishedTasks)
					var persisted model.Task
					require.NoError(t, model.DB.First(&persisted, task.ID).Error)
					assert.EqualValues(t, model.TaskStatusInProgress, persisted.Status)
					assert.Equal(t, progress, persisted.Progress)
					assert.Zero(t, persisted.FinishTime)
					assert.Equal(t, initialQuota, getUserQuota(t, userID))
					assert.Zero(t, countLogs(t))
					require.True(t, model.HasUnfinishedSyncTasks(), "the scheduler must run again even at 100%")

					adaptor.parse = &relaycommon.TaskInfo{TaskID: task.GetUpstreamTaskID(), Status: terminal, Progress: "100%"}
					if terminal == model.TaskStatusFailure {
						adaptor.parse.Reason = "upstream finalization failed"
					}
					assert.Equal(t, 1, RunTaskPollingOnce(context.Background(), nil).UnfinishedTasks)
					require.NoError(t, model.DB.First(&persisted, task.ID).Error)
					assert.EqualValues(t, terminal, persisted.Status)
					assert.NotZero(t, persisted.FinishTime)
					if terminal == model.TaskStatusFailure {
						assert.Zero(t, persisted.Quota)
						assert.Equal(t, initialQuota+taskQuota, getUserQuota(t, userID))
						assert.EqualValues(t, 1, countLogs(t))
					} else {
						assert.Equal(t, taskQuota, persisted.Quota)
						assert.Equal(t, initialQuota, getUserQuota(t, userID))
						assert.Zero(t, countLogs(t))
					}
					quota, logs := getUserQuota(t, userID), countLogs(t)
					assert.False(t, model.HasUnfinishedSyncTasks())
					assert.Zero(t, RunTaskPollingOnce(context.Background(), nil).UnfinishedTasks)
					assert.Equal(t, quota, getUserQuota(t, userID))
					assert.Equal(t, logs, countLogs(t), "terminal tasks must not be settled or refunded again")
				})
			}
		}
	}
}

func TestSweepTimedOutTasksHonorsRefundRolloutBoundary(t *testing.T) {
	truncate(t)

	const (
		userID          = 403
		initialQuota    = 10_000
		legacyTaskQuota = 1_800
		modernTaskQuota = 1_200
	)
	seedUser(t, userID, initialQuota)

	legacyTask := makeTask(userID, 0, legacyTaskQuota, 0, BillingSourceWallet, 0)
	legacyTask.TaskID = "legacy_timeout_without_refund"
	legacyTask.Progress = "50%"
	legacyTask.SubmitTime = 1771718399 // 2026-02-21 23:59:59 UTC
	require.NoError(t, model.DB.Create(legacyTask).Error)

	modernTask := makeTask(userID, 0, modernTaskQuota, 0, BillingSourceWallet, 0)
	modernTask.TaskID = "modern_timeout_with_refund"
	modernTask.Progress = "50%"
	modernTask.SubmitTime = 1771718400 // 2026-02-22 00:00:00 UTC
	require.NoError(t, model.DB.Create(modernTask).Error)

	previousTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 1
	t.Cleanup(func() { constant.TaskTimeoutMinutes = previousTimeout })

	sweepTimedOutTasks(context.Background())

	var reloadedLegacy model.Task
	var reloadedModern model.Task
	require.NoError(t, model.DB.First(&reloadedLegacy, legacyTask.ID).Error)
	require.NoError(t, model.DB.First(&reloadedModern, modernTask.ID).Error)
	assert.EqualValues(t, model.TaskStatusFailure, reloadedLegacy.Status)
	assert.EqualValues(t, model.TaskStatusFailure, reloadedModern.Status)
	assert.Zero(t, reloadedLegacy.Quota)
	assert.Zero(t, reloadedModern.Quota)
	assert.Contains(t, reloadedLegacy.FailReason, "old system")
	assert.Equal(t, "Task timed out", reloadedModern.FailReason)
	assert.Equal(t, initialQuota+modernTaskQuota, getUserQuota(t, userID))
	assert.Equal(t, int64(1), countLogs(t))
}

// TASK_TIMEOUT_MINUTES defaults to 72 hours, the longest a vendor keeps a
// task running (Ark can be configured to 72h, Vidu off-peak runs 48h).
func TestSweepTimedOutTasksAtTheDefaultDeadline(t *testing.T) {
	truncate(t)

	const userID, initialQuota, taskQuota = 404, 10_000, 1_500
	seedUser(t, userID, initialQuota)
	running := makeTask(userID, 0, taskQuota, 0, BillingSourceWallet, 0)
	running.TaskID = "running_for_60_hours"
	running.Progress = "50%"
	running.SubmitTime = time.Now().Add(-60 * time.Hour).Unix()
	require.NoError(t, model.DB.Create(running).Error)
	stuck := makeTask(userID, 0, taskQuota, 0, BillingSourceWallet, 0)
	stuck.TaskID = "running_for_73_hours"
	stuck.Progress = "100%"
	stuck.SubmitTime = time.Now().Add(-73 * time.Hour).Unix()
	require.NoError(t, model.DB.Create(stuck).Error)

	previousTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 4320
	t.Cleanup(func() { constant.TaskTimeoutMinutes = previousTimeout })

	sweepTimedOutTasks(context.Background())

	var reloadedRunning, reloadedStuck model.Task
	require.NoError(t, model.DB.First(&reloadedRunning, running.ID).Error)
	require.NoError(t, model.DB.First(&reloadedStuck, stuck.ID).Error)
	assert.NotEqualValues(t, model.TaskStatusFailure, reloadedRunning.Status)
	assert.Equal(t, taskQuota, reloadedRunning.Quota)
	assert.EqualValues(t, model.TaskStatusFailure, reloadedStuck.Status)
	assert.Equal(t, "Task timed out", reloadedStuck.FailReason)
	assert.Equal(t, initialQuota+taskQuota, getUserQuota(t, userID))
	assert.Zero(t, reloadedStuck.Quota)
	sweepTimedOutTasks(context.Background())
	assert.Equal(t, initialQuota+taskQuota, getUserQuota(t, userID))
	assert.EqualValues(t, 1, countLogs(t), "a timed out task is refunded only once")
}

type scriptedPollingAdaptor struct {
	statusCode int
	body       []byte
	fetchErr   error
	parse      *relaycommon.TaskInfo
	parseErr   error
}

func (a *scriptedPollingAdaptor) Init(*relaycommon.RelayInfo) {}
func (a *scriptedPollingAdaptor) FetchTask(string, string, *model.Task, string) (*http.Response, error) {
	if a.fetchErr != nil {
		return nil, a.fetchErr
	}
	code := a.statusCode
	if code == 0 {
		code = http.StatusOK
	}
	body := a.body
	if body == nil {
		body = []byte(`{}`)
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(body))}, nil
}
func (a *scriptedPollingAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	if a.parseErr != nil {
		return nil, a.parseErr
	}
	if a.parse != nil {
		return a.parse, nil
	}
	return &relaycommon.TaskInfo{Status: model.TaskStatusInProgress}, nil
}
func (a *scriptedPollingAdaptor) AdjustBillingOnComplete(*model.Task, *relaycommon.TaskInfo) int {
	return 0
}

type scriptedBatchPollingAdaptor struct {
	scriptedPollingAdaptor
	results map[string]*BatchTaskResult
}

func (a *scriptedBatchPollingAdaptor) FetchMode() string { return "batch" }
func (a *scriptedBatchPollingAdaptor) FetchBatchTasks(string, string, []*model.Task, string) (*http.Response, error) {
	return a.FetchTask("", "", nil, "")
}
func (a *scriptedBatchPollingAdaptor) ParseBatchResult([]*model.Task, *http.Response, []byte) (map[string]*BatchTaskResult, error) {
	if a.parseErr != nil {
		return nil, a.parseErr
	}
	return a.results, nil
}

func TestUpdateVideoSingleTaskPollClassification(t *testing.T) {
	testCases := []struct {
		name          string
		statusCode    int
		fetchErr      error
		parse         *relaycommon.TaskInfo
		parseErr      error
		priorFailures int
		priorState    string
		maxFailures   int
		wantStatus    model.TaskStatus
		wantFailures  int
		wantRefund    bool
		wantReason    string
		wantState     string
		wantUnchanged bool
	}{
		{
			name:          "404 fails immediately and refunds",
			statusCode:    http.StatusNotFound,
			wantStatus:    model.TaskStatusFailure,
			wantRefund:    true,
			wantReason:    "Upstream task not found",
			wantUnchanged: false,
		},
		{
			name:          "401 increments without changing status",
			statusCode:    http.StatusUnauthorized,
			wantStatus:    model.TaskStatusInProgress,
			wantFailures:  1,
			wantUnchanged: true,
		},
		{
			name:          "429 reaches threshold and refunds",
			statusCode:    http.StatusTooManyRequests,
			priorFailures: 2,
			maxFailures:   3,
			wantStatus:    model.TaskStatusFailure,
			wantFailures:  3,
			wantRefund:    true,
			wantReason:    "Failed to query the upstream task status",
		},
		{
			name:          "UNKNOWN increments",
			statusCode:    http.StatusOK,
			parse:         &relaycommon.TaskInfo{Status: model.TaskStatusUnknown, Reason: "weird"},
			wantStatus:    model.TaskStatusInProgress,
			wantFailures:  1,
			wantUnchanged: true,
		},
		{
			name:          "valid 2xx resets the failure counter",
			statusCode:    http.StatusOK,
			parse:         &relaycommon.TaskInfo{Status: model.TaskStatusInProgress},
			priorFailures: 5,
			wantStatus:    model.TaskStatusInProgress,
			wantFailures:  0,
		},
		{
			name:       "omit state preserves previous plugin state",
			statusCode: http.StatusOK,
			parse:      &relaycommon.TaskInfo{Status: model.TaskStatusInProgress},
			priorState: `{"req_key":"keep"}`,
			wantStatus: model.TaskStatusInProgress,
			wantState:  `{"req_key":"keep"}`,
		},
		{
			name:       "returned state replaces plugin state",
			statusCode: http.StatusOK,
			parse: &relaycommon.TaskInfo{
				Status:      model.TaskStatusInProgress,
				PluginState: []byte(`{"req_key":"new"}`),
			},
			priorState: `{"req_key":"old"}`,
			wantStatus: model.TaskStatusInProgress,
			wantState:  `{"req_key":"new"}`,
		},
		{
			name:          "other 4xx non-terminal is unrecognized",
			statusCode:    http.StatusBadRequest,
			parse:         &relaycommon.TaskInfo{Status: model.TaskStatusInProgress},
			wantStatus:    model.TaskStatusInProgress,
			wantFailures:  1,
			wantUnchanged: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			truncate(t)
			const userID, tokenID, channelID = 510, 510, 510
			const initialQuota, preConsumed, tokenRemain = 10_000, 4_000, 7_000
			seedUser(t, userID, initialQuota)
			seedToken(t, tokenID, userID, "sk-poll-class", tokenRemain)
			ch := &model.Channel{Id: channelID, Type: constant.ChannelTypeKling, Name: "poll", Key: "sk-test", Status: common.ChannelStatusEnabled}

			if testCase.maxFailures > 0 {
				previous := constant.TaskPollMaxFailures
				constant.TaskPollMaxFailures = testCase.maxFailures
				t.Cleanup(func() { constant.TaskPollMaxFailures = previous })
			}

			task := makeTask(userID, channelID, preConsumed, tokenID, BillingSourceWallet, 0)
			task.TaskID = "task_poll_class"
			task.PrivateData.UpstreamTaskID = "upstream_poll_class"
			task.PrivateData.PollFailures = testCase.priorFailures
			if testCase.priorState != "" {
				task.PrivateData.PluginState = []byte(testCase.priorState)
			}
			require.NoError(t, model.DB.Create(task).Error)

			adaptor := &scriptedPollingAdaptor{statusCode: testCase.statusCode, fetchErr: testCase.fetchErr, parse: testCase.parse, parseErr: testCase.parseErr}
			require.NoError(t, updateVideoSingleTask(context.Background(), adaptor, ch, task.GetUpstreamTaskID(), map[string]*model.Task{
				task.GetUpstreamTaskID(): task,
			}))

			var persisted model.Task
			require.NoError(t, model.DB.First(&persisted, task.ID).Error)
			assert.EqualValues(t, testCase.wantStatus, persisted.Status)
			assert.Equal(t, testCase.wantFailures, persisted.PrivateData.PollFailures)
			if testCase.wantUnchanged {
				assert.Empty(t, persisted.FailReason)
			}
			if testCase.wantReason != "" {
				assert.Equal(t, testCase.wantReason, persisted.FailReason)
			}
			if testCase.wantState != "" {
				assert.JSONEq(t, testCase.wantState, string(persisted.PrivateData.PluginState))
			}
			if testCase.wantRefund {
				assert.Equal(t, initialQuota+preConsumed, getUserQuota(t, userID))
				assert.Equal(t, tokenRemain+preConsumed, getTokenRemainQuota(t, tokenID))
				assert.Zero(t, persisted.Quota)
				log := getLastLog(t)
				require.NotNil(t, log)
				assert.Equal(t, model.LogTypeRefund, log.Type)
			} else {
				assert.Equal(t, initialQuota, getUserQuota(t, userID))
				assert.Equal(t, tokenRemain, getTokenRemainQuota(t, tokenID))
			}
		})
	}
}

func TestUpdateBatchTasksPollClassification(t *testing.T) {
	testCases := []struct {
		name         string
		statusCode   int
		resultStatus model.TaskStatus
		wantStatus   model.TaskStatus
		wantFailures int
		wantRefund   bool
		wantReason   string
	}{
		{
			name:       "404 fails the batch and refunds",
			statusCode: http.StatusNotFound,
			wantStatus: model.TaskStatusFailure,
			wantRefund: true,
			wantReason: "Upstream task not found",
		},
		{
			name:         "401 increments every task",
			statusCode:   http.StatusUnauthorized,
			wantStatus:   model.TaskStatusInProgress,
			wantFailures: 1,
		},
		{
			name:         "UNKNOWN increments",
			statusCode:   http.StatusOK,
			resultStatus: model.TaskStatusUnknown,
			wantStatus:   model.TaskStatusInProgress,
			wantFailures: 1,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			truncate(t)
			const userID, tokenID, channelID = 610, 610, 610
			const initialQuota, preConsumed, tokenRemain = 10_000, 4_000, 7_000
			seedUser(t, userID, initialQuota)
			seedToken(t, tokenID, userID, "sk-batch-class", tokenRemain)
			seedTaskPollingChannel(t, channelID, true)

			task := makeTask(userID, channelID, preConsumed, tokenID, BillingSourceWallet, 0)
			task.TaskID = "task_batch_class"
			task.PrivateData.UpstreamTaskID = "upstream_batch_class"
			require.NoError(t, model.DB.Create(task).Error)
			upstreamID := task.GetUpstreamTaskID()

			adaptor := &scriptedBatchPollingAdaptor{
				scriptedPollingAdaptor: scriptedPollingAdaptor{statusCode: testCase.statusCode},
			}
			if testCase.resultStatus != "" {
				adaptor.results = map[string]*BatchTaskResult{
					upstreamID: {TaskInfo: relaycommon.TaskInfo{TaskID: upstreamID, Status: string(testCase.resultStatus), Reason: "weird"}},
				}
			}

			require.NoError(t, UpdateBatchTasks(context.Background(), adaptor, map[int][]string{channelID: {upstreamID}}, map[string]*model.Task{upstreamID: task}))

			var persisted model.Task
			require.NoError(t, model.DB.First(&persisted, task.ID).Error)
			assert.EqualValues(t, testCase.wantStatus, persisted.Status)
			assert.Equal(t, testCase.wantFailures, persisted.PrivateData.PollFailures)
			if testCase.wantReason != "" {
				assert.Equal(t, testCase.wantReason, persisted.FailReason)
			}
			if testCase.wantRefund {
				assert.Equal(t, initialQuota+preConsumed, getUserQuota(t, userID))
				assert.Zero(t, persisted.Quota)
			} else {
				assert.Equal(t, initialQuota, getUserQuota(t, userID))
			}
		})
	}
}

// A task reports once, when it reaches its final state: not per poll, not
// when another poller lost the race, never when no instance may report it.
func TestTaskReportsOnceAtTheFinalState(t *testing.T) {
	truncate(t)
	const userID, tokenID, channelID = 520, 520, 520
	seedUser(t, userID, 10_000)
	seedToken(t, tokenID, userID, "sk-poll-report", 7_000)
	ch := &model.Channel{Id: channelID, Type: constant.ChannelTypeKling, Name: "poll", Key: "sk-test", Status: common.ChannelStatusEnabled}

	var reported []string
	previous := ReportTaskFunc
	ReportTaskFunc = func(task *model.Task) { reported = append(reported, task.TaskID+":"+string(task.Status)) }
	t.Cleanup(func() { ReportTaskFunc = previous })

	newTask := func(id string, plugins bool) *model.Task {
		task := makeTask(userID, channelID, 1_000, tokenID, BillingSourceWallet, 0)
		task.TaskID = id
		task.PrivateData.UpstreamTaskID = "upstream_" + id
		if plugins {
			task.PrivateData.RequestPlugins = &model.TaskRequestPlugins{Instances: []string{"audit"}}
		}
		require.NoError(t, model.DB.Create(task).Error)
		return task
	}
	reload := func(task *model.Task) *model.Task {
		var stored model.Task
		require.NoError(t, model.DB.First(&stored, task.ID).Error)
		return &stored
	}
	poll := func(task *model.Task, status model.TaskStatus) {
		adaptor := &scriptedPollingAdaptor{parse: &relaycommon.TaskInfo{Status: string(status), Url: "https://cdn.example.com/v.mp4"}}
		require.NoError(t, updateVideoSingleTask(context.Background(), adaptor, ch, task.GetUpstreamTaskID(), map[string]*model.Task{
			task.GetUpstreamTaskID(): task,
		}))
	}

	task := newTask("report_once", true)
	stale := reload(task)
	poll(task, model.TaskStatusInProgress)
	poll(reload(task), model.TaskStatusInProgress)
	assert.Empty(t, reported)

	poll(reload(task), model.TaskStatusSuccess)
	assert.Equal(t, []string{"report_once:SUCCESS"}, reported)
	// Another poller that read the row before it finished loses the update.
	poll(stale, model.TaskStatusSuccess)
	assert.Len(t, reported, 1)

	plain := newTask("no_plugins", false)
	poll(plain, model.TaskStatusSuccess)
	assert.Len(t, reported, 1)

	failed := newTask("fails", true)
	poll(failed, model.TaskStatusFailure)
	assert.Equal(t, "fails:FAILURE", reported[1])

	previousTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 1
	t.Cleanup(func() { constant.TaskTimeoutMinutes = previousTimeout })
	timedOut := newTask("times_out", true)
	require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", timedOut.ID).Update("submit_time", time.Now().Add(-time.Hour).Unix()).Error)
	sweepTimedOutTasks(context.Background())
	sweepTimedOutTasks(context.Background())
	assert.Equal(t, []string{"report_once:SUCCESS", "fails:FAILURE", "times_out:FAILURE"}, reported)
}

func TestPollTaskBatchRedactsDataAndBoundsResponseSize(t *testing.T) {
	truncate(t)
	seedTaskPollingChannel(t, 121, true)
	task := seedPollingTask(t, 121, "batch_pub_1", "batch_up_1")
	baseURL := "https://vendor.example"
	adaptor := &batchPollingTestAdaptor{
		body: `{"ok":true}`,
		items: map[string]*BatchTaskResult{
			"batch_up_1": {
				TaskInfo: relaycommon.TaskInfo{Status: string(model.TaskStatusSuccess)},
				Data:     map[string]any{"response": map[string]any{"bytesBase64Encoded": "secret-inline-video", "videos": []any{map[string]any{"uri": "https://cdn.example/v.mp4"}}}},
			},
		},
	}
	require.NoError(t, pollTaskBatch(context.Background(), adaptor, 121, baseURL, "k", "", []*model.Task{task}))
	var stored model.Task
	require.NoError(t, model.DB.Where("id = ?", task.ID).First(&stored).Error)
	assert.NotContains(t, string(stored.Data), "secret-inline-video")
	assert.Contains(t, string(stored.Data), "https://cdn.example/v.mp4")

	task2 := seedPollingTask(t, 121, "batch_pub_2", "batch_up_2")
	oversized := &batchPollingTestAdaptor{body: strings.Repeat("x", (16<<20)+10)}
	require.NoError(t, pollTaskBatch(context.Background(), oversized, 121, baseURL, "k", "", []*model.Task{task2}))
	var reloaded model.Task
	require.NoError(t, model.DB.Where("id = ?", task2.ID).First(&reloaded).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status)
	assert.Equal(t, 1, reloaded.PrivateData.PollFailures)
}

type batchPollingTestAdaptor struct {
	body  string
	items map[string]*BatchTaskResult
}

func (a *batchPollingTestAdaptor) Init(*relaycommon.RelayInfo) {}
func (a *batchPollingTestAdaptor) FetchTask(string, string, *model.Task, string) (*http.Response, error) {
	return nil, io.EOF
}
func (a *batchPollingTestAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	return nil, nil
}
func (a *batchPollingTestAdaptor) AdjustBillingOnComplete(*model.Task, *relaycommon.TaskInfo) int {
	return 0
}
func (a *batchPollingTestAdaptor) FetchMode() string { return "batch" }
func (a *batchPollingTestAdaptor) FetchBatchTasks(string, string, []*model.Task, string) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(a.body))}, nil
}
func (a *batchPollingTestAdaptor) ParseBatchResult([]*model.Task, *http.Response, []byte) (map[string]*BatchTaskResult, error) {
	return a.items, nil
}
