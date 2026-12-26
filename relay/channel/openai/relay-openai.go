package openai

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openrouter"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/tokenkit"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func sendStreamData(c *gin.Context, info *relaycommon.RelayInfo, data string, forceFormat bool, thinkToContent bool) error {
	if data == "" {
		return nil
	}

	if !forceFormat && !thinkToContent {
		return helper.StringData(c, data)
	}

	var lastStreamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &lastStreamResponse); err != nil {
		return err
	}

	if !thinkToContent {
		return helper.ObjectData(c, lastStreamResponse)
	}

	hasThinkingContent := false
	hasContent := false
	var thinkingContent strings.Builder
	for _, choice := range lastStreamResponse.Choices {
		if len(choice.Delta.GetReasoningContent()) > 0 {
			hasThinkingContent = true
			thinkingContent.WriteString(choice.Delta.GetReasoningContent())
		}
		if len(choice.Delta.GetContentString()) > 0 {
			hasContent = true
		}
	}

	// Handle think to content conversion
	if info.ThinkingContentInfo.IsFirstThinkingContent {
		if hasThinkingContent {
			response := lastStreamResponse.Copy()
			for i := range response.Choices {
				// send `think` tag with thinking content
				response.Choices[i].Delta.SetContentString("<think>\n" + thinkingContent.String())
				response.Choices[i].Delta.ReasoningContent = nil
				response.Choices[i].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.IsFirstThinkingContent = false
			info.ThinkingContentInfo.HasSentThinkingContent = true
			return helper.ObjectData(c, response)
		}
	}

	if lastStreamResponse.Choices == nil || len(lastStreamResponse.Choices) == 0 {
		return helper.ObjectData(c, lastStreamResponse)
	}

	// Process each choice
	for i, choice := range lastStreamResponse.Choices {
		// Handle transition from thinking to content
		// only send `</think>` tag when previous thinking content has been sent
		if hasContent && !info.ThinkingContentInfo.SendLastThinkingContent && info.ThinkingContentInfo.HasSentThinkingContent {
			response := lastStreamResponse.Copy()
			for j := range response.Choices {
				response.Choices[j].Delta.SetContentString("\n</think>\n")
				response.Choices[j].Delta.ReasoningContent = nil
				response.Choices[j].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.SendLastThinkingContent = true
			helper.ObjectData(c, response)
		}

		// Convert reasoning content to regular content if any
		if len(choice.Delta.GetReasoningContent()) > 0 {
			lastStreamResponse.Choices[i].Delta.SetContentString(choice.Delta.GetReasoningContent())
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		} else if !hasThinkingContent && !hasContent {
			// flush thinking content
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		}
	}

	return helper.ObjectData(c, lastStreamResponse)
}

func inspectOpenAIStreamFrame(info *relaycommon.RelayInfo, data string) (bool, *types.NewAPIError) {
	if data == "" {
		return false, nil
	}
	if info != nil && info.RelayMode == relayconstant.RelayModeCompletions {
		choices := ojson.Get(data, "choices")
		if choices.IsArray() {
			for _, ch := range choices.Array() {
				if ch.Get("text").Str != "" {
					return true, nil
				}
			}
		}
	} else {
		choices := ojson.Get(data, "choices")
		if choices.IsArray() && len(choices.Array()) > 0 {
			for _, ch := range choices.Array() {
				delta := ch.Get("delta")
				if delta.Get("content").Str != "" ||
					delta.Get("reasoning_content").Str != "" ||
					delta.Get("reasoning").Str != "" ||
					delta.Get("refusal").Str != "" {
					return true, nil
				}
				if tcs := delta.Get("tool_calls"); tcs.IsArray() && len(tcs.Array()) > 0 {
					return true, nil
				}
				if fc := delta.Get("function_call"); fc.Exists() && fc.Type != ojson.Null {
					return true, nil
				}
				if aud := delta.Get("audio"); aud.Exists() && aud.Type != ojson.Null {
					return true, nil
				}
			}
			return false, nil
		}
	}

	if errNode := ojson.Get(data, "error"); errNode.Exists() && errNode.Type != ojson.Null {
		var errResp dto.OpenAITextResponse
		if err := common.UnmarshalJsonStr(data, &errResp); err == nil {
			if oaiErr := errResp.GetOpenAIError(); oaiErr != nil && (oaiErr.Message != "" || oaiErr.Type != "") {
				return false, types.WithOpenAIError(*oaiErr, http.StatusBadGateway)
			}
		}
		return false, types.NewOpenAIError(fmt.Errorf("upstream stream error"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	return false, nil
}

func OaiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	model := info.UpstreamModelName
	var responseId string
	var createAt int64 = 0
	var systemFingerprint string
	var containStreamUsage bool
	var responseTextBuilder strings.Builder
	var toolCount int
	var usage = &dto.Usage{}
	var lastStreamData string
	var secondLastStreamData string // 保留倒数第二个stream data；部分兼容网关把完整usage放在倒数第二个事件
	var hasDeliveredOutput bool
	var undeliveredStreamErr *types.NewAPIError
	seenStreamToolCalls := make(map[string]struct{})
	var streamFunctionCallNames []string
	var convertedText strings.Builder

	commitWritten := func(data string) {
		if data == "" {
			return
		}
		delivered, _ := inspectOpenAIStreamFrame(info, data)
		if delivered || hasOpenAIStreamOutput(data) {
			hasDeliveredOutput = true
		}
		frame := observeStreamChoices(info, data, seenStreamToolCalls, &streamFunctionCallNames)
		// 转 Claude 和 Gemini 时，客户端的 RelayMode 不会走 Chat 的文本估算。
		// 复用已解码的上游帧，避免改变给客户端补发的 usage。
		if frame != nil && (info.RelayFormat == types.RelayFormatClaude || info.RelayFormat == types.RelayFormatGemini) {
			for _, choice := range frame.Choices {
				convertedText.WriteString(ojson.ParseBytes(choice.Delta.Content).Str)
				convertedText.WriteString(cmp.Or(ojson.ParseBytes(choice.Delta.ReasoningContent).Str, ojson.ParseBytes(choice.Delta.Reasoning).Str))
			}
		}
		if err := processTokenData(info, data, &responseTextBuilder, &toolCount); err != nil {
			logger.LogError(c, common.LogText("error processing stream token data: %s", err.Error()))
		}
	}
	// writePending sends the buffered frame. Its text is billable only after
	// that write succeeds, so a flush failure cannot charge an unseen delta.
	writePending := func(sr *helper.StreamResult) bool {
		if lastStreamData == "" {
			return true
		}
		pending := lastStreamData
		if err := HandleStreamFormat(c, info, pending, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
			common.SysLog(common.LogText("error handling stream format: %s", err.Error()))
			lastStreamData = ""
			if !hasDeliveredOutput {
				undeliveredStreamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
			}
			if sr != nil {
				sr.Error(err)
				sr.Stop(err)
			}
			return false
		}
		commitWritten(pending)
		return true
	}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if len(data) > 0 {
			_, sseErr := inspectOpenAIStreamFrame(info, data)
			if sseErr != nil {
				if lastStreamData != "" {
					_ = writePending(nil)
				}
				lastStreamData = ""
				if info.RelayFormat == types.RelayFormatOpenAI {
					if writeErr := helper.StringData(c, data); writeErr != nil && !hasDeliveredOutput {
						undeliveredStreamErr = sseErr
					}
				} else if !hasDeliveredOutput {
					undeliveredStreamErr = sseErr
				} else {
					helper.WriteStreamProtocolError(c, info.RelayFormat, sseErr)
				}
				info.StreamStatus.MarkResponseFailed()
				info.StreamStatus.MarkFailed(string(sseErr.GetErrorCode()), sseErr.ToOpenAIError().Type, sseErr.StatusCode)
				sr.Stop(sseErr)
				return
			}
		}
		if !writePending(sr) {
			return
		}
		if len(data) > 0 {
			if lastStreamData != "" {
				secondLastStreamData = lastStreamData
			}
			lastStreamData = data
		}
	}, helper.WithFirstResponsePredicate(hasOpenAIStreamOutput))

	info.StreamStatus.RequireTerminal()
	markFailed := func() {
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}

	// 处理最后的响应。先解析是否要发出最后一帧，写出成功后再把这帧算进用量。
	shouldSendLastResp := true
	lastFrameHasFinish := false
	lastFrameCommitted := false
	savedUsage := usage
	savedContainStreamUsage := containStreamUsage
	isDeferredFinalFormat := info.RelayFormat == types.RelayFormatClaude || info.RelayFormat == types.RelayFormatGemini
	if lastStreamData != "" {
		if err := handleLastResponse(lastStreamData, &responseId, &createAt, &systemFingerprint, &model, &usage,
			&containStreamUsage, info, &shouldSendLastResp, &lastFrameHasFinish); err != nil {
			logger.LogError(c, common.LogText("error handling last response: %s, lastStreamData: [%s]", err.Error(), lastStreamData))
		}
	}
	lastFrameCutOff := info.StreamStatus.CutOff() && !(isDeferredFinalFormat && lastFrameHasFinish &&
		(info.StreamStatus.EndReason == relaycommon.StreamEndReasonEOF || info.StreamStatus.EndReason == relaycommon.StreamEndReasonNone))
	lastDelivered, _ := inspectOpenAIStreamFrame(info, lastStreamData)
	lastDelivered = lastDelivered || hasOpenAIStreamOutput(lastStreamData)
	if lastFrameCutOff && !hasDeliveredOutput && !lastDelivered {
		markFailed()
		return nil, helper.UpstreamStreamCutOffError()
	}
	if !hasDeliveredOutput && !lastDelivered && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		markFailed()
		return nil, types.NewOpenAIError(fmt.Errorf("client disconnected before the response was written"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	if info.RelayFormat == types.RelayFormatOpenAI && shouldSendLastResp && lastStreamData != "" {
		frameToSend := lastStreamData
		if !info.ShouldIncludeUsage && containStreamUsage {
			if stripped, err := ojson.Delete(lastStreamData, "usage"); err == nil {
				frameToSend = stripped
			}
		}
		if err := sendStreamData(c, info, frameToSend, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
			usage = savedUsage
			containStreamUsage = savedContainStreamUsage
			if !hasDeliveredOutput {
				markFailed()
				if (info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone) ||
					(c != nil && c.Request != nil && c.Request.Context().Err() != nil) {
					return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				}
				return nil, helper.UpstreamStreamCutOffError()
			}
		} else {
			commitWritten(lastStreamData)
			lastFrameCommitted = true
		}
	} else if info.RelayFormat == types.RelayFormatOpenAI && !shouldSendLastResp && containStreamUsage && lastStreamData != "" &&
		!lastFrameCutOff && !info.StreamStatus.ResponseFailed() && info.StreamStatus.EndReason != relaycommon.StreamEndReasonClientGone {
		// A pure usage-only final frame omitted because include_usage is false
		// still carries upstream usage metadata for settlement on clean end.
		observeStreamChoices(info, lastStreamData, seenStreamToolCalls, &streamFunctionCallNames)
	}
	if lastFrameCutOff && !hasDeliveredOutput {
		markFailed()
		return nil, helper.UpstreamStreamCutOffError()
	}
	if !hasDeliveredOutput && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		markFailed()
		return nil, types.NewOpenAIError(fmt.Errorf("client disconnected before the response was written"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}

	// 部分兼容网关把完整的累计usage附在倒数第二个事件上，随后发送一个空的最后事件。
	// 仅当最后一个事件没有有效usage时，回退到倒数第二个事件的完整快照。
	usageFrame := lastStreamData
	usedSecondLastUsage := false
	if !containStreamUsage && secondLastStreamData != "" {
		var streamResp struct {
			Usage *dto.Usage `json:"usage"`
		}
		err := common.Unmarshal([]byte(secondLastStreamData), &streamResp)
		if err == nil && streamResp.Usage != nil &&
			streamResp.Usage.PromptTokens > 0 &&
			(streamResp.Usage.CompletionTokens > 0 || streamResp.Usage.TotalTokens > 0) {
			usage = dto.MergeUsageNonZero(usage, streamResp.Usage)
			containStreamUsage = true
			usedSecondLastUsage = true
			usageFrame = secondLastStreamData

			if common.DebugEnabled {
				logger.LogDebug(c, "usage extracted from second last SSE: PromptTokens=%d, CompletionTokens=%d, TotalTokens=%d, InputTokens=%d, OutputTokens=%d",
					usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
					usage.InputTokens, usage.OutputTokens)
			}
		}
	}

	if responseTextBuilder.Len() > 0 || toolCount > 0 || len(streamFunctionCallNames) > 0 {
		hasDeliveredOutput = true
	}
	if isDeferredFinalFormat && lastStreamData == "" && !hasDeliveredOutput {
		markFailed()
		if undeliveredStreamErr != nil {
			return nil, undeliveredStreamErr
		}
		if !helper.ResponseBodyStarted(c) {
			return nil, helper.UpstreamStreamCutOffError()
		}
		helper.WriteStreamProtocolError(c, info.RelayFormat, helper.UpstreamStreamCutOffError())
		return &dto.Usage{}, nil
	}
	// [DONE] with no data frames is still a clean end for OpenAI format.
	// Requiring a received body here turned that end into a failure and refunded the prompt hold.
	hasTerminalCompletion := info.StreamStatus.EndReason == relaycommon.StreamEndReasonDone ||
		info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) ||
		(isDeferredFinalFormat && lastFrameHasFinish)
	streamFailedOrAborted := info.StreamStatus.ResponseFailed() ||
		info.StreamStatus.HasErrors() ||
		!info.StreamStatus.IsNormalEnd() ||
		!hasTerminalCompletion

	if !hasDeliveredOutput && streamFailedOrAborted {
		markFailed()
		if undeliveredStreamErr != nil {
			return nil, undeliveredStreamErr
		}
		return &dto.Usage{}, nil
	}

	usageFrameBytes := func() []byte {
		if !containStreamUsage && !lastFrameCommitted {
			return nil
		}
		return common.StringToByteSlice(usageFrame)
	}

	if isDeferredFinalFormat {
		if lastFrameCutOff {
			if !usedSecondLastUsage {
				usage = savedUsage
				containStreamUsage = savedContainStreamUsage
			}
			if !containStreamUsage {
				usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
				usage.CompletionTokens += toolCount * 7
			}
			applyUsagePostProcessing(info, usage, usageFrameBytes())
			for _, name := range streamFunctionCallNames {
				info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
			}
			markFailed()
			helper.WriteStreamProtocolError(c, info.RelayFormat, helper.UpstreamStreamCutOffError())
			return usage, nil
		}
		if info.StreamStatus.ResponseFailed() || info.StreamStatus.HasErrors() || !info.StreamStatus.IsNormalEnd() {
			if !usedSecondLastUsage {
				usage = savedUsage
				containStreamUsage = savedContainStreamUsage
			}
			if !containStreamUsage {
				usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
				usage.CompletionTokens += toolCount * 7
			}
			applyUsagePostProcessing(info, usage, usageFrameBytes())
			for _, name := range streamFunctionCallNames {
				info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
			}
			markFailed()
			return usage, nil
		}

		// Preview usage for the final frame without committing it before write succeeds.
		var finalUsage dto.Usage
		if containStreamUsage && usage != nil {
			finalUsage = *usage
		} else {
			var previewText strings.Builder
			previewText.WriteString(responseTextBuilder.String())
			previewToolCount := toolCount
			switch info.RelayMode {
			case relayconstant.RelayModeChatCompletions:
				var streamResponse dto.ChatCompletionsStreamResponse
				if err := common.UnmarshalJsonStr(lastStreamData, &streamResponse); err == nil {
					_ = ProcessStreamResponse(streamResponse, &previewText, &previewToolCount)
				}
			case relayconstant.RelayModeCompletions:
				var streamResponse dto.CompletionsStreamResponse
				if err := common.UnmarshalJsonStr(lastStreamData, &streamResponse); err == nil {
					processCompletionsStreamResponse(streamResponse, &previewText)
				}
			}
			estimated := service.ResponseText2Usage(c, previewText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
			estimated.CompletionTokens += previewToolCount * 7
			finalUsage = *estimated
		}
		applyUsagePostProcessing(info, &finalUsage, usageFrameBytes())

		hadPriorWrite := helper.ResponseBodyStarted(c)
		if anyFinalWritten, err := handleFinalResponse(c, info, lastStreamData, responseId, createAt, model, systemFingerprint, &finalUsage, containStreamUsage); err != nil {
			logger.LogError(c, common.LogText("failed to handle final response: %s", err.Error()))
			clientGone := info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone ||
				(c != nil && c.Request != nil && c.Request.Context().Err() != nil)
			if clientGone {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			}
			markFailed()
			if !usedSecondLastUsage {
				usage = savedUsage
				containStreamUsage = savedContainStreamUsage
			}
			if !hasDeliveredOutput {
				if !hadPriorWrite && !anyFinalWritten {
					if clientGone {
						return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
					}
					return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
				}
				if !clientGone {
					helper.WriteStreamProtocolError(c, info.RelayFormat, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway))
				}
				return &dto.Usage{}, nil
			}
			if !containStreamUsage {
				usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
				usage.CompletionTokens += toolCount * 7
			}
			applyUsagePostProcessing(info, usage, usageFrameBytes())
			for _, name := range streamFunctionCallNames {
				info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
			}
			if !clientGone {
				helper.WriteStreamProtocolError(c, info.RelayFormat, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway))
			}
			return usage, nil
		}

		commitWritten(lastStreamData)
		lastFrameCommitted = true
		if !containStreamUsage {
			usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
			usage.CompletionTokens += toolCount * 7
		} else if convertedText.Len() > 0 {
			service.EstimateForwardedOutput(info, info.Generation.Usage, convertedText.String)
		}
		applyUsagePostProcessing(info, usage, usageFrameBytes())
		for _, name := range streamFunctionCallNames {
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
		}
		if c != nil && info.StreamStatus != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		return usage, nil
	}

	if !containStreamUsage {
		usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += toolCount * 7
	} else {
		service.EstimateForwardedOutput(info, info.Generation.Usage, responseTextBuilder.String)
	}

	applyUsagePostProcessing(info, usage, usageFrameBytes())

	for _, name := range streamFunctionCallNames {
		info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
	}

	if info.StreamStatus.CutOff() {
		markFailed()
		helper.WriteStreamProtocolError(c, info.RelayFormat, helper.UpstreamStreamCutOffError())
		return usage, nil
	}

	if info.StreamStatus.ResponseFailed() || info.StreamStatus.HasErrors() || !info.StreamStatus.IsNormalEnd() {
		markFailed()
		return usage, nil
	}

	HandleFinalResponse(c, info, lastStreamData, responseId, createAt, model, systemFingerprint, usage, containStreamUsage)

	return usage, nil
}

func observeChatFinishReason(info *relaycommon.RelayInfo, reason *string) {
	if reason == nil || *reason == "" {
		return
	}
	if *reason == "error" {
		info.StreamStatus.MarkFailed("", "", 0)
		return
	}
	if *reason == constant.FinishReasonContentFilter {
		info.PerformanceBusinessRejection = true
	}
	info.StreamStatus.MarkCompleted()
}

// ObserveChatStreamOutcome reads the original Chat frame before a provider
// rewrites it. Adaptors with their own token accounting can ignore the frame.
func ObserveChatStreamOutcome(info *relaycommon.RelayInfo, data string) *chatStreamFrame {
	var frame chatStreamFrame
	if err := common.UnmarshalJsonStr(data, &frame); err != nil {
		return nil
	}
	for _, choice := range frame.Choices {
		info.Generation.HasOutput = info.Generation.HasOutput || hasNonEmptyJSONValue(choice.Text) || choice.Delta.hasOutput()
		observeChatFinishReason(info, choice.FinishReason)
	}
	if upstream := dto.GetOpenAIError(frame.Error); upstream != nil && upstream.Message != "" {
		info.StreamStatus.MarkFailed("", upstream.Type, 0)
	}
	info.Generation.HasOutput = info.Generation.HasOutput || service.UsageHasOutputTokens(frame.Usage)
	return &frame
}

// observeStreamChoices keeps even partial usage frames. The final chunk may
// contain only a finish reason, or omit counts reported earlier.
func observeStreamChoices(info *relaycommon.RelayInfo, data string, seen map[string]struct{}, names *[]string) *chatStreamFrame {
	streamResponse := ObserveChatStreamOutcome(info, data)
	if streamResponse == nil {
		return nil
	}
	if u := streamResponse.Usage; u != nil {
		service.ObserveChatUsage(info, u, ojson.Get(data, "usage"))
	}
	for _, choice := range streamResponse.Choices {
		var calls []dto.ToolCallResponse
		if len(choice.Delta.ToolCalls) == 0 || common.Unmarshal(choice.Delta.ToolCalls, &calls) != nil {
			continue
		}
		for i, tc := range calls {
			name := strings.TrimSpace(tc.Function.Name)
			if name == "" {
				continue
			}
			toolIdx := i
			if tc.Index != nil {
				toolIdx = *tc.Index
			}
			fallbackKey := fmt.Sprintf("index\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			activeKey := fmt.Sprintf("active\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			callID := strings.TrimSpace(tc.ID)
			if callID != "" {
				idKey := fmt.Sprintf("id\x00%d\x00%s", choice.Index, callID)
				if _, ok := seen[idKey]; ok {
					continue
				}
				seen[idKey] = struct{}{}
				seen[activeKey] = struct{}{}
				if _, delayedID := seen[fallbackKey]; delayedID {
					delete(seen, fallbackKey)
					continue
				}
			} else {
				if _, ok := seen[fallbackKey]; ok {
					continue
				}
				if _, ok := seen[activeKey]; ok {
					continue
				}
				seen[fallbackKey] = struct{}{}
				seen[activeKey] = struct{}{}
			}
			*names = append(*names, name)
		}
	}
	return streamResponse
}

func decodeChatResponse(c *gin.Context, info *relaycommon.RelayInfo, status int, responseBody []byte, response *dto.OpenAITextResponse) *types.NewAPIError {
	err := common.Unmarshal(responseBody, response)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if oaiError := response.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return types.WithOpenAIError(*oaiError, status)
	}

	info.ObserveResponseModel(response.Model)
	// Preserve usage before prompt estimation or protocol conversion can replace it.
	service.ObserveChatUsage(info, &response.Usage, ojson.GetBytes(responseBody, "usage"))
	service.EstimateForwardedOutput(info, info.Generation.Usage, func() string {
		var text strings.Builder
		for i := range response.Choices {
			message := &response.Choices[i].Message
			text.WriteString(message.StringContent())
			text.WriteString(message.GetReasoningContent())
		}
		return text.String()
	})
	ObserveChatOutcome(c, info, responseBody, response.Choices, &response.Usage)
	for _, choice := range response.Choices {
		for _, tc := range choice.Message.ParseToolCalls() {
			info.CountBillableToolCallOnce(dto.BuildInCallFunctionCall, tc.Function.Name, tc.ID)
		}
	}
	info.ApplyVendorToolUsage(responseBody)
	return nil
}

// ObserveChatOutcome records output and completion before provider-specific
// usage normalization. It never writes a response or decides whether to retry.
func ObserveChatOutcome(c *gin.Context, info *relaycommon.RelayInfo, responseBody []byte, choices []dto.OpenAITextResponseChoice, usage *dto.Usage) {
	info.Generation.JSONUnfinished = true
	info.Generation.HasOutput = service.UsageHasOutputTokens(usage)
	for _, choice := range choices {
		if text, _ := choice.Message.Content.(string); text != "" || choice.Message.GetReasoningContent() != "" {
			info.Generation.HasOutput = true
		}
		if choice.FinishReason != "" && choice.FinishReason != "error" {
			info.Generation.JSONUnfinished = false
		}
		if choice.FinishReason == constant.FinishReasonContentFilter {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
		}
	}
	if !info.Generation.HasOutput && len(choices) > 0 {
		info.Generation.HasOutput = chatHasOutput(responseBody)
	}
}

func OpenaiHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	var simpleResponse dto.OpenAITextResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body: %s", responseBody)
	// Unmarshal to simpleResponse
	if info.ChannelType == constant.ChannelTypeOpenRouter && info.ChannelOtherSettings.IsOpenRouterEnterprise() {
		// 尝试解析为 openrouter enterprise
		var enterpriseResponse openrouter.OpenRouterEnterpriseResponse
		err = common.Unmarshal(responseBody, &enterpriseResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if enterpriseResponse.Success {
			responseBody = enterpriseResponse.Data
		} else {
			logger.LogError(c, common.LogText("openrouter enterprise response success=false, data: %s", enterpriseResponse.Data))
			return nil, types.NewOpenAIError(fmt.Errorf("openrouter response success=false"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	if apiErr := decodeChatResponse(c, info, resp.StatusCode, responseBody, &simpleResponse); apiErr != nil {
		return nil, apiErr
	}

	forceFormat := false
	if info.ChannelSetting.ForceFormat {
		forceFormat = true
	}

	usageModified := false
	if simpleResponse.Usage.PromptTokens == 0 {
		completionTokens := simpleResponse.Usage.CompletionTokens
		if completionTokens == 0 {
			for _, choice := range simpleResponse.Choices {
				ctkm := tokenkit.Count(info.UpstreamModelName, choice.Message.StringContent()+choice.Message.GetReasoningContent())
				completionTokens += ctkm
			}
		}
		fallbackUsage := &dto.Usage{
			PromptTokens:     info.GetEstimatePromptTokens(),
			CompletionTokens: completionTokens,
			TotalTokens:      info.GetEstimatePromptTokens() + completionTokens,
		}
		simpleResponse.Usage = *fallbackUsage
		usageModified = true
	}

	applyUsagePostProcessing(info, &simpleResponse.Usage, responseBody)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if usageModified {
			usageJSON, err := common.Marshal(simpleResponse.Usage)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
			responseBody, err = ojson.SetRawBytes(responseBody, "usage", usageJSON)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		if forceFormat {
			responseBody, err = common.Marshal(simpleResponse)
			if err != nil {
				return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		} else {
			break
		}
	case types.RelayFormatClaude:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatClaude, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatGemini, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		geminiRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = geminiRespStr
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &simpleResponse.Usage, nil
}
