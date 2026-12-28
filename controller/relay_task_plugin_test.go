package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type taskSubmissionTestBilling struct {
	events         *[]string
	settleErr      error
	reserveErr     error
	onSettle       func()
	refunds        int
	preConsumed    int
	settledQuota   int
	settled        bool
	panicOnReserve bool
}

func (b *taskSubmissionTestBilling) Settle(quota int) error {
	*b.events = append(*b.events, "settle")
	b.settledQuota = quota
	b.settled = true
	if b.onSettle != nil {
		b.onSettle()
	}
	return b.settleErr
}

func (b *taskSubmissionTestBilling) Refund(*gin.Context) {
	*b.events = append(*b.events, "refund")
	b.refunds++
}

func (b *taskSubmissionTestBilling) NeedsRefund() bool        { return !b.settled && b.refunds == 0 }
func (b *taskSubmissionTestBilling) GetPreConsumedQuota() int { return b.preConsumed }
func (b *taskSubmissionTestBilling) Reserve(int) error {
	if b.panicOnReserve {
		panic("task stream panic")
	}
	*b.events = append(*b.events, "reserve")
	return b.reserveErr
}

func (b *taskSubmissionTestBilling) ReserveBeforeSubmit(quota int) error { return b.Reserve(quota) }

func TestPresentTaskSubmissionUsesNativePresenterAfterPersistence(t *testing.T) {
	plugin, err := pluginruntime.CompilePlugin(`
export const meta = {apiVersion:1,key:"presenter-test",name:"Presenter",version:"1.0.0",author:{name:"Test"},models:["model"],fetchMode:"per_task",routes:[{method:"POST",path:"/vendor/jobs",type:"submit",decode:"decode",render:"created"}]};
export const native = {decode:function(ctx){return {kind:"submit",model:"model",requestBody:ctx.body.value};},created:function(ctx,task){return {data:{task_id:task.task_id},upstream:task.data};}};
export function buildSubmitRequest(){return {}} export function parseSubmitResponse(){return {taskId:"upstream"}} export function buildQueryRequest(){return {}} export function parseTaskResult(){return {status:"SUCCESS"}}
`, pluginruntime.Options{})
	require.NoError(t, err)
	priceData := types.PriceData{}
	priceData.AddOtherRatio("seconds", 5)
	task := &model.Task{TaskID: "task_public", SubmitTime: 123}
	task.SetData(map[string]any{"task_id": "upstream_private"})
	outcome := &taskSubmissionOutcome{
		Result:    &relay.TaskSubmitResult{},
		Task:      task,
		RelayInfo: &relaycommon.RelayInfo{PriceData: priceData},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/vendor/jobs", strings.NewReader(`{"model":"model"}`))
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Plugin: plugin, Route: plugin.Meta.Routes[0]})
	c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{Path: "/vendor/jobs", Method: http.MethodPost, Body: map[string]any{"kind": "json", "value": map[string]any{"model": "model"}}})

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{
		"data":{"task_id":"task_public"},
		"upstream":{"task_id":"upstream_private"}
	}`, recorder.Body.String())
	assert.JSONEq(t, `{"seconds":5}`, recorder.Header().Get("X-New-Api-Other-Ratios"))
}

// The submit presenter may answer with the vendor's status; a native route that
// already relayed the vendor's event stream gets nothing more.
func TestPresentTaskSubmissionHonorsReplyWrapperAndRelayedStreams(t *testing.T) {
	plugin, err := pluginruntime.CompilePlugin(`
export const meta = {apiVersion:1,key:"accepted-test",name:"Accepted",version:"1.0.0",author:{name:"Test"},models:["model"],fetchMode:"per_task",routes:[{method:"POST",path:"/vendor/jobs",type:"submit",decode:"decode",render:"created"}]};
export const native = {decode:function(ctx){return {kind:"submit",model:"model",requestBody:ctx.body.value};},created:function(ctx,task){return {__status:202,__body:{id:task.task_id}};}};
export function buildSubmitRequest(){return {}} export function parseSubmitResponse(){return {taskId:"upstream"}} export function buildQueryRequest(){return {}} export function parseTaskResult(){return {status:"SUCCESS"}}
`, pluginruntime.Options{})
	require.NoError(t, err)
	present := func(recorder *httptest.ResponseRecorder, written bool) {
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/vendor/jobs", strings.NewReader(`{"model":"model"}`))
		c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Plugin: plugin, Route: plugin.Meta.Routes[0]})
		c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{Path: "/vendor/jobs", Method: http.MethodPost, Body: map[string]any{"kind": "json", "value": map[string]any{"model": "model"}}})
		if written {
			_, _ = c.Writer.WriteString("data: {}\n\n")
		}
		presentTaskSubmission(c, &taskSubmissionOutcome{Result: &relay.TaskSubmitResult{}, Task: &model.Task{TaskID: "task_public"}, RelayInfo: &relaycommon.RelayInfo{}})
	}

	accepted := httptest.NewRecorder()
	present(accepted, false)
	assert.Equal(t, http.StatusAccepted, accepted.Code)
	assert.JSONEq(t, `{"id":"task_public"}`, accepted.Body.String())

	streamed := httptest.NewRecorder()
	present(streamed, true)
	assert.Equal(t, "data: {}\n\n", streamed.Body.String())
}

func TestPresentTaskSubmissionFallbackUsesPersistedPublicID(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	outcome := &taskSubmissionOutcome{
		Result:    &relay.TaskSubmitResult{},
		Task:      &model.Task{TaskID: "task_persisted", SubmitTime: 456},
		RelayInfo: &relaycommon.RelayInfo{OriginModelName: "video-model"},
	}

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{
		"id":"task_persisted",
		"task_id":"task_persisted",
		"status":"queued",
		"model":"video-model",
		"created_at":456
	}`, recorder.Body.String())
}

func TestPresentTaskSubmissionUsesHostOpenAIVideoCreateReceipt(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(pluginruntime.ContextKeyPinnedEndpoint, pluginruntime.PinnedEndpoint{
		Protocol:  "openai_video",
		Operation: pluginruntime.HostProtocolOperation{Name: "create"},
	})
	task := &model.Task{
		TaskID:     "task_public",
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  456,
		Properties: model.Properties{OriginModelName: "video-model"},
	}
	outcome := &taskSubmissionOutcome{Result: &relay.TaskSubmitResult{}, Task: task, RelayInfo: &relaycommon.RelayInfo{}}

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{"id":"task_public","object":"video","model":"video-model","status":"queued","progress":0,"created_at":456}`, recorder.Body.String())
	assert.NotContains(t, recorder.Body.String(), "task_id")
}

func TestExecuteTaskSubmissionRefundsWhenInsertFails(t *testing.T) {
	for _, failure := range []string{"missing table", "zero rows"} {
		t.Run(failure, func(t *testing.T) {
			var events []string
			db := setupTaskSubmissionDatabase(t, failure == "zero rows", &events)
			if failure == "zero rows" {
				require.NoError(t, db.Callback().Create().Replace("gorm:create", func(*gorm.DB) {}))
			}
			billing := &taskSubmissionTestBilling{events: &events}
			c := taskSubmissionTestContext()
			info := taskSubmissionRelayInfo(billing)

			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{
					UpstreamTaskID: "upstream_private",
					Platform:       constant.TaskPlatform("plugin"),
				}, nil
			})

			assert.Nil(t, outcome)
			require.NotNil(t, taskErr)
			assert.Equal(t, "task_insert_failed", taskErr.Code)
			assert.Equal(t, []string{"reserve", "insert", "refund"}, events)
			assert.Equal(t, 1, billing.refunds)
			assert.False(t, c.Writer.Written())
		})
	}
}

func TestExecuteTaskSubmissionSettlementFailureStaysDurableAndWritesNothing(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, settleErr: errors.New("settlement failed")}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "task_billing_settlement_failed", taskErr.Code)
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.Zero(t, billing.refunds)
	var stored model.Task
	require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
	assert.True(t, stored.SubmitBillingPending())
	assert.Empty(t, model.GetAllUnFinishSyncTasks(1))
	assert.False(t, model.HasUnfinishedSyncTasks())
	imageErr := waitTaskPluginImageTask(c, &stored, pluginProtocolBridgeDeps{})
	require.NotNil(t, imageErr)
	assert.Equal(t, "task_billing_settlement_failed", imageErr.Code)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionPersistsPinnedPluginProvenance(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })

	c := taskSubmissionTestContext()
	c.Set(common.RequestIdKey, "request-public")
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{
		Generation: &pluginruntime.RoutingGeneration{Number: 42},
		Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{
			Key:        "document-parser",
			Name:       "Document Parser",
			Version:    "1.2.3",
			APIVersion: 1,
			Author: pluginruntime.AuthorMeta{
				Name: "Community Author",
				URL:  "https://plugins.example/author",
			},
		}},
	})
	billing := &taskSubmissionTestBilling{events: &events}
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream-private",
			Platform:       constant.TaskPlatform("document-parser"),
		}, nil
	})

	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	require.NotNil(t, outcome.Task.PrivateData.Execution)
	require.NotNil(t, outcome.Task.PrivateData.Execution.TaskPlugin)
	assert.Equal(t, "request-public", outcome.Task.PrivateData.Execution.RequestID)
	assert.Equal(t, "/plugin/submit", outcome.Task.PrivateData.Execution.RequestPath)
	assert.Equal(t, "1.2.3", outcome.Task.PrivateData.Execution.TaskPlugin.Version)
	assert.Equal(t, uint64(42), outcome.Task.PrivateData.Execution.TaskPlugin.Generation)
	require.NotNil(t, outcome.Task.PrivateData.Execution.TaskPlugin.Author)
	assert.Equal(t, "Community Author", outcome.Task.PrivateData.Execution.TaskPlugin.Author.Name)
	assert.Equal(t, "https://plugins.example/author", outcome.Task.PrivateData.Execution.TaskPlugin.Author.URL)

	var stored model.Task
	require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
	require.NotNil(t, stored.PrivateData.Execution)
	require.NotNil(t, stored.PrivateData.Execution.TaskPlugin)
	assert.Equal(t, "document-parser", stored.PrivateData.Execution.TaskPlugin.Key)
	require.NotNil(t, stored.PrivateData.Execution.TaskPlugin.Author)
	assert.Equal(t, "Community Author", stored.PrivateData.Execution.TaskPlugin.Author.Name)
	assert.Equal(t, "upstream-private", stored.PrivateData.UpstreamTaskID)
}

// A submit route declaring retainResult: false persists the task row for
// billing but never writes the upstream snapshot for an immediate terminal
// result, while the in-memory task still carries it for the presenter. An
// asynchronous result on the same route is retained because polling and
// retrieval depend on it.
func TestExecuteTaskSubmissionHonorsRouteRetainResult(t *testing.T) {
	retainFalse := false
	for _, tc := range []struct {
		name          string
		immediate     *relaycommon.TaskInfo
		wantDiscarded bool
	}{
		{"immediate success is discarded", &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Progress: "100%", Url: "https://cdn.example/a.png"}, true},
		{"immediate failure is discarded", &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "rejected"}, true},
		{"asynchronous result is retained", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make([]string, 0, 3)
			database, _ := openTaskDialectDatabase(t, &model.Task{}, &model.User{}, &model.Channel{})
			previousDB := model.DB
			model.DB = database
			t.Cleanup(func() { model.DB = previousDB })
			previousLogConsumeEnabled := common.LogConsumeEnabled
			common.LogConsumeEnabled = false
			t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })

			c := taskSubmissionTestContext()
			c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
				Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{Key: "sync-images"}},
				Route:  pluginruntime.Route{Method: http.MethodPost, Path: "/sync/images", Type: pluginruntime.RouteTypeSubmit, RetainResult: &retainFalse},
			})
			info := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
			upstream := []byte(`{"data":[{"url":"https://cdn.example/a.png"}]}`)

			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{
					UpstreamTaskID: "task_public",
					Platform:       constant.TaskPlatform("sync-images"),
					TaskData:       upstream,
					Immediate:      tc.immediate,
				}, nil
			})
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			assert.JSONEq(t, string(upstream), string(outcome.Task.Data), "presenter keeps the in-memory snapshot")
			assert.Equal(t, tc.wantDiscarded, outcome.Task.PrivateData.ResultDiscarded)
			assert.Equal(t, !tc.wantDiscarded, outcome.Task.ResultRetrievable())

			var stored model.Task
			require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
			assert.Equal(t, tc.wantDiscarded, stored.PrivateData.ResultDiscarded)
			var nullCount int64
			require.NoError(t, database.Model(&model.Task{}).Where("task_id = ? AND data IS NULL", "task_public").Count(&nullCount).Error)
			if tc.wantDiscarded {
				assert.Equal(t, int64(1), nullCount, "snapshot column must stay NULL")
				assert.Equal(t, tc.immediate.Url, outcome.Task.PrivateData.ResultURL, "retain the inline URL for presentation")
				assert.Empty(t, stored.PrivateData.ResultURL)
				artifacts, err := projectTaskArtifacts(&stored)
				require.NoError(t, err)
				assert.Empty(t, artifacts)
			} else {
				assert.Equal(t, int64(0), nullCount)
				assert.JSONEq(t, string(upstream), string(stored.Data))
			}
			listed := model.TaskGetAllUserTask(1, 0, 10, model.SyncTaskQueryParams{})
			require.Len(t, listed, 1)
			assert.Empty(t, listed[0].Data, "task lists never select the snapshot column")
		})
	}
}

func TestExecuteTaskSubmissionRefundsCancellationBeforeDurableBarrier(t *testing.T) {
	events := make([]string, 0, 2)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		cancel()
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDisconnectBeforeUpstreamAcceptanceSkipsSubmitAndRefunds(t *testing.T) {
	events := make([]string, 0, 1)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	cancel()
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)
	submitted := false

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		submitted = true
		return nil, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.False(t, submitted)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionCallerCancellationDuringSubmitRefundsBeforeDurableBarrier(t *testing.T) {
	events := make([]string, 0, 1)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)
	submitStarted := make(chan struct{})
	done := make(chan struct{})
	var outcome *taskSubmissionOutcome
	var taskErr *dto.TaskError

	go func() {
		defer close(done)
		outcome, taskErr = executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
			close(submitStarted)
			<-c.Request.Context().Done()
			return nil, service.TaskErrorWrapperLocal(c.Request.Context().Err(), "do_request_failed", http.StatusInternalServerError)
		})
	}()
	select {
	case <-submitStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "submission did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "submission did not stop after disconnect")
	}

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDisconnectAfterDurableInsertDoesNotRefund(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	c := taskSubmissionTestContext()
	c.Set(pluginruntime.ContextKeyProtocolRequest, pluginruntime.ProtocolRequestContext{
		Protocol: "openai_responses",
		RouteRequestContext: pluginruntime.RouteRequestContext{
			Body: map[string]any{"kind": "json", "value": map[string]any{"background": true}},
		},
	})
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	billing := &taskSubmissionTestBilling{
		events: &events,
		onSettle: func() {
			var stored model.Task
			require.NoError(t, database.First(&stored).Error)
			assert.True(t, stored.PrivateData.ResponsesBackground)
			assert.True(t, stored.SubmitBillingPending())
			assert.Empty(t, model.GetAllUnFinishSyncTasks(1))
			replayEvents := []string{}
			replay := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &replayEvents})
			require.Error(t, service.SettleTaskSubmission(c, replay, &stored))
			assert.Empty(t, replayEvents, "a reloaded pending row must not authorize settlement")
			// A same-status metadata update must survive settlement.
			stored.PrivateData.ResultURL = "https://example.invalid/asset"
			require.NoError(t, database.Model(&stored).Update("private_data", stored.PrivateData).Error)
			cancel()
		},
	}
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	assert.Equal(t, "task_public", outcome.Task.TaskID)
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.Zero(t, billing.refunds)
	ready := model.GetAllUnFinishSyncTasks(1)
	require.Len(t, ready, 1)
	assert.False(t, ready[0].SubmitBillingPending())
	assert.Equal(t, outcome.Task.ID, ready[0].ID)
	assert.True(t, ready[0].PrivateData.ResponsesBackground)
	assert.Equal(t, "https://example.invalid/asset", ready[0].PrivateData.ResultURL)
	assert.Error(t, outcome.Task.UpdateSubmitBilling(), "the same status and quota cannot republish a settled submission")
	assert.Error(t, service.SettleTaskSubmission(c, info, outcome.Task))
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.False(t, c.Writer.Written())
}

// setupTaskSubmissionDatabase opens the dialect selected by
// TEST_TASK_DB_DIALECT (SQLite in memory by default) and records every task
// INSERT in events so tests can assert the reserve → insert → settle order.
// Without migrate the task table does not exist and inserts fail.
func setupTaskSubmissionDatabase(t *testing.T, migrate bool, events *[]string) *gorm.DB {
	t.Helper()
	previousDB := model.DB
	models := []any{&model.Channel{}}
	if migrate {
		models = append(models, &model.Task{})
	}
	database, _ := openTaskDialectDatabase(t, models...)
	require.NoError(t, database.Callback().Create().Before("gorm:create").Register("test:task-submit-order", func(*gorm.DB) {
		*events = append(*events, "insert")
	}))
	model.DB = database
	t.Cleanup(func() { model.DB = previousDB })
	return database
}

func taskSubmissionTestContext() *gin.Context {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/submit", strings.NewReader(`{}`))
	return c
}

func taskSubmissionRelayInfo(billing relaycommon.BillingSettler) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		UserId:          1,
		UsingGroup:      "default",
		OriginModelName: "plugin-model",
		Billing:         billing,
		TaskRelayInfo: &relaycommon.TaskRelayInfo{
			PublicTaskID:  "task_public",
			LockedChannel: &model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Name: "plugin"},
		},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, ChannelType: constant.ChannelTypeTaskPlugin},
	}
}

// Uses the real submit adaptor, expression evaluator, BillingSession, task row
// and consume log. Set TEST_TASK_DB_DIALECT plus TEST_MYSQL_DSN or
// TEST_POSTGRES_DSN to exercise the same contract on an external test database.
// Unique table prefixes keep the fixture isolated from all existing tables.
// openTaskDialectDatabase opens the engine selected by TEST_TASK_DB_DIALECT
// (default SQLite in memory; MySQL and PostgreSQL through TEST_MYSQL_DSN and
// TEST_POSTGRES_DSN) with a unique table prefix, migrates the given models and
// drops them on cleanup. It logs the engine version so database verification
// runs leave a record.
func openTaskDialectDatabase(t *testing.T, models ...any) (*gorm.DB, common.DatabaseType) {
	t.Helper()
	dialect := common.DatabaseType(os.Getenv("TEST_TASK_DB_DIALECT"))
	var driver gorm.Dialector
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		driver = sqlite.Open(":memory:")
	case common.DatabaseTypeMySQL:
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	common.SetDatabaseTypes(dialect, dialect)
	t.Cleanup(func() { common.SetDatabaseTypes(oldMain, oldLog) })
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("tsubmit_%d_", time.Now().UnixNano())}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	if dialect == common.DatabaseTypeSQLite {
		// SQLite :memory: databases are private to each connection.
		sqlDB.SetMaxOpenConns(1)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(models...))
	t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(models...)) })
	var version string
	if dialect == common.DatabaseTypeSQLite {
		require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
	} else {
		require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
	}
	t.Logf("database: %s %s", dialect, version)
	return db, dialect
}

func setupTaskSettlementDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db, _ := openTaskDialectDatabase(
		t,
		&model.User{},
		&model.Channel{},
		&model.Task{},
		&model.Log{},
		&model.VolcAssetCredential{},
		&model.Token{},
		&model.SubscriptionPlan{},
		&model.UserSubscription{},
		&model.SubscriptionPreConsumeRecord{},
	)
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldRedis, oldMemory, oldBatch, oldConsume, oldExport := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, false, false, true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldRedis, oldMemory, oldBatch, oldConsume, oldExport
		_ = model.PurgeSubscriptionPlanCache()
	})
	return db
}

func TestImmediateTaskSettlementDatabase(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	const expression = `u("units") == 7 ? tier("missing", u("missing") * 1.0) : u("units") == 8 ? tier("invalid", -1.0) : u("units") > 3 ? tier("bulk", u("units") * 0.01) : tier("small", u("units") * 0.01)`
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": expression})
	const source = `
export const meta={apiVersion:1,key:"generic-settlement",name:"Generic settlement",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",usageSchema:{units:{type:"number",unit:"count"}}};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/compile",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:"vendor-job",taskData:resp.body,immediate:{status:resp.body.status,reason:"provider rejected job"}};}
export function extractUsage(){return {units:4};}
export function extractUsageOnComplete(ctx,result,body){return body.usage;}
export function parseTaskResult(){throw new Error("completed submissions must not poll");}
export function buildQueryRequest(){throw new Error("completed submissions must not poll");}
`
	plugin, err := pluginruntime.CompilePlugin(source, pluginruntime.Options{})
	require.NoError(t, err)
	for index, tc := range []struct {
		name, status string
		actual       any
		count        float64
	}{
		{"partial", "SUCCESS", 2, 2}, {"zero", "SUCCESS", 0, 0}, {"larger", "SUCCESS", 6, 6},
		{"invalid usage", "SUCCESS", -1, 4}, {"expression failure", "SUCCESS", 7, 4}, {"negative result", "SUCCESS", 8, 4}, {"missing usage", "SUCCESS", nil, 4}, {"failed", "FAILURE", 9, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := map[string]any{"status": tc.status}
				if tc.actual != nil {
					body["usage"] = map[string]any{"units": tc.actual}
				}
				encoded, err := common.Marshal(body)
				if err != nil {
					panic(err)
				}
				_, _ = w.Write(encoded)
			}))
			defer server.Close()
			initial := int(20 * common.QuotaPerUnit)
			user := model.User{Username: fmt.Sprintf("task_user_%d", index), AffCode: fmt.Sprintf("task_aff_%d", index), Quota: initial}
			require.NoError(t, db.Create(&user).Error)
			ch := model.Channel{Name: "test provider", Type: constant.ChannelTypeTaskPlugin}
			require.NoError(t, db.Create(&ch).Error)
			c := taskSubmissionTestContext()
			c.Set("group", "default")
			c.Set("username", user.Username)
			c.Set("task_request", map[string]any{"model": "document-model"})
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "document-model")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			common.SetContextKey(c, constant.ContextKeyChannelId, ch.Id)
			common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
			info := taskSubmissionRelayInfo(nil)
			info.UserId = user.Id
			info.OriginModelName = "document-model"
			info.UserGroup = "default"
			info.UsingGroup = "default"
			info.IsPlayground = true
			info.UserSetting.BillingPreference = "wallet_only"
			info.PublicTaskID = model.GenerateTaskID()
			info.LockedChannel = &ch
			outcome, taskErr := executeTaskSubmission(c, info)
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			want := common.QuotaRound(tc.count * 0.01 * common.QuotaPerUnit)
			assert.Equal(t, want, outcome.Result.Quota)
			assert.Equal(t, want, info.PriceData.Quota)
			var stored model.Task
			require.NoError(t, db.Where("task_id = ?", info.PublicTaskID).First(&stored).Error)
			assert.Equal(t, want, stored.Quota)
			require.NotNil(t, stored.PrivateData.BillingContext)
			assert.Equal(t, 1, stored.PrivateData.BillingContext.RatioSnapshotVersion)
			submit := stored.PrivateData.SubmitBilling
			require.NotNil(t, submit)
			assert.Equal(t, model.TaskSubmitSettled, submit.State)
			assert.Empty(t, submit.AccountingErrors)
			assert.Equal(t, want, submit.TargetQuota)
			require.NotNil(t, submit.ConfirmedQuota)
			assert.Equal(t, want, *submit.ConfirmedQuota)
			require.NotNil(t, submit.TokenConsumed)
			assert.Zero(t, *submit.TokenConsumed, "playground skips token accounting")
			reservation := common.QuotaRound(0.04 * common.QuotaPerUnit)
			assert.Equal(t, max(reservation, want), submit.PreConsumedQuota)
			assert.Equal(t, max(want-reservation, 0), submit.ExtraReserved)
			assert.Equal(t, model.TaskStatus(tc.status), stored.Status)
			assert.Positive(t, stored.FinishTime)
			assert.Equal(t, float64(4), info.TieredBillingSnapshot.EstimatedQuotaBeforeGroup/(0.01*common.QuotaPerUnit))
			if tc.status == "SUCCESS" {
				assert.Equal(t, tc.count, stored.PrivateData.BillingContext.TieredSnapshot.UsageFacts["units"])
			}
			var updated model.User
			require.NoError(t, db.First(&updated, user.Id).Error)
			assert.Equal(t, initial-want, updated.Quota)
			assert.Equal(t, want, updated.UsedQuota)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ?", user.Id).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, want, logs[0].Quota)
			var other map[string]any
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			if tc.status == "SUCCESS" {
				assert.Equal(t, tc.count, other["usage_facts"].(map[string]any)["units"])
			}
			assert.False(t, c.Writer.Written(), "presentation must follow persistence and settlement")
			require.NoError(t, info.Billing.Settle(want))
			info.Billing.Refund(c)
			require.NoError(t, db.First(&updated, user.Id).Error)
			assert.Equal(t, initial-want, updated.Quota, "terminal settlement is idempotent")
		})
	}
}

func reservedTaskSubmission(t *testing.T, db *gorm.DB, name string) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	user := model.User{Username: name, AffCode: name, Quota: 1000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "test-" + name, RemainQuota: 1000}
	require.NoError(t, db.Create(&token).Error)
	ch := model.Channel{Name: "test provider", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&ch).Error)
	if common.RedisEnabled {
		// The optional external Redis instance is reserved for this suite.
		keys := []string{fmt.Sprintf("user:%d", user.Id), "token:" + common.GenerateHMAC(token.Key)}
		count, err := common.RDB.Exists(t.Context(), keys...).Result()
		require.NoError(t, err)
		require.Zero(t, count, "expected isolated task cache keys")
		t.Cleanup(func() { require.NoError(t, common.RDB.Del(context.Background(), keys...).Err()) })
	}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(nil)
	info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
	info.ForcePreConsume = true
	info.UserSetting.BillingPreference = "wallet_only"
	info.UserSetting.QuotaWarningEnabled = new(false)
	info.PublicTaskID = model.GenerateTaskID()
	info.LockedChannel = &ch
	info.ChannelId = ch.Id
	require.Nil(t, service.PreConsumeBilling(c, 100, info))
	return c, info
}

func TestExecuteTaskSubmissionImmediateFailure(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	for index, tc := range []struct {
		failModel string
		state     string
		taskQuota int
		balance   int
		token     int
		logs      int64
		settled   bool
	}{
		{"User", model.TaskSubmitFundingError, 100, 900, 900, 0, false},
		// settleQuota updates funding and token in one SQL transaction, so a
		// token update error rolls back the wallet refund as well.
		{"Token", model.TaskSubmitFundingError, 100, 900, 900, 0, false},
		// Soft-deleting a token during an in-flight task must not block its
		// atomic settlement/refund via tx.Unscoped().
		{"deleted token", model.TaskSubmitSettled, 0, 1000, 1000, 1, true},
		{"Task", model.TaskSubmitPending, 100, 1000, 1000, 1, false},
	} {
		t.Run("failure at "+tc.failModel, func(t *testing.T) {
			c, info := reservedTaskSubmission(t, db, fmt.Sprintf("fail_%d", index))
			if tc.failModel == "deleted token" {
				require.NoError(t, db.Delete(&model.Token{}, info.TokenId).Error)
			} else {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-settlement", func(tx *gorm.DB) {
					if tx.Statement.Schema != nil && tx.Statement.Schema.Name == tc.failModel {
						tx.AddError(errors.New("injected settlement error"))
					}
				}))
				t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove("test:fail-settlement")) })
			}
			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{Platform: "plugin", Immediate: &relaycommon.TaskInfo{Status: model.TaskStatusFailure}}, nil
			})
			if tc.settled {
				require.NotNil(t, outcome)
				require.Nil(t, taskErr)
			} else {
				require.Nil(t, outcome)
				require.NotNil(t, taskErr)
				assert.Equal(t, "task_billing_settlement_failed", taskErr.Code)
			}
			var stored model.Task
			require.NoError(t, db.Where("task_id = ?", info.PublicTaskID).First(&stored).Error)
			assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), stored.Status)
			assert.Equal(t, tc.taskQuota, stored.Quota)
			assert.Equal(t, !tc.settled, stored.SubmitBillingPending())
			submit := stored.PrivateData.SubmitBilling
			require.NotNil(t, submit)
			assert.Equal(t, tc.state, submit.State)
			assert.Equal(t, 100, submit.PreConsumedQuota)
			assert.Zero(t, submit.TargetQuota)
			require.NotNil(t, submit.TokenConsumed)
			assert.Equal(t, 100, *submit.TokenConsumed)
			if tc.settled {
				require.NotNil(t, submit.ConfirmedQuota)
				assert.Zero(t, *submit.ConfirmedQuota)
			} else {
				assert.Nil(t, submit.ConfirmedQuota)
			}
			var updated model.User
			require.NoError(t, db.First(&updated, info.UserId).Error)
			assert.Equal(t, tc.balance, updated.Quota)
			assert.Zero(t, updated.UsedQuota)
			assert.EqualValues(t, tc.logs, updated.RequestCount)
			var updatedToken model.Token
			require.NoError(t, db.Unscoped().First(&updatedToken, info.TokenId).Error)
			assert.Equal(t, tc.token, updatedToken.RemainQuota)
			var count int64
			require.NoError(t, db.Model(&model.Log{}).Where("user_id = ?", info.UserId).Count(&count).Error)
			assert.Equal(t, tc.logs, count)
		})
	}
}

func TestExecuteTaskSubmissionAccountingFailuresKeepTaskPollable(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	c, info := reservedTaskSubmission(t, db, "usage")
	// Inject a failed external log sink and a zero-row usage update. The
	// channel update must still run, and neither error can trigger a refund.
	previousSink := model.LogSink
	model.LogSink = func(*model.Log) error {
		assert.False(t, model.HasUnfinishedSyncTasks(), "do not publish before initial accounting finishes")
		return errors.New("injected log sink error")
	}
	t.Cleanup(func() { model.LogSink = previousSink })
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:missing-user", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "User" {
			tx.Where("1 = 0")
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove("test:missing-user")) })
	info.PriceData.Quota = 100
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{Platform: "plugin", Quota: 100, UpstreamTaskID: "queued"}, nil
	})
	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	ready := model.GetAllUnFinishSyncTasks(1)
	require.Len(t, ready, 1)
	assert.Equal(t, outcome.Task.ID, ready[0].ID)
	submit := ready[0].PrivateData.SubmitBilling
	require.NotNil(t, submit)
	require.NotNil(t, submit.ConfirmedQuota)
	assert.Equal(t, 100, *submit.ConfirmedQuota)
	assert.Equal(t, []string{"log", "user_usage"}, submit.AccountingErrors)
	var user model.User
	require.NoError(t, db.First(&user, info.UserId).Error)
	assert.Equal(t, 900, user.Quota)
	assert.Zero(t, user.RequestCount)
	var channel model.Channel
	require.NoError(t, db.First(&channel, info.ChannelId).Error)
	assert.EqualValues(t, 100, channel.UsedQuota)
}

func TestExecuteTaskSubmissionBatchAccounting(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	common.BatchUpdateEnabled = true
	for _, tc := range []struct {
		name      string
		target    int
		immediate *relaycommon.TaskInfo
	}{
		{"extra", 130, nil},
		{"partial", 60, nil},
		{"failed", 0, &relaycommon.TaskInfo{Status: model.TaskStatusFailure}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := reservedTaskSubmission(t, db, tc.name)
			info.PriceData.Quota = tc.target
			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{Platform: "plugin", Quota: tc.target, UpstreamTaskID: "queued", Immediate: tc.immediate}, nil
			})
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			var stored model.Task
			require.NoError(t, db.First(&stored, outcome.Task.ID).Error)
			assert.Equal(t, tc.target, stored.Quota)
			submit := stored.PrivateData.SubmitBilling
			require.NotNil(t, submit)
			assert.Equal(t, model.TaskSubmitSettled, submit.State)
			assert.Equal(t, max(tc.target, 100), submit.PreConsumedQuota)
			assert.Equal(t, new(tc.target), submit.ConfirmedQuota)
			assertTaskBalances(t, db, info, tc.target)
			model.FlushBatchUpdate()
			assertTaskBalances(t, db, info, tc.target)
		})
	}
}

func assertTaskBalances(t *testing.T, db *gorm.DB, info *relaycommon.RelayInfo, charged int) {
	t.Helper()
	var user model.User
	require.NoError(t, db.First(&user, info.UserId).Error)
	assert.Equal(t, 1000-charged, user.Quota)
	assert.Equal(t, charged, user.UsedQuota)
	assert.Equal(t, 1, user.RequestCount)
	var token model.Token
	require.NoError(t, db.First(&token, info.TokenId).Error)
	assert.Equal(t, 1000-charged, token.RemainQuota)
	assert.Equal(t, charged, token.UsedQuota)
	var channel model.Channel
	require.NoError(t, db.First(&channel, info.ChannelId).Error)
	assert.EqualValues(t, charged, channel.UsedQuota)
	if common.RedisEnabled {
		cached, err := model.GetUserQuota(info.UserId, false)
		require.NoError(t, err)
		assert.Equal(t, user.Quota, cached)
		cachedToken, err := model.GetTokenByKey(info.TokenKey, false)
		require.NoError(t, err)
		assert.Equal(t, token.RemainQuota, cachedToken.RemainQuota)
		assert.Equal(t, token.UsedQuota, cachedToken.UsedQuota)
	}
}

type taskUsagePoll struct {
	terminalSettlementPollingAdaptor
	result relaycommon.TaskInfo
}

func (p *taskUsagePoll) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	return &p.result, nil
}

func useTaskRedis(t *testing.T) {
	t.Helper()
	options := &redis.Options{Addr: os.Getenv("TEST_TASK_REDIS_ADDR")}
	if options.Addr == "" {
		options.Addr = miniredis.RunT(t).Addr()
	} else if strings.HasPrefix(options.Addr, "/") {
		options.Network = "unix"
	}
	oldRDB, enabled := common.RDB, common.RedisEnabled
	client := redis.NewClient(options)
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() {
		common.RDB, common.RedisEnabled = oldRDB, enabled
		require.NoError(t, client.Close())
	})
}

func TestExecuteTaskSubmissionRedisBatchSettlement(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	useTaskRedis(t)
	common.BatchUpdateEnabled = true
	oldAdaptor := service.GetTaskAdaptorFunc
	t.Cleanup(func() { service.GetTaskAdaptorFunc = oldAdaptor })
	t.Run("mixed batch and failed retry reserve", func(t *testing.T) {
		c, info := reservedTaskSubmission(t, db, "mixed")
		// An ordinary relay and a task must share the same spendable balance.
		reserved, err := model.TryReserveUserQuota(info.UserId, 40)
		require.NoError(t, err)
		require.True(t, reserved)
		t.Cleanup(model.FlushBatchUpdate)
		require.NotNil(t, service.PreConsumeBilling(c, 970, info), "the stale DB balance must not authorize another 870")

		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:retry-token", func(tx *gorm.DB) {
			if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "Token" {
				tx.AddError(errors.New("token reservation failed"))
			}
		}))
		require.NotNil(t, service.PreConsumeBilling(c, 120, info))
		require.NoError(t, db.Callback().Update().Remove("test:retry-token"))
		assert.Equal(t, 100, info.Billing.GetPreConsumedQuota())
		cached, err := model.GetUserQuota(info.UserId, false)
		require.NoError(t, err)
		assert.Equal(t, 860, cached)
		token, err := model.GetTokenByKey(info.TokenKey, false)
		require.NoError(t, err)
		assert.Equal(t, 900, token.RemainQuota)
		stored, err := model.GetUserQuota(info.UserId, true)
		require.NoError(t, err)
		assert.Equal(t, 860, stored, "reservations must survive a lost cache before the next batch")
		model.FlushBatchUpdate()
		stored, err = model.GetUserQuota(info.UserId, true)
		require.NoError(t, err)
		assert.Equal(t, 860, stored)
	})
	const expr = `tier("usage", u("seconds"))`
	for _, tc := range []struct {
		name, status     string
		submitted, final int
	}{
		{"supplement", model.TaskStatusSuccess, 100, 140},
		{"reduction", model.TaskStatusSuccess, 130, 70},
		{"zero_delta", model.TaskStatusSuccess, 60, 60},
		{"refund", model.TaskStatusFailure, 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := reservedTaskSubmission(t, db, tc.name)
			info.PriceData.Quota = tc.submitted
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
				ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: 1,
				GroupRatio: 1, QuotaPerUnit: 1, TaskUsageBilling: true, UsageFacts: map[string]any{"seconds": float64(tc.submitted)},
			}
			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{Platform: "plugin", Quota: tc.submitted, UpstreamTaskID: "job"}, nil
			})
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			var submitted model.Task
			require.NoError(t, db.First(&submitted, outcome.Task.ID).Error)
			require.NotNil(t, submitted.PrivateData.SubmitBilling)
			assert.Equal(t, new(tc.submitted), submitted.PrivateData.SubmitBilling.ConfirmedQuota)
			assert.Equal(t, model.TaskSubmitSettled, submitted.PrivateData.SubmitBilling.State)
			assertTaskBalances(t, db, info, tc.submitted)
			model.FlushBatchUpdate()
			service.GetTaskAdaptorFunc = func(constant.TaskPlatform) service.TaskPollingAdaptor {
				return &taskUsagePoll{result: relaycommon.TaskInfo{
					Status: tc.status, Reason: "failed", UsageFacts: map[string]any{"seconds": float64(tc.final)},
				}}
			}
			var stale model.Task
			require.NoError(t, db.First(&stale, submitted.ID).Error)
			for _, task := range []*model.Task{&submitted, &stale} {
				require.NoError(t, service.UpdateVideoTasks(t.Context(), task.Platform, map[int][]string{task.ChannelId: {"job"}}, map[string]*model.Task{"job": task}))
			}
			var settled model.Task
			require.NoError(t, db.First(&settled, submitted.ID).Error)
			assert.EqualValues(t, tc.status, settled.Status)
			assert.Equal(t, tc.final, settled.Quota)
			require.NotNil(t, settled.PrivateData.FinalBilling)
			assert.Equal(t, "settled", settled.PrivateData.FinalBilling.State)
			if tc.status == model.TaskStatusSuccess {
				assert.Equal(t, "usage", settled.PrivateData.BillingContext.TieredSnapshot.EstimatedTier)
			}
			assertTaskBalances(t, db, info, tc.final)
			model.FlushBatchUpdate()
			assertTaskBalances(t, db, info, tc.final)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ?", info.UserId).Order("id").Find(&logs).Error)
			if tc.submitted == tc.final {
				require.Len(t, logs, 1)
			} else {
				require.Len(t, logs, 2)
				if tc.final > tc.submitted {
					assert.Equal(t, model.LogTypeConsume, logs[1].Type)
					assert.Equal(t, tc.final-tc.submitted, logs[1].Quota)
				} else {
					assert.Equal(t, model.LogTypeRefund, logs[1].Type)
					assert.Equal(t, tc.submitted-tc.final, logs[1].Quota)
				}
			}
		})
	}
}

type taskRefillConnPool struct {
	*sql.DB
	afterCommit func() error
}

func (p *taskRefillConnPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &taskRefillTx{Tx: tx, afterCommit: p.afterCommit}, nil
}

type taskRefillTx struct {
	*sql.Tx
	afterCommit func() error
}

func (tx *taskRefillTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.afterCommit != nil {
		return tx.afterCommit()
	}
	return nil
}

func TestStaleTokenCannotGrantTrustAfterTaskReserve(t *testing.T) {
	require.NoError(t, i18n.Init())
	db := setupTaskSettlementDatabase(t)
	useTaskRedis(t)
	c, info := reservedTaskSubmission(t, db, "trust")
	settings := operation_setting.GetQuotaSetting()
	previous := settings.TrustQuotaUSD
	settings.TrustQuotaUSD = 500 / common.QuotaPerUnit
	t.Cleanup(func() { settings.TrustQuotaUSD = previous })

	token, err := model.GetTokenByKey(info.TokenKey, false)
	require.NoError(t, err)
	require.Equal(t, 900, token.RemainQuota)
	c.Set("token_quota", token.RemainQuota)
	// After authentication the token limit changed. An ordinary relay
	// must not bypass prepayment using the balance from the old session.
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", info.TokenId).
		Updates(map[string]any{"remain_quota": 50, "used_quota": 950}).Error)
	info.Billing = nil
	info.ForcePreConsume = false
	info.PublicTaskID = ""
	apiErr := service.PreConsumeBilling(c, 100, info)
	require.NotNil(t, apiErr)
	assert.Equal(t, "pre_consume_token_quota_failed", string(apiErr.GetErrorCode()))
	wallet, err := model.GetUserQuota(info.UserId, true)
	require.NoError(t, err)
	assert.Equal(t, 900, wallet)
	token, err = model.GetTokenById(info.TokenId)
	require.NoError(t, err)
	assert.Equal(t, 50, token.RemainQuota)
}

func TestTaskReserveAfterCacheLoss(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, scenario := range []string{"refund during refill", "mixed reservations", "redis recovery", "offline refund"} {
		t.Run(scenario, func(t *testing.T) {
			db := setupTaskSettlementDatabase(t)
			useTaskRedis(t)
			common.BatchUpdateEnabled = scenario != "redis recovery"
			t.Cleanup(model.FlushBatchUpdate)
			c, info := reservedTaskSubmission(t, db, "review")
			keys := []string{fmt.Sprintf("user:%d", info.UserId), "token:" + common.GenerateHMAC(info.TokenKey)}
			if scenario == "offline refund" {
				require.Nil(t, service.PreConsumeBilling(c, 1000, info))
			}
			// Prime both caches even if an implementation evicts on reserve.
			_, err := model.GetUserQuota(info.UserId, false)
			require.NoError(t, err)
			_, err = model.GetTokenByKey(info.TokenKey, false)
			require.NoError(t, err)
			var balance, next int
			switch scenario {
			case "refund during refill":
				model.FlushBatchUpdate()
				require.NoError(t, common.RDB.Del(t.Context(), keys...).Err())
				// A reader fills each cold hash between transaction commit and cache publication.
				// Hook Commit instead of gorm:commit_or_rollback_transaction so SQLite's single
				// connection is released before the refill queries run.
				sqlDB, err := db.DB()
				require.NoError(t, err)
				originalPool := db.Statement.ConnPool
				db.Statement.ConnPool = &taskRefillConnPool{DB: sqlDB, afterCommit: func() error {
					amount, err := model.GetUserQuota(info.UserId, false)
					require.NoError(t, err)
					assert.Equal(t, 1000, amount)
					token, err := model.GetTokenByKey(info.TokenKey, false)
					require.NoError(t, err)
					assert.Equal(t, 1000, token.RemainQuota)
					return nil
				}}
				err = info.Billing.Settle(0)
				db.Statement.ConnPool = originalPool
				require.NoError(t, err)
				wallet, err := model.GetUserQuota(info.UserId, false)
				require.NoError(t, err)
				assert.Equal(t, 1000, wallet)
				token, err := model.GetTokenByKey(info.TokenKey, false)
				require.NoError(t, err)
				assert.Equal(t, 1000, token.RemainQuota)
				assert.Zero(t, token.UsedQuota)
				balance, next = 1000, 1050
			case "mixed reservations":
				ok, err := model.TryReserveUserQuota(info.UserId, 40)
				require.NoError(t, err)
				require.True(t, ok)
				ok, err = model.TryReserveTokenQuota(info.TokenId, info.TokenKey, 40, false)
				require.NoError(t, err)
				require.True(t, ok)
				require.NoError(t, common.RDB.Del(t.Context(), keys...).Err())
				// Cover the first retry on this session as well as a new one.
				require.NotNil(t, service.PreConsumeBilling(c, 970, info))
				require.NoError(t, common.RDB.Del(t.Context(), keys...).Err())
				balance, next = 860, 870
			case "redis recovery", "offline refund":
				if scenario == "offline refund" {
					_, err = model.ValidateUserToken(info.TokenKey)
					require.ErrorIs(t, err, model.ErrTokenInvalid)
				}
				// Keep the original cache intact while a different client is offline.
				live := common.RDB
				unavailable := redis.NewClient(&redis.Options{Addr: "localhost:0"})
				require.NoError(t, unavailable.Close())
				common.RDB = unavailable
				if scenario == "offline refund" {
					refundErr := info.Billing.Settle(0)
					common.RDB = live
					require.NoError(t, refundErr)
					token, err := model.ValidateUserToken(info.TokenKey)
					require.NoError(t, err)
					assert.Equal(t, 1000, token.RemainQuota)
					balance, next = 900, 901
				} else {
					reserveErr := service.PreConsumeBilling(c, 800, info)
					common.RDB = live
					require.Nil(t, reserveErr)
					balance, next = 100, 101
				}
				// A legitimate spend must heal the stale snapshot even before
				// a later overspend attempt forces another balance check.
				info.Billing = nil
				info.PublicTaskID = model.GenerateTaskID()
				require.Nil(t, service.PreConsumeBilling(taskSubmissionTestContext(), 100, info))
				wallet, err := model.GetUserQuota(info.UserId, false)
				require.NoError(t, err)
				assert.Equal(t, balance, wallet)
				token, err := model.GetTokenByKey(info.TokenKey, false)
				require.NoError(t, err)
				assert.Equal(t, balance, token.RemainQuota)
				assert.Equal(t, 1000-balance, token.UsedQuota)
			}

			info.Billing = nil
			info.PublicTaskID = model.GenerateTaskID()
			assert.NotNil(t, service.PreConsumeBilling(taskSubmissionTestContext(), next, info))
			// Also exercise both guards independently of the wallet preflight.
			ok, err := model.TryReserveUserQuota(info.UserId, next)
			require.NoError(t, err)
			assert.False(t, ok)
			ok, err = model.TryReserveTokenQuota(info.TokenId, info.TokenKey, next, false)
			require.NoError(t, err)
			assert.False(t, ok)
			model.FlushBatchUpdate()
			for _, forceDB := range []bool{false, true} {
				wallet, err := model.GetUserQuota(info.UserId, forceDB)
				require.NoError(t, err)
				token, err := model.GetTokenByKey(info.TokenKey, forceDB)
				require.NoError(t, err)
				assert.Equal(t, balance, wallet)
				assert.Equal(t, balance, token.RemainQuota)
				assert.Equal(t, 1000-balance, token.UsedQuota)
			}
		})
	}
}

func TestExecuteTaskSubmissionInlineResultAfterWriteFailure(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	common.BatchUpdateEnabled = true
	for _, tc := range []struct {
		name, alsoFail string
		wallet         int
	}{
		{"write only", "", 940},
		{"funding failed", "User", 900},
		{"token and receipt failed", "Token", 900},
		{"deleted token", "deleted", 940},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, info := reservedTaskSubmission(t, db, tc.name)
			info.PriceData.Quota = 60
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:submission-write", func(tx *gorm.DB) {
				if tc.alsoFail != "deleted" && tx.Statement.Schema != nil && (tx.Statement.Schema.Name == "Task" || tx.Statement.Schema.Name == tc.alsoFail) {
					tx.AddError(errors.New("submission write failed"))
				}
			}))
			t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove("test:submission-write")) })
			pinned := imageProtocolTestEndpoint(t)
			c, recorder := newImageProtocolTestContext("")
			c.Set(pluginruntime.ContextKeyPinnedEndpoint, pinned)
			deps := pluginProtocolTestDeps()
			deps.submit = func(c *gin.Context, _ *relaycommon.RelayInfo) (*taskSubmissionOutcome, *dto.TaskError) {
				return executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
					if tc.alsoFail == "deleted" {
						require.NoError(t, db.Delete(&model.Token{}, info.TokenId).Error)
					}
					return &relay.TaskSubmitResult{
						Platform: "image-bridge", Quota: 60, TaskData: []byte(`{"images":["https://cdn.example/inline.png"]}`),
						Immediate: &relaycommon.TaskInfo{Status: model.TaskStatusSuccess},
					}, nil
				})
			}
			serveTaskPluginImageProtocol(c, pinned, deps)
			var stored model.Task
			require.NoError(t, db.Where("task_id = ?", info.PublicTaskID).First(&stored).Error)
			assert.True(t, stored.PrivateData.ResultDiscarded)
			assert.Empty(t, stored.Data)
			require.NotNil(t, stored.PrivateData.SubmitBilling)
			switch tc.alsoFail {
			case "deleted":
				// tx.Unscoped() settles the soft-deleted token atomically with the wallet.
				assert.Equal(t, model.TaskSubmitSettled, stored.PrivateData.SubmitBilling.State)
				assert.Equal(t, new(60), stored.PrivateData.SubmitBilling.ConfirmedQuota)
			default:
				// When the Task receipt write also fails, the stored marker stays pending;
				// for "Token", atomic settlement still rolls back the wallet refund (checked below).
				assert.Equal(t, model.TaskSubmitPending, stored.PrivateData.SubmitBilling.State)
			}
			assert.Error(t, service.SettleTaskSubmission(c, info, &stored))
			if tc.alsoFail != "User" && tc.alsoFail != "Token" {
				assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.Contains(t, recorder.Body.String(), "https://cdn.example/inline.png")
				if tc.alsoFail == "" {
					assertTaskBalances(t, db, info, 60)
				}
				var user model.User
				require.NoError(t, db.First(&user, info.UserId).Error)
				assert.Equal(t, 940, user.Quota)
				assert.Equal(t, 60, user.UsedQuota)
				assert.Equal(t, 1, user.RequestCount)
				var logs []model.Log
				require.NoError(t, db.Where("user_id = ?", info.UserId).Find(&logs).Error)
				require.Len(t, logs, 1)
				assert.Equal(t, 60, logs[0].Quota)
				return
			}
			assert.Equal(t, http.StatusInternalServerError, recorder.Code)
			assert.Contains(t, recorder.Body.String(), "task_billing_settlement_failed")
			assert.NotContains(t, recorder.Body.String(), "inline.png")
			wallet, err := model.GetUserQuota(info.UserId, true)
			require.NoError(t, err)
			assert.Equal(t, tc.wallet, wallet)
		})
	}
}

// Exercise real route preparation, channel re-pinning and wallet/token/
// subscription accounting. Only selection of the second channel is
// deterministic here.
func TestStructuredTaskRetryDatabase(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	previousRetries, previousDisable, previousLog := common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = 1, false, false
	t.Cleanup(func() {
		common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousRetries, previousDisable, previousLog
	})
	service.InitHttpClient()
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": `tier("fixed",0.01)`})
	const source = `
export const meta={apiVersion:1,key:"KEY",name:"Retry test",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",
routes:[{method:"POST",path:"/plugin/submit",type:"submit",decode:"create",render:"show"OPT}]};
export const native={
  create(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
  show(ctx,task){return {id:task.task_id};},
  error(ctx,e){return {by:meta.key,upstream:e.upstream || null,message:e.message};}
};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/"+meta.key,body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:resp.body.id,taskData:resp.body};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
	registry := pluginruntime.NewRegistry()
	for _, spec := range []struct {
		key string
		opt string
	}{
		{"retry-alpha", `,upstreamError:"structured"`},
		{"retry-beta", `,upstreamError:"structured"`},
		{"retry-plain", ""},
	} {
		code := strings.Replace(strings.Replace(source, "KEY", spec.key, 1), "OPT", spec.opt, 1)
		_, err := registry.Register(code, pluginruntime.Options{})
		require.NoError(t, err)
	}
	gen := registry.Generation()
	candidates := gen.LookupDeclaredRoutes("POST", "/plugin/submit")
	require.Len(t, candidates, 3)
	for i, tc := range []struct {
		name        string
		secondIdx   int
		status      int
		billingPref string
		want        string
	}{
		{"final HTTP failure", 1, 400, "wallet_only", `{"by":"retry-beta","upstream":{"status":400,"code":2101,"retryAfter":"2"},"message":"Invalid request"}`},
		{"retry switches to non-structured plugin", 2, 400, "wallet_only", `{"by":"retry-plain","upstream":null,"message":"{\"error\":{\"code\":2101,\"message\":\"last-private\"}}"}`},
		{"local failure", 1, 0, "wallet_only", `{"by":"retry-beta","upstream":null,"message":"Task request failed"}`},
		{"retry succeeds", 1, 200, "wallet_only", ""},
		{"subscription final failure refunds", 1, 503, "subscription_only", `{"by":"retry-beta","upstream":{"status":503,"retryAfter":"2"},"message":"Task request failed"}`},
		{"subscription retry succeeds and settles idempotently", 1, 200, "subscription_only", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.billingPref == "subscription_only" && tc.status != 200 && common.UsingMainDatabase(common.DatabaseTypeSQLite) {
				// model.RefundSubscriptionPreConsume opens a nested DB.Transaction,
				// which deadlocks on a single-connection SQLite :memory: pool.
				t.Skip("subscription refund requires multi-connection DB (verified on MySQL and PostgreSQL)")
			}
			initial := int(20 * common.QuotaPerUnit)
			charge := common.QuotaRound(0.01 * common.QuotaPerUnit)
			user := model.User{Username: fmt.Sprintf("retry_user_%d", i), AffCode: fmt.Sprintf("retry_%d", i), Quota: initial}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("retry-token-%d", i), RemainQuota: initial}
			require.NoError(t, db.Create(&token).Error)
			var sub *model.UserSubscription
			if tc.billingPref == "subscription_only" {
				plan := model.SubscriptionPlan{
					Title:               fmt.Sprintf("RetryPlan-%d", i),
					DurationUnit:        model.SubscriptionDurationDay,
					DurationValue:       1,
					TotalAmount:         int64(initial),
					QuotaResetPeriod:    model.SubscriptionResetNever,
					AllowWalletOverflow: common.GetPointer(false),
					Enabled:             true,
				}
				require.NoError(t, db.Create(&plan).Error)
				now := model.GetDBTimestamp()
				created := model.UserSubscription{
					UserId:              user.Id,
					PlanId:              plan.Id,
					AmountTotal:         int64(initial),
					AmountUsed:          0,
					StartTime:           now,
					EndTime:             now + 3600,
					Status:              "active",
					AllowWalletOverflow: false,
				}
				require.NoError(t, db.Create(&created).Error)
				sub = &created
			}
			secondKey := candidates[tc.secondIdx].Plugin.Meta.Key
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sub != nil {
					var heldSub model.UserSubscription
					assert.NoError(t, db.First(&heldSub, sub.Id).Error)
					assert.Equal(t, int64(charge), heldSub.AmountUsed)
				} else {
					var held model.User
					assert.NoError(t, db.First(&held, user.Id).Error)
					assert.Equal(t, initial-charge, held.Quota)
				}
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					assert.Equal(t, "/retry-alpha", r.URL.Path)
					w.Header().Set("Retry-After", "9")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":123,"message":"first-private"}`))
					return
				}
				assert.Equal(t, "/"+secondKey, r.URL.Path)
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(tc.status)
				if tc.status == 200 {
					_, _ = w.Write([]byte(`{"id":"vendor-job"}`))
					return
				}
				_, _ = w.Write([]byte(`{"error":{"code":2101,"message":"last-private"}}`))
			}))
			defer server.Close()
			channels := make([]model.Channel, len(candidates))
			for j, candidate := range candidates {
				channels[j] = model.Channel{Name: candidate.Plugin.Meta.Key, Type: constant.ChannelTypeTaskPlugin, Key: "test", BaseURL: &server.URL}
				channels[j].SetSetting(kitdto.ChannelSettings{TaskPluginKey: candidate.Plugin.Meta.Key})
				require.NoError(t, db.Create(&channels[j]).Error)
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/plugin/submit", strings.NewReader(`{"model":"document-model"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("group", "default")
			c.Set("username", user.Username)
			c.Set("id", user.Id)
			c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Generation: gen, Plugin: candidates[0].Plugin, Route: candidates[0].Route, Candidates: candidates})
			middleware.PrepareTaskPluginRoute()(c)
			require.False(t, c.IsAborted(), rec.Body.String())
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channels[0], "document-model"))
			info := taskSubmissionRelayInfo(nil)
			info.RequestId = fmt.Sprintf("retry-req-%d", i)
			info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
			info.UserGroup, info.OriginModelName = "default", "document-model"
			info.UserSetting.BillingPreference = tc.billingPref
			info.PublicTaskID, info.LockedChannel = model.GenerateTaskID(), &channels[0]
			outcome, taskErr := executeTaskSubmissionWith(c, info, func(ctx *gin.Context, ri *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				if ri.RetryIndex == 1 && tc.status == 0 {
					return nil, service.TaskErrorWrapperLocal(errors.New("local failure"), "local", 500)
				}
				result, err := relay.RelayTaskSubmit(ctx, ri)
				if err != nil && tc.secondIdx != 2 {
					assert.NotContains(t, fmt.Sprint(err.Error, err.Message), "private")
				}
				ri.LockedChannel = &channels[tc.secondIdx]
				return result, err
			})
			require.False(t, c.Writer.Written())
			expectedCalls := int32(2)
			if tc.status == 0 {
				expectedCalls = 1
			}
			require.Equal(t, expectedCalls, calls.Load(), "%+v", taskErr)
			var tasks int64
			require.NoError(t, db.Model(&model.Task{}).Where("user_id = ?", user.Id).Count(&tasks).Error)
			if tc.status == 200 {
				require.Nil(t, taskErr)
				require.NotNil(t, outcome)
				assert.Equal(t, int64(1), tasks)
				require.NoError(t, info.Billing.Settle(charge))
				info.Billing.Refund(c)
			} else {
				require.NotNil(t, taskErr)
				assert.Nil(t, outcome)
				assert.Zero(t, tasks)
				respondTaskSubmissionError(c, taskErr)
				assert.Equal(t, taskErr.StatusCode, rec.Code)
				assert.JSONEq(t, tc.want, rec.Body.String())
				charge = 0
			}
			require.Eventually(t, func() bool {
				var u model.User
				var tok model.Token
				if db.First(&u, user.Id).Error != nil || db.First(&tok, token.Id).Error != nil {
					return false
				}
				if sub != nil {
					var s model.UserSubscription
					if db.First(&s, sub.Id).Error != nil {
						return false
					}
					if tc.status != 200 {
						var recRow model.SubscriptionPreConsumeRecord
						if db.Where("request_id = ?", info.RequestId).First(&recRow).Error != nil || recRow.Status != "refunded" {
							return false
						}
					}
					return s.AmountUsed == int64(charge) && u.Quota == initial && u.UsedQuota == charge && tok.RemainQuota == initial-charge && tok.UsedQuota == charge
				}
				return u.Quota == initial-charge && u.UsedQuota == charge && tok.RemainQuota == initial-charge && tok.UsedQuota == charge
			}, 3*time.Second, 10*time.Millisecond)
		})
	}
}

func TestExecuteTaskSubmissionChargesDeliveredStreamOnInsertError(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	c, info := reservedTaskSubmission(t, db, "stream")
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail-insert", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "Task" {
			tx.AddError(errors.New("injected task insert error"))
		}
	}))
	info.PriceData.Quota = 60
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		c.SSEvent("result", "ready")
		return &relay.TaskSubmitResult{Platform: "plugin", Quota: 60}, nil
	})
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "task_insert_failed", taskErr.Code)
	assert.True(t, c.Writer.Written())
	var user model.User
	require.NoError(t, db.First(&user, info.UserId).Error)
	assert.Equal(t, 940, user.Quota)
	assert.Equal(t, 60, user.UsedQuota)
	assert.Equal(t, 1, user.RequestCount)
	var logs []model.Log
	require.NoError(t, db.Where("user_id = ?", info.UserId).Find(&logs).Error)
	require.Len(t, logs, 1)
	assert.Equal(t, 60, logs[0].Quota)
}

// A panic after the vendor stream is written settles that result once.
// The hold is not refunded, and the panic text is not appended to the body.
func TestExecuteTaskSubmissionPanicAfterWriteSettlesWithoutRefund(t *testing.T) {
	events := make([]string, 0)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, preConsumed: 40, panicOnReserve: true}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/submit", strings.NewReader(`{}`))
	info := taskSubmissionRelayInfo(billing)

	var outcome *taskSubmissionOutcome
	var taskErr *dto.TaskError
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		outcome, taskErr = executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
			_, err := c.Writer.WriteString("data: delivered\n\n")
			require.NoError(t, err)
			return &relay.TaskSubmitResult{Platform: "plugin", Quota: 60}, nil
		})
	}()

	require.Equal(t, []string{"settle"}, events)
	assert.Equal(t, 60, billing.settledQuota)
	assert.Zero(t, billing.refunds)
	assert.False(t, panicked)
	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "data: delivered\n\n", recorder.Body.String())
	assert.NotContains(t, recorder.Body.String(), "task stream panic")
}

func TestStructuredSubmitPreservesRetryPolicy(t *testing.T) {
	c := taskSubmissionTestContext()
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Route: pluginruntime.Route{Type: pluginruntime.RouteTypeSubmit, UpstreamError: pluginruntime.RouteUpstreamErrorStructured},
	})
	for _, tc := range []struct {
		status int
		want   string
	}{
		{400, "stop"}, {408, "stop"}, {504, "stop"}, {524, "stop"},
		{401, "retry"}, {403, "retry"}, {429, "retry"}, {503, "retry"},
	} {
		taskErr := &dto.TaskError{StatusCode: tc.status, Upstream: &dto.TaskUpstreamError{Status: tc.status}}
		assert.Equal(t, tc.want, decideTaskRetry(c, taskErr, 1).Action, tc.status)
		assert.Equal(t, "stop", decideTaskRetry(c, taskErr, 0).Action, tc.status)
	}
}

func TestAcceptedSubmitStreamNeverRetries(t *testing.T) {
	c := taskSubmissionTestContext()
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "task_accepted", Source: "system"}, decideTaskRetry(c, &dto.TaskError{StatusCode: 502, LocalError: true, NoRetry: true}, 3))
}

// Local task rejections carry a message but no cause; the response and the
// decision record must still be produced.
func TestRespondTaskSubmissionErrorWithoutCause(t *testing.T) {
	previousErrorLog := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = previousErrorLog })
	c := taskSubmissionTestContext()
	taskErr := &dto.TaskError{Code: "get_channel_failed", Message: "no channel", StatusCode: http.StatusServiceUnavailable, LocalError: true}
	require.NotPanics(t, func() { respondTaskSubmissionError(c, taskErr) })
	assert.Equal(t, http.StatusServiceUnavailable, c.Writer.Status())
	events := service.RequestPolicy(c).Events()
	require.Len(t, events, 1)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "request_failed", Source: "system"}, events[0].Decision)
	assert.Equal(t, http.StatusServiceUnavailable, events[0].Status)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"}, decideTaskRetry(c, &dto.TaskError{StatusCode: http.StatusForbidden, LocalError: true, Message: "billing"}, 2), "local errors stop once the status rules do not force a retry")
}

func TestExecuteTaskSubmissionRefundsWhenFinalReserveFails(t *testing.T) {
	events := []string{}
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, reserveErr: errors.New("insufficient funds")}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{Platform: "plugin", Quota: 600, Immediate: &relaycommon.TaskInfo{Status: "SUCCESS"}}, nil
	})
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
	assert.Equal(t, []string{"reserve", "refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDeliveredStreamDisconnectStillPersistsAndLogs(t *testing.T) {
	t.Run("disconnect after full stream persists task and logs consumption", func(t *testing.T) {
		db := setupTaskSettlementDatabase(t)
		c, info := reservedTaskSubmission(t, db, "stream-disconnect-ok")
		reqCtx, cancel := context.WithCancel(c.Request.Context())
		c.Request = c.Request.WithContext(reqCtx)
		info.PriceData.Quota = 60

		outcome, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
			c.SSEvent("result", "ready")
			cancel()
			return &relay.TaskSubmitResult{
				Platform:       "plugin",
				Quota:          60,
				UpstreamTaskID: "up-stream-1",
				Immediate:      &relaycommon.TaskInfo{Status: model.TaskStatusSuccess},
			}, nil
		})
		require.Nil(t, taskErr)
		require.NotNil(t, outcome)
		var user model.User
		require.NoError(t, db.First(&user, info.UserId).Error)
		assert.Equal(t, 940, user.Quota)
		assert.Equal(t, 60, user.UsedQuota)
		assert.Equal(t, 1, user.RequestCount)
		var logs []model.Log
		require.NoError(t, db.Where("user_id = ?", info.UserId).Find(&logs).Error)
		require.Len(t, logs, 1)
		assert.Equal(t, 60, logs[0].Quota)
	})

	t.Run("error after partial stream settles and records consumption log in defer", func(t *testing.T) {
		db := setupTaskSettlementDatabase(t)
		c, info := reservedTaskSubmission(t, db, "stream-disconnect-partial")
		info.PriceData.Quota = 60

		outcome, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
			c.SSEvent("chunk", "partial")
			return nil, service.TaskErrorWrapperLocal(errors.New("client closed"), "stream_aborted", http.StatusBadGateway)
		})
		require.Nil(t, outcome)
		require.NotNil(t, taskErr)
		var user model.User
		require.NoError(t, db.First(&user, info.UserId).Error)
		assert.Equal(t, 900, user.Quota)
		assert.Equal(t, 100, user.UsedQuota)
		assert.Equal(t, 1, user.RequestCount)
		var logs []model.Log
		require.NoError(t, db.Where("user_id = ?", info.UserId).Find(&logs).Error)
		require.Len(t, logs, 1)
		assert.Equal(t, 100, logs[0].Quota)
	})
}

// 令牌预扣失败属于本机校验拒绝：不发起上游请求、不触发重试、不归因成上游响应，也不写渠道错误日志或触发渠道自动禁用。
func TestTaskPreConsumeFailureIsLocalAndDoesNotRetryOrLogChannelError(t *testing.T) {
	db := setupTaskSettlementDatabase(t)
	previousRetries, previousDisable, previousErrorLog := common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = 2, true, true
	t.Cleanup(func() {
		common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousRetries, previousDisable, previousErrorLog
	})
	service.InitHttpClient()
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": `tier("fixed",0.01)`})

	const source = `
export const meta={apiVersion:1,key:"preconsume-local",name:"Preconsume local",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",
routes:[{method:"POST",path:"/plugin/preconsume",type:"submit",decode:"create",render:"show"}]};
export const native={
  create(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
  show(ctx,task){return {id:task.task_id};}
};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/submit",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:resp.body.id,taskData:resp.body};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
	registry := pluginruntime.NewRegistry()
	_, err := registry.Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	gen := registry.Generation()
	candidates := gen.LookupDeclaredRoutes("POST", "/plugin/preconsume")
	require.Len(t, candidates, 1)

	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"should-not-run"}`))
	}))
	defer server.Close()

	user := model.User{Username: "preconsume_user", AffCode: "preconsume_u", Quota: int(20 * common.QuotaPerUnit)}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "preconsume-exhausted-token", Name: "exhausted-key", RemainQuota: -17065, UnlimitedQuota: false}
	require.NoError(t, db.Create(&token).Error)
	channel := model.Channel{
		Name:    "upstream-channel",
		Type:    constant.ChannelTypeTaskPlugin,
		Key:     "test-key",
		Status:  common.ChannelStatusEnabled,
		AutoBan: common.GetPointer(1),
		BaseURL: &server.URL,
	}
	channel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: candidates[0].Plugin.Meta.Key})
	require.NoError(t, db.Create(&channel).Error)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/preconsume", strings.NewReader(`{"model":"document-model"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("group", "default")
	c.Set("username", user.Username)
	c.Set("id", user.Id)
	c.Set("token_id", token.Id)
	c.Set("token_name", token.Name)
	c.Set("original_model", "document-model")
	c.Set("auto_ban", true)
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Generation: gen,
		Plugin:     candidates[0].Plugin,
		Route:      candidates[0].Route,
		Candidates: candidates,
	})
	middleware.PrepareTaskPluginRoute()(c)
	require.False(t, c.IsAborted(), rec.Body.String())
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "document-model"))

	info := taskSubmissionRelayInfo(nil)
	info.RequestId = "preconsume-local-req"
	info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
	info.UserGroup, info.OriginModelName = "default", "document-model"
	info.UserSetting.BillingPreference = "wallet_only"
	info.PublicTaskID, info.LockedChannel = model.GenerateTaskID(), &channel

	outcome, taskErr := executeTaskSubmissionWith(c, info, relay.RelayTaskSubmit)
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
	assert.Equal(t, string(kittypes.ErrorCodePreConsumeTokenQuotaFailed), taskErr.Code)
	assert.True(t, taskErr.LocalError)
	assert.Contains(t, taskErr.Message, "token quota is not enough")
	assert.Zero(t, upstreamCalls.Load(), "预扣费失败不得向上游发请求")
	assert.Equal(t, 1, service.RequestPolicy(c).Attempts, "本机令牌额度不足不得重试")
	assert.Len(t, c.GetStringSlice("use_channel"), 1)

	events := service.RequestPolicy(c).Events()
	require.Len(t, events, 3)
	assert.Equal(t, service.PolicyDecision{Action: "attempt", Reason: "channel_selected", Source: "routing"}, events[0].Decision)
	assert.Equal(t, "local", events[1].ErrorSource)
	assert.Equal(t, string(kittypes.ErrorCodePreConsumeTokenQuotaFailed), events[1].ErrorCode)
	assert.Equal(t, service.PolicyDecision{Action: "failure", Reason: "local_rejection", Source: "local"}, events[1].Decision)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"}, events[2].Decision)
	assert.Equal(t, "unchanged", events[2].Health)

	var errorLogCount int64
	require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&errorLogCount).Error)
	assert.Zero(t, errorLogCount, "本机预扣费失败不应写入渠道错误日志")

	var storedChannel model.Channel
	require.NoError(t, db.First(&storedChannel, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusEnabled, storedChannel.Status)

	respondTaskSubmissionError(c, taskErr)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Len(t, service.RequestPolicy(c).Events(), 3, "已有终止决策时不重复追加终态事件")
}

func TestTaskErrorAdaptationAndRetryPolicy(t *testing.T) {
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = previousAutoDisable })

	assert.Nil(t, service.TaskErrorFromAPIError(nil))
	assert.Nil(t, taskSubmissionAPIError(nil))

	nilCauseLocalErr := kittypes.NewErrorWithStatusCode(
		errors.New("placeholder"),
		kittypes.ErrorCodePreConsumeTokenQuotaFailed,
		http.StatusForbidden,
		kittypes.ErrOptionWithSkipRetry(),
	)
	nilCauseLocalErr.Err = nil

	for _, tc := range []struct {
		name           string
		taskErr        *dto.TaskError
		retryTimes     int
		wantLocal      bool
		wantSource     string
		wantCode       kittypes.ErrorCode
		wantDisable    bool
		wantDecision   service.PolicyDecision
		wantMsgContain string
	}{
		{
			name: "pre-consume token quota 403",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewErrorWithStatusCode(
				errors.New("token quota is not enough, token remain quota: ＄-0.034130, need quota: ＄0.002764"),
				kittypes.ErrorCodePreConsumeTokenQuotaFailed,
				http.StatusForbidden,
				kittypes.ErrOptionWithSkipRetry(),
				kittypes.ErrOptionWithNoRecordErrorLog(),
			)),
			retryTimes:     2,
			wantLocal:      true,
			wantSource:     "local",
			wantCode:       kittypes.ErrorCodePreConsumeTokenQuotaFailed,
			wantDisable:    false,
			wantDecision:   service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
			wantMsgContain: "token quota is not enough",
		},
		{
			name: "pre-consume db 500 skip retry",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewError(
				errors.New("database unavailable"),
				kittypes.ErrorCodeUpdateDataError,
				kittypes.ErrOptionWithSkipRetry(),
			)),
			retryTimes:   2,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodeUpdateDataError,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name:         "TaskErrorFromAPIError handles nil inner Err",
			taskErr:      service.TaskErrorFromAPIError(nilCauseLocalErr),
			retryTimes:   1,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodePreConsumeTokenQuotaFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name: "TaskErrorFromAPIError preserves upstream error",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewOpenAIError(
				errors.New("Permission denied"),
				kittypes.ErrorCodeBadResponseStatusCode,
				http.StatusForbidden,
			)),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "upstream",
			wantCode:     kittypes.ErrorCodeBadResponseStatusCode,
			wantDisable:  true,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
		{
			name:         "local wrapper without NewAPIError stays local",
			taskErr:      &dto.TaskError{Code: "get_channel_failed", Message: "Permission denied", StatusCode: http.StatusForbidden, LocalError: true},
			retryTimes:   2,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodeGetChannelFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name:         "transport error keeps transport source",
			taskErr:      service.TaskErrorWrapper(errors.New("dial tcp timeout"), "do_request_failed", http.StatusInternalServerError),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "transport",
			wantCode:     kittypes.ErrorCodeDoRequestFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
		{
			name:         "upstream 403 keeps upstream source and disable check",
			taskErr:      service.TaskErrorWrapper(errors.New("Permission denied"), "fail_to_fetch_task", http.StatusForbidden),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "upstream",
			wantCode:     kittypes.ErrorCodeBadResponseStatusCode,
			wantDisable:  true,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotNil(t, tc.taskErr)
			assert.Equal(t, tc.wantLocal, tc.taskErr.LocalError)
			if tc.wantMsgContain != "" {
				assert.Contains(t, tc.taskErr.Message, tc.wantMsgContain)
			}

			apiErr := taskSubmissionAPIError(tc.taskErr)
			require.NotNil(t, apiErr)
			assert.Equal(t, tc.wantSource, service.RelayErrorSource(apiErr))
			assert.Equal(t, tc.wantCode, apiErr.GetErrorCode())
			assert.Equal(t, tc.wantDisable, service.ShouldDisableChannel(apiErr))

			c := taskSubmissionTestContext()
			assert.Equal(t, tc.wantDecision, decideTaskRetry(c, tc.taskErr, tc.retryTimes))
		})
	}
}
