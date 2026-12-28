package openai

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func OaiResponsesToChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	responsesResp, apiErr := decodeResponsesResponse(info, resp.StatusCode, body)
	if responsesResp.FailureType() == dto.ResponsesEventCancelled {
		return nil, cancelledResponsesError()
	}
	if apiErr != nil {
		return nil, apiErr
	}
	responseValue, usage, err := convertResponsesResponseForClient(c, info, responsesResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	responseBody, err := common.Marshal(responseValue)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	return usage, nil
}

func OaiResponsesToChatBufferedStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RequireTerminal()
	markFailed := func() {
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	markFailedIfNotCancelled := func() {
		if info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeCancelled) {
			info.StreamStatus.MarkResponseFailed()
		}
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	accumulator := relayconvert.NewResponsesBufferedAccumulator()
	// Only Chat can return a custom invocation and its result as custom.
	accumulator.SkipCustomToolRecovery = info.RelayFormat != types.RelayFormatOpenAI
	billing := service.NewBufferedResponsesUsageAccumulator(info)
	defer billing.Finish()
	var finalResponse *dto.OpenAIResponsesResponse
	var streamErr *types.NewAPIError

	scanner := helper.NewStreamScanner(resp.Body)
	scanner.Split(bufio.ScanLines)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 6 || line[:5] != "data:" {
			continue
		}
		data := line[5:]
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			if data == "[DONE]" {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
				break
			}
			continue
		}

		streamResp, err := billing.Decode(data)
		if err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal buffered responses stream event: %s", err.Error()))
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if streamResp.IsFailure() {
			markFailedIfNotCancelled()
			return nil, responsesStreamAPIError(streamResp)
		}
		accumulator.ProcessEvent(streamResp)
		switch streamResp.Type {
		case "response.completed", "response.done", "response.incomplete":
			if info.StreamStatus.ResponseFailed() || info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCancelled) {
				streamErr = responsesStreamAPIError(streamResp)
				break
			}
			finalResponse = streamResp.Response
			if streamResp.Type == "response.incomplete" {
				if finalResponse == nil {
					finalResponse = &dto.OpenAIResponsesResponse{}
				}
				finalResponse.MarkIncomplete()
			}
		case "error", "response.failed", "response.error", "response.cancelled", "response.canceled":
			streamErr = responsesStreamAPIError(streamResp)
		default:
			if info.StreamStatus.ResponseFailed() || info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCancelled) {
				streamErr = responsesStreamAPIError(streamResp)
			}
		}
		if streamErr != nil {
			break
		}
		if finalResponse != nil {
			break
		}
	}
	if streamErr != nil {
		markFailed()
		return nil, streamErr
	}
	if err := scanner.Err(); err != nil {
		if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			markFailed()
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
		markFailed()
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	if finalResponse == nil {
		if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
			reqErr := c.Request.Context().Err()
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, reqErr)
			markFailed()
			return nil, types.NewOpenAIError(reqErr, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		if info.StreamStatus.EndReason == relaycommon.StreamEndReasonNone {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
		}
		// Never fabricate a completed response when no terminal event arrived
		// (including bare EOF, [DONE] without terminal, or missing response payload).
		markFailed()
		return nil, helper.UpstreamStreamCutOffError()
	}
	info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	accumulator.SupplementResponseOutput(finalResponse)
	observed := billing.FinishBuffered(finalResponse)
	terminal := finalResponse.Usage
	if observed.CompletionTokens > 0 && (terminal == nil || terminal.OutputTokens == 0 && terminal.CompletionTokens == 0) {
		// The accumulator has already applied the terminal snapshot, including
		// explicit cache resets. Keep its details and project the final counters
		// into the Responses fields even when they were estimated locally.
		terminal = dto.MergeUsageNonZero(terminal, observed)
		terminal.InputTokens = observed.PromptTokens
		terminal.OutputTokens = observed.CompletionTokens
		finalResponse.Usage = terminal
		if billing.OutputEstimated {
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}

	responseValue, usage, err := convertResponsesResponseForClient(c, info, finalResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	responseBody, err := common.Marshal(responseValue)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	return usage, nil
}

// A cancelled generation must not be restarted on another channel.
func cancelledResponsesError() *types.NewAPIError {
	return types.NewOpenAIError(fmt.Errorf("upstream response cancelled"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

func responsesStreamAPIError(event *dto.ResponsesStreamResponse) *types.NewAPIError {
	kind := event.FailureType()
	if kind == dto.ResponsesEventCancelled {
		return cancelledResponsesError()
	}
	detail := types.OpenAIError{Code: event.Code, Message: event.Message, Param: event.Param}
	if event.Response != nil {
		if nested := event.Response.GetOpenAIError(); nested != nil && (nested.Type != "" || nested.Message != "") {
			// Keep the existing policy for recognized legacy failure payloads.
			if nested.Type != "" && kind != "error" {
				return types.WithOpenAIError(*nested, http.StatusInternalServerError)
			}
			detail = *nested
		}
	}
	// New provider diagnostics are for the client. Never use their arbitrary
	// code or text as evidence for a fee, channel disable or retry exclusion.
	failure := fmt.Errorf("responses stream error: %s", kind)
	if detail.Code == nil || detail.Code == "" {
		detail.Code = string(types.ErrorCodeBadResponse)
	}
	if detail.Message == "" {
		detail.Message = failure.Error()
	}
	return types.NewOpenAIError(failure, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithClientDetail(detail))
}

func convertResponsesResponseForClient(c *gin.Context, info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse) (any, *dto.Usage, error) {
	if responseID := helper.GetResponseID(c); responseID != "" {
		response.ID = responseID
	}

	usage := relayconvert.UsageFromResponsesUsage(response.Usage)
	if usage == nil || usage.TotalTokens == 0 {
		text := service.ExtractOutputTextFromResponses(response)
		usage = service.ResponseText2Usage(c, text, info.UpstreamModelName, info.GetEstimatePromptTokens())
		response.Usage = relayconvert.UsageFromChatUsage(usage)
	}

	result, err := service.ConvertResponse(c, info, info.RelayFormat, response)
	if err != nil {
		return nil, nil, err
	}
	if result.Usage != nil && result.Usage.TotalTokens != 0 {
		usage = result.Usage
	}
	return result.Value, usage, nil
}

func OaiResponsesToChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	responseId := helper.GetResponseID(c)
	createAt := time.Now().Unix()
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAIResponses, info.RelayFormat, relayconvert.ResponseStreamOptions{
		ID:      responseId,
		Model:   info.UpstreamModelName,
		Created: createAt,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	streamErr := (*types.NewAPIError)(nil)
	var failedUsage *dto.Usage
	sentClientOutput := false
	billing := service.NewResponsesUsageAccumulator(info)
	defer billing.Finish()

	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo == nil {
		info.ClaudeConvertInfo = &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone}
	}

	markFailed := func() {
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		if info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeCancelled) {
			info.StreamStatus.MarkResponseFailed()
		}
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	// writeFailed stops the stream after a failed client write. When the client
	// went away the upstream already produced output, so the request settles
	// normally instead of failing; any other write error stays a server error.
	writeFailed := func(err error) bool {
		if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			return false
		}
		streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
		return false
	}

	var deliveredText strings.Builder
	sendStreamResult := func(result relayconvert.ResponseResult) bool {
		switch value := result.Value.(type) {
		case dto.ChatCompletionsStreamResponse:
			if len(value.Choices) == 0 && value.Usage == nil {
				return true
			}
			if err := helper.ObjectData(c, &value); err != nil {
				return writeFailed(err)
			}
			noteDeliveredChatText(&deliveredText, &value)
		case *dto.ChatCompletionsStreamResponse:
			if value == nil || (len(value.Choices) == 0 && value.Usage == nil) {
				return true
			}
			if err := helper.ObjectData(c, value); err != nil {
				return writeFailed(err)
			}
			noteDeliveredChatText(&deliveredText, value)
		case dto.ClaudeResponse:
			if err := helper.ClaudeData(c, value); err != nil {
				return writeFailed(err)
			}
			noteDeliveredClaudeText(&deliveredText, &value)
		case *dto.ClaudeResponse:
			if value == nil {
				return true
			}
			if err := helper.ClaudeData(c, *value); err != nil {
				return writeFailed(err)
			}
			noteDeliveredClaudeText(&deliveredText, value)
		case dto.GeminiChatResponse:
			if err := helper.ObjectData(c, &value); err != nil {
				return writeFailed(err)
			}
			noteDeliveredGeminiText(&deliveredText, &value)
		case *dto.GeminiChatResponse:
			if value == nil {
				return true
			}
			if err := helper.ObjectData(c, value); err != nil {
				return writeFailed(err)
			}
			noteDeliveredGeminiText(&deliveredText, value)
		default:
			streamErr = types.NewOpenAIError(fmt.Errorf("unsupported converted stream response type %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
			return false
		}
		sentClientOutput = true
		return true
	}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if streamErr != nil {
			stopStream(sr, streamErr)
			return
		}

		streamResp, err := billing.Decode(data)
		if err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal responses stream event: %s", err.Error()))
			sr.Error(err)
			return
		}

		if streamResp.Response != nil {
			info.ObserveResponseModel(streamResp.Response.Model)
		}
		if streamResp.IsFailure() {
			if streamResp.Response != nil {
				failedUsage = streamResp.Response.Usage
			}
			streamErr = responsesStreamAPIError(streamResp)
			// The accumulator already recorded this terminal. Stop(err) would
			// overwrite cancellation with a transport failure.
			if info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCancelled) {
				sr.Done()
				return
			}
			stopStream(sr, streamErr)
			return
		}

		results, err := service.ConvertStreamResponseChunk(c, info, state, streamResp)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			stopStream(sr, streamErr)
			return
		}
		for _, result := range results {
			if !sendStreamResult(result) {
				stopStream(sr, streamErr)
				return
			}
		}
	})

	info.StreamStatus.RequireTerminal()
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}

	// Official usage can be attached before the converted frame is written.
	// Failure, cutoff, and client disconnect bill only text that flush succeeded.
	deliveredUsage := func() *dto.Usage {
		if deliveredText.Len() == 0 {
			return nil
		}
		return service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	if streamErr != nil {
		markFailed()
		delivered := deliveredUsage()
		if delivered == nil {
			if sentClientOutput {
				// A role-only event commits the stream but is not billable output.
				// Keep the failure/refund path without retrying a started response.
				streamErr = types.NewError(streamErr, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			return nil, streamErr
		}
		usage := relayconvert.UsageFromResponsesUsage(failedUsage)
		if usage == nil || usage.TotalTokens == 0 {
			usage = delivered
		} else {
			if usage.PromptTokens == 0 {
				usage.PromptTokens = delivered.PromptTokens
			}
			if usage.CompletionTokens == 0 {
				usage.CompletionTokens = delivered.CompletionTokens
			}
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		logger.LogError(c, common.LogText("responses stream failed after output was delivered, billing the delivered output: %s", streamErr.Error()))
		helper.WriteStreamProtocolError(c, info.RelayFormat, streamErr.ForClient())
		return usage, nil
	}
	if info.StreamStatus != nil && info.StreamStatus.CutOff() {
		clientGone := c != nil && c.Request != nil && c.Request.Context().Err() != nil
		markFailed()
		usage := deliveredUsage()
		if usage == nil {
			if clientGone {
				return nil, types.NewOpenAIError(c.Request.Context().Err(), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			return nil, helper.UpstreamStreamCutOffError()
		}
		if !clientGone {
			helper.WriteStreamProtocolError(c, info.RelayFormat, helper.UpstreamStreamCutOffError())
		}
		return usage, nil
	}

	usage := state.Usage()
	// Official usage with tokens wins. Otherwise the settlement is an estimate
	// and must be taken again after the final frames flush: a tool-only stream
	// emits its function call there, and the pre-finalize text is still empty.
	estimatedUsage := usage == nil || usage.TotalTokens == 0
	if estimatedUsage {
		usage = deliveredUsage()
		if usage == nil {
			// Nothing reached the client, but the request still consumed the
			// prompt. A zero Usage is non-nil, so settlement refunds that hold.
			// Failure paths keep the nil from deliveredUsage and refund.
			usage = service.ResponseText2Usage(c, "", info.UpstreamModelName, info.GetEstimatePromptTokens())
		}
		state.SetUsage(usage)
	}
	if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		usage = deliveredUsage()
		if usage == nil {
			markFailed()
			return nil, types.NewOpenAIError(fmt.Errorf("upstream stream ended before a terminal event"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		return usage, nil
	}

	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo != nil {
		info.ClaudeConvertInfo.Usage = usage
	}
	finalResults, err := service.FinalizeStreamResponse(c, info, state)
	if err != nil {
		markFailed()
		if helper.ResponseBodyStarted(c) {
			helper.WriteStreamProtocolError(c, info.RelayFormat, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
			return usage, nil
		}
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	for _, result := range finalResults {
		if estimatedUsage && info.RelayFormat == types.RelayFormatClaude {
			refreshClaudeMessageDelta(result, deliveredUsage(), usage)
		}
		if !sendStreamResult(result) {
			markFailed()
			usage = deliveredUsage()
			if usage == nil {
				if streamErr == nil {
					if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
						streamErr = types.NewOpenAIError(fmt.Errorf("upstream stream ended before a terminal event"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
					} else {
						streamErr = helper.UpstreamStreamCutOffError()
					}
				}
				return nil, streamErr
			}
			return usage, nil
		}
	}
	if estimatedUsage {
		if delivered := deliveredUsage(); delivered != nil {
			usage = delivered
			state.SetUsage(usage)
		}
	}
	if info.RelayFormat == types.RelayFormatOpenAI && info.ShouldIncludeUsage && usage != nil {
		if err := helper.ObjectData(c, helper.GenerateFinalUsageResponse(responseId, createAt, info.UpstreamModelName, *usage)); err != nil {
			writeFailed(err)
			markFailed()
			if !helper.ResponseBodyStarted(c) {
				if streamErr == nil {
					if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
						streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
					} else {
						streamErr = helper.UpstreamStreamCutOffError()
					}
				}
				return nil, streamErr
			}
			return usage, nil
		}
	}

	if info.RelayFormat == types.RelayFormatOpenAI {
		helper.Done(c)
	}
	return usage, nil
}

func responsesStreamEventError(streamResp *dto.ResponsesStreamResponse, rawData string) *types.NewAPIError {
	if streamResp != nil && streamResp.Response != nil {
		if oaiErr := streamResp.Response.GetOpenAIError(); oaiErr != nil && oaiErr.Type != "" {
			return types.WithOpenAIError(*oaiErr, http.StatusInternalServerError)
		}
	}
	if streamResp != nil && streamResp.Type == "error" {
		if streamResp.Message != "" || streamResp.Code != "" {
			msg := streamResp.Message
			if msg == "" {
				msg = fmt.Sprintf("responses stream error: %s", streamResp.Code)
			}
			return types.WithOpenAIError(types.OpenAIError{
				Message: msg,
				Type:    "server_error",
				Param:   streamResp.Param,
				Code:    streamResp.Code,
			}, http.StatusInternalServerError)
		}
		if rawData != "" {
			var envelope struct {
				Error any `json:"error"`
			}
			if err := common.UnmarshalJsonStr(rawData, &envelope); err == nil {
				if oaiErr := dto.GetOpenAIError(envelope.Error); oaiErr != nil && (oaiErr.Message != "" || oaiErr.Type != "") {
					if oaiErr.Type == "" {
						oaiErr.Type = "server_error"
					}
					return types.WithOpenAIError(*oaiErr, http.StatusInternalServerError)
				}
			}
		}
	}
	eventType := ""
	if streamResp != nil {
		eventType = streamResp.Type
	}
	return types.NewOpenAIError(fmt.Errorf("responses stream error: %s", eventType), types.ErrorCodeBadResponse, http.StatusInternalServerError)
}

func noteDeliveredChatText(dst *strings.Builder, chunk *dto.ChatCompletionsStreamResponse) {
	if dst == nil || chunk == nil {
		return
	}
	for _, choice := range chunk.Choices {
		dst.WriteString(choice.Delta.GetContentString())
		dst.WriteString(choice.Delta.GetReasoningContent())
		for _, call := range choice.Delta.ToolCalls {
			dst.WriteString(call.Function.Name)
			dst.WriteString(call.Function.Arguments)
		}
	}
}

func noteDeliveredGeminiText(dst *strings.Builder, resp *dto.GeminiChatResponse) {
	if dst == nil || resp == nil {
		return
	}
	for _, candidate := range resp.Candidates {
		for _, part := range candidate.Content.Parts {
			// Match geminiResponseUsageText: thoughts stay billable, and a
			// function call with no text is still delivered output.
			if part.Text != "" {
				dst.WriteString(part.Text)
			}
			if part.FunctionCall != nil {
				dst.WriteString(part.FunctionCall.FunctionName)
				args, _ := common.Marshal(part.FunctionCall.Arguments)
				dst.Write(args)
			}
		}
	}
}

func noteDeliveredClaudeText(dst *strings.Builder, chunk *dto.ClaudeResponse) {
	if dst == nil || chunk == nil {
		return
	}
	if chunk.Type == "content_block_start" && chunk.ContentBlock != nil {
		block := chunk.ContentBlock
		switch block.Type {
		case "tool_use", "server_tool_use", "mcp_tool_use":
			dst.WriteString(block.Name)
		}
	}
	if chunk.Delta == nil {
		return
	}
	if chunk.Delta.Text != nil {
		dst.WriteString(*chunk.Delta.Text)
	}
	if chunk.Delta.Thinking != nil {
		dst.WriteString(*chunk.Delta.Thinking)
	}
	if chunk.Delta.PartialJson != nil {
		dst.WriteString(*chunk.Delta.PartialJson)
	}
}

// refreshClaudeMessageDelta updates the usage snapshot on a not-yet-sent
// message_delta so the client sees the text that already flushed. The wallet
// still settles the handler's returned usage.
func refreshClaudeMessageDelta(result relayconvert.ResponseResult, delivered, fallback *dto.Usage) {
	chunk, ok := result.Value.(*dto.ClaudeResponse)
	if !ok || chunk == nil || chunk.Type != "message_delta" || chunk.Usage == nil {
		return
	}
	bill := delivered
	if bill == nil {
		bill = fallback
	}
	if bill == nil {
		return
	}
	chunk.Usage.InputTokens = bill.PromptTokens
	chunk.Usage.OutputTokens = bill.CompletionTokens
}
