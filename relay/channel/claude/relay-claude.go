package claude

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

func stopReasonClaude2OpenAI(reason string) string {
	return relayconvert.StopReasonClaudeToOpenAI(reason)
}

func maybeMarkClaudeRefusal(c *gin.Context, info *relaycommon.RelayInfo, stopReason string) {
	if c == nil {
		return
	}
	if strings.EqualFold(stopReason, "refusal") {
		info.PerformanceBusinessRejection = true
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "claude_stop_reason=refusal")
	}
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	return relayconvert.StreamResponseClaude2OpenAI(claudeResponse)
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseClaude2OpenAI(claudeResponse)
}

type ClaudeResponseInfo = relayconvert.ClaudeResponseInfo

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	openAIUsage := relayconvert.UsageFromClaudeUsage(usage)
	if openAIUsage == nil {
		return 0
	}
	return openAIUsage.PromptTokens - usage.PromptTokens - usage.PromptTokensDetails.CachedTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	mapped := relayconvert.UsageFromClaudeUsage(usage)
	if mapped == nil {
		return dto.Usage{}
	}
	return *mapped
}

func buildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	return relayconvert.BuildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
}

func shouldSkipClaudeMessageDeltaUsagePatch(info *relaycommon.RelayInfo) bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	if info == nil {
		return false
	}
	return info.ChannelSetting.PassThroughBodyEnabled
}

func patchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	return relayconvert.PatchClaudeMessageDeltaUsageData(data, usage)
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	return relayconvert.FormatClaudeResponseInfo(claudeResponse, oaiResponse, claudeInfo)
}

func claudeResponseDeliversOutput(claudeResponse *dto.ClaudeResponse) bool {
	if claudeResponse == nil {
		return false
	}
	switch claudeResponse.Type {
	case "content_block_start":
		block := claudeResponse.ContentBlock
		if block == nil {
			return false
		}
		switch block.Type {
		case "text":
			return block.Text != nil && *block.Text != ""
		case "thinking":
			return (block.Thinking != nil && *block.Thinking != "") || block.Signature != ""
		case "redacted_thinking":
			return block.Data != ""
		case "tool_use", "server_tool_use", "mcp_tool_use":
			return true
		default:
			if strings.HasSuffix(block.Type, "_tool_result") {
				return true
			}
			return block.Text != nil && *block.Text != ""
		}
	case "content_block_delta":
		delta := claudeResponse.Delta
		if delta == nil {
			return false
		}
		return (delta.Text != nil && *delta.Text != "") ||
			(delta.Thinking != nil && *delta.Thinking != "") ||
			(delta.PartialJson != nil && *delta.PartialJson != "") ||
			delta.Signature != "" ||
			delta.Type == "signature_delta" ||
			len(delta.Citation) > 0
	default:
		return false
	}
}

func observeClaudeDeliveredOutput(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) bool {
	if !claudeResponseDeliversOutput(claudeResponse) {
		return false
	}
	if claudeInfo != nil && claudeResponse.Type == "content_block_start" && claudeResponse.ContentBlock != nil {
		block := claudeResponse.ContentBlock
		if block.Text != nil && *block.Text != "" {
			claudeInfo.ResponseText.WriteString(*block.Text)
		}
		if block.Thinking != nil && *block.Thinking != "" {
			claudeInfo.ResponseText.WriteString(*block.Thinking)
		}
	}
	return true
}

func openAIStreamChunkDeliversOutput(response *dto.ChatCompletionsStreamResponse) bool {
	if response == nil {
		return false
	}
	for i := range response.Choices {
		delta := &response.Choices[i].Delta
		if delta.GetContentString() != "" ||
			delta.GetReasoningContent() != "" ||
			len(delta.ToolCalls) > 0 ||
			len(delta.Annotations) > 0 {
			return true
		}
	}
	return false
}

func HandleStreamResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, data string) *types.NewAPIError {
	_, err := HandleStreamResponseChunk(c, info, claudeInfo, data)
	return err
}

func HandleStreamResponseChunk(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, data string) (bool, *types.NewAPIError) {
	var claudeResponse dto.ClaudeResponse
	err := common.UnmarshalJsonStr(data, &claudeResponse)
	if err != nil {
		common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
		return false, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return false, types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	if claudeResponse.Type == "message_start" && claudeResponse.Message != nil {
		info.ObserveResponseModel(claudeResponse.Message.Model)
	}
	if claudeResponse.StopReason != "" {
		maybeMarkClaudeRefusal(c, info, claudeResponse.StopReason)
	}
	if claudeResponse.Delta != nil && claudeResponse.Delta.StopReason != nil {
		maybeMarkClaudeRefusal(c, info, *claudeResponse.Delta.StopReason)
	}
	if info.RelayFormat == types.RelayFormatClaude {
		if claudeResponse.Type == "message_delta" {
			// 确保 message_delta 的 usage 包含完整的 input_tokens 和 cache 相关字段
			// 解决 AWS Bedrock 等上游返回的 message_delta 缺少这些字段的问题
			if !shouldSkipClaudeMessageDeltaUsagePatch(info) {
				data = patchClaudeMessageDeltaUsageData(data, buildMessageDeltaPatchUsage(&claudeResponse, claudeInfo))
			}
		}
		if err := helper.ClaudeChunkData(c, claudeResponse, data); err != nil {
			return false, claudeStreamWriteError(c, info, err)
		}
		if claudeResponse.Type == "message_stop" {
			info.StreamStatus.MarkCompleted()
		}
		FormatClaudeResponseInfo(&claudeResponse, nil, claudeInfo)
		if claudeResponse.Type == "message_start" {
			// message_start, 获取usage
			if info.HasChannelMeta() && claudeResponse.Message != nil && claudeResponse.Message.Model != "" {
				info.UpstreamModelName = claudeResponse.Message.Model
			}
		}
		countClaudeStreamBillableTools(info, &claudeResponse)
		return observeClaudeDeliveredOutput(&claudeResponse, claudeInfo), nil
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		state, err := claudeToChatStreamState(info)
		if err != nil {
			return false, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		response, err := state.ConvertChunk(&claudeResponse)
		if err != nil {
			return false, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		if claudeInfo == nil {
			return false, nil
		}
		switch claudeResponse.Type {
		case "message_start", "content_block_start", "content_block_delta", "message_delta":
		default:
			if claudeResponse.Type == "message_stop" {
				info.StreamStatus.MarkCompleted()
			}
			return false, nil
		}
		if response != nil {
			response.Id = claudeInfo.ResponseId
			response.Created = claudeInfo.Created
			response.Model = claudeInfo.Model
			if claudeResponse.Type == "message_start" && claudeResponse.Message != nil {
				if claudeResponse.Message.Id != "" {
					response.Id = claudeResponse.Message.Id
				}
				if claudeResponse.Message.Model != "" {
					response.Model = claudeResponse.Message.Model
				}
			}
			if err := helper.ObjectData(c, response); err != nil {
				logger.LogError(c, common.LogText("send_stream_response_failed: %s", err.Error()))
				return false, claudeStreamWriteError(c, info, err)
			}
		}
		if !FormatClaudeResponseInfo(&claudeResponse, response, claudeInfo) {
			return false, nil
		}
		_ = observeClaudeDeliveredOutput(&claudeResponse, claudeInfo)
		countClaudeStreamBillableTools(info, &claudeResponse)
		if response == nil {
			return false, nil
		}
		return openAIStreamChunkDeliversOutput(response), nil
	} else if info.RelayFormat == types.RelayFormatGemini {
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			return false, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		results, err := service.ConvertStreamResponseChunk(c, info, state, &claudeResponse)
		if err != nil {
			return false, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		if claudeInfo == nil {
			return false, nil
		}
		switch claudeResponse.Type {
		case "message_start", "content_block_start", "content_block_delta", "message_delta":
		default:
			if claudeResponse.Type == "message_stop" {
				info.StreamStatus.MarkCompleted()
			}
			return false, nil
		}
		if sendErr := sendGeminiStreamResults(c, info, results); sendErr != nil {
			return false, sendErr
		}
		if !FormatClaudeResponseInfo(&claudeResponse, nil, claudeInfo) {
			return false, nil
		}
		chunkHasOutput := observeClaudeDeliveredOutput(&claudeResponse, claudeInfo)
		countClaudeStreamBillableTools(info, &claudeResponse)
		return chunkHasOutput && len(results) > 0, nil
	}
	return false, nil
}

func claudeToChatStreamState(info *relaycommon.RelayInfo) (*relayconvert.ClaudeToChatStreamState, error) {
	if info != nil && info.ClaudeToChatStreamState != nil {
		state, ok := info.ClaudeToChatStreamState.(*relayconvert.ClaudeToChatStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Chat stream state %T", info.ClaudeToChatStreamState)
		}
		return state, nil
	}

	state := relayconvert.NewClaudeToChatStreamState()
	if info != nil {
		info.ClaudeToChatStreamState = state
	}
	return state, nil
}

func claudeToGeminiStreamState(info *relaycommon.RelayInfo) (*relayconvert.ResponseStreamState, error) {
	if info != nil && info.ChatToGeminiStreamState != nil {
		state, ok := info.ChatToGeminiStreamState.(*relayconvert.ResponseStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Gemini stream state %T", info.ChatToGeminiStreamState)
		}
		return state, nil
	}

	state, err := relayconvert.NewResponseStreamState(types.RelayFormatClaude, types.RelayFormatGemini, relayconvert.ResponseStreamOptions{})
	if err != nil {
		return nil, err
	}
	if info != nil {
		info.ChatToGeminiStreamState = state
	}
	return state, nil
}

func claudeStreamWriteError(c *gin.Context, info *relaycommon.RelayInfo, err error) *types.NewAPIError {
	if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
		if info != nil && info.StreamStatus != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
		}
		return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
	}
	return types.NewError(err, types.ErrorCodeBadResponse)
}

func sendGeminiStreamResults(c *gin.Context, info *relaycommon.RelayInfo, results []relayconvert.ResponseResult) *types.NewAPIError {
	for _, result := range results {
		geminiResponse, ok := result.Value.(*dto.GeminiChatResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected Gemini stream response, got %T", result.Value), types.ErrorCodeBadResponseBody)
		}
		if geminiResponse == nil {
			continue
		}
		data, err := common.Marshal(geminiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		if err := helper.StringData(c, string(data)); err != nil {
			return claudeStreamWriteError(c, info, err)
		}
	}
	return nil
}

func countClaudeStreamBillableTools(info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) {
	if claudeResponse == nil {
		return
	}
	if claudeResponse.Type == "content_block_start" && claudeResponse.ContentBlock != nil {
		countClaudeContentBlockTools(info, claudeResponse.ContentBlock)
	}
	if claudeResponse.Type == "message_delta" && claudeResponse.Usage != nil {
		// message_delta usage is cumulative, so the last report wins.
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}
}

// countClaudeContentBlockTools counts the billable tool calls of one content
// block. On a channel whose upstream prices search itself
// (WebSearchBillingKey), every web_search_tool_result that carries results
// bills one search: usage.server_tool_use replaces that count when reported,
// and it stands when a stream ends before message_delta.
func countClaudeContentBlockTools(info *relaycommon.RelayInfo, block *dto.ClaudeMediaMessage) {
	switch block.Type {
	case "tool_use":
		info.CountBillableToolCall(dto.BuildInCallToolUse, block.Name)
	case "web_search_tool_result":
		if _, delivered := block.Content.([]any); delivered && info.WebSearchBillingKey != "" {
			info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		}
	}
}

// recordClaudeServerToolUse bills the server tool requests Anthropic reports
// in usage.server_tool_use. Searches and fetches use the channel's own keys
// when its adaptor sets them; otherwise web_fetch, code_execution, and
// tool_search have no built-in price and bill only once an operator prices
// them.
func recordClaudeServerToolUse(info *relaycommon.RelayInfo, serverToolUse *dto.ClaudeServerToolUse) {
	if info == nil || serverToolUse == nil {
		return
	}
	for name, count := range map[string]int{
		cmp.Or(info.WebSearchBillingKey, dto.BuildInToolWebSearch): serverToolUse.WebSearchRequests,
		cmp.Or(info.WebFetchBillingKey, "web_fetch"):               serverToolUse.WebFetchRequests,
		"code_execution": serverToolUse.CodeExecutionRequests,
		"tool_search":    serverToolUse.ToolSearchRequests,
	} {
		if count > 0 {
			info.SetBillableToolCount(name, count)
		}
	}
}

func FinalizeStreamUsage(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	// Claude input_tokens excludes cache reads and writes, so a fully cached
	// prompt reports zero input; the prompt is uncounted only when the total
	// with cache is zero as well. Zero output is uncounted only when content
	// was streamed, so a refusal before any output keeps its zeros.
	missingInputUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage).PromptTokens == 0
	missingOutputUsage := claudeInfo.Usage.CompletionTokens == 0 && claudeInfo.ResponseText.Len() > 0
	if missingInputUsage || missingOutputUsage || !claudeInfo.Done {
		if common.DebugEnabled {
			common.SysLog(common.LogText("claude response usage is not complete, maybe upstream error"))
		}
		// 只补缺失字段，不整份覆盖——保留 message_start 已拿到的 cache 字段
		fallback := service.ResponseText2Usage(c, claudeInfo.ResponseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		// Each tool_use block costs about 40 output tokens beyond its name and JSON
		// input (measured on Claude Haiku 4.5 and Sonnet 5 agent turns).
		fallback.CompletionTokens += claudeInfo.ToolUseCount * 40
		if missingOutputUsage ||
			(!claudeInfo.Done && fallback.CompletionTokens > claudeInfo.Usage.CompletionTokens) {
			claudeInfo.Usage.CompletionTokens = fallback.CompletionTokens
		}
		if missingInputUsage {
			claudeInfo.Usage.PromptTokens = fallback.PromptTokens
		}
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
	}
	if claudeInfo.Usage != nil {
		claudeInfo.Usage.UsageSemantic = "anthropic"
	}
	relayconvert.FinalizeClaudeStreamBillingUsage(claudeInfo)
}

func HandleStreamFinalResponse(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	FinalizeStreamUsage(c, info, claudeInfo)

	if info.RelayFormat == types.RelayFormatClaude {
		//
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		if info.ShouldIncludeUsage {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
			response := helper.GenerateFinalUsageResponse(claudeInfo.ResponseId, claudeInfo.Created, info.UpstreamModelName, openAIUsage)
			err := helper.ObjectData(c, response)
			if err != nil {
				common.SysLog(common.LogText("send final response failed: %s", err.Error()))
			}
		}
		helper.Done(c)
	} else if info.RelayFormat == types.RelayFormatGemini {
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			common.SysLog(common.LogText("error creating Gemini stream state: %s", err.Error()))
			return
		}
		results, err := service.FinalizeStreamResponse(c, info, state)
		if err != nil {
			common.SysLog(common.LogText("error finalizing Gemini stream response: %s", err.Error()))
			return
		}
		if sendErr := sendGeminiStreamResults(c, info, results); sendErr != nil {
			common.SysLog(common.LogText("send final Gemini stream response failed: %s", sendErr.Error()))
		}
	}
}

func markStreamFailed(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) {
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.MarkResponseFailed()
	if apiErr != nil {
		info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
	}
	if c != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
}

// HandleMidStreamError records stream failure state, finalizes partial output
// usage without emitting completion markers (no fake [DONE]), and writes a
// protocol-valid SSE error frame to the client.
func HandleMidStreamError(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, apiErr *types.NewAPIError) {
	markStreamFailed(c, info, apiErr)
	logger.LogWarn(c, common.LogText("claude stream failed after delivering output; settling partial usage: %s", apiErr.Error()))
	FinalizeStreamUsage(c, info, claudeInfo)

	if c == nil {
		return
	}
	helper.SetEventStreamHeaders(c)
	upstreamURLs := common.UpstreamAddresses(c)
	reqID := c.GetString(common.RequestIdKey)
	if info.RelayFormat == types.RelayFormatClaude {
		claudeErr := apiErr.ToClaudeError(upstreamURLs...)
		if reqID != "" {
			claudeErr.Message = common.MessageWithRequestId(claudeErr.Message, reqID)
		}
		_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "error", Error: claudeErr})
		return
	}
	oaiErr := apiErr.ToOpenAIError(upstreamURLs...)
	if reqID != "" {
		oaiErr.Message = common.MessageWithRequestId(oaiErr.Message, reqID)
	}
	_ = helper.ObjectData(c, gin.H{"error": oaiErr})
}

func ClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	var err *types.NewAPIError
	hasDeliveredOutput := false
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var delivered bool
		delivered, err = HandleStreamResponseChunk(c, info, claudeInfo, data)
		if delivered {
			hasDeliveredOutput = true
		}
		if err != nil {
			sr.Stop(err)
			return
		}
	})
	info.StreamStatus.RequireTerminal()
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	if err != nil {
		if !hasDeliveredOutput {
			markStreamFailed(c, info, err)
			return nil, err
		}
		if info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
			FinalizeStreamUsage(c, info, claudeInfo)
			return claudeInfo.Usage, nil
		}
		HandleMidStreamError(c, info, claudeInfo, err)
		return claudeInfo.Usage, nil
	}
	if info.StreamStatus.CutOff() {
		cutOffErr := helper.UpstreamStreamCutOffError()
		if !hasDeliveredOutput {
			markStreamFailed(c, info, cutOffErr)
			return nil, cutOffErr
		}
		HandleMidStreamError(c, info, claudeInfo, cutOffErr)
		return claudeInfo.Usage, nil
	}
	if info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		if !hasDeliveredOutput {
			cancelErr := types.NewError(fmt.Errorf("client disconnected before response output"), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			markStreamFailed(c, info, cancelErr)
			return nil, cancelErr
		}
		FinalizeStreamUsage(c, info, claudeInfo)
		return claudeInfo.Usage, nil
	}

	HandleStreamFinalResponse(c, info, claudeInfo)
	return claudeInfo.Usage, nil
}

func HandleClaudeResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, httpResp *http.Response, data []byte) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.Unmarshal(data, &claudeResponse)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(claudeResponse.Model)
	maybeMarkClaudeRefusal(c, info, claudeResponse.StopReason)
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	wireBillingUsage := false
	if claudeResponse.Usage != nil {
		claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
		claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.TotalTokens = claudeResponse.Usage.InputTokens + claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		claudeInfo.Usage.BillingUsage = dto.CloneBillingUsage(claudeResponse.Usage.BillingUsage)
		wireBillingUsage = claudeInfo.Usage.BillingUsage != nil
		if claudeInfo.Usage.BillingUsage == nil {
			claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(claudeResponse.Usage)
		}
		claudeInfo.Usage.PromptTokensDetails.CachedTokens = claudeResponse.Usage.CacheReadInputTokens
		claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = claudeResponse.Usage.CacheCreationInputTokens
		claudeInfo.Usage.ClaudeCacheCreation5mTokens = claudeResponse.Usage.GetCacheCreation5mTokens()
		claudeInfo.Usage.ClaudeCacheCreation1hTokens = claudeResponse.Usage.GetCacheCreation1hTokens()
	}
	var responseText strings.Builder
	toolUseCount := 0
	for i := range claudeResponse.Content {
		block := &claudeResponse.Content[i]
		if block.Text != nil && *block.Text != "" {
			responseText.WriteString(*block.Text)
		}
		if block.Thinking != nil && *block.Thinking != "" {
			responseText.WriteString(*block.Thinking)
		}
		if block.Type == "tool_use" || block.Type == "server_tool_use" || block.Type == "mcp_tool_use" {
			toolUseCount++
			if block.Name != "" {
				responseText.WriteString(block.Name)
			}
			if block.Input != nil {
				if inputBytes, marshalErr := common.Marshal(block.Input); marshalErr == nil {
					responseText.Write(inputBytes)
				}
			}
		}
	}
	missingInputUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage).PromptTokens == 0
	missingOutputUsage := claudeInfo.Usage.CompletionTokens == 0 && (responseText.Len() > 0 || toolUseCount > 0)
	if claudeResponse.Usage == nil || missingInputUsage || missingOutputUsage {
		fallback := service.ResponseText2Usage(c, responseText.String(), cmp.Or(info.GetUpstreamModelName(), info.OriginModelName), info.GetEstimatePromptTokens())
		fallback.CompletionTokens += toolUseCount * 40
		if claudeResponse.Usage == nil || missingInputUsage {
			claudeInfo.Usage.PromptTokens = fallback.PromptTokens
		}
		if claudeResponse.Usage == nil || missingOutputUsage {
			claudeInfo.Usage.CompletionTokens = fallback.CompletionTokens
		}
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		if !wireBillingUsage {
			patchedUsage := &dto.ClaudeUsage{}
			if claudeResponse.Usage != nil {
				*patchedUsage = *claudeResponse.Usage
				patchedUsage.BillingUsage = nil
			}
			patchedUsage.InputTokens = claudeInfo.Usage.PromptTokens
			patchedUsage.OutputTokens = claudeInfo.Usage.CompletionTokens
			claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(patchedUsage)
			if claudeInfo.Usage.BillingUsage != nil {
				claudeInfo.Usage.BillingUsage.Estimated = true
			}
		} else {
			claudeInfo.Usage.BillingUsage = patchClaudeWireBillingUsage(
				claudeInfo.Usage.BillingUsage,
				claudeResponse.Usage,
				claudeInfo.Usage.PromptTokens,
				claudeInfo.Usage.CompletionTokens,
				missingInputUsage,
				missingOutputUsage,
			)
		}
	}
	var responseData []byte
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		openaiResponse := ResponseClaude2OpenAI(&claudeResponse)
		openaiResponse.Usage = buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		responseData, err = common.Marshal(openaiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatOpenAIResponses:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, &claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responsesResponse, ok := convertResult.Value.(*dto.OpenAIResponsesResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected OpenAI Responses response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
		}
		if responseID := helper.GetResponseID(c); responseID != "" {
			responsesResponse.ID = responseID
		}
		responseData, err = common.Marshal(responsesResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		responseData = data
	case types.RelayFormatGemini:
		{
			convertResult, convertErr := service.ConvertResponse(c, info, types.RelayFormatGemini, &claudeResponse)
			if convertErr != nil {
				return types.NewError(convertErr, types.ErrorCodeBadResponseBody)
			}
			geminiResponse, ok := convertResult.Value.(*dto.GeminiChatResponse)
			if !ok {
				return types.NewError(fmt.Errorf("expected Gemini generateContent response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
			}
			responseData, err = common.Marshal(geminiResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		}
	}

	for i := range claudeResponse.Content {
		countClaudeContentBlockTools(info, &claudeResponse.Content[i])
	}
	if claudeResponse.Usage != nil {
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}

	service.IOCopyBytesGracefully(c, httpResp, responseData)
	return nil
}

func patchClaudeWireBillingUsage(
	billingUsage *dto.BillingUsage,
	wireUsage *dto.ClaudeUsage,
	promptTokens, completionTokens int,
	missingInputUsage, missingOutputUsage bool,
) *dto.BillingUsage {
	canonical, ok := billingUsage.CanonicalUsage()
	if !ok {
		patchedUsage := &dto.ClaudeUsage{}
		if wireUsage != nil {
			*patchedUsage = *wireUsage
			patchedUsage.BillingUsage = nil
		}
		patchedUsage.InputTokens = promptTokens
		patchedUsage.OutputTokens = completionTokens
		rebuilt := dto.NewClaudeMessagesBillingUsage(patchedUsage)
		if rebuilt != nil {
			rebuilt.Estimated = true
		}
		return rebuilt
	}

	patched := dto.CloneBillingUsage(billingUsage)
	if missingOutputUsage && canonical.CompletionTokens == 0 && completionTokens > 0 {
		patched = dto.CloneBillingUsageWithEstimatedCompletion(patched, completionTokens)
	}
	if missingInputUsage && canonical.PromptTokens == 0 && canonical.InputTokens == 0 && promptTokens > 0 {
		switch {
		case patched.OpenAIUsage != nil:
			if patched.OpenAIUsage.PromptTokens == 0 && patched.OpenAIUsage.InputTokens == 0 {
				patched.OpenAIUsage.PromptTokens = promptTokens
				patched.OpenAIUsage.InputTokens = promptTokens
				out := max(patched.OpenAIUsage.CompletionTokens, patched.OpenAIUsage.OutputTokens)
				if total := promptTokens + out; patched.OpenAIUsage.TotalTokens < total {
					patched.OpenAIUsage.TotalTokens = total
				}
				patched.Estimated = true
			}
		case patched.ClaudeUsage != nil:
			if patched.ClaudeUsage.InputTokens == 0 &&
				patched.ClaudeUsage.CacheReadInputTokens == 0 &&
				patched.ClaudeUsage.CacheCreationInputTokens == 0 {
				patched.ClaudeUsage.InputTokens = promptTokens
				patched.Estimated = true
			}
		case patched.GeminiUsageMetadata != nil:
			if patched.GeminiUsageMetadata.PromptTokenCount == 0 &&
				patched.GeminiUsageMetadata.ToolUsePromptTokenCount == 0 {
				patched.GeminiUsageMetadata.PromptTokenCount = promptTokens
				total := patched.GeminiUsageMetadata.PromptTokenCount +
					patched.GeminiUsageMetadata.CandidatesTokenCount +
					patched.GeminiUsageMetadata.ThoughtsTokenCount
				if patched.GeminiUsageMetadata.TotalTokenCount < total {
					patched.GeminiUsageMetadata.TotalTokenCount = total
				}
				patched.Estimated = true
			}
		}
	}
	return patched
}

func ClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	logger.LogDebug(c, "responseBody: %s", responseBody)
	handleErr := HandleClaudeResponseData(c, info, claudeInfo, resp, responseBody)
	if handleErr != nil {
		return nil, handleErr
	}
	return claudeInfo.Usage, nil
}
