package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"

	"github.com/MoeForge/moego/ojson"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"
)

// TaskPollingAdaptor 定义轮询所需的最小适配器接口，避免 service -> relay 的循环依赖
type TaskPollingAdaptor interface {
	Init(info *relaycommon.RelayInfo)
	FetchTask(baseURL string, key string, task *model.Task, proxy string) (*http.Response, error)
	ParseTaskResult(task *model.Task, resp *http.Response, body []byte) (*relaycommon.TaskInfo, error)
	// AdjustBillingOnComplete 在任务到达终态（成功/失败）时由轮询循环调用。
	// 返回正数触发差额结算（补扣/退还），返回 0 保持预扣费金额不变。
	AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int
}

type BatchTaskPollingAdaptor interface {
	TaskPollingAdaptor
	FetchMode() string
	FetchBatchTasks(baseURL, key string, tasks []*model.Task, proxy string) (*http.Response, error)
	ParseBatchResult(tasks []*model.Task, resp *http.Response, body []byte) (map[string]*BatchTaskResult, error)
}

const (
	pollClassOK           = "ok"
	pollClassOtherClient  = "other_client"
	pollClassNotFound     = "not_found"
	pollClassAuth         = "auth"
	pollClassTransient    = "transient"
	pollClassUnrecognized = "unrecognized"
	pollClassHookError    = "hook_error"
	pollClassTransport    = "transport_error"
)

type BatchTaskResult struct {
	TaskInfo   relaycommon.TaskInfo
	Action     string
	SubmitTime int64
	StartTime  int64
	FinishTime int64
	Data       any
}

// GetTaskAdaptorFunc 由 main 包注入，用于获取指定平台的任务适配器。
// 打破 service -> relay -> relay/channel -> service 的循环依赖。
var GetTaskAdaptorFunc func(platform constant.TaskPlatform) TaskPollingAdaptor

// ReportTaskFunc is injected by main: it hands a task that reached its final
// state to the request plugins' report hooks (requestplugin.ReportTask).
var ReportTaskFunc func(task *model.Task)

// reportFinalTask reports a task once, after its final state is stored and
// settled. A task no instance may report costs nothing.
func reportFinalTask(task *model.Task) {
	if ReportTaskFunc != nil && task.PrivateData.RequestPlugins != nil {
		ReportTaskFunc(task)
	}
}

// claimTerminalTask writes a review marker in the same CAS as the terminal
// status. A crash after this point must never lead to an automatic replay.
func claimTerminalTask(task *model.Task, from model.TaskStatus) (bool, error) {
	if from == model.TaskStatusSuccess || from == model.TaskStatusFailure || task.SubmitBillingPending() {
		return false, nil
	}
	if !task.PollingQuarantined() {
		task.PrivateData.PollRetry = nil
	}
	task.PrivateData.FinalBilling = &model.TaskFinalBilling{
		State: "pending", PreConsumedQuota: task.Quota, UpdatedAt: common.GetTimestamp(),
	}
	won, err := task.UpdateWithStatus(from)
	if won {
		// The persisted pending state cannot authorize another worker to settle.
		task.PrivateData.FinalBilling.State = ""
	} else if task.ID > 0 {
		// A synchronous caller must not display an outcome that lost the CAS.
		var current model.Task
		if readErr := model.DB.First(&current, task.ID).Error; readErr == nil {
			*task = current
		} else {
			task.Status, task.Progress, task.PrivateData.ResultURL, task.Data = from, "", "", nil
			err = errors.Join(err, readErr)
		}
	}
	return won, err
}

// failUnpollableTask is also used when there is no adaptor or upstream ID.
// Only the winner may refund and report. Legacy timeouts never refund.
func failUnpollableTask(ctx context.Context, task *model.Task, reason string, legacy bool) bool {
	from := task.Status
	task.Status = model.TaskStatusFailure
	task.Progress = taskcommon.ProgressComplete
	task.FinishTime = common.GetTimestamp()
	task.FailReason = reason
	var won bool
	var err error
	if legacy {
		task.Quota = 0
		won, err = task.UpdateWithStatus(from)
	} else {
		won, err = claimTerminalTask(task, from)
	}
	if err != nil {
		logger.LogError(ctx, common.LogText("failed to finalize unpollable task id=%d: %v", task.ID, err))
	}
	if !won {
		return false
	}
	if !legacy {
		RefundTaskQuota(ctx, task, reason)
	}
	reportFinalTask(task)
	return true
}

// sweepTimedOutTasks 在主轮询之前独立清理超时任务。
// 每次最多处理 100 条，剩余的下个周期继续处理。
// 使用 per-task CAS (UpdateWithStatus) 防止覆盖被正常轮询已推进的任务。
func sweepTimedOutTasks(ctx context.Context) {
	if constant.TaskTimeoutMinutes <= 0 {
		return
	}
	cutoff := time.Now().Unix() - int64(constant.TaskTimeoutMinutes)*60
	tasks := model.GetTimedOutUnfinishedTasks(cutoff, 100)
	if len(tasks) == 0 {
		return
	}

	if err := model.QuarantineAmbiguousTasks(ctx, tasks); err != nil {
		logger.LogError(ctx, common.LogText("failed to check task polling identities: %v", err))
		return
	}
	reason := "Task timed out"
	legacyReason := "Task timed out (a task left by the old system is not refunded; contact the administrator)"
	timedOutCount := 0
	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		legacy := task.SubmitTime > 0 && task.SubmitTime < model.TaskRefundLegacyCutoff
		if failUnpollableTask(ctx, task, lo.If(legacy, legacyReason).Else(reason), legacy) {
			timedOutCount++
		}
	}

	if timedOutCount > 0 {
		logger.LogInfo(ctx, common.LogText("sweepTimedOutTasks: timed out %d tasks", timedOutCount))
	}
}

// TaskPollSummary is the result recorded on an async_task_poll system task row,
// summarizing one polling pass.
type TaskPollSummary struct {
	UnfinishedTasks  int `json:"unfinished_tasks"`
	PlatformsScanned int `json:"platforms_scanned"`
	NullTasksFailed  int `json:"null_tasks_failed"`
}

// RunTaskPollingOnce performs one async-task (Suno/video) polling pass
// synchronously. It honors ctx cancellation (the system-task runner cancels it
// when the lease is lost) and, when report is non-nil, reports progress as
// (processedPlatforms, totalPlatforms). It returns immediately if the task
// adaptor factory has not been wired yet, to avoid a nil call during startup.
func RunTaskPollingOnce(ctx context.Context, report func(processed, total int)) TaskPollSummary {
	summary := TaskPollSummary{}
	if GetTaskAdaptorFunc == nil {
		return summary
	}
	if ctx == nil {
		ctx = context.Background()
	}

	common.SysLog(common.LogText("task progress polling started"))
	sweepTimedOutTasks(ctx)
	allTasks := model.GetAllUnFinishSyncTasks(constant.TaskQueryLimit)
	summary.UnfinishedTasks = len(allTasks)
	if err := model.QuarantineAmbiguousTasks(ctx, allTasks); err != nil {
		logger.LogError(ctx, common.LogText("failed to check task polling identities: %v", err))
		return summary
	}
	platformTask := make(map[constant.TaskPlatform][]*model.Task)
	for _, t := range allTasks {
		platformTask[t.Platform] = append(platformTask[t.Platform], t)
	}

	totalPlatforms := len(platformTask)
	processedPlatforms := 0
	for platform, tasks := range platformTask {
		if ctx.Err() != nil {
			break
		}
		if report != nil {
			report(processedPlatforms, totalPlatforms)
		}
		processedPlatforms++
		if len(tasks) == 0 {
			continue
		}
		summary.PlatformsScanned++
		taskChannelM := make(map[int][]string)
		taskM := make(map[string]*model.Task)
		for _, task := range tasks {
			if ctx.Err() != nil {
				return summary
			}
			upstreamID := task.GetUpstreamTaskID()
			if upstreamID == "" {
				logger.LogWarn(ctx, common.LogText("task id=%d has no upstream or public task ID", task.ID))
				if failUnpollableTask(ctx, task, "Failed to query the upstream task status", false) {
					summary.NullTasksFailed++
				}
				continue
			}
			if task.PollingQuarantined() {
				continue
			}
			rowID := strconv.FormatInt(task.ID, 10)
			taskM[rowID] = task
			taskChannelM[task.ChannelId] = append(taskChannelM[task.ChannelId], rowID)
		}
		if len(taskChannelM) == 0 {
			continue
		}

		DispatchPlatformUpdate(ctx, platform, taskChannelM, taskM)
	}
	if report != nil && ctx.Err() == nil {
		report(totalPlatforms, totalPlatforms)
	}
	common.SysLog(common.LogText("task progress polling finished"))
	return summary
}

// Back off local faults independently of upstream failures. The scheduler
// normally runs every 15 seconds; cap retries at one attempt per four minutes.
func deferLocalPoll(ctx context.Context, task *model.Task, class string) {
	if task == nil || task.PollingQuarantined() || task.SubmitBillingPending() || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return
	}
	count := 1
	if prev := task.PrivateData.PollRetry; prev != nil && prev.Class == class && prev.Count > 0 {
		count += prev.Count
	}
	retry := &model.TaskPollRetry{Class: class, Count: count, NextAt: common.GetTimestamp() + (15 << min(count-1, 4))}
	if err := task.DeferPolling(ctx, retry); err != nil {
		logger.LogError(ctx, common.LogText("failed to defer polling for task id=%d: %v", task.ID, err))
		return
	}
	task.PrivateData.PollRetry = retry
	logger.LogWarn(ctx, common.LogText("task polling deferred (channel=%d, class=%s, count=%d, next=%d, submitted=%d)", task.ChannelId, class, count, retry.NextAt, task.SubmitTime))
}

// CanPollTaskNow applies the scheduler's identity and retry checks to a
// single task requested by a synchronous image or video client.
func CanPollTaskNow(ctx context.Context, task *model.Task) bool {
	if task.PollingQuarantined() || task.SubmitBillingPending() || task.PrivateData.FinalBilling != nil || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure || task.GetUpstreamTaskID() == "" {
		return false
	}
	if retry := task.PrivateData.PollRetry; retry != nil && retry.NextAt > common.GetTimestamp() {
		return false
	}
	if err := model.QuarantineAmbiguousTasks(ctx, []*model.Task{task}); err != nil {
		logger.LogError(ctx, common.LogText("failed to check task polling identities: %v", err))
		return false
	}
	return !task.PollingQuarantined()
}

func pollingChannelError(err error) string {
	switch {
	case errors.Is(err, model.ErrPollingChannelMissing):
		return "channel_missing"
	case errors.Is(err, model.ErrPollingChannelDisabled):
		return "channel_disabled"
	case errors.Is(err, model.ErrPollingKeyRevoked):
		return "credential_revoked"
	default:
		return "channel_unavailable"
	}
}

// DispatchPlatformUpdate 按平台分发轮询更新
func DispatchPlatformUpdate(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) {
	if ctx == nil {
		ctx = context.Background()
	}
	if platform == constant.TaskPlatformMidjourney {
		// MJ 轮询由其自身处理，这里预留入口
		return
	}
	adaptor := GetTaskAdaptorFunc(platform)
	if batchAdaptor, ok := adaptor.(BatchTaskPollingAdaptor); ok && batchAdaptor.FetchMode() == "batch" {
		if err := UpdateBatchTasks(ctx, batchAdaptor, taskChannelM, taskM); err != nil {
			common.SysLog(common.LogText("UpdateBatchTasks fail: %s", err))
		}
		return
	}
	if err := UpdateVideoTasks(ctx, platform, taskChannelM, taskM); err != nil {
		common.SysLog(common.LogText("UpdateVideoTasks fail: %s", err))
	}
}

func UpdateBatchTasks(ctx context.Context, adaptor BatchTaskPollingAdaptor, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := updateBatchTasks(ctx, adaptor, channelId, taskIds, taskM)
		if err != nil {
			logger.LogError(ctx, common.LogText("channel #%d failed to update async tasks: %s", channelId, err.Error()))
		}
	}
	return nil
}

func updateBatchTasks(ctx context.Context, adaptor BatchTaskPollingAdaptor, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, common.LogText("channel #%d has %d unfinished tasks", channelId, len(taskIds)))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(taskIds) == 0 {
		return nil
	}
	ch, err := model.ChannelForTaskPolling(channelId)
	if err != nil {
		for _, id := range taskIds {
			deferLocalPoll(ctx, taskM[id], pollingChannelError(err))
		}
		return fmt.Errorf("channel %d unavailable, deferring polling: %w", channelId, err)
	}
	proxy := ch.GetSetting().Proxy
	baseURL := ch.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(ch.Type)
	}
	// A batch uses the single credential selected for its submitting identity.
	// Account-based adaptors still need the channel's lines to locate the account.
	type pollBatch struct {
		key   string
		tasks []*model.Task
	}
	var batches []*pollBatch
	byCredential := make(map[model.PollingCredential]*pollBatch)
	for _, id := range taskIds {
		task := taskM[id]
		if task == nil || task.PollingQuarantined() || task.SubmitBillingPending() || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
			continue
		}
		key, err := ch.TaskPollingKey(task)
		if err != nil {
			deferLocalPoll(ctx, task, pollingChannelError(err))
			continue
		}
		credential := task.PollingCredential()
		batch := byCredential[credential]
		if batch == nil {
			batch = &pollBatch{key: key}
			byCredential[credential] = batch
			batches = append(batches, batch)
		}
		batch.tasks = append(batch.tasks, task)
	}
	var errs []error
	for i, batch := range batches {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i > 0 {
			if err := ch.RecheckPollingCredentials(); err != nil {
				for _, remaining := range batches[i:] {
					for _, task := range remaining.tasks {
						deferLocalPoll(ctx, task, pollingChannelError(err))
					}
				}
				return errors.Join(append(errs, err)...)
			}
		}
		adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: ch.Type, ChannelId: ch.Id, ChannelBaseUrl: baseURL,
			ChannelSetting: ch.GetSetting(), HeadersOverride: ch.GetHeaderOverride(), ApiKey: batch.key,
		}})
		if err := pollTaskBatch(ctx, adaptor, channelId, baseURL, batch.key, proxy, batch.tasks); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// pollTaskBatch sends one batch query for tasks and applies the results it
// returns for them.
func pollTaskBatch(ctx context.Context, adaptor BatchTaskPollingAdaptor, channelId int, baseURL, key, proxy string, tasks []*model.Task) error {
	resp, err := adaptor.FetchBatchTasks(baseURL, key, tasks, proxy)
	if err != nil {
		common.SysLog(common.LogText("Get Task Do req error: %v", err))
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransport, 0, err.Error())
	}
	defer resp.Body.Close()
	const maxTaskPollResponseBytes = 16 << 20
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxTaskPollResponseBytes+1))
	if err != nil {
		common.SysLog(common.LogText("Get Suno Task parse body error: %v", err))
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransport, resp.StatusCode, err.Error())
	}
	if int64(len(responseBody)) > maxTaskPollResponseBytes {
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransport, resp.StatusCode, "upstream task batch response exceeds size limit")
	}
	switch classifyPollHTTP(resp.StatusCode) {
	case pollClassNotFound:
		for _, task := range tasks {
			if task != nil {
				logger.LogWarn(ctx, common.LogText("task %s poll %s (failures=%d, http=%d): %s", task.TaskID, pollClassNotFound, task.PrivateData.PollFailures, resp.StatusCode, unrecognizedPollDetail("", responseBody)))
			}
		}
		return failTasksFromPoll(ctx, adaptor, tasks, "Upstream task not found")
	case pollClassAuth:
		logger.LogWarn(ctx, common.LogText("task poll auth failure channel_id=%d http=%d", channelId, resp.StatusCode))
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassAuth, resp.StatusCode, "")
	case pollClassTransient:
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransient, resp.StatusCode, "")
	}
	responseItems, err := adaptor.ParseBatchResult(tasks, resp, responseBody)
	if err != nil {
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassHookError, resp.StatusCode, err.Error())
	}
	batch := make(map[string]*model.Task, len(tasks))
	for _, task := range tasks {
		batch[task.GetUpstreamTaskID()] = task
	}
	for upstreamID, responseItem := range responseItems {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		task := batch[upstreamID]
		if task == nil {
			logger.LogWarn(ctx, common.LogText("Batch task response ignored: unknown task_id=%s", upstreamID))
			continue
		}
		snap := task.Snapshot()
		task.PrivateData.PollRetry = nil
		httpClass := classifyPollHTTP(resp.StatusCode)
		parsedStatus := model.TaskStatus(responseItem.TaskInfo.Status)
		if parsedStatus == model.TaskStatusUnknown || parsedStatus == "" || !knownPollStatus(parsedStatus) {
			if err := recordPollFailure(ctx, adaptor, task, snap.Status, pollClassUnrecognized, resp.StatusCode, responseItem.TaskInfo.Reason); err != nil {
				common.SysLog(common.LogText("UpdateSunoTask task error: %s", err.Error()))
			}
			continue
		}
		if httpClass == pollClassOtherClient && isNonTerminalPollStatus(parsedStatus) {
			if err := recordPollFailure(ctx, adaptor, task, snap.Status, pollClassUnrecognized, resp.StatusCode, responseItem.TaskInfo.Reason); err != nil {
				common.SysLog(common.LogText("UpdateSunoTask task error: %s", err.Error()))
			}
			continue
		}
		if isNonTerminalPollStatus(parsedStatus) {
			task.PrivateData.PollFailures = 0
		}
		if len(responseItem.TaskInfo.PluginState) > 0 {
			task.PrivateData.PluginState = responseItem.TaskInfo.PluginState
		}
		task.Status = lo.If(parsedStatus != "", parsedStatus).Else(task.Status)
		task.FailReason = lo.If(responseItem.TaskInfo.Reason != "", responseItem.TaskInfo.Reason).Else(task.FailReason)
		task.SubmitTime = lo.If(responseItem.SubmitTime != 0, responseItem.SubmitTime).Else(task.SubmitTime)
		task.StartTime = lo.If(responseItem.StartTime != 0, responseItem.StartTime).Else(task.StartTime)
		task.FinishTime = lo.If(responseItem.FinishTime != 0, responseItem.FinishTime).Else(task.FinishTime)
		if responseItem.TaskInfo.Progress != "" {
			task.Progress = responseItem.TaskInfo.Progress
		}
		if responseItem.TaskInfo.Reason != "" || task.Status == model.TaskStatusFailure {
			logger.LogInfo(ctx, common.LogText("%s failed: %s", task.TaskID, task.FailReason))
			task.Status = model.TaskStatusFailure
			task.Progress = "100%"
		}
		if responseItem.TaskInfo.Status == model.TaskStatusSuccess {
			task.Progress = "100%"
		}
		if responseItem.Data != nil {
			rawData, marshalErr := common.Marshal(responseItem.Data)
			if marshalErr != nil {
				logger.LogWarn(ctx, common.LogText("Batch task %s data marshal failed: %s", task.TaskID, marshalErr.Error()))
			} else {
				redactedData := redactVideoResponseBody(rawData)
				const maxBatchTaskDataBytes = 4 << 20
				if len(redactedData) > maxBatchTaskDataBytes {
					logger.LogWarn(ctx, common.LogText("Batch task %s redacted data exceeds %d bytes; preserving existing task data", task.TaskID, maxBatchTaskDataBytes))
				} else {
					task.SetData(json.RawMessage(redactedData))
				}
			}
		} else if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
			logger.LogWarn(ctx, common.LogText(
				"Batch task %s reached terminal status without data; preserving existing task data",
				task.TaskID,
			))
		}
		if responseItem.TaskInfo.Url != "" {
			task.PrivateData.ResultURL = responseItem.TaskInfo.Url
		}

		isDone := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
		terminalTransition := isDone && snap.Status != task.Status
		var won bool
		var updateErr error
		if terminalTransition {
			won, updateErr = claimTerminalTask(task, snap.Status)
		} else {
			won, updateErr = task.UpdateWithStatus(snap.Status)
		}
		if updateErr != nil {
			common.SysLog(common.LogText("UpdateSunoTask task error: %s", updateErr.Error()))
			continue
		}
		if !won {
			logger.LogWarn(ctx, common.LogText("Batch task %s already transitioned by another process, skip billing", task.TaskID))
			continue
		}
		if terminalTransition {
			finalizeTerminalTask(ctx, adaptor, task, &responseItem.TaskInfo)
		}
	}
	return nil
}

// UpdateVideoTasks 按渠道更新所有视频任务
func UpdateVideoTasks(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	channelIDs := make([]int, 0, len(taskChannelM))
	for channelID := range taskChannelM {
		channelIDs = append(channelIDs, channelID)
	}
	slices.Sort(channelIDs)

	var wg sync.WaitGroup
	for _, channelId := range channelIDs {
		taskIds := taskChannelM[channelId]
		if len(taskIds) == 0 {
			continue
		}
		taskIds = append([]string(nil), taskIds...)

		wg.Add(1)
		gopool.Go(func() {
			defer wg.Done()
			if err := updateVideoTasks(ctx, platform, channelId, taskIds, taskM); err != nil {
				logger.LogError(ctx, common.LogText("Channel #%d failed to update video async tasks: %s", channelId, err.Error()))
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func updateVideoTasks(ctx context.Context, platform constant.TaskPlatform, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, common.LogText("Channel #%d pending video tasks: %d", channelId, len(taskIds)))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(taskIds) == 0 {
		return nil
	}
	cacheGetChannel, err := model.ChannelForTaskPolling(channelId)
	if err != nil {
		for _, id := range taskIds {
			deferLocalPoll(ctx, taskM[id], pollingChannelError(err))
		}
		return fmt.Errorf("channel %d unavailable, deferring polling: %w", channelId, err)
	}
	adaptor := GetTaskAdaptorFunc(platform)
	if adaptor == nil {
		for _, id := range taskIds {
			deferLocalPoll(ctx, taskM[id], "adaptor_missing")
		}
		return fmt.Errorf("video adaptor not found")
	}
	info := &relaycommon.RelayInfo{}
	info.ChannelMeta = &relaycommon.ChannelMeta{
		ChannelType:     cacheGetChannel.Type,
		ChannelId:       cacheGetChannel.Id,
		ChannelBaseUrl:  cacheGetChannel.GetBaseURL(),
		ChannelSetting:  cacheGetChannel.GetSetting(),
		HeadersOverride: cacheGetChannel.GetHeaderOverride(),
	}
	info.ApiKey = cacheGetChannel.Key
	adaptor.Init(info)
	disablePollingSleep := cacheGetChannel.GetOtherSettings().DisableTaskPollingSleep
	for i, taskId := range taskIds {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i > 0 && !common.MemoryCacheEnabled {
			if err := cacheGetChannel.RecheckPollingCredentials(); err != nil {
				for _, id := range taskIds[i:] {
					deferLocalPoll(ctx, taskM[id], pollingChannelError(err))
				}
				return err
			}
		}
		if err := updateVideoSingleTask(ctx, adaptor, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, common.LogText("Failed to update video task %s: %s", taskId, err.Error()))
		}
		if disablePollingSleep || i == len(taskIds)-1 {
			continue
		}

		// sleep 1 second between tasks for this channel only.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return nil
}

func updateVideoSingleTask(ctx context.Context, adaptor TaskPollingAdaptor, ch *model.Channel, taskId string, taskM map[string]*model.Task) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	baseURL := constant.GetChannelBaseURL(ch.Type)
	if ch.GetBaseURL() != "" {
		baseURL = ch.GetBaseURL()
	}
	proxy := ch.GetSetting().Proxy

	task := taskM[taskId]
	if task == nil {
		logger.LogError(ctx, common.LogText("Task %s not found in taskM", taskId))
		return fmt.Errorf("task %s not found", taskId)
	}
	if task.PollingQuarantined() || task.SubmitBillingPending() || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return nil
	}
	key, err := ch.TaskPollingKey(task)
	if err != nil {
		deferLocalPoll(ctx, task, pollingChannelError(err))
		return err
	}
	from := task.Status
	resp, err := adaptor.FetchTask(baseURL, key, task, proxy)
	if err != nil {
		return recordPollFailure(ctx, adaptor, task, from, pollClassTransport, 0, err.Error())
	}
	defer resp.Body.Close()
	const maxTaskPollResponseBytes = 16 << 20
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxTaskPollResponseBytes+1))
	if err != nil {
		return recordPollFailure(ctx, adaptor, task, from, pollClassTransport, resp.StatusCode, err.Error())
	}
	if int64(len(responseBody)) > maxTaskPollResponseBytes {
		return recordPollFailure(ctx, adaptor, task, from, pollClassTransport, resp.StatusCode, "upstream task response exceeds size limit")
	}

	logger.LogDebug(ctx, "updateVideoSingleTask response: %s", responseBody)

	switch classifyPollHTTP(resp.StatusCode) {
	case pollClassNotFound:
		logger.LogWarn(ctx, common.LogText("task %s poll %s (failures=%d, http=%d): %s", task.TaskID, pollClassNotFound, task.PrivateData.PollFailures, resp.StatusCode, unrecognizedPollDetail("", responseBody)))
		return failTaskFromPoll(ctx, adaptor, task, from, "Upstream task not found")
	case pollClassAuth:
		logger.LogWarn(ctx, common.LogText("task poll auth failure channel_id=%d task=%s http=%d", ch.Id, task.TaskID, resp.StatusCode))
		return recordPollFailure(ctx, adaptor, task, from, pollClassAuth, resp.StatusCode, "")
	case pollClassTransient:
		return recordPollFailure(ctx, adaptor, task, from, pollClassTransient, resp.StatusCode, "")
	}

	// Only a downstream New API channel can return a gateway TaskDto.
	// A vendor's code:"success" still requires its plugin parser and usage hook.
	var envelope taskdto.TaskResponse[taskdto.TaskDto]
	var taskResult *relaycommon.TaskInfo
	if ch.Type == constant.ChannelTypeNewAPI && common.Unmarshal(responseBody, &envelope) == nil &&
		envelope.IsSuccess() && envelope.Data.TaskID != "" &&
		knownPollStatus(model.TaskStatus(envelope.Data.Status)) {
		dto := envelope.Data
		if dto.TaskID != task.GetUpstreamTaskID() {
			return recordPollFailure(ctx, adaptor, task, from, pollClassUnrecognized, resp.StatusCode, "upstream task id mismatch")
		}
		taskResult = &relaycommon.TaskInfo{TaskID: dto.TaskID, Status: dto.Status, Url: dto.ResultURL, Progress: dto.Progress, Reason: dto.FailReason}
		// A gateway may wrap the vendor payload. Older responses omit the
		// numeric row ID, platform or nested data. Use the validated plugin
		// measurements, preserving the gateway's public result when available.
		if dto.Status == model.TaskStatusSuccess {
			payload := dto.Data
			trimmedData := strings.TrimSpace(string(dto.Data))
			hasDTOData := trimmedData != "" && trimmedData != "null"
			if !hasDTOData {
				payload = responseBody
			}
			parsed, parseErr := adaptor.ParseTaskResult(task, resp, payload)
			if parseErr == nil && parsed != nil && parsed.Status == dto.Status {
				taskResult.UsageFacts = parsed.UsageFacts
				taskResult.TotalTokens, taskResult.CompletionTokens = parsed.TotalTokens, parsed.CompletionTokens
				if taskResult.Url == "" {
					taskResult.Url = parsed.Url
				}
			}
			if taskResult.Url == "" && (strings.HasPrefix(dto.FailReason, "https://") || strings.HasPrefix(dto.FailReason, "http://")) {
				taskResult.Url = dto.FailReason
			}
			if taskResult.Url == "" && parseErr == nil && parsed != nil &&
				(parsed.Status == model.TaskStatusFailure ||
					(hasDTOData && (parsed.Status == model.TaskStatusUnknown || parsed.Status == "" || !knownPollStatus(model.TaskStatus(parsed.Status))))) {
				taskResult = parsed
			}
		}
	} else if taskResult, err = adaptor.ParseTaskResult(task, resp, responseBody); err != nil {
		return recordPollFailure(ctx, adaptor, task, from, pollClassHookError, resp.StatusCode, err.Error())
	}
	if taskResult == nil {
		return recordPollFailure(ctx, adaptor, task, from, pollClassUnrecognized, resp.StatusCode, "empty task result")
	}

	parsedStatus := model.TaskStatus(taskResult.Status)
	if parsedStatus == model.TaskStatusUnknown || parsedStatus == "" || !knownPollStatus(parsedStatus) {
		return recordPollFailure(ctx, adaptor, task, from, pollClassUnrecognized, resp.StatusCode, unrecognizedPollDetail(taskResult.Reason, responseBody))
	}
	if classifyPollHTTP(resp.StatusCode) == pollClassOtherClient && isNonTerminalPollStatus(parsedStatus) {
		return recordPollFailure(ctx, adaptor, task, from, pollClassUnrecognized, resp.StatusCode, unrecognizedPollDetail(taskResult.Reason, responseBody))
	}

	return ApplyVideoTaskResult(ctx, adaptor, task, taskResult, responseBody)
}

// ApplyVideoTaskResult persists one parsed upstream observation. Realtime
// refresh and scheduled polling share the same terminal CAS and settlement.
func ApplyVideoTaskResult(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo, responseBody []byte) error {
	if task.PollingQuarantined() || task.SubmitBillingPending() || task.PrivateData.FinalBilling != nil || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return nil
	}
	if taskResult == nil {
		return errors.New("missing video task result")
	}
	parsedStatus := model.TaskStatus(taskResult.Status)
	if !knownPollStatus(parsedStatus) {
		return errors.New("unknown video task status")
	}
	// A synchronous caller may immediately render this task. Build a separate
	// candidate and expose only a committed result or the winner of a lost CAS.
	snap := task.Snapshot()
	next := *task
	next.PrivateData.PollRetry = nil
	next.Data = redactVideoResponseBody(responseBody)
	if len(taskResult.PluginState) > 0 {
		next.PrivateData.PluginState = taskResult.PluginState
	}
	if isNonTerminalPollStatus(parsedStatus) {
		next.PrivateData.PollFailures = 0
	}

	now := time.Now().Unix()
	shouldFinalizeBilling := false

	next.Status = parsedStatus
	switch parsedStatus {
	case model.TaskStatusSubmitted:
		next.Progress = taskcommon.ProgressSubmitted
	case model.TaskStatusQueued:
		next.Progress = taskcommon.ProgressQueued
	case model.TaskStatusInProgress:
		next.Progress = taskcommon.ProgressInProgress
		if next.StartTime == 0 {
			next.StartTime = now
		}
	case model.TaskStatusSuccess:
		next.Progress = taskcommon.ProgressComplete
		if next.FinishTime == 0 {
			next.FinishTime = now
		}
		if strings.HasPrefix(taskResult.Url, "data:") {
			// data: URI (e.g. Vertex base64 encoded video) — keep in Data, not in ResultURL
			next.PrivateData.ResultURL = taskcommon.BuildProxyURL(next.TaskID)
		} else if taskResult.Url != "" {
			// Direct upstream URL (e.g. Kling, Ali, Doubao, etc.)
			next.PrivateData.ResultURL = taskResult.Url
		} else {
			// No URL from adaptor — construct proxy URL using public task ID
			next.PrivateData.ResultURL = taskcommon.BuildProxyURL(next.TaskID)
		}
		shouldFinalizeBilling = true
	case model.TaskStatusFailure:
		next.Status = model.TaskStatusFailure
		next.Progress = taskcommon.ProgressComplete
		if next.FinishTime == 0 {
			next.FinishTime = now
		}
		next.FailReason = taskResult.Reason
		logger.LogInfo(ctx, common.LogText("Task %s failed: %s", next.TaskID, next.FailReason))
		taskResult.Progress = taskcommon.ProgressComplete
		shouldFinalizeBilling = true
	}
	if taskResult.Progress != "" {
		next.Progress = taskResult.Progress
	}

	if shouldFinalizeBilling {
		won, err := claimTerminalTask(&next, snap.Status)
		if err != nil {
			return err
		}
		// claimTerminalTask reloads the winning row after a lost CAS.
		*task = next
		if won {
			finalizeTerminalTask(ctx, adaptor, task, taskResult)
		}
		return nil
	}
	if snap.Equal(next.Snapshot()) {
		return nil
	}
	won, err := next.UpdateWithStatus(snap.Status)
	if err != nil {
		return err
	}
	if !won {
		// A terminal writer or an identity quarantine may have won while
		// this in-progress response was in flight. Never echo stale fields.
		var current model.Task
		if err := model.DB.First(&current, task.ID).Error; err != nil {
			return err
		}
		*task = current
		return nil
	}
	*task = next
	return nil
}

// finalizeTerminalTask 终态统一收尾（状态 CAS 赢家调用，恰好一次）：采样 + 结算 + 失败兜底退款。
func finalizeTerminalTask(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) {
	perfmetrics.RecordTaskResult(task, taskResult)
	handled := settleTaskBillingOnComplete(ctx, adaptor, task, taskResult)
	if !handled {
		if task.Status == model.TaskStatusFailure {
			RefundTaskQuota(ctx, task, task.FailReason)
		} else {
			finishTaskBilling(ctx, task, false)
		}
	}
	reportFinalTask(task)
}

func redactVideoResponseBody(body []byte) []byte {
	// Only the redacted members change; the rest keeps the upstream bytes.
	if !ojson.ValidBytes(body) || !ojson.GetBytesNoCopy(body, "@this").IsObject() {
		return body
	}
	doc := ojson.NewDoc(body)
	if resp := ojson.GetBytesNoCopy(body, "response"); resp.IsObject() {
		_ = doc.Delete("response.bytesBase64Encoded")
		if video := resp.Get("video"); video.Type == ojson.String {
			_ = doc.Set("response.video", truncateBase64(video.Str))
		}
		if videos := resp.Get("videos"); videos.IsArray() {
			for i, video := range videos.Array() {
				if video.IsObject() {
					_ = doc.Delete(fmt.Sprintf("response.videos.%d.bytesBase64Encoded", i))
				}
			}
		}
	}
	if steps := ojson.GetBytesNoCopy(body, "steps"); steps.IsArray() {
		for i, step := range steps.Array() {
			parts := step.Get("content")
			if !parts.IsArray() {
				continue
			}
			for j, part := range parts.Array() {
				if part.Get("type").String() == "video" {
					_ = doc.Delete(fmt.Sprintf("steps.%d.content.%d.data", i, j))
				}
			}
		}
	}
	return doc.Bytes()
}

func truncateBase64(s string) string {
	const maxKeep = 256
	if len(s) <= maxKeep {
		return s
	}
	return s[:maxKeep] + "..."
}

// settleTaskBillingOnComplete 任务完成时的统一计费调整。
// 返回 true 表示用量结算路径已接管最终计费；失败任务仅在返回 false 时补做全额退款。
// 优先级：1. tiered snapshot → 2. adaptor 调整 → 3. token 重算。
//
// 表达式求值失败会保留预扣额度，因此也视为已接管，避免错误全退。
func settleTaskBillingOnComplete(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) bool {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.TieredSnapshot != nil {
		// 用量表达式结算只适用于成功任务；失败任务由调用方全额退款。
		if task.Status == model.TaskStatusFailure {
			return false
		}
		result, usageFacts, err := EvaluateTaskCompletionUsage(bc.TieredSnapshot, taskResult.UsageFacts)
		if err != nil {
			logger.LogWarn(ctx, common.LogText("task %s expression settlement failed, keeping the pre-consumed quota: %v", task.TaskID, err))
			if outcome := task.PrivateData.FinalBilling; outcome != nil {
				outcome.State = "retained"
				finishTaskBilling(ctx, task, false)
			}
			return true
		}
		if result.Clamp != nil {
			logger.LogWarn(ctx, common.LogText("task %s expression settlement quota was clamped: %+v", task.TaskID, result.Clamp))
		}
		completion := *bc.TieredSnapshot
		completion.UsageFacts, completion.EstimatedTier = usageFacts, result.MatchedTier
		return applyTaskSettlement(ctx, task, taskQuotaAdjustment{
			target: result.ActualQuotaAfterGroup, reason: common.NewMessage("Settled by the task usage expression"),
			clamps: []*common.QuotaClamp{result.Clamp}, completion: &completion,
		})
	}
	// 按次计费的成功任务保持预扣；失败任务由调用方全额退款。
	if bc := task.PrivateData.BillingContext; bc != nil && bc.PerCallBilling {
		logger.LogInfo(ctx, common.LogText("task %s is billed per request, skipping difference settlement", task.TaskID))
		return false
	}
	// 优先让 adaptor 决定最终额度。
	if actualQuota := adaptor.AdjustBillingOnComplete(task, taskResult); actualQuota > 0 {
		return RecalculateTaskQuota(ctx, task, actualQuota, common.NewMessage("Adjusted by the channel adaptor"))
	}
	// 回退到 token 重算。
	tokens := taskResult.TotalTokens
	if tokens == 0 && taskResult.CompletionTokens > 0 {
		tokens = taskResult.CompletionTokens
	}
	if tokens > 0 {
		return RecalculateTaskQuotaByTokens(ctx, task, tokens, taskResult.UsageFacts)
	}
	return false
}

func classifyPollHTTP(statusCode int) string {
	switch {
	case statusCode >= 200 && statusCode < 300:
		return pollClassOK
	case statusCode == http.StatusNotFound || statusCode == http.StatusGone:
		return pollClassNotFound
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return pollClassAuth
	case statusCode == http.StatusTooManyRequests || statusCode >= 500:
		return pollClassTransient
	case statusCode >= 400 && statusCode < 500:
		return pollClassOtherClient
	default:
		return pollClassTransient
	}
}

func knownPollStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
		return true
	default:
		return false
	}
}

func isNonTerminalPollStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress:
		return true
	default:
		return false
	}
}

// unrecognizedPollDetail pairs the plugin's reason with a bounded copy of the
// upstream body so the WARN line is enough to diagnose a parser gap.
func unrecognizedPollDetail(reason string, body []byte) string {
	const maxBodyChars = 512
	redacted := string(redactVideoResponseBody(body))
	if len(redacted) > maxBodyChars {
		redacted = redacted[:maxBodyChars] + "…"
	}
	if strings.TrimSpace(reason) == "" {
		return "body=" + redacted
	}
	return reason + "; body=" + redacted
}

func recordPollFailure(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, fromStatus model.TaskStatus, class string, statusCode int, detail string) error {
	task.PrivateData.PollRetry = nil
	task.PrivateData.PollFailures++
	// TASK_POLL_MAX_FAILURES <= 0 disables the consecutive-failure cutoff, matching
	// TASK_TIMEOUT_MINUTES semantics; the 72h sweep (TASK_TIMEOUT_MINUTES default
	// 4320) remains the only backstop.
	giveUp := constant.TaskPollMaxFailures > 0 && task.PrivateData.PollFailures >= constant.TaskPollMaxFailures
	if giveUp || class == pollClassUnrecognized || class == pollClassHookError {
		// The redacted body is intentionally not persisted to Task.Data on these
		// paths, and the fail reason of a task that is given up is a fixed
		// sentence, so the WARN line is the only operator-visible copy of the
		// class, the status and what the plugin could not interpret.
		logger.LogWarn(ctx, common.LogText("task %s poll %s (failures=%d, http=%d): %s", task.TaskID, class, task.PrivateData.PollFailures, statusCode, detail))
	}
	if giveUp {
		return failTaskFromPoll(ctx, adaptor, task, fromStatus, "Failed to query the upstream task status")
	}
	if _, err := task.UpdateWithStatus(fromStatus); err != nil {
		return err
	}
	return nil
}

func recordPollFailureForTasks(ctx context.Context, adaptor TaskPollingAdaptor, tasks []*model.Task, class string, statusCode int, detail string) error {
	var firstErr error
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if err := recordPollFailure(ctx, adaptor, task, task.Status, class, statusCode, detail); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func failTaskFromPoll(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, fromStatus model.TaskStatus, reason string) error {
	now := time.Now().Unix()
	task.Status = model.TaskStatusFailure
	task.Progress = taskcommon.ProgressComplete
	if task.FinishTime == 0 {
		task.FinishTime = now
	}
	task.FailReason = reason
	won, err := claimTerminalTask(task, fromStatus)
	if err != nil {
		return err
	}
	if !won {
		return nil
	}
	finalizeTerminalTask(ctx, adaptor, task, relaycommon.FailTaskInfo(reason))
	return nil
}

func failTasksFromPoll(ctx context.Context, adaptor TaskPollingAdaptor, tasks []*model.Task, reason string) error {
	var firstErr error
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if err := failTaskFromPoll(ctx, adaptor, task, task.Status, reason); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
