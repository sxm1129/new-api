package openai

import (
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
	"github.com/gin-gonic/gin"
)

func OaiChatToResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	var chatResp dto.OpenAITextResponse
	if apiErr := decodeChatResponse(c, info, resp.StatusCode, body, &chatResp); apiErr != nil {
		return nil, apiErr
	}
	if responseID := helper.GetResponseID(c); responseID != "" {
		chatResp.Id = responseID
	}
	convertResult, err := service.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, &chatResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	responsesResp, ok := convertResult.Value.(*dto.OpenAIResponsesResponse)
	if !ok {
		return nil, types.NewOpenAIError(fmt.Errorf("expected OpenAI responses response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	usage := convertResult.Usage
	if usage == nil || usage.TotalTokens == 0 {
		text := service.ExtractOutputTextFromResponses(responsesResp)
		usage = service.ResponseText2Usage(c, text, info.UpstreamModelName, info.GetEstimatePromptTokens())
		responsesResp.Usage = relayconvert.UsageFromChatUsage(usage)
	}

	responseBody, err := common.Marshal(responsesResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	return usage, nil
}

func OaiChatToResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	responseID := helper.GetResponseID(c)
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, relayconvert.ResponseStreamOptions{
		ID:                 responseID,
		Model:              info.UpstreamModelName,
		EmitSequenceNumber: true,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	streamErr := (*types.NewAPIError)(nil)
	// upstreamFailure is the upstream or conversion failure the client was
	// told about with response.failed. responseFailedWritten is set only
	// after that failure sequence, including response.failed, is on the wire.
	var upstreamFailure *types.NewAPIError
	responseFailedWritten := false
	// deliveredText is only the delta text whose event write succeeded.
	// Converter usageText is recorded before the write and is not delivery.
	// committedUsage is official usage from a chunk whose events all flushed.
	var deliveredText strings.Builder
	var committedUsage *dto.Usage
	deliveredEvent := false
	hasOutputDelta := false
	markFailed := func() {
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	requestContextErr := func() error {
		if c != nil && c.Request != nil {
			return c.Request.Context().Err()
		}
		return nil
	}

	sendEvent := func(event relayconvert.ChatToResponsesStreamEvent) bool {
		data, err := common.Marshal(event.Payload)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
			return false
		}
		writeErr := helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: event.Type}, string(data))
		if writeErr != nil || !helper.ResponseFrameWritten(writeErr) {
			// A flush error leaves the frame buffered. Client disconnect and
			// write errors both settle only frames that flushed.
			if requestContextErr() != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, writeErr)
				return false
			}
			streamErr = types.NewOpenAIError(writeErr, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			return false
		}
		switch event.Type {
		case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			deliveredText.WriteString(event.Payload.Delta)
			if event.Payload.Delta != "" {
				hasOutputDelta = true
			}
		}
		deliveredEvent = true
		return true
	}
	failResponsesStream := func(err error) bool {
		failureResults, handled := service.FailResponsesStream(c, state, err)
		if !handled {
			return false
		}
		info.StreamStatus.MarkFailed("", "", 0)
		for _, result := range failureResults {
			event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
			if !ok {
				streamErr = types.NewOpenAIError(fmt.Errorf("expected OAI responses stream event, got %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
				return true
			}
			if !sendEvent(event) {
				return true
			}
		}
		responseFailedWritten = len(failureResults) > 0
		return true
	}

	seenStreamToolCalls := make(map[string]struct{})
	var streamFunctionCallNames []string

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if streamErr != nil {
			stopStream(sr, streamErr)
			return
		}

		var errorResp dto.OpenAITextResponse
		if err := common.UnmarshalJsonStr(data, &errorResp); err == nil {
			if oaiError := errorResp.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
				if failResponsesStream(fmt.Errorf("%s", oaiError.Message)) {
					// Skip retry stays on the error for a write that never landed.
					// A response.failed that did land is settled after the scan.
					upstreamFailure = types.WithOpenAIError(*oaiError, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
					sr.Stop(upstreamFailure)
					return
				}
				streamErr = types.WithOpenAIError(*oaiError, resp.StatusCode)
				stopStream(sr, streamErr)
				return
			}
		}

		var chunk dto.ChatCompletionsStreamResponse
		if err := common.UnmarshalJsonStr(data, &chunk); err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal chat stream response: %s", err.Error()))
			if failResponsesStream(err) {
				upstreamFailure = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
				sr.Stop(upstreamFailure)
				return
			}
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			stopStream(sr, streamErr)
			return
		}

		info.ObserveResponseModel(chunk.Model)
		results, err := service.ConvertStreamResponseChunk(c, info, state, &chunk)
		if err != nil {
			if failResponsesStream(err) {
				upstreamFailure = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
				sr.Stop(upstreamFailure)
				return
			}
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			stopStream(sr, streamErr)
			return
		}
		chunkSent := true
		for _, result := range results {
			event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
			if !ok {
				streamErr = types.NewOpenAIError(fmt.Errorf("expected OAI responses stream event, got %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
				stopStream(sr, streamErr)
				return
			}
			if !sendEvent(event) {
				chunkSent = false
				stopStream(sr, streamErr)
				return
			}
		}
		// Usage, tool calls, and completion are recorded only after every event
		// in that chunk has flushed. An unsent chunk must not pollute settlement.
		if chunkSent {
			observeStreamChoices(info, data, seenStreamToolCalls, &streamFunctionCallNames)
			for _, name := range streamFunctionCallNames {
				info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
			}
			streamFunctionCallNames = streamFunctionCallNames[:0]
			if usage := state.Usage(); usage != nil && usage.TotalTokens > 0 {
				committedUsage = usage
			}
		}
	}, helper.WithFirstResponsePredicate(hasOpenAIStreamOutput))

	info.StreamStatus.RequireTerminal()
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}

	if streamErr != nil {
		markFailed()
		if hasOutputDelta || (committedUsage != nil && committedUsage.TotalTokens > 0) {
			usage := committedUsage
			if usage == nil || usage.TotalTokens == 0 {
				usage = service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
			}
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, streamErr)
			return usage, nil
		}
		return nil, streamErr
	}

	usage := state.Usage()
	noUpstreamUsage := usage == nil || usage.TotalTokens == 0
	if upstreamFailure != nil {
		markFailed()
		if noUpstreamUsage && state.UsageText() == "" {
			// Nothing was delivered. If response.failed never made it onto the
			// wire, Relay still has to surface this error. Once it is on the wire,
			// a nil error stops Relay from appending another error and [DONE],
			// and ResponseFailed with empty usage is what makes the charge refundable.
			if !responseFailedWritten {
				return nil, upstreamFailure
			}
			openAIErr := upstreamFailure.ToOpenAIError()
			code := string(upstreamFailure.GetErrorCode())
			if code != "" || openAIErr.Type != "" || upstreamFailure.StatusCode != 0 {
				info.StreamStatus.MarkFailed(code, openAIErr.Type, upstreamFailure.StatusCode)
			}
			return &dto.Usage{}, nil
		}
		if !hasOutputDelta && (committedUsage == nil || committedUsage.TotalTokens == 0) {
			if !responseFailedWritten {
				return nil, upstreamFailure
			}
			return &dto.Usage{}, nil
		}
		if committedUsage != nil && committedUsage.TotalTokens > 0 {
			return committedUsage, nil
		}
		return service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens()), nil
	}
	if info.StreamStatus.CutOff() {
		markFailed()
		if !hasOutputDelta && (committedUsage == nil || committedUsage.TotalTokens == 0) {
			if requestContextErr() != nil {
				return nil, types.NewOpenAIError(fmt.Errorf("upstream stream ended before a terminal event"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			return nil, helper.UpstreamStreamCutOffError()
		}
		if committedUsage != nil && committedUsage.TotalTokens > 0 {
			usage = committedUsage
			service.EstimateForwardedOutput(info, info.Generation.Usage, deliveredText.String)
		} else {
			usage = service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		}
		helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, helper.UpstreamStreamCutOffError())
		return usage, nil
	}
	if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		if !hasOutputDelta && (committedUsage == nil || committedUsage.TotalTokens == 0) {
			markFailed()
			return nil, types.NewOpenAIError(fmt.Errorf("request context done: %w", requestContextErr()), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		if committedUsage != nil && committedUsage.TotalTokens > 0 {
			service.EstimateForwardedOutput(info, info.Generation.Usage, deliveredText.String)
			return committedUsage, nil
		}
		return service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens()), nil
	}
	if noUpstreamUsage {
		// UsageText is recorded when the converter builds an event, before the
		// write. Settlement uses only text whose flush succeeded.
		usage = service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		state.SetUsage(usage)
	} else {
		service.EstimateForwardedOutput(info, info.Generation.Usage, deliveredText.String)
	}

	finalResults, err := service.FinalizeStreamResponse(c, info, state)
	if err == nil && noUpstreamUsage {
		pending := deliveredText.String()
		for _, result := range finalResults {
			event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
			if !ok {
				continue
			}
			switch event.Type {
			case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
				pending += event.Payload.Delta
			}
		}
		usage = service.ResponseText2Usage(c, pending, info.UpstreamModelName, info.GetEstimatePromptTokens())
		state.SetUsage(usage)
		completedUsage := relayconvert.UsageFromChatUsage(usage)
		for _, result := range finalResults {
			event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
			if !ok || event.Payload.Response == nil {
				continue
			}
			if event.Type == "response.completed" || event.Type == "response.incomplete" {
				event.Payload.Response.Usage = completedUsage
			}
		}
	}
	if err != nil {
		markFailed()
		if deliveredEvent {
			if !hasOutputDelta && noUpstreamUsage {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
				return &dto.Usage{}, nil
			}
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
			return usage, nil
		}
		if failResponsesStream(err) {
			return usage, streamErr
		}
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	for _, result := range finalResults {
		event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
		if !ok {
			markFailed()
			typeErr := types.NewOpenAIError(fmt.Errorf("expected OAI responses stream event, got %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
			if deliveredEvent {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, typeErr)
				if !hasOutputDelta && noUpstreamUsage {
					return &dto.Usage{}, nil
				}
				return usage, nil
			}
			return nil, typeErr
		}
		if !sendEvent(event) {
			clientGone := info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone || requestContextErr() != nil
			markFailed()
			if !hasOutputDelta && (committedUsage == nil || committedUsage.TotalTokens == 0) {
				if streamErr != nil {
					return nil, streamErr
				}
				if clientGone {
					return nil, types.NewOpenAIError(fmt.Errorf("request context done: %w", requestContextErr()), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				}
				return nil, helper.UpstreamStreamCutOffError()
			}
			if noUpstreamUsage {
				usage = service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
			}
			protocolErr := streamErr
			if protocolErr == nil {
				protocolErr = helper.UpstreamStreamCutOffError()
			}
			if !clientGone {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, protocolErr)
			}
			return usage, nil
		}
	}
	if noUpstreamUsage {
		usage = service.ResponseText2Usage(c, deliveredText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		state.SetUsage(usage)
	} else {
		service.EstimateForwardedOutput(info, info.Generation.Usage, deliveredText.String)
	}

	return usage, nil
}

// stopStream ends a converted stream from the scanner callback. A nil
// streamErr (the stream stops because the client went away) must reach
// StreamResult.Stop as an untyped nil; a typed nil *NewAPIError is a non-nil
// error that StreamResult would record as a failure and dereference.
func stopStream(sr *helper.StreamResult, streamErr *types.NewAPIError) {
	if streamErr == nil {
		sr.Stop(nil)
		return
	}
	sr.Stop(streamErr)
}
