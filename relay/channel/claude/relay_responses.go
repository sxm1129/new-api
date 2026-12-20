package claude

import (
	"fmt"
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

func ClaudeResponsesStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	responseID := helper.GetResponseID(c)
	created := common.GetTimestamp()
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatClaude, types.RelayFormatOpenAIResponses, relayconvert.ResponseStreamOptions{
		ID:                 responseID,
		Model:              info.UpstreamModelName,
		Created:            created,
		EmitSequenceNumber: true,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	hostedBridge := relayconvert.NewClaudeHostedStreamBridge()

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   responseID,
		Created:      created,
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	var streamErr *types.NewAPIError
	// streamFailed means a Responses-native terminal error was sent successfully.
	// In that case the scanner stops without a transport error and any genuinely
	// delivered partial upstream output remains billable.
	streamFailed := false
	hasDeliveredOutput := false

	stopResponsesStream := func(sr *helper.StreamResult, apiErr *types.NewAPIError) {
		if apiErr == nil {
			sr.Stop(nil)
			return
		}
		sr.Stop(apiErr)
	}
	sendResponsesEvent := func(eventType string, payload dto.ResponsesStreamResponse) bool {
		payload.Type = eventType
		data, err := common.Marshal(payload)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
			return false
		}
		if err := helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: eventType}, string(data)); err != nil {
			if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
				if info.StreamStatus != nil {
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
				}
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			} else {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			}
			return false
		}
		return true
	}
	sendResult := func(result relayconvert.ResponseResult) bool {
		event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
		if !ok {
			streamErr = types.NewOpenAIError(
				fmt.Errorf("expected OpenAI Responses stream event, got %T", result.Value),
				types.ErrorCodeBadResponse,
				http.StatusInternalServerError,
			)
			return false
		}
		return sendResponsesEvent(event.Type, event.Payload)
	}
	failResponsesStream := func(err error, apiErr *types.NewAPIError) bool {
		failureResults, handled := state.FailResponsesStream("server_error", err.Error(), "")
		if !handled {
			return false
		}
		for _, result := range failureResults {
			if !sendResult(result) {
				return true
			}
		}
		streamFailed = true
		markStreamFailed(c, info, apiErr)
		return true
	}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var claudeResponse dto.ClaudeResponse
		if err := common.UnmarshalJsonStr(data, &claudeResponse); err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal Claude stream event: %s", err.Error()))
			unmarshalErr := types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			if failResponsesStream(err, unmarshalErr) {
				// A nil streamErr here is intentional: the protocol-level failure
				// event was delivered, so only the scanner needs to stop.
				stopResponsesStream(sr, streamErr)
				return
			}
			streamErr = unmarshalErr
			stopResponsesStream(sr, streamErr)
			return
		}
		if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
			claudeAPIErr := types.WithClaudeError(*claudeError, http.StatusInternalServerError)
			if failResponsesStream(fmt.Errorf("%s", claudeError.Message), claudeAPIErr) {
				stopResponsesStream(sr, streamErr)
				return
			}
			streamErr = claudeAPIErr
			stopResponsesStream(sr, streamErr)
			return
		}

		if claudeResponse.StopReason != "" {
			maybeMarkClaudeRefusal(c, info, claudeResponse.StopReason)
		}
		if claudeResponse.Delta != nil && claudeResponse.Delta.StopReason != nil {
			maybeMarkClaudeRefusal(c, info, *claudeResponse.Delta.StopReason)
		}
		if claudeResponse.Type == "message_start" && claudeResponse.Message != nil {
			info.ObserveResponseModel(claudeResponse.Message.Model)
			if claudeResponse.Message.Model != "" {
				info.UpstreamModelName = claudeResponse.Message.Model
			}
		}
		hostedEvents, consumed, err := hostedBridge.Convert(&claudeResponse, state)
		if err != nil {
			convertAPIErr := types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			if failResponsesStream(err, convertAPIErr) {
				stopResponsesStream(sr, streamErr)
				return
			}
			streamErr = convertAPIErr
			stopResponsesStream(sr, streamErr)
			return
		}
		for _, event := range hostedEvents {
			if !sendResponsesEvent(event.Type, event.Payload) {
				stopResponsesStream(sr, streamErr)
				return
			}
		}
		if consumed {
			FormatClaudeResponseInfo(&claudeResponse, nil, claudeInfo)
			chunkDeliversOutput := observeClaudeDeliveredOutput(&claudeResponse, claudeInfo)
			countClaudeStreamBillableTools(info, &claudeResponse)
			if claudeResponse.Type == "message_stop" {
				info.StreamStatus.MarkCompleted()
			}
			if chunkDeliversOutput && len(hostedEvents) > 0 {
				hasDeliveredOutput = true
			}
			return
		}

		results, err := service.ConvertStreamResponseChunk(c, info, state, &claudeResponse)
		if err != nil {
			convertAPIErr := types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			if failResponsesStream(err, convertAPIErr) {
				stopResponsesStream(sr, streamErr)
				return
			}
			streamErr = convertAPIErr
			stopResponsesStream(sr, streamErr)
			return
		}
		for _, result := range results {
			if !sendResult(result) {
				stopResponsesStream(sr, streamErr)
				return
			}
		}
		FormatClaudeResponseInfo(&claudeResponse, nil, claudeInfo)
		chunkDeliversOutput := observeClaudeDeliveredOutput(&claudeResponse, claudeInfo)
		countClaudeStreamBillableTools(info, &claudeResponse)
		if claudeResponse.Type == "message_stop" {
			info.StreamStatus.MarkCompleted()
		}
		if chunkDeliversOutput && len(results) > 0 {
			hasDeliveredOutput = true
		}
	})
	info.StreamStatus.RequireTerminal()
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	if streamErr != nil {
		if hasDeliveredOutput && info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
			FinalizeStreamUsage(c, info, claudeInfo)
			return claudeInfo.Usage, nil
		}
		markStreamFailed(c, info, streamErr)
		// Output already sent to the client must be settled. An error return
		// skips settlement and refunds the whole pre-consume.
		if hasDeliveredOutput {
			FinalizeStreamUsage(c, info, claudeInfo)
			return claudeInfo.Usage, nil
		}
		return nil, streamErr
	}
	if streamFailed {
		if !hasDeliveredOutput {
			// response.failed is already on the wire. A non-nil error makes
			// Relay append another error and [DONE] and refunds the hold.
			// Zero usage keeps that delivered failure on the settlement path.
			return &dto.Usage{}, nil
		}
		FinalizeStreamUsage(c, info, claudeInfo)
		return claudeInfo.Usage, nil
	}
	if info.StreamStatus != nil && info.StreamStatus.CutOff() {
		cutOffErr := helper.UpstreamStreamCutOffError()
		if !hasDeliveredOutput {
			markStreamFailed(c, info, cutOffErr)
			return nil, cutOffErr
		}
		FinalizeStreamUsage(c, info, claudeInfo)
		helper.WriteStreamProtocolError(c, types.RelayFormatOpenAIResponses, cutOffErr)
		return claudeInfo.Usage, nil
	}
	if info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		if !hasDeliveredOutput {
			cancelErr := types.NewOpenAIError(fmt.Errorf("client disconnected before response output"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			markStreamFailed(c, info, cancelErr)
			return nil, cancelErr
		}
		FinalizeStreamUsage(c, info, claudeInfo)
		return claudeInfo.Usage, nil
	}

	HandleStreamFinalResponse(c, info, claudeInfo)
	openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
	state.SetUsage(&openAIUsage)
	finalResults, err := service.FinalizeStreamResponse(c, info, state)
	if err != nil {
		finalAPIErr := types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
		if failResponsesStream(err, finalAPIErr) && streamFailed {
			if !hasDeliveredOutput {
				return &dto.Usage{}, nil
			}
			FinalizeStreamUsage(c, info, claudeInfo)
			return claudeInfo.Usage, nil
		}
		if hasDeliveredOutput {
			FinalizeStreamUsage(c, info, claudeInfo)
			return claudeInfo.Usage, nil
		}
		return nil, finalAPIErr
	}
	for _, result := range finalResults {
		if !sendResult(result) {
			if hasDeliveredOutput {
				FinalizeStreamUsage(c, info, claudeInfo)
				return claudeInfo.Usage, nil
			}
			// Nothing reached the client and response.failed was not fully
			// written (streamFailed is still false). Surface the write error.
			if streamErr == nil {
				streamErr = types.NewOpenAIError(fmt.Errorf("failed to write the responses stream"), types.ErrorCodeBadResponse, http.StatusBadGateway)
			}
			markStreamFailed(c, info, streamErr)
			return nil, streamErr
		}
	}
	return claudeInfo.Usage, nil
}
