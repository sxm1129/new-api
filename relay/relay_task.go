package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const (
	contextKeyRemixOriginRatios = "_task_remix_origin_ratios"
	contextKeyRemixOriginFacts  = "_task_remix_origin_facts"
)

// structuredTaskUpstreamError projects only fields the native presenter may
// see. Free-form upstream text must never enter a TaskError or its logs.
func structuredTaskUpstreamError(resp *http.Response) *dto.TaskUpstreamError {
	if resp == nil {
		return nil
	}
	upstream := &dto.TaskUpstreamError{Status: resp.StatusCode}
	if values := resp.Header.Values("Retry-After"); len(values) == 1 {
		value := strings.Trim(values[0], " \t")
		if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
			upstream.RetryAfter = strconv.FormatUint(seconds, 10)
		} else if date, err := http.ParseTime(value); err == nil {
			upstream.RetryAfter = date.UTC().Format(http.TimeFormat)
		}
	}
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnprocessableEntity {
		return upstream
	}
	if resp.Body == nil {
		return upstream
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, jsplugin.MaxRejectedBodyBytes+1))
	if err != nil || len(body) > jsplugin.MaxRejectedBodyBytes {
		return upstream
	}
	var fields map[string]json.RawMessage
	if common.Unmarshal(body, &fields) != nil {
		return upstream
	}
	raw, present := fields["code"]
	if !present {
		var nested map[string]json.RawMessage
		if common.Unmarshal(fields["error"], &nested) != nil {
			return upstream
		}
		raw = nested["code"]
	}
	// An arbitrary identifier can itself be a credential. Only accept
	// signed 32-bit integers and a fixed vocabulary of public error names.
	if code, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32); err == nil {
		upstream.Code = int32(code)
	} else {
		var name string
		if common.Unmarshal(raw, &name) == nil {
			switch name {
			case "invalid_request_error", "invalid_parameter", "invalid_value", "content_policy_violation":
				upstream.Code = name
			}
		}
	}
	return upstream
}

type TaskSubmitResult struct {
	UpstreamTaskID string
	TaskData       []byte
	ClientResponse any
	Platform       constant.TaskPlatform
	Quota          int
	Immediate      *relaycommon.TaskInfo
	PluginState    []byte
	//PerCallPrice   types.PriceData
}

// ResolveOriginTask 处理基于已有任务的提交（remix / continuation）：
// 查找原始任务、从中提取模型名称、将渠道锁定到原始任务的渠道
// （通过 info.LockedChannel，重试时复用同一渠道并轮换 key），
// 以及提取 OtherRatios（时长、分辨率）。
// 该函数在控制器的重试循环之前调用一次，其结果通过 info 字段和上下文持久化。
func ResolveOriginTask(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	// 检测 remix action
	path := c.Request.URL.Path
	if strings.Contains(path, "/v1/videos/") && strings.HasSuffix(path, "/remix") {
		info.Action = constant.TaskActionRemix
	}

	// 提取 remix 任务的 video_id
	if info.Action == constant.TaskActionRemix {
		videoID := c.Param("video_id")
		if strings.TrimSpace(videoID) == "" {
			return service.TaskErrorWrapperLocal(fmt.Errorf("video_id is required"), "invalid_request", http.StatusBadRequest)
		}
		info.OriginTaskID = videoID
	}

	if info.OriginTaskID == "" {
		return nil
	}

	initialModel := info.OriginModelName
	if initialModel == "" {
		initialModel = common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	}

	// 查找原始任务
	originTask, exist, err := model.GetByTaskId(info.UserId, info.OriginTaskID)
	if err != nil {
		return service.TaskErrorWrapper(err, "get_origin_task_failed", http.StatusInternalServerError, common.UpstreamAddresses(c)...)
	}
	if !exist {
		return service.TaskErrorWrapperLocal(errors.New("task_origin_not_exist"), "task_not_exist", http.StatusBadRequest)
	}

	// 校验渠道约束（VolcAsset / Token Pin），防止 remix/continuation 覆盖绑定渠道造成跨渠道泄露或绕过令牌绑定
	volcAssetPinned := false
	if constraints := service.GetChannelConstraints(c); constraints != nil {
		for _, pin := range constraints.Pins {
			if pin.Source == dto.PinSourceVolcAsset {
				volcAssetPinned = true
				if pin.ChannelId != originTask.ChannelId {
					return service.TaskErrorWrapperLocal(
						fmt.Errorf("referenced asset channel (%d) conflicts with origin task channel (%d)", pin.ChannelId, originTask.ChannelId),
						"volc_asset_channel_conflict",
						http.StatusBadRequest,
					)
				}
			}
		}
		for _, pin := range constraints.Pins {
			if pin.ChannelId == originTask.ChannelId {
				continue
			}
			if volcAssetPinned && pin.Source != dto.PinSourceVolcAsset {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("referenced asset channel (%d) conflicts with channel constraint (%d)", originTask.ChannelId, pin.ChannelId),
					"volc_asset_channel_conflict",
					http.StatusBadRequest,
				)
			}
			if pin.Source == dto.PinSourceToken {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("token channel pin (%d) conflicts with origin task channel (%d)", pin.ChannelId, originTask.ChannelId),
					"channel_pin_conflict",
					http.StatusForbidden,
				)
			}
		}
	}

	// 从原始任务推导模型名称
	if info.OriginModelName == "" {
		if originTask.Properties.OriginModelName != "" {
			info.OriginModelName = originTask.Properties.OriginModelName
		} else if originTask.Properties.UpstreamModelName != "" {
			info.OriginModelName = originTask.Properties.UpstreamModelName
		} else {
			var taskData map[string]any
			_ = common.Unmarshal(originTask.Data, &taskData)
			if m, ok := taskData["model"].(string); ok && m != "" {
				info.OriginModelName = m
			}
		}
	}

	// 当 Distribute 因请求体未携带 model（如 /v1/videos/:video_id/remix）延后了令牌模型限制校验时，
	// 在解析出原始任务模型后补做校验。
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		rawLimits, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		if !ok {
			return service.TaskErrorWrapperLocal(
				errors.New(i18n.T(c, i18n.MsgDistributorTokenNoModelAccess)),
				"token_model_forbidden",
				http.StatusForbidden,
			)
		}
		tokenModelLimit, _ := rawLimits.(map[string]bool)
		if !middleware.TokenModelLimitAllows(tokenModelLimit, info.OriginModelName) {
			return service.TaskErrorWrapperLocal(
				errors.New(i18n.T(c, i18n.MsgDistributorTokenModelForbidden, map[string]any{"Model": info.OriginModelName})),
				"token_model_forbidden",
				http.StatusForbidden,
			)
		}
	}

	// 锁定到原始任务的渠道（重试时复用同一渠道，轮换 key）
	ch, err := model.GetChannelById(originTask.ChannelId, true)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "channel_not_found", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		if volcAssetPinned {
			return service.TaskErrorWrapperLocal(
				errors.New("referenced asset channel is not enabled for the requested group or model"),
				"volc_asset_channel_forbidden",
				http.StatusForbidden,
			)
		}
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "task_channel_disable", http.StatusBadRequest)
	}
	usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	if usingGroup == "" && info != nil {
		usingGroup = info.UsingGroup
	}
	if usingGroup == "" {
		usingGroup = common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	}
	if usingGroup == "" {
		usingGroup = "default"
	}
	selectedGroup, allowed := service.MatchPinnedChannelGroupModel(c, usingGroup, info.OriginModelName, ch.Id)
	if !allowed {
		if volcAssetPinned {
			return service.TaskErrorWrapperLocal(
				errors.New("referenced asset channel is not enabled for the requested group or model"),
				"volc_asset_channel_forbidden",
				http.StatusForbidden,
			)
		}
		return service.TaskErrorWrapperLocal(
			errors.New("origin task channel is not enabled for the requested group or model"),
			"origin_task_channel_forbidden",
			http.StatusForbidden,
		)
	}
	if usingGroup == "auto" && selectedGroup != "" {
		common.SetContextKey(c, constant.ContextKeyAutoGroup, selectedGroup)
		if info != nil && (info.UsingGroup == "" || info.UsingGroup == "auto") {
			info.UsingGroup = selectedGroup
		}
	}
	info.LockedChannel = ch

	if originTask.ChannelId != info.ChannelId {
		key, keyIdx, newAPIError := ch.GetNextEnabledKey()
		if newAPIError != nil {
			return service.TaskErrorWrapper(newAPIError, "channel_no_available_key", newAPIError.StatusCode, common.UpstreamAddresses(c)...)
		}
		if info.HasChannelMeta() && info.ChannelId > 0 {
			releaseModel := initialModel
			if releaseModel == "" {
				releaseModel = info.OriginModelName
			}
			service.ReleaseHalfOpenProbeForContext(c, info.ChannelId, releaseModel)
		}
		if c.Keys != nil {
			delete(c.Keys, "platform")
			delete(c.Keys, "task_plugin_key")
			delete(c.Keys, "expected_task_plugin_key")
			delete(c.Keys, jsplugin.ContextKeyPinnedPlugin)
		}
		channelSetting := ch.GetSetting()
		channelOtherSetting := ch.GetOtherSettings()
		paramOverride := ch.GetParamOverride()
		headerOverride := ch.GetHeaderOverride()
		common.SetContextKey(c, constant.ContextKeyChannelKey, key)
		common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, ch.GetBaseURL())
		common.SetContextKey(c, constant.ContextKeyChannelId, originTask.ChannelId)
		common.SetContextKey(c, constant.ContextKeyChannelName, ch.Name)
		common.SetContextKey(c, constant.ContextKeyChannelCreateTime, ch.CreatedTime)
		common.SetContextKey(c, constant.ContextKeyChannelSetting, channelSetting)
		common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, channelOtherSetting)
		common.SetContextKey(c, constant.ContextKeyChannelParamOverride, paramOverride)
		common.SetContextKey(c, constant.ContextKeyChannelHeaderOverride, headerOverride)
		common.SetContextKey(c, constant.ContextKeyChannelAutoBan, ch.GetAutoBan())
		common.SetContextKey(c, constant.ContextKeyChannelModelMapping, ch.GetModelMapping())
		common.SetContextKey(c, constant.ContextKeyChannelStatusCodeMapping, ch.GetStatusCodeMapping())
		if ch.ChannelInfo.IsMultiKey {
			common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)
			common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, keyIdx)
		} else {
			common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, false)
		}
		if common.GetContextKeyString(c, constant.ContextKeyOriginalModel) == "" && info.OriginModelName != "" {
			common.SetContextKey(c, constant.ContextKeyOriginalModel, info.OriginModelName)
		}

		if info.ChannelMeta == nil {
			info.ChannelMeta = &relaycommon.ChannelMeta{}
		}
		info.ChannelBaseUrl = ch.GetBaseURL()
		info.ChannelId = originTask.ChannelId
		info.ChannelType = ch.Type
		info.ApiKey = key
		info.ChannelCreateTime = ch.CreatedTime
		info.ChannelSetting = channelSetting
		info.ChannelOtherSettings = channelOtherSetting
		info.ParamOverride = paramOverride
		info.HeadersOverride = headerOverride
		info.ChannelIsMultiKey = ch.ChannelInfo.IsMultiKey
		if ch.ChannelInfo.IsMultiKey {
			info.ChannelMultiKeyIndex = keyIdx
		} else {
			info.ChannelMultiKeyIndex = 0
		}
	}

	if ch.Type == constant.ChannelTypeTaskPlugin || ch.Type == constant.ChannelTypeNewAPI {
		pluginKey := ""
		if ch.Type == constant.ChannelTypeTaskPlugin {
			pluginKey = strings.TrimSpace(ch.GetSetting().TaskPluginKey)
		}
		platform := originTask.Platform
		if pluginKey != "" {
			platform = constant.TaskPlatform(pluginKey)
		}
		if platform != "" {
			c.Set("platform", string(platform))
			generation := jsplugin.DefaultRegistry.Generation()
			if plugin, ok := ResolveTaskPluginForPlatform(generation, platform); ok && plugin != nil {
				c.Set("task_plugin_key", plugin.Meta.Key)
				c.Set("platform", plugin.Meta.Key)
				c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{
					Generation: generation,
					Plugin:     plugin,
				})
			} else if pluginKey != "" {
				c.Set("task_plugin_key", pluginKey)
			}
		}
	}

	// 提取 remix 参数（时长、分辨率 → OtherRatios / UsageFacts）
	if info.Action == constant.TaskActionRemix {
		originFacts := make(map[string]any)
		var taskData map[string]any
		if len(originTask.Data) > 0 {
			_ = common.Unmarshal(originTask.Data, &taskData)
		}
		parsedSeconds := 0
		switch v := taskData["seconds"].(type) {
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				parsedSeconds = min(n, relaycommon.MaxTaskDurationSeconds)
			}
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
				if v >= float64(relaycommon.MaxTaskDurationSeconds) {
					parsedSeconds = relaycommon.MaxTaskDurationSeconds
				} else {
					parsedSeconds = int(v)
				}
			}
		}
		sizeStr, _ := taskData["size"].(string)

		if originTask.PrivateData.BillingContext != nil {
			// 新的 remix 逻辑：直接从原始任务的 BillingContext 中提取 OtherRatios / UsageFacts（如果存在）
			for s, f := range originTask.PrivateData.BillingContext.OtherRatios {
				if s == "seconds" && !math.IsInf(f, 0) && f > float64(relaycommon.MaxTaskDurationSeconds) {
					f = float64(relaycommon.MaxTaskDurationSeconds)
				}
				info.PriceData.AddOtherRatio(s, f)
			}
			if snap := originTask.PrivateData.BillingContext.TieredSnapshot; snap != nil {
				for k, v := range snap.UsageFacts {
					if k == "seconds" {
						if fv, ok := v.(float64); ok && !math.IsNaN(fv) && !math.IsInf(fv, 0) && fv > float64(relaycommon.MaxTaskDurationSeconds) {
							v = float64(relaycommon.MaxTaskDurationSeconds)
						}
					}
					originFacts[k] = v
				}
			}
			// 跨模式回退：当 BillingContext 缺少 seconds/size facts（如 per-call 原任务 → tiered remix）
			// 或缺少 OtherRatios（如 tiered 原任务 → per-call remix）时，从 originTask.Data 与 originFacts 互补。
			if _, ok := originFacts["seconds"]; !ok && parsedSeconds > 0 {
				originFacts["seconds"] = float64(parsedSeconds)
			}
			if _, ok := originFacts["size"]; !ok && sizeStr != "" {
				originFacts["size"] = sizeStr
			}
			ratios := info.PriceData.OtherRatios()
			if _, hasSec := ratios["seconds"]; !hasSec {
				sec := float64(parsedSeconds)
				if rawSec, ok := originFacts["seconds"]; ok {
					switch v := rawSec.(type) {
					case float64:
						if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
							sec = min(v, float64(relaycommon.MaxTaskDurationSeconds))
						}
					case int:
						if v > 0 {
							sec = float64(min(v, relaycommon.MaxTaskDurationSeconds))
						}
					}
				}
				if sec > 0 {
					info.PriceData.AddOtherRatio("seconds", sec)
				}
			}
			if _, hasSize := ratios["size"]; !hasSize {
				sz, _ := originFacts["size"].(string)
				if sz == "" {
					sz = sizeStr
				}
				if sz != "" {
					if sz == "1792x1024" || sz == "1024x1792" {
						info.PriceData.AddOtherRatio("size", 1.666667)
					} else {
						info.PriceData.AddOtherRatio("size", 1)
					}
				}
			}
		} else {
			// 旧的 remix 逻辑：直接从 task data 解析 seconds 和 size（如果存在）
			seconds := parsedSeconds
			if seconds <= 0 {
				seconds = 4
			}
			info.PriceData.AddOtherRatio("seconds", float64(seconds))
			info.PriceData.AddOtherRatio("size", 1)
			if sizeStr == "1792x1024" || sizeStr == "1024x1792" {
				info.PriceData.AddOtherRatio("size", 1.666667)
			}
			originFacts["seconds"] = float64(seconds)
			if sizeStr != "" {
				originFacts["size"] = sizeStr
			}
		}
		if ratios := info.PriceData.OtherRatios(); len(ratios) > 0 {
			c.Set(contextKeyRemixOriginRatios, ratios)
		}
		if len(originFacts) > 0 {
			c.Set(contextKeyRemixOriginFacts, originFacts)
		}
	}

	return nil
}

// ApplyChannelPin copies plugin-declared origin-task facts from the prepare
// context onto RelayInfo and, when the resolved pin retries on the same
// channel, writes LockedChannel. ResolveOriginTask is unchanged.
func ApplyChannelPin(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	if info == nil {
		return nil
	}
	if info.TaskRelayInfo == nil {
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{}
	}
	if tasks, ok := common.GetContextKeyType[[]*model.Task](c, constant.ContextKeyOriginTasks); ok {
		refs := make([]relaycommon.OriginTaskRef, 0, len(tasks))
		for _, task := range tasks {
			if task == nil {
				continue
			}
			refs = append(refs, relaycommon.OriginTaskRef{
				TaskID:         task.TaskID,
				UpstreamTaskID: task.GetUpstreamTaskID(),
				Action:         task.Action,
				Status:         string(task.Status),
				Data:           append([]byte(nil), task.Data...),
			})
		}
		info.OriginTasks = refs
	}
	pin, found, _ := service.GetChannelConstraints(c).ResolvedPin()
	if !found || pin.RetryMode != dto.PinRetrySameChannel {
		return nil
	}
	ch, err := model.ChannelForRelay(pin.ChannelId)
	if err != nil {
		if pin.Source == dto.PinSourceVolcAsset {
			return service.TaskErrorWrapperLocal(err, "asset_channel_unavailable", http.StatusBadRequest)
		}
		return service.TaskErrorWrapperLocal(err, "origin_task_channel_disabled", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		if pin.Source == dto.PinSourceVolcAsset {
			return service.TaskErrorWrapperLocal(errors.New("the channel of the referenced asset is disabled"), "asset_channel_unavailable", http.StatusBadRequest)
		}
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "origin_task_channel_disabled", http.StatusBadRequest)
	}
	info.LockedChannel = ch
	return nil
}

// ApplyOriginTaskAffinity is the compatibility name for ApplyChannelPin.
func ApplyOriginTaskAffinity(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	return ApplyChannelPin(c, info)
}

// RelayTaskSubmit 完成 task 提交的全部流程（每次尝试调用一次）：
// 刷新渠道元数据 → 确定 platform/adaptor → 验证请求 →
// 估算计费(EstimateBilling) → 计算价格 → 预扣费（重试时补足差额）→
// 构建/发送/解析上游请求 → 提交后计费调整(AdjustBillingOnSubmit)。
// 共享控制器编排负责未落库退款、最终额度预留、落库和结算。
func RelayTaskSubmit(c *gin.Context, info *relaycommon.RelayInfo) (*TaskSubmitResult, *dto.TaskError) {
	info.InitChannelMeta(c)

	// The attempt's late request plugins see the client body before it is
	// validated and priced; a changed body is decoded again.
	if changed, apiErr := requestplugin.TaskAttempt(c, info); apiErr != nil {
		return nil, requestplugin.TaskError(apiErr)
	} else if changed {
		if taskErr := middleware.RefreshTaskPluginRequest(c); taskErr != nil {
			return nil, taskErr
		}
	}

	// 1. 确定 platform → 创建适配器 → 验证请求
	platform := constant.TaskPlatform(c.GetString("platform"))
	if platform == "" {
		platform = GetTaskPlatform(c)
	}
	platform, adaptor := getTaskAdaptorForRequest(c, platform)
	if adaptor == nil {
		code, message := TaskPlatformUnavailableError(platform)
		return nil, service.TaskErrorWrapperLocal(errors.New(message), code, http.StatusBadRequest)
	}
	// buildSubmitRequest runs during validation and the unreleased plugin
	// contract exposes this host-generated id to that hook.
	if info.PublicTaskID == "" {
		info.PublicTaskID = model.GenerateTaskID()
	}
	adaptor.Init(info)
	// Plugin submit hooks run during ValidateRequestAndSetAction and cache the
	// upstream body. OriginModelName is already seeded on that line (protocol
	// resolved_task_model, legacy submit, or GenRelayInfo original_model), so
	// map before validation. The empty-name CoverTaskActionToModelName
	// synthesis happens after validate and cannot move; skip the late block
	// when early mapping ran so a chain is never applied twice.
	mappedBeforeValidate := info.OriginModelName != ""
	if mappedBeforeValidate {
		info.UpstreamModelName = info.OriginModelName
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
		}
	}
	if taskErr := adaptor.ValidateRequestAndSetAction(c, info); taskErr != nil {
		return nil, taskErr
	}

	// 2. 确定模型名称
	modelName := info.OriginModelName
	if modelName == "" {
		modelName = service.CoverTaskActionToModelName(platform, info.Action)
	}

	if !mappedBeforeValidate {
		info.OriginModelName = modelName
		info.UpstreamModelName = modelName
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
		}
	}

	// 4. 价格计算：基础模型价格。重试可能换了插件或渠道，每次尝试都重新定价，
	//    不沿用上一次尝试的表达式快照；但 remix 从原任务解析的倍率/用量需跨尝试保留。
	var remixOtherRatios map[string]float64
	var remixOriginFacts map[string]any
	if info.Action == constant.TaskActionRemix {
		if saved, ok := common.GetContextKeyType[map[string]float64](c, contextKeyRemixOriginRatios); ok && len(saved) > 0 {
			remixOtherRatios = saved
		} else if ratios := info.PriceData.OtherRatios(); len(ratios) > 0 {
			remixOtherRatios = ratios
			c.Set(contextKeyRemixOriginRatios, remixOtherRatios)
		}
		if saved, ok := common.GetContextKeyType[map[string]any](c, contextKeyRemixOriginFacts); ok && len(saved) > 0 {
			remixOriginFacts = saved
		}
	}
	info.OriginModelName = modelName
	info.TieredBillingSnapshot = nil
	var priceData types.PriceData
	var err error
	pluginKey := c.GetString("task_plugin_key")
	pinnedValue, _ := c.Get(jsplugin.ContextKeyPinnedPlugin)
	pinnedPlugin, _ := pinnedValue.(jsplugin.PinnedPlugin)
	if pinnedPlugin.Plugin != nil {
		pluginKey = pinnedPlugin.Plugin.Meta.Key
	}
	exprStr, overridden, exists := billing_setting.ResolveTaskBillingExpr(pluginKey, modelName, info.UpstreamModelName)
	useTiered := exists || billing_setting.GetBillingMode(modelName) == billing_setting.BillingModeTieredExpr
	// A plugin that also relays the model charges its chat requests with the
	// model-level price. Its tasks share only a per-call price or a usage
	// expression; any other price would charge them a chat price.
	relaysModel := pinnedPlugin.Plugin != nil && pinnedPlugin.Plugin.Meta.RelaysModel(modelName)
	if exists && !billing_setting.TaskPriceExpr(exprStr, overridden, relaysModel) {
		err = errors.New(i18n.T(c, i18n.MsgRelayTaskPriceNotConfigured, map[string]any{"Model": modelName, "Plugin": pluginKey}))
		return nil, service.TaskErrorWrapper(err, "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
	}
	if useTiered {
		provider, supported := adaptor.(channel.TaskUsageFactsProvider)
		if billingexpr.UsesFixedPricing(exprStr) {
			return nil, service.TaskErrorWrapper(fmt.Errorf("fixed pricing is not supported for task usage expressions"), "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
		if !exists || !supported {
			return nil, service.TaskErrorWrapper(fmt.Errorf("task model %s has no usage expression or meter", modelName), "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
		sharedModel := pinnedPlugin.Generation.SharedModel(modelName) || pinnedPlugin.Generation.SharedModel(info.UpstreamModelName)
		if sharedModel && pinnedPlugin.Plugin != nil {
			schema, _ := pinnedPlugin.Plugin.Meta.UsageForModels(info.UpstreamModelName, modelName)
			if !billing_setting.TaskExprCompatible(exprStr, schema) {
				return nil, service.TaskErrorWrapper(fmt.Errorf("task model %s pricing is not configured for plugin %s", modelName, pluginKey), "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
			}
		}
		var facts map[string]any
		if validatedProvider, ok := adaptor.(channel.TaskValidatedUsageFactsProvider); ok {
			facts, err = validatedProvider.ExtractUsageFactsValidated(c, info)
			if err != nil {
				return nil, service.TaskErrorWrapperLocal(err, "plugin_usage_invalid", http.StatusBadRequest)
			}
		} else {
			facts = provider.ExtractUsageFacts(c, info)
		}
		if info.Action == constant.TaskActionRemix && (len(remixOriginFacts) > 0 || len(remixOtherRatios) > 0) {
			if facts == nil {
				facts = make(map[string]any)
			}
			for k, v := range remixOriginFacts {
				if _, ok := facts[k]; !ok {
					facts[k] = v
				}
			}
			if _, ok := facts["seconds"]; !ok {
				if sec := remixOtherRatios["seconds"]; sec > 0 && !math.IsNaN(sec) && !math.IsInf(sec, 0) {
					facts["seconds"] = min(sec, float64(relaycommon.MaxTaskDurationSeconds))
				}
			}
			if _, ok := facts["size"]; !ok {
				if sz := remixOtherRatios["size"]; sz > 0 && !math.IsNaN(sz) && !math.IsInf(sz, 0) {
					facts["size"] = sz
					if pinnedPlugin.Plugin != nil {
						schema, _ := pinnedPlugin.Plugin.Meta.UsageForModels(info.UpstreamModelName, modelName)
						if field, hasSize := schema["size"]; hasSize && len(field.Enum) > 0 {
							candidate := "720x1280"
							if sz > 1 {
								candidate = "1792x1024"
							}
							if slices.Contains(field.Enum, candidate) {
								facts["size"] = candidate
							} else {
								facts["size"] = field.Enum[0]
							}
						}
					}
				}
			}
		}
		cost, trace, runErr := billingexpr.RunExprWithRequest(exprStr, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: facts})
		if runErr != nil || cost < 0 {
			if runErr == nil {
				runErr = fmt.Errorf("negative task expression result")
			}
			return nil, service.TaskErrorWrapper(runErr, "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
		groupRatioInfo := helper.HandleGroupRatio(c, info)
		quota, clamp := common.QuotaRoundChecked(cost * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
		noteTaskQuotaClamp(info, clamp)
		priceData = types.PriceData{Quota: quota, QuotaToPreConsume: quota, GroupRatioInfo: groupRatioInfo}
		info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr, ModelName: modelName, ExprString: exprStr, ExprHash: billingexpr.ExprHashString(exprStr), GroupRatio: groupRatioInfo.GroupRatio, EstimatedQuotaBeforeGroup: cost * common.QuotaPerUnit, EstimatedQuotaAfterGroup: quota, EstimatedTier: trace.MatchedTier, QuotaPerUnit: common.QuotaPerUnit, ExprVersion: billingexpr.ExprVersion(exprStr), TaskUsageBilling: true, UsageFacts: facts}
	} else {
		priceData, err = helper.ModelPriceHelperPerCall(c, info)
		if err == nil && relaysModel && !priceData.UsePrice {
			err = errors.New(i18n.T(c, i18n.MsgRelayTaskPriceNotConfigured, map[string]any{"Model": modelName, "Plugin": pluginKey}))
		}
		if err != nil {
			return nil, service.TaskErrorWrapper(err, "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
	}
	info.PriceData = priceData

	// 5. 计费估算：让适配器根据用户请求提供 OtherRatios（时长、分辨率等）
	//    必须在 ModelPriceHelperPerCall 之后调用（它会重建 PriceData）。
	//    ResolveOriginTask 可能已在 remix 路径中预设了 OtherRatios，此处合并。
	if info.TieredBillingSnapshot == nil {
		for k, v := range remixOtherRatios {
			if k == "seconds" && !math.IsInf(v, 0) && v > float64(relaycommon.MaxTaskDurationSeconds) {
				v = float64(relaycommon.MaxTaskDurationSeconds)
			}
			info.PriceData.AddOtherRatio(k, v)
		}
		var estimatedRatios map[string]float64
		if validatedProvider, ok := adaptor.(channel.TaskValidatedBillingProvider); ok {
			estimatedRatios, err = validatedProvider.EstimateBillingValidated(c, info)
			if err != nil {
				return nil, service.TaskErrorWrapperLocal(err, "plugin_usage_invalid", http.StatusBadRequest)
			}
		} else {
			estimatedRatios = adaptor.EstimateBilling(c, info)
		}
		if len(estimatedRatios) > 0 {
			for k, v := range estimatedRatios {
				info.PriceData.AddOtherRatio(k, v)
			}
		}
	}

	// 6. 将 OtherRatios 应用到基础额度（饱和转换，防止溢出成负数）
	if info.TieredBillingSnapshot == nil && !common.StringsContains(constant.TaskPricePatches, modelName) {
		quotaWithRatios := info.PriceData.ApplyOtherRatiosToFloat(float64(info.PriceData.Quota))
		quota, clamp := common.QuotaFromFloatChecked(quotaWithRatios)
		info.PriceData.Quota = quota
		noteTaskQuotaClamp(info, clamp)
	}

	// 7. 预扣费：首次尝试创建计费会话；重试时会话已存在，换到更贵的渠道要在
	//    发起上游请求前补足预扣，余额不足就不发请求。
	if info.Billing != nil || !info.PriceData.FreeModel {
		info.ForcePreConsume = true
		if apiErr := service.PreConsumeBilling(c, info.PriceData.Quota, info); apiErr != nil {
			return nil, service.TaskErrorFromAPIError(apiErr)
		}
	}

	// 8. 构建请求体
	requestBody, err := adaptor.BuildRequestBody(c, info)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "build_request_failed", http.StatusInternalServerError, common.UpstreamAddresses(c)...)
	}
	// The egress request plugins check the body the attempt sends; the
	// reservation of a stopped attempt is refunded.
	requestBody, apiErr := requestplugin.TaskEgress(c, info, requestBody)
	if apiErr != nil {
		return nil, requestplugin.TaskError(apiErr)
	}
	if requestBody != nil {
		shouldValidate, credErr := requiresOutboundVolcAssetValidation(c, info)
		if credErr != nil {
			return nil, service.TaskErrorWrapperLocal(credErr, "volc_asset_unverified", http.StatusForbidden)
		}
		if shouldValidate {
			var validateErr error
			switch rb := requestBody.(type) {
			case *bytes.Buffer:
				validateErr = middleware.ValidateOutboundVolcAssetsReader(c, bytes.NewReader(rb.Bytes()))
			case common.ReplayableBody:
				reader, readErr := rb.NewReader()
				if readErr != nil {
					return nil, service.TaskErrorWrapperLocal(readErr, "read_request_body_failed", http.StatusBadRequest)
				}
				validateErr = middleware.ValidateOutboundVolcAssetsReader(c, reader)
				_ = reader.Close()
			case io.ReadSeeker:
				pos, seekErr := rb.Seek(0, io.SeekCurrent)
				if seekErr != nil {
					return nil, service.TaskErrorWrapperLocal(seekErr, "read_request_body_failed", http.StatusBadRequest)
				}
				validateErr = middleware.ValidateOutboundVolcAssetsReader(c, rb)
				if _, resetErr := rb.Seek(pos, io.SeekStart); resetErr != nil {
					return nil, service.TaskErrorWrapperLocal(resetErr, "read_request_body_failed", http.StatusBadRequest)
				}
			default:
				outboundRaw, readErr := io.ReadAll(requestBody)
				if readErr != nil {
					return nil, service.TaskErrorWrapperLocal(readErr, "read_request_body_failed", http.StatusBadRequest)
				}
				requestBody = bytes.NewReader(outboundRaw)
				validateErr = middleware.ValidateOutboundVolcAssets(c, outboundRaw)
			}
			if validateErr != nil {
				return nil, service.TaskErrorWrapperLocal(validateErr, "volc_asset_unverified", http.StatusForbidden)
			}
		}
	}

	// 9. 发送请求
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "do_request_failed", http.StatusInternalServerError, common.UpstreamAddresses(c)...)
	}
	if resp == nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("upstream returned an empty response"), "fail_to_fetch_task", http.StatusBadGateway)
	}
	defer resp.Body.Close()
	// Any 2xx is a successful submission: task APIs commonly answer 201 Created
	// or 202 Accepted, and parseSubmitResponse receives the exact status code.
	if resp.StatusCode/100 != 2 {
		pinned, _ := common.GetContextKeyType[jsplugin.PinnedRoute](c, jsplugin.ContextKeyPinnedRoute)
		if pinned.Route.Type == jsplugin.RouteTypeSubmit && pinned.Route.UpstreamError == jsplugin.RouteUpstreamErrorStructured {
			return nil, &dto.TaskError{
				Code: "fail_to_fetch_task", StatusCode: resp.StatusCode,
				Error:    fmt.Errorf("task submission returned HTTP %d", resp.StatusCode),
				Upstream: structuredTaskUpstreamError(resp),
			}
		}
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, service.TaskErrorWrapper(errors.New(string(responseBody)), "fail_to_fetch_task", resp.StatusCode, common.UpstreamAddresses(c)...)
	}

	// 10. Parse only. The controller presents the response after the durable
	// task barrier and billing settlement.
	parsed, taskErr := adaptor.ParseResponse(c, resp, info)
	if taskErr != nil {
		return nil, taskErr
	}
	if parsed == nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("task adaptor returned an empty response"), "plugin_submit_response_invalid", http.StatusBadGateway)
	}

	// 11. 提交后计费调整：让适配器根据上游实际返回调整 OtherRatios
	finalQuota := info.PriceData.Quota
	if parsed.Immediate != nil && parsed.Immediate.Status == model.TaskStatusFailure {
		finalQuota = 0
	} else if snap := info.TieredBillingSnapshot; snap != nil {
		if parsed.Immediate != nil && parsed.Immediate.Status == model.TaskStatusSuccess && len(parsed.Immediate.UsageFacts) > 0 {
			settlement, facts, err := service.EvaluateTaskCompletionUsage(snap, parsed.Immediate.UsageFacts)
			if err != nil {
				logger.LogWarn(c, common.LogText("task immediate usage settlement failed; retaining reserved quota: %v", err))
			} else {
				finalQuota = settlement.ActualQuotaAfterGroup
				snap.UsageFacts = facts
				snap.EstimatedTier = settlement.MatchedTier
				noteTaskQuotaClamp(info, settlement.Clamp)
			}
		}
	} else {
		if adjustedRatios := adaptor.AdjustBillingOnSubmit(info, parsed.TaskData); len(adjustedRatios) > 0 {
			if adjustedQuota, ok := recalcQuotaFromRatios(info, adjustedRatios); ok {
				// 基于调整后的 ratios 重新计算 quota
				finalQuota = adjustedQuota
				info.PriceData.ReplaceOtherRatios(adjustedRatios)
				info.PriceData.Quota = finalQuota
			}
		}
	}

	info.PriceData.Quota = finalQuota

	return &TaskSubmitResult{
		UpstreamTaskID: parsed.UpstreamTaskID,
		TaskData:       parsed.TaskData,
		ClientResponse: parsed.ClientResponse,
		Platform:       platform,
		Quota:          finalQuota,
		Immediate:      parsed.Immediate,
		PluginState:    parsed.PluginState,
	}, nil
}

// recalcQuotaFromRatios 根据 adjustedRatios 重新计算 quota。
// 公式: baseQuota × ∏(ratio) — 其中 baseQuota 是不含 OtherRatios 的基础额度。
func recalcQuotaFromRatios(info *relaycommon.RelayInfo, ratios map[string]float64) (int, bool) {
	// 从 PriceData 获取不含 OtherRatios 的基础价格
	baseQuota := info.PriceData.RemoveOtherRatiosFromFloat(float64(info.PriceData.Quota))
	priceData := info.PriceData
	if !priceData.ReplaceOtherRatios(ratios) {
		return 0, false
	}
	// 应用新的 ratios
	result := priceData.ApplyOtherRatiosToFloat(baseQuota)
	quota, clamp := common.QuotaFromFloatChecked(result)
	noteTaskQuotaClamp(info, clamp)
	return quota, true
}

// noteTaskQuotaClamp records the first quota saturation event onto the task's
// RelayInfo so LogTaskConsumption can surface it on the submit log's
// admin_info. First non-nil clamp wins.
func noteTaskQuotaClamp(info *relaycommon.RelayInfo, clamp *common.QuotaClamp) {
	if clamp == nil || info == nil {
		return
	}
	if info.QuotaClamp == nil {
		info.QuotaClamp = clamp
	}
}

var fetchRespBuilders = map[int]func(c *gin.Context) (respBody []byte, taskResp *dto.TaskError){
	relayconstant.RelayModeVideoFetchByID: videoFetchByIDRespBodyBuilder,
}

func RelayTaskFetch(c *gin.Context, relayMode int) (taskResp *dto.TaskError) {
	respBuilder, ok := fetchRespBuilders[relayMode]
	if !ok {
		taskResp = service.TaskErrorWrapperLocal(errors.New("invalid_relay_mode"), "invalid_relay_mode", http.StatusBadRequest)
		return
	}

	respBody, taskErr := respBuilder(c)
	if taskErr != nil {
		return taskErr
	}
	if len(respBody) == 0 {
		respBody = []byte("{\"code\":\"success\",\"data\":null}")
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	_, err := io.Copy(c.Writer, bytes.NewBuffer(respBody))
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "copy_response_body_failed", http.StatusInternalServerError)
		return
	}
	return
}

func videoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	taskId := c.Param("task_id")
	if taskId == "" {
		taskId = c.GetString("task_id")
	}
	userId := c.GetInt("id")

	originTask, exist, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
		return
	}
	if !exist || !originTask.ResultRetrievable() {
		taskResp = service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
		return
	}

	isOpenAIVideoAPI := strings.HasPrefix(c.Request.RequestURI, "/v1/videos/")

	// Gemini/Vertex 支持实时查询：用户 fetch 时直接从上游拉取最新状态
	if realtimeResp := tryRealtimeFetch(originTask, isOpenAIVideoAPI); len(realtimeResp) > 0 {
		respBody = realtimeResp
		return
	}

	// OpenAI Video API 格式: 走各 adaptor 的 ConvertToOpenAIVideo
	if isOpenAIVideoAPI {
		adaptor := GetTaskAdaptor(originTask.Platform)
		if adaptor == nil {
			taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("invalid channel id: %d", originTask.ChannelId), "invalid_channel_id", http.StatusBadRequest)
			return
		}
		if converter, ok := adaptor.(channel.OpenAIVideoConverter); ok {
			openAIVideoData, err := converter.ConvertToOpenAIVideo(originTask)
			if err != nil {
				taskResp = service.TaskErrorWrapper(err, "convert_to_openai_video_failed", http.StatusInternalServerError)
				return
			}
			respBody = openAIVideoData
			return
		}
		taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("not_implemented:%s", originTask.Platform), "not_implemented", http.StatusNotImplemented)
		return
	}

	// 通用 TaskDto 格式
	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: TaskModel2Dto(originTask),
	})
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return
}

// tryRealtimeFetch keeps the Gemini/Vertex response format even when the
// task is terminal, the channel is unavailable, or the refresh fails.
func tryRealtimeFetch(task *model.Task, isOpenAIVideoAPI bool) []byte {
	terminal := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
	if isOpenAIVideoAPI && (terminal || task.SubmitBillingPending() || task.PrivateData.FinalBilling != nil) {
		return nil
	}
	kind := task.PrivateData.SubmissionChannelType
	if kind == 0 && task.PrivateData.RequestPlugins != nil {
		kind = task.PrivateData.RequestPlugins.ChannelType
	}
	if kind == 0 {
		kind, _ = strconv.Atoi(string(task.Platform))
	}
	if kind != 0 {
		if kind != constant.ChannelTypeGemini && kind != constant.ChannelTypeVertexAi {
			return nil
		}
		if terminal {
			return realtimeVideoResponse(task, task.Data)
		}
	}
	channelModel, err := model.ChannelForTaskPolling(task.ChannelId)
	if kind == 0 {
		// Legacy pinned endpoints stored only the plugin name. Prefer a live
		// channel's type because a plugin can also run on a type-61 channel.
		if err == nil {
			kind = channelModel.Type
		} else if errors.Is(err, model.ErrPollingChannelDisabled) {
			// Read the format only. Never poll with a disabled credential.
			if saved, readErr := model.GetChannelById(task.ChannelId, false); readErr == nil {
				kind = saved.Type
			}
		}
		if kind == 0 {
			for _, candidate := range []int{constant.ChannelTypeGemini, constant.ChannelTypeVertexAi} {
				if taskPluginKeys[constant.TaskPlatform(strconv.Itoa(candidate))] == string(task.Platform) {
					kind = candidate
					break
				}
			}
		}
	}
	if kind != constant.ChannelTypeGemini && kind != constant.ChannelTypeVertexAi {
		return nil
	}
	if err == nil && channelModel.Type == kind && service.CanPollTaskNow(context.Background(), task) {
		refreshRealtimeVideoTask(task, channelModel)
	}
	if isOpenAIVideoAPI {
		return nil
	}
	return realtimeVideoResponse(task, task.Data)
}

func refreshRealtimeVideoTask(task *model.Task, channelModel *model.Channel) {
	key, err := channelModel.TaskPollingKey(task)
	if err != nil {
		return
	}
	baseURL := constant.GetChannelBaseURL(channelModel.Type)
	if channelModel.GetBaseURL() != "" {
		baseURL = channelModel.GetBaseURL()
	}
	proxy := channelModel.GetSetting().Proxy
	adaptor := GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(channelModel.Type)))
	if adaptor == nil {
		return
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType:     channelModel.Type,
		ChannelId:       channelModel.Id,
		ChannelBaseUrl:  baseURL,
		ApiKey:          key,
		ChannelSetting:  channelModel.GetSetting(),
		HeadersOverride: channelModel.GetHeaderOverride(),
	}})

	resp, err := adaptor.FetchTask(baseURL, key, task, proxy)
	if err != nil || resp == nil {
		return
	}
	defer resp.Body.Close()
	// Client refreshes do not consume the scheduler's failure budget.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	const maxTaskRefreshResponseBytes = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTaskRefreshResponseBytes+1))
	if err != nil || int64(len(body)) > maxTaskRefreshResponseBytes {
		return
	}

	ti, err := adaptor.ParseTaskResult(task, resp, body)
	if err != nil || ti == nil {
		return
	}

	if err := service.ApplyVideoTaskResult(context.Background(), adaptor, task, ti, body); err != nil {
		logger.LogError(context.Background(), common.LogText("Failed to update video task %s: %s", task.TaskID, err.Error()))
	}
}

func realtimeVideoResponse(task *model.Task, body []byte) []byte {
	format := detectVideoFormat(body)
	url := task.PrivateData.ResultURL
	if task.Status == model.TaskStatusSuccess {
		url = task.GetResultURL()
		if url == "" {
			url = taskcommon.BuildProxyURL(task.TaskID)
		}
	} else if task.Status == model.TaskStatusFailure {
		url = ""
	}
	out := map[string]any{
		"error":    nil,
		"format":   format,
		"metadata": nil,
		"status":   mapTaskStatusToSimple(task.Status),
		"task_id":  task.TaskID,
		"url":      url,
	}
	respBody, _ := common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: out,
	})
	return respBody
}

// detectVideoFormat 从 Gemini/Vertex 原始响应中探测视频格式
func detectVideoFormat(rawBody []byte) string {
	var raw map[string]any
	if err := common.Unmarshal(rawBody, &raw); err != nil {
		return "mp4"
	}
	respObj, ok := raw["response"].(map[string]any)
	if !ok {
		return "mp4"
	}
	vids, ok := respObj["videos"].([]any)
	if !ok || len(vids) == 0 {
		return "mp4"
	}
	v0, ok := vids[0].(map[string]any)
	if !ok {
		return "mp4"
	}
	mt, ok := v0["mimeType"].(string)
	if !ok || mt == "" || strings.Contains(mt, "mp4") {
		return "mp4"
	}
	return mt
}

// mapTaskStatusToSimple 将内部 TaskStatus 映射为简化状态字符串
func mapTaskStatusToSimple(status model.TaskStatus) string {
	switch status {
	case model.TaskStatusSuccess:
		return "succeeded"
	case model.TaskStatusFailure:
		return "failed"
	case model.TaskStatusQueued, model.TaskStatusSubmitted:
		return "queued"
	default:
		return "processing"
	}
}

func TaskModel2Dto(task *model.Task) *dto.TaskDto {
	return &dto.TaskDto{
		ID:         task.ID,
		CreatedAt:  task.CreatedAt,
		UpdatedAt:  task.UpdatedAt,
		TaskID:     task.TaskID,
		Platform:   string(task.Platform),
		UserId:     task.UserId,
		Group:      task.Group,
		ChannelId:  task.ChannelId,
		Quota:      task.Quota,
		Action:     constant.NormalizeTaskAction(task.Action),
		Status:     string(task.Status),
		FailReason: task.PublicFailReason(),
		ResultURL:  task.GetResultURL(),
		SubmitTime: task.SubmitTime,
		StartTime:  task.StartTime,
		FinishTime: task.FinishTime,
		Progress:   task.Progress,
		Properties: task.Properties,
		Username:   task.Username,
		Data:       task.PublicData(),
	}
}
