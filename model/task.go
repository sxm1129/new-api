package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	commonRelay "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"gorm.io/gorm"
)

type TaskStatus string

func (t TaskStatus) ToVideoStatus() string {
	var status string
	switch t {
	case TaskStatusNotStart, TaskStatusQueued, TaskStatusSubmitted:
		status = dto.VideoStatusQueued
	case TaskStatusInProgress:
		status = dto.VideoStatusInProgress
	case TaskStatusSuccess:
		status = dto.VideoStatusCompleted
	case TaskStatusFailure:
		status = dto.VideoStatusFailed
	default:
		status = dto.VideoStatusUnknown // Default fallback
	}
	return status
}

const (
	TaskStatusNotStart   TaskStatus = "NOT_START"
	TaskStatusSubmitted             = "SUBMITTED"
	TaskStatusQueued                = "QUEUED"
	TaskStatusInProgress            = "IN_PROGRESS"
	TaskStatusFailure               = "FAILURE"
	TaskStatusSuccess               = "SUCCESS"
	TaskStatusUnknown               = "UNKNOWN"
)

// TaskRefundLegacyCutoff separates tasks created before timeout refunds were
// introduced. Those legacy tasks are failed without an automatic refund.
const TaskRefundLegacyCutoff int64 = 1771718400 // 2026-02-22 00:00:00 UTC

type Task struct {
	ID         int64                 `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	CreatedAt  int64                 `json:"created_at" gorm:"index"`
	UpdatedAt  int64                 `json:"updated_at"`
	TaskID     string                `json:"task_id" gorm:"type:varchar(191);index"` // 第三方id，不一定有/ song id\ Task id
	Platform   constant.TaskPlatform `json:"platform" gorm:"type:varchar(30);index"` // 平台
	UserId     int                   `json:"user_id" gorm:"index"`
	Group      string                `json:"group" gorm:"type:varchar(50)"` // 修正计费用
	ChannelId  int                   `json:"channel_id" gorm:"index"`
	Quota      int                   `json:"quota"`
	Action     string                `json:"action" gorm:"type:varchar(40);index"` // 任务类型, song, lyrics, description-mode
	Status     TaskStatus            `json:"status" gorm:"type:varchar(20);index"` // 任务状态
	FailReason string                `json:"fail_reason"`
	SubmitTime int64                 `json:"submit_time" gorm:"index"`
	StartTime  int64                 `json:"start_time" gorm:"index"`
	FinishTime int64                 `json:"finish_time" gorm:"index"`
	Progress   string                `json:"progress" gorm:"type:varchar(20);index"`
	Properties Properties            `json:"properties" gorm:"type:json"`
	Username   string                `json:"username,omitempty" gorm:"-"`
	// 禁止返回给用户，内部可能包含key等隐私信息
	PrivateData TaskPrivateData `json:"-" gorm:"column:private_data;type:json"`
	Data        json.RawMessage `json:"data" gorm:"type:json"`
}

func (t *Task) SetData(data any) {
	b, _ := common.Marshal(data)
	t.Data = json.RawMessage(b)
}

func (t *Task) GetData(v any) error {
	return common.Unmarshal(t.Data, &v)
}

type Properties struct {
	Input             string `json:"input"`
	UpstreamModelName string `json:"upstream_model_name,omitempty"`
	OriginModelName   string `json:"origin_model_name,omitempty"`
}

func (m *Properties) Scan(val any) error {
	bytesValue := jsonScanBytes(val)
	if len(bytesValue) == 0 {
		*m = Properties{}
		return nil
	}
	return common.Unmarshal(bytesValue, m)
}

func (m Properties) Value() (driver.Value, error) {
	if m == (Properties{}) {
		return nil, nil
	}
	// 必须返回 string 而非 []byte:PG simple protocol 下 []byte 按 bytea 编码,
	// 写 json 列会触发 SQLSTATE 22P02。
	b, err := common.Marshal(m)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

type TaskPrivateData struct {
	Key            string `json:"key,omitempty"`
	UpstreamTaskID string `json:"upstream_task_id,omitempty"` // 上游真实 task ID
	ResultURL      string `json:"result_url,omitempty"`       // 任务成功后的结果 URL（视频地址等）
	// Execution records safe, immutable request provenance. It lives next to
	// other private task state so public task DTOs cannot expose it by accident.
	Execution *TaskExecutionSnapshot `json:"execution,omitempty"`
	// 计费上下文：用于异步退款/差额结算（轮询阶段读取）
	BillingSource  string              `json:"billing_source,omitempty"`  // "wallet" 或 "subscription"
	SubscriptionId int                 `json:"subscription_id,omitempty"` // 订阅 ID，用于订阅退款
	TokenId        int                 `json:"token_id,omitempty"`        // 令牌 ID，用于令牌额度退款
	NodeName       string              `json:"node_name,omitempty"`       // 发起任务的节点名，轮询结算阶段据此归属日志而非最后查询节点
	BillingContext *TaskBillingContext `json:"billing_context,omitempty"` // 计费参数快照（用于轮询阶段重新计算）
	SubmitBilling  *TaskSubmitBilling  `json:"submit_billing,omitempty"`
	FinalBilling   *TaskFinalBilling   `json:"final_billing,omitempty"`
	// ResponsesBackground records that the openai_responses create request
	// asked for background:true. Every task is durable and survives client
	// disconnect regardless; this only echoes the protocol-level request
	// attribute back on retrieval snapshots.
	ResponsesBackground bool `json:"responses_background,omitempty"`
	// PluginState is plugin-owned cross-round data. Unlike Task.Data it is
	// only replaced when a hook explicitly returns state.
	PluginState json.RawMessage `json:"plugin_state,omitempty"`
	// PollFailures counts consecutive unrecognized or transient poll outcomes.
	PollFailures int `json:"poll_failures,omitempty"`
	// Local routing faults must not spend the upstream failure allowance.
	PollRetry *TaskPollRetry `json:"poll_retry,omitempty"`
	// ResultDiscarded marks an immediate result delivered inline by openai_image
	// or a route with retainResult: false. Retrieval treats the task as missing.
	ResultDiscarded bool `json:"result_discarded,omitempty"`
	// CredentialAccount is the account of the plugin credential that
	// submitted the task, which polls the task and fetches its content.
	CredentialAccount string `json:"credential_account,omitempty"`
	// StaticKeyRef pins the submitting key without persisting its bearer value.
	StaticKeyRef string `json:"static_key_ref,omitempty"`
	// A named task plugin can serve several channel types with different wire formats.
	SubmissionChannelType int `json:"submission_channel_type,omitempty"`
	// RequestPlugins is set when a request plugin instance may report the
	// task: the task reports once, at its final state.
	RequestPlugins *TaskRequestPlugins `json:"request_plugins,omitempty"`
}

const (
	TaskSubmitPending      = "pending"
	TaskSubmitFundingError = "funding_error"
	TaskSubmitTokenError   = "token_error"
	TaskSubmitQueued       = "queued"
	TaskSubmitSettled      = "settled"
)

// TaskSubmitBilling records the reservation independently of the requested
// settlement. An absent ConfirmedQuota is unknown, distinct from a refund to 0.
type TaskSubmitBilling struct {
	State            string   `json:"state"`
	PreConsumedQuota int      `json:"pre_consumed_quota"`
	TokenConsumed    *int     `json:"token_consumed,omitempty"`
	ExtraReserved    int      `json:"extra_reserved"`
	Trusted          bool     `json:"trusted"`
	TargetQuota      int      `json:"target_quota"`
	ConfirmedQuota   *int     `json:"confirmed_quota,omitempty"`
	AccountingErrors []string `json:"accounting_errors,omitempty"`
	UpdatedAt        int64    `json:"updated_at"`
	fresh            bool     // Only the inserting request can settle. Never restored from storage.
}

type TaskPollRetry struct {
	Class  string `json:"class"`
	Count  int    `json:"count"`
	NextAt int64  `json:"next_at"`
}

type TaskFinalBilling struct {
	State            string `json:"state"`
	PreConsumedQuota int    `json:"pre_consumed_quota"`
	TargetQuota      *int   `json:"target_quota,omitempty"`
	UpdatedAt        int64  `json:"updated_at"`
}

// Legacy tasks have no submission marker. Queued is accepted by the existing
// batch accounting path and must never trigger a second settlement.
func (t *Task) SubmitBillingPending() bool {
	submit := t.PrivateData.SubmitBilling
	return submit != nil && submit.State != TaskSubmitSettled && submit.State != TaskSubmitQueued
}

// TaskRequestPlugins is what the report of a task needs from its
// submission. The request id and path are in Execution; the model, group,
// user, channel and token are on the task.
type TaskRequestPlugins struct {
	// Instances are the ids of the report instances that matched.
	Instances   []string `json:"instances"`
	Format      string   `json:"format"`
	ChannelType int      `json:"channel_type,omitempty"`
	Attempt     int      `json:"attempt,omitempty"`
	Username    string   `json:"username,omitempty"`
	TokenName   string   `json:"token_name,omitempty"`
	// StartedAt is when the submission started, in Unix milliseconds.
	StartedAt int64 `json:"started_at"`
	// Request is the client body as a report shows it, inline media
	// replaced by references; null when it is not JSON or too large.
	Request json.RawMessage           `json:"request,omitempty"`
	Media   []jsplugin.TransformMedia `json:"media,omitempty"`
	// Record is the submission's public record.
	Record []commonRelay.RequestPluginRecord `json:"record,omitempty"`
}

type TaskExecutionSnapshot struct {
	RequestID   string              `json:"request_id,omitempty"`
	RequestPath string              `json:"request_path,omitempty"`
	TaskPlugin  *TaskPluginSnapshot `json:"task_plugin,omitempty"`
}

// TaskPluginSnapshot contains credential-free identity only. Plugin source,
// request/response payloads, and channel secrets must never be added here.
type TaskPluginSnapshot struct {
	Key        string                    `json:"key"`
	Name       string                    `json:"name"`
	Version    string                    `json:"version"`
	Author     *TaskPluginAuthorSnapshot `json:"author,omitempty"`
	APIVersion int                       `json:"api_version"`
	Generation uint64                    `json:"generation"`
}

type TaskPluginAuthorSnapshot struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// TaskBillingContext 记录任务提交时的计费参数，以便轮询阶段可以重新计算额度。
type TaskBillingContext struct {
	// Version 1 distinguishes a frozen zero from an absent legacy ratio.
	RatioSnapshotVersion int                          `json:"ratio_snapshot_version,omitempty"`
	ModelPrice           float64                      `json:"model_price,omitempty"`       // 模型单价
	GroupRatio           float64                      `json:"group_ratio,omitempty"`       // 分组倍率
	ModelRatio           float64                      `json:"model_ratio,omitempty"`       // 模型倍率
	OtherRatios          map[string]float64           `json:"other_ratios,omitempty"`      // 附加倍率（时长、分辨率等）
	OriginModelName      string                       `json:"origin_model_name,omitempty"` // 模型名称，必须为OriginModelName
	PerCallBilling       bool                         `json:"per_call_billing,omitempty"`  // 按次计费：跳过轮询阶段的差额结算
	TieredSnapshot       *billingexpr.BillingSnapshot `json:"tiered_snapshot,omitempty"`
}

// ResultRetrievable reports whether retrieval surfaces (native query routes,
// protocol retrieve endpoints, artifact projection) may serve this task.
func (t *Task) ResultRetrievable() bool {
	return !t.PrivateData.ResultDiscarded
}

// GetUpstreamTaskID 获取上游真实 task ID（用于与 provider 通信）
// 旧数据没有 UpstreamTaskID 时，TaskID 本身就是上游 ID
func (t *Task) GetUpstreamTaskID() string {
	if t.PrivateData.UpstreamTaskID != "" {
		return t.PrivateData.UpstreamTaskID
	}
	return t.TaskID
}

// GetResultURL 获取任务结果 URL（视频地址等）
// 新数据存在 PrivateData.ResultURL 中；旧数据回退到 FailReason（历史兼容）
func (t *Task) GetResultURL() string {
	if t.PrivateData.ResultURL != "" {
		if t.Status == TaskStatusFailure && common.PublicErrorText(t.PrivateData.ResultURL) != t.PrivateData.ResultURL {
			return ""
		}
		return t.PrivateData.ResultURL
	}
	if t.HasLegacyResultURL() {
		return t.FailReason
	}
	return ""
}

func (t *Task) HasLegacyResultURL() bool {
	if t.Status == TaskStatusFailure {
		return false
	}
	scheme, rest, ok := strings.Cut(strings.TrimSpace(t.FailReason), ":")
	return ok && (strings.EqualFold(scheme, "data") || strings.HasPrefix(rest, "//") &&
		(strings.EqualFold(scheme, "https") || strings.EqualFold(scheme, "http")))
}

// Older successful tasks use FailReason for their result URL.
func (t *Task) PublicFailReason() string {
	if t.Status == TaskStatusSuccess && t.HasLegacyResultURL() {
		return t.FailReason
	}
	return common.PublicErrorText(t.FailReason)
}

func (t *Task) PublicData() json.RawMessage {
	if t.Status == TaskStatusFailure && len(t.Data) > 0 {
		return json.RawMessage(common.PublicErrorFieldsJSON(string(t.Data)))
	}
	return t.Data
}

// GenerateTaskID 生成对外暴露的 task_xxxx 格式 ID
func GenerateTaskID() string {
	key, _ := common.GenerateRandomCharsKey(32)
	return "task_" + key
}

func (p *TaskPrivateData) Scan(val any) error {
	bytesValue := jsonScanBytes(val)
	if len(bytesValue) == 0 {
		return nil
	}
	return common.Unmarshal(bytesValue, p)
}

func (p TaskPrivateData) Value() (driver.Value, error) {
	if p.ResultDiscarded {
		// A plugin can return the inline image itself as the result URL.
		// The submit presenter and report still have the in-memory result.
		p.ResultURL = ""
	}
	if p.Key == "" && p.UpstreamTaskID == "" && p.ResultURL == "" &&
		p.Execution == nil && p.BillingSource == "" && p.SubscriptionId == 0 &&
		p.TokenId == 0 && p.NodeName == "" && p.BillingContext == nil && p.SubmitBilling == nil && p.FinalBilling == nil &&
		!p.ResponsesBackground && len(p.PluginState) == 0 && p.PollFailures == 0 &&
		p.PollRetry == nil && p.CredentialAccount == "" && p.StaticKeyRef == "" && p.SubmissionChannelType == 0 && !p.ResultDiscarded && p.RequestPlugins == nil {
		return nil, nil
	}
	// 同 Properties.Value:string 避免 PG simple protocol 的 bytea 编码。
	b, err := common.Marshal(p)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// SyncTaskQueryParams 用于包含所有搜索条件的结构体，可以根据需求添加更多字段
type SyncTaskQueryParams struct {
	Platform       constant.TaskPlatform
	ChannelID      string
	TaskID         string
	UserID         string
	Action         string
	Status         string
	StartTimestamp int64
	EndTimestamp   int64
	UserIDs        []int
}

func InitTask(platform constant.TaskPlatform, relayInfo *commonRelay.RelayInfo) *Task {
	properties := Properties{}
	privateData := TaskPrivateData{}
	if relayInfo != nil && relayInfo.ChannelMeta != nil {
		privateData.SubmissionChannelType = relayInfo.ChannelType
		// A New API channel may rotate between several gateway tokens, so the
		// task keeps the key that submitted it and polls with the same identity.
		if relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeGemini ||
			relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeVertexAi ||
			relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeNewAPI {
			privateData.Key = relayInfo.ChannelMeta.ApiKey
		}
		if relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeTaskPlugin {
			if credential, ok := jsplugin.ParseCredential(relayInfo.ChannelMeta.ApiKey); ok {
				privateData.CredentialAccount = credential.AccountID
			} else if relayInfo.ApiKey != "" {
				privateData.StaticKeyRef = staticTaskKeyRef(relayInfo.ApiKey)
			}
		}
		if relayInfo.UpstreamModelName != "" {
			properties.UpstreamModelName = relayInfo.UpstreamModelName
		}
		if relayInfo.OriginModelName != "" {
			properties.OriginModelName = relayInfo.OriginModelName
		}
	}

	// 使用预生成的公开 ID（如果有），否则新生成
	taskID := ""
	if relayInfo.TaskRelayInfo != nil && relayInfo.TaskRelayInfo.PublicTaskID != "" {
		taskID = relayInfo.TaskRelayInfo.PublicTaskID
	} else {
		taskID = GenerateTaskID()
	}

	t := &Task{
		TaskID:      taskID,
		UserId:      relayInfo.UserId,
		Group:       relayInfo.UsingGroup,
		SubmitTime:  time.Now().Unix(),
		Status:      TaskStatusNotStart,
		Progress:    "0%",
		ChannelId:   relayInfo.ChannelId,
		Platform:    platform,
		Properties:  properties,
		PrivateData: privateData,
	}
	return t
}

func TaskGetAllUserTask(userId int, startIdx int, num int, queryParams SyncTaskQueryParams) []*Task {
	var tasks []*Task
	var err error

	// 初始化查询构建器
	query := DB.Where("user_id = ?", userId)

	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.StartTimestamp != 0 {
		// 假设您已将前端传来的时间戳转换为数据库所需的时间格式，并处理了时间戳的验证和解析
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	// Task lists never render the persisted upstream snapshot; the dashboard
	// loads media through the artifacts endpoint instead.
	err = query.Omit("channel_id", "data").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

func TaskGetAllTasks(startIdx int, num int, queryParams SyncTaskQueryParams) []*Task {
	var tasks []*Task
	var err error

	// 初始化查询构建器
	query := DB

	// 添加过滤条件
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.UserID != "" {
		query = query.Where("user_id = ?", queryParams.UserID)
	}
	if len(queryParams.UserIDs) != 0 {
		query = query.Where("user_id in (?)", queryParams.UserIDs)
	}
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	err = query.Omit("data").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

// unfinishedTasks keeps tasks whose status is neither FAILURE nor SUCCESS.
// It writes the condition as the ranges around the two terminal statuses
// (FAILURE sorts before SUCCESS), so the database reads only unfinished rows
// from the status index instead of scanning every finished task.
func unfinishedTasks(tx *gorm.DB) *gorm.DB {
	return tx.Where("status < ? OR (status > ? AND status < ?) OR status > ?",
		TaskStatusFailure, TaskStatusFailure, TaskStatusSuccess, TaskStatusSuccess)
}

func GetTimedOutUnfinishedTasks(cutoffUnix int64, limit int) []*Task {
	return pollableTasks(DB, &cutoffUnix, limit, false)
}

func GetAllUnFinishSyncTasks(limit int) []*Task {
	return pollableTasks(DB, nil, limit, false)
}

func HasUnfinishedSyncTasks() bool {
	// The same scheduler runs both polling and expiry. A deferred or
	// quarantined task must still wake it when the task itself expires.
	db := DB.Select("id", "private_data", "submit_time").Session(&gorm.Session{})
	return len(pollableTasks(db, nil, 1, true)) > 0
}

// Pending submissions must not consume the polling limit or expire while the
// submitter is still settling. Page past them without dialect-specific JSON SQL.
func pollableTasks(db *gorm.DB, cutoff *int64, limit int, includeExpired bool) []*Task {
	var tasks []*Task
	var last *Task
	now := common.GetTimestamp()
	for limit < 0 || len(tasks) < limit {
		q := db.Scopes(unfinishedTasks)
		if cutoff != nil {
			q = q.Where("submit_time < ?", *cutoff).Order("submit_time")
			if last != nil {
				q = q.Where("(submit_time > ? OR (submit_time = ? AND id > ?))", last.SubmitTime, last.SubmitTime, last.ID)
			}
		} else if last != nil {
			q = q.Where("id > ?", last.ID)
		}
		size := limit
		if last != nil {
			size = max(32, limit-len(tasks))
		}
		var page []*Task
		if err := q.Order("id").Limit(size).Find(&page).Error; err != nil {
			common.SysError(common.LogText("failed to read tasks for polling: %v", err))
			return nil
		}
		for _, task := range page {
			expired := includeExpired && constant.TaskTimeoutMinutes > 0 && task.SubmitTime < now-int64(constant.TaskTimeoutMinutes)*60
			if retry := task.PrivateData.PollRetry; cutoff == nil && !expired && retry != nil && (task.PollingQuarantined() || retry.NextAt > now) {
				continue
			}
			if !task.SubmitBillingPending() {
				tasks = append(tasks, task)
				if len(tasks) == limit {
					return tasks
				}
			}
		}
		if size < 0 || len(page) < size {
			break
		}
		last = page[len(page)-1]
	}
	return tasks
}

// Keep the same identity across replicas and process restarts, even on
// installations without an explicitly configured session secret.
func staticTaskKeyRef(key string) string {
	return common.HmacSha256("new-api/task/static-credential", key)
}

// PollingCredential is the per-channel identity used to scope both upstream
// task IDs and batch requests. Never store the fingerprint in task data or logs.
type PollingCredential struct {
	account string
	key     [sha256.Size]byte
}

func (t *Task) PollingCredential() PollingCredential {
	credential := PollingCredential{account: t.PrivateData.CredentialAccount}
	if t.PrivateData.Key != "" {
		credential.key = sha256.Sum256([]byte(t.PrivateData.Key))
	} else if t.PrivateData.StaticKeyRef != "" {
		credential.key = sha256.Sum256([]byte(t.PrivateData.StaticKeyRef))
	}
	return credential
}

const ambiguousPollingID = "ambiguous_id"

func (t *Task) PollingQuarantined() bool {
	return t.PrivateData.PollRetry != nil && t.PrivateData.PollRetry.Class == ambiguousPollingID
}

// QuarantineAmbiguousTasks checks beyond the polling page. Persist the
// conflict on BOTH rows before either can time out. A peer disappearing
// does not prove ownership of a previously ambiguous upstream result.
func QuarantineAmbiguousTasks(ctx context.Context, tasks []*Task) error {
	return quarantineAmbiguousTasks(DB.WithContext(ctx), tasks)
}

func quarantineAmbiguousTasks(db *gorm.DB, tasks []*Task) error {
	type operation struct {
		platform constant.TaskPlatform
		channel  int
		upstream string
	}
	candidates := make(map[operation]map[int64]PollingCredential, len(tasks))
	conflicts := make(map[int64]bool)
	channels := make(map[int]bool)
	for _, task := range tasks {
		if task.GetUpstreamTaskID() == "" {
			continue
		}
		key := operation{task.Platform, task.ChannelId, task.GetUpstreamTaskID()}
		if candidates[key] == nil {
			candidates[key] = make(map[int64]PollingCredential)
		}
		channels[task.ChannelId] = true
	}
	if len(channels) == 0 {
		return nil
	}
	ids := make([]int, 0, len(channels))
	for id := range channels {
		ids = append(ids, id)
	}
	var rows []*Task
	query := db.Select("id", "platform", "channel_id", "task_id", "private_data").
		Where("channel_id IN ?", ids).Scopes(unfinishedTasks)
	if len(tasks) == 1 {
		query = query.Where("platform = ?", tasks[0].Platform)
	}
	err := query.FindInBatches(&rows, 128, func(_ *gorm.DB, _ int) error {
		for _, row := range rows {
			key := operation{row.Platform, row.ChannelId, row.GetUpstreamTaskID()}
			if peers := candidates[key]; peers != nil {
				peers[row.ID] = row.PollingCredential()
				if row.PollingQuarantined() {
					conflicts[row.ID] = true
				}
			}
		}
		return nil
	}).Error
	if err != nil {
		return err
	}
	for _, peers := range candidates {
		if len(peers) < 2 {
			continue
		}
		seen := make(map[PollingCredential]int64, len(peers))
		for id, credential := range peers {
			// A missing legacy binding can resolve to any of the other
			// credentials. Only distinct, explicit bindings prove separation.
			if credential == (PollingCredential{}) {
				for peer := range peers {
					conflicts[peer] = true
				}
				break
			}
			if prior, ok := seen[credential]; ok {
				conflicts[prior], conflicts[id] = true, true
			}
			seen[credential] = id
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	lockedIDs := make([]int64, 0, len(conflicts))
	for id := range conflicts {
		lockedIDs = append(lockedIDs, id)
	}
	slices.Sort(lockedIDs)
	newlyQuarantined := 0
	err = db.Transaction(func(tx *gorm.DB) error {
		for _, id := range lockedIDs {
			var current Task
			if err := lockForUpdate(tx).Select("status", "private_data").First(&current, id).Error; err != nil {
				return err
			}
			if current.PollingQuarantined() || current.Status == TaskStatusFailure || current.Status == TaskStatusSuccess {
				continue
			}
			current.PrivateData.PollRetry = &TaskPollRetry{Class: ambiguousPollingID, Count: 1}
			if err := tx.Model(&Task{}).Where("id = ?", id).Update("private_data", current.PrivateData).Error; err != nil {
				return err
			}
			newlyQuarantined++
		}
		return nil
	})
	if err == nil {
		if newlyQuarantined > 0 {
			common.SysError(common.LogText("Suspended polling for %d tasks with ambiguous upstream IDs", newlyQuarantined))
		}
		for _, task := range tasks {
			if conflicts[task.ID] {
				task.PrivateData.PollRetry = &TaskPollRetry{Class: ambiguousPollingID, Count: 1}
			}
		}
	}
	return err
}

// DeferPolling only adds local retry information. A parallel poll of the
// same status may already have replaced the plugin state or returned a URL.
func (t *Task) DeferPolling(ctx context.Context, retry *TaskPollRetry) error {
	if t.ID <= 0 {
		return errors.New("cannot defer a task without a primary key")
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current Task
		if err := lockForUpdate(tx).Select("status", "private_data").First(&current, t.ID).Error; err != nil {
			return err
		}
		if current.Status != t.Status || current.SubmitBillingPending() || current.PollingQuarantined() {
			return nil
		}
		current.PrivateData.PollRetry = retry
		return tx.Model(&Task{}).Where("id = ? AND status = ?", t.ID, t.Status).Update("private_data", current.PrivateData).Error
	})
}

func GetByOnlyTaskId(taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var task *Task
	var err error
	err = DB.Where("task_id = ?", taskId).First(&task).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return task, exist, err
}

// GetUniqueByOnlyTaskId resolves a public task identifier only when exactly one
// row owns it. Historical task identifiers were not globally unique, so
// capability-based reads must fail closed instead of selecting an arbitrary
// tenant's row.
func GetUniqueByOnlyTaskId(taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var tasks []*Task
	if err := DB.Where("task_id = ?", taskId).Order("id").Limit(2).Find(&tasks).Error; err != nil {
		return nil, false, err
	}
	if len(tasks) != 1 {
		return nil, false, nil
	}
	return tasks[0], true, nil
}

func GetByTaskId(userId int, taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var task *Task
	var err error
	err = DB.Where("user_id = ? and task_id = ?", userId, taskId).
		First(&task).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return task, exist, err
}

func GetByTaskIdsForPlatforms(userID int, platforms []constant.TaskPlatform, taskIDs []string) ([]*Task, error) {
	if len(platforms) == 0 || len(taskIDs) == 0 {
		return nil, nil
	}
	var tasks []*Task
	err := DB.
		Where("user_id = ? AND platform IN ? AND task_id IN ?", userID, platforms, taskIDs).
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// GetTaskForProtocolObservation reloads one public task through the ownership
// boundary used by long-lived plugin protocol observers. A missing task,
// foreign user, and wrong plugin platform are deliberately indistinguishable.
func GetTaskForProtocolObservation(ctx context.Context, userID int, platform constant.TaskPlatform, taskID string) (*Task, bool, error) {
	if taskID == "" {
		return nil, false, nil
	}
	var task Task
	err := DB.WithContext(ctx).
		Where("user_id = ? AND platform = ? AND task_id = ?", userID, platform, taskID).
		First(&task).Error
	exists, err := RecordExist(err)
	if err != nil || !exists {
		return nil, exists, err
	}
	return &task, true, nil
}

func (Task *Task) Insert() error {
	return Task.InsertWithContext(context.Background())
}

// Legacy pollable tasks used the public ID before a separate upstream ID
// was persisted. They share the same identity namespace as newer submissions.
func (t *Task) hasPollingIdentity() bool {
	return t.PrivateData.UpstreamTaskID != "" || (t.Platform != "" && t.TaskID != "")
}

// Async registrations and terminal decisions use the same channel lock.
// The task row alone cannot prevent a new peer from appearing during the
// identity check. SQLite serializes writers and rejects stale write snapshots.
func (t *Task) lockPollingChannel(tx *gorm.DB) error {
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return nil
	}
	// A channel deleted after submission must not prevent a durable receipt.
	return lockForUpdate(tx).Select("id").Where("id = ?", t.ChannelId).Find(&Channel{}).Error
}

// InsertWithContext creates the row. omitColumns are left out of the INSERT
// (for example "data" when the submit route discards the upstream snapshot)
// while the in-memory task keeps its values for presentation.
func (t *Task) InsertWithContext(ctx context.Context, omitColumns ...string) error {
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		active := t.hasPollingIdentity() && t.Status != TaskStatusSuccess && t.Status != TaskStatusFailure
		if active {
			if err := t.lockPollingChannel(tx); err != nil {
				return err
			}
		}
		result := tx.Omit(omitColumns...).Create(t)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 || t.ID == 0 {
			return errors.New("task insert did not persist a task")
		}
		if active {
			// Fence in-flight progress updates too. They may contain private
			// preview data, so a peer must never be visible without the marker.
			return quarantineAmbiguousTasks(tx, []*Task{t})
		}
		return nil
	})
	if err != nil {
		return err
	}
	if submit := t.PrivateData.SubmitBilling; submit != nil && submit.State == TaskSubmitPending {
		submit.fresh = true
	}
	return nil
}

// ClaimSubmitBilling consumes the inserting request's permission once. A
// pending marker read from the database only authorizes manual review.
func (t *Task) ClaimSubmitBilling() bool {
	submit := t.PrivateData.SubmitBilling
	if t.ID == 0 || submit == nil || !submit.fresh || submit.State != TaskSubmitPending {
		return false
	}
	submit.fresh = false
	return true
}

// UpdateSubmitBilling transitions the inserted pending task before it becomes
// eligible for polling. The transition always changes private_data.
func (t *Task) UpdateSubmitBilling() error {
	submit := t.PrivateData.SubmitBilling
	if t.ID == 0 || submit == nil || submit.State == TaskSubmitPending {
		return errors.New("missing task submission result")
	}
	// Merge with the latest private data. SQL comparisons on the entire JSON
	// value are not portable, and a concurrent metadata change must survive.
	var current Task
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Select("private_data").First(&current, t.ID).Error; err != nil {
			return err
		}
		pending := current.PrivateData.SubmitBilling
		if pending == nil || pending.State != TaskSubmitPending ||
			pending.PreConsumedQuota != submit.PreConsumedQuota || pending.TargetQuota != submit.TargetQuota {
			return errors.New("task submission is no longer pending")
		}
		current.PrivateData.SubmitBilling = submit
		if current.PrivateData.ResultDiscarded {
			// Value omits inline results from storage. Keep the original URL
			// for the response presenter and the one submission report.
			current.PrivateData.ResultURL = t.PrivateData.ResultURL
		}
		result := tx.Model(t).Where("status = ? AND quota = ?", t.Status, submit.PreConsumedQuota).
			Updates(map[string]any{"quota": t.Quota, "private_data": current.PrivateData})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("task changed during submission settlement")
		}
		return nil
	})
	if err == nil {
		t.PrivateData = current.PrivateData
	}
	return err
}

type taskSnapshot struct {
	Status       TaskStatus
	Progress     string
	StartTime    int64
	FinishTime   int64
	FailReason   string
	ResultURL    string
	Data         json.RawMessage
	PluginState  json.RawMessage
	PollFailures int
	PollRetry    *TaskPollRetry
}

func (s taskSnapshot) Equal(other taskSnapshot) bool {
	return s.Status == other.Status &&
		s.Progress == other.Progress &&
		s.StartTime == other.StartTime &&
		s.FinishTime == other.FinishTime &&
		s.FailReason == other.FailReason &&
		s.ResultURL == other.ResultURL &&
		bytes.Equal(s.Data, other.Data) &&
		bytes.Equal(s.PluginState, other.PluginState) &&
		s.PollFailures == other.PollFailures && s.PollRetry == other.PollRetry
}

func (t *Task) Snapshot() taskSnapshot {
	return taskSnapshot{
		Status:       t.Status,
		Progress:     t.Progress,
		StartTime:    t.StartTime,
		FinishTime:   t.FinishTime,
		FailReason:   t.FailReason,
		ResultURL:    t.PrivateData.ResultURL,
		Data:         t.Data,
		PluginState:  t.PrivateData.PluginState,
		PollFailures: t.PrivateData.PollFailures,
		PollRetry:    t.PrivateData.PollRetry,
	}
}

func (Task *Task) Update() error {
	var err error
	err = DB.Save(Task).Error
	return err
}

func (t *Task) UpdateQuota() error {
	return DB.Model(t).Update("quota", t.Quota).Error
}

func (t *Task) UpdatePrivateData() error {
	return t.updateBillingSnapshot(false)
}

func (t *Task) UpdateQuotaAndPrivateData() error {
	return t.updateBillingSnapshot(true)
}

func (t *Task) updateBillingSnapshot(includeQuota bool) error {
	if t.ID <= 0 {
		return errors.New("cannot update a task without a primary key")
	}
	values := map[string]any{"private_data": t.PrivateData}
	if includeQuota {
		values["quota"] = t.Quota
	}
	result := DB.Model(t).Where("status = ?", t.Status).Updates(values)
	if result.Error != nil || result.RowsAffected == 1 {
		return result.Error
	}
	// MySQL can report zero changed rows for an identical snapshot. Verify it
	// against the primary rather than accepting a missing or superseded task.
	var stored Task
	if err := DB.Select("status", "quota", "private_data").First(&stored, t.ID).Error; err != nil {
		return err
	}
	if stored.Status != t.Status || (includeQuota && stored.Quota != t.Quota) {
		return errors.New("task changed during settlement")
	}
	// MySQL stores JSON objects in its own key order and normalizes whitespace
	// even inside a plugin's RawMessage. Compare their decoded contents.
	var snapshots [2]any
	for i, data := range []TaskPrivateData{stored.PrivateData, t.PrivateData} {
		value, err := data.Value()
		if err != nil {
			return err
		}
		if value != nil {
			if err := common.UnmarshalJsonStr(value.(string), &snapshots[i]); err != nil {
				return err
			}
		}
	}
	if !reflect.DeepEqual(snapshots[0], snapshots[1]) {
		return errors.New("task billing snapshot was not persisted")
	}
	return nil
}

// UpdateWithStatus performs a conditional UPDATE guarded by fromStatus (CAS).
// Returns (true, nil) if this caller won the update, (false, nil) if
// another process already moved the task out of fromStatus. MySQL commonly
// reports changed rows rather than matched rows, so a same-value no-op update
// can also return false even when the status predicate still matched.
//
// Uses Model().Select("*").Updates() instead of Save() because GORM's Save
// falls back to INSERT ON CONFLICT when the WHERE-guarded UPDATE matches
// zero rows, which silently bypasses the CAS guard.
func (t *Task) UpdateWithStatus(fromStatus TaskStatus) (bool, error) {
	if t.ID <= 0 {
		return false, errors.New("cannot transition a task without a primary key")
	}
	// A quarantine does not change public task status. Serialize the check
	// with the write, so a response already in flight cannot clear it. The
	// timeout sweeper keeps the marker when failing an isolated task.
	var won bool
	err := DB.Transaction(func(tx *gorm.DB) error {
		// The pre-poll scan can become stale while the provider is answering.
		// Check active rows again before publishing a terminal result or refund.
		if (t.Status == TaskStatusSuccess || t.Status == TaskStatusFailure) && !t.PollingQuarantined() && t.hasPollingIdentity() {
			if err := t.lockPollingChannel(tx); err != nil {
				return err
			}
			if err := quarantineAmbiguousTasks(tx, []*Task{t}); err != nil {
				return err
			}
			if t.PollingQuarantined() {
				return nil
			}
		}
		var current Task
		err := lockForUpdate(tx).Select("private_data").Where("status = ?", fromStatus).First(&current, t.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.PollingQuarantined() && (!t.PollingQuarantined() || t.Status != TaskStatusFailure) {
			return nil
		}
		result := tx.Model(t).Where("status = ?", fromStatus).Select("*").Updates(t)
		won = result.RowsAffected > 0
		return result.Error
	})
	return won && err == nil, err
}

// TaskBulkUpdateByID performs an unconditional bulk UPDATE by primary key IDs.
// WARNING: This function has NO CAS (Compare-And-Swap) guard — it will overwrite
// any concurrent status changes. DO NOT use in billing/quota lifecycle flows
// (e.g., timeout, success, failure transitions that trigger refunds or settlements).
// For status transitions that involve billing, use Task.UpdateWithStatus() instead.
func TaskBulkUpdateByID(ids []int64, params map[string]any) error {
	if len(ids) == 0 {
		return nil
	}
	return DB.Model(&Task{}).
		Where("id in (?)", ids).
		Updates(params).Error
}

type TaskQuotaUsage struct {
	Mode  string  `json:"mode"`
	Count float64 `json:"count"`
}

// TaskCountAllTasks returns total tasks that match the given query params (admin usage)
func TaskCountAllTasks(queryParams SyncTaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Task{})
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.UserID != "" {
		query = query.Where("user_id = ?", queryParams.UserID)
	}
	if len(queryParams.UserIDs) != 0 {
		query = query.Where("user_id in (?)", queryParams.UserIDs)
	}
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}

// TaskCountAllUserTask returns total tasks for given user
func TaskCountAllUserTask(userId int, queryParams SyncTaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Task{}).Where("user_id = ?", userId)
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}
func (t *Task) ToOpenAIVideo() *dto.OpenAIVideo {
	openAIVideo := dto.NewOpenAIVideo()
	openAIVideo.ID = t.TaskID
	openAIVideo.Status = t.Status.ToVideoStatus()
	openAIVideo.Model = t.Properties.OriginModelName
	openAIVideo.SetProgressStr(t.Progress)
	openAIVideo.CreatedAt = t.CreatedAt
	if t.Status == TaskStatusSuccess {
		if t.FinishTime != 0 {
			openAIVideo.CompletedAt = t.FinishTime
		} else {
			openAIVideo.CompletedAt = t.UpdatedAt
		}
	}
	return openAIVideo
}
