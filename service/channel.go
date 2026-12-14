package service

import (
	"crypto/subtle"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

func formatNotifyType(channelId int, status int) string {
	return fmt.Sprintf("%s_%d_%d", dto.NotifyTypeChannelUpdate, channelId, status)
}

func shouldCloseActiveWebSocketsAfterDisable(channelId int) (bool, *model.Channel) {
	channel, err := model.GetChannelById(channelId, true)
	if err != nil {
		common.SysLog(common.LogText("failed to check channel status before closing active websockets: channel_id=%d, error=%v", channelId, err))
		return true, nil
	}
	return channel.Status != common.ChannelStatusEnabled, channel
}

func afterChannelAutoDisabled(channelId int, channelName, usingKey, reason string) *model.Channel {
	closeWebSockets, channel := shouldCloseActiveWebSocketsAfterDisable(channelId)
	if closeWebSockets {
		CloseActiveWebSocketsForChannel(channelId, ChannelDisabledCloseReason)
	}
	params := map[string]any{"Name": channelName, "Id": channelId, "Reason": reason}
	NotifyChannelWatchers(formatNotifyType(channelId, common.ChannelStatusAutoDisabled), func(lang string) (string, string) {
		return i18n.Translate(lang, i18n.MsgChannelNotifyDisabledSubject, params), i18n.Translate(lang, i18n.MsgChannelNotifyDisabledContent, params)
	})
	if common.IsMasterNode && channel != nil {
		scheduledPlugins.disabled(channel, usingKey, time.Now())
	}
	return channel
}

// disable & notify
func DisableChannel(channelError types.ChannelError, reason string) {
	disableChannel(channelError, reason, isAccountLevelDisableReason(reason))
}

func disableChannel(channelError types.ChannelError, reason string, accountLevel bool) {
	common.SysLog(common.LogText("channel %q (#%d) failed, disabling it, reason: %s", channelError.ChannelName, channelError.ChannelId, common.LocalLogPreview(reason)))

	// 检查是否启用自动禁用功能
	if !channelError.AutoBan {
		common.SysLog(common.LogText("channel %q (#%d) has automatic disabling turned off, skipping", channelError.ChannelName, channelError.ChannelId))
		return
	}

	success := model.UpdateChannelStatus(channelError.ChannelId, channelError.UsingKey, common.ChannelStatusAutoDisabled, reason)
	if success {
		channel := afterChannelAutoDisabled(channelError.ChannelId, channelError.ChannelName, channelError.UsingKey, reason)
		if accountLevel && channel != nil && (channel.Status != common.ChannelStatusEnabled || (channel.ChannelInfo.IsMultiKey && strings.TrimSpace(channelError.UsingKey) != "")) {
			disableLinkedSplitTierChannels(channel, channelError.UsingKey, reason)
		}
	}
}

var explicitAccountStatusCodeRe = regexp.MustCompile(`\b(?:status[_\s-]*code\s*[:=]\s*|status\s+code\s+|http(?:/[0-9.]+)?\s+)(?:401|402)\b`)

func isAccountLevelDisableReason(reason string) bool {
	lower := strings.ToLower(strings.TrimSpace(reason))
	if lower == "" {
		return false
	}
	if explicitAccountStatusCodeRe.MatchString(lower) {
		return true
	}
	accountKeywords := []string{
		"insufficient_balance",
		"insufficient balance",
		"insufficient_quota",
		"insufficient quota",
		"exceeded your current quota",
		"out of credit",
		"credit balance",
		"payment required",
		"arrears",
		"overdue",
		"account_deactivated",
		"account disabled",
		"invalid_api_key",
		"invalid api key",
		"authentication_error",
		"authentication failed",
		"余额不足",
		"欠费",
		"余额已用尽",
	}
	for _, kw := range accountKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func disableLinkedSplitTierChannels(source *model.Channel, usingKey string, reason string) {
	if source == nil {
		return
	}
	tag := strings.TrimSpace(source.GetTag())
	if tag == "" {
		return
	}
	failedKey := strings.TrimSpace(usingKey)
	if failedKey == "" && !source.ChannelInfo.IsMultiKey {
		failedKey = strings.TrimSpace(source.Key)
	}
	if failedKey == "" {
		return
	}
	siblings, err := model.GetChannelsByTag(tag, false, true)
	if err != nil {
		common.SysError(common.LogText("failed to list linked split-tier channels for tag %q triggered by channel #%d: %v", tag, source.Id, err))
		return
	}
	siblingReason := fmt.Sprintf("linked tag %s disabled by channel #%d: %s", tag, source.Id, reason)
	for _, sibling := range siblings {
		if sibling == nil || sibling.Id == source.Id || sibling.Status != common.ChannelStatusEnabled {
			continue
		}
		if sibling.AutoBan != nil && !sibling.GetAutoBan() {
			continue
		}
		matched := false
		siblingUsingKey := ""
		if !sibling.ChannelInfo.IsMultiKey {
			matched = subtle.ConstantTimeCompare([]byte(strings.TrimSpace(sibling.Key)), []byte(failedKey)) == 1
		} else {
			for _, k := range sibling.GetKeys() {
				if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(k)), []byte(failedKey)) == 1 {
					matched = true
					siblingUsingKey = k
					break
				}
			}
		}
		if !matched {
			continue
		}
		if model.UpdateChannelStatus(sibling.Id, siblingUsingKey, common.ChannelStatusAutoDisabled, siblingReason) {
			afterChannelAutoDisabled(sibling.Id, sibling.Name, siblingUsingKey, siblingReason)
			common.SysLog(common.LogText("cascade disabled linked split-tier channel %q (#%d) under tag %q triggered by channel #%d, reason: %s", sibling.Name, sibling.Id, tag, source.Id, common.LocalLogPreview(reason)))
		}
	}
}

func EnableChannel(channelId int, usingKey string, channelName string) {
	success := model.UpdateChannelStatus(channelId, usingKey, common.ChannelStatusEnabled, "")
	if success {
		params := map[string]any{"Name": channelName, "Id": channelId}
		NotifyChannelWatchers(formatNotifyType(channelId, common.ChannelStatusEnabled), func(lang string) (string, string) {
			return i18n.Translate(lang, i18n.MsgChannelNotifyEnabledSubject, params), i18n.Translate(lang, i18n.MsgChannelNotifyEnabledContent, params)
		})
	}
}

func ShouldDisableChannel(err *types.NewAPIError) bool {
	if !common.AutomaticDisableChannelEnabled {
		return false
	}
	if err == nil {
		return false
	}
	// Channel key and config errors fail for every request, so they disable.
	// Errors new-api raised itself never do: the request may not have reached
	// the upstream, and their message can carry client input that would
	// otherwise match a disable keyword.
	switch RelayErrorSource(err) {
	case "channel":
		return true
	case "local":
		return false
	}
	if types.IsSkipRetryError(err) {
		return false
	}
	if operation_setting.ShouldDisableByStatusCode(err.StatusCode) {
		return true
	}

	lowerMessage := strings.ToLower(err.Error())
	search, _ := AcSearch(lowerMessage, operation_setting.AutomaticDisableKeywords, true)
	return search
}

func ShouldEnableChannel(newAPIError *types.NewAPIError, status int) bool {
	if !common.AutomaticEnableChannelEnabled {
		return false
	}
	if newAPIError != nil {
		return false
	}
	if status != common.ChannelStatusAutoDisabled {
		return false
	}
	return true
}
