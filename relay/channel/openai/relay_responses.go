package openai

import (
	"fmt"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func OaiResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	// read response body
	var responsesResponse dto.OpenAIResponsesResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	err = common.Unmarshal(responseBody, &responsesResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if oaiError := responsesResponse.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}

	info.ObserveResponseModel(responsesResponse.Model)
	responseBody = rewriteSGLangResponsesCreatedAt(info, responseBody, "created_at", responsesResponse.CreatedAt)

	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	// compute usage
	usage := &dto.Usage{}
	service.ApplyResponsesUsage(usage, responsesResponse.Usage)
	// Count actual tool invocations from Output (not tool declarations).
	for _, output := range responsesResponse.Output {
		switch output.Type {
		case dto.BuildInCallWebSearchCall:
			info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		case dto.BuildInCallFileSearchCall:
			info.CountBillableToolCall(dto.BuildInCallFileSearchCall, "")
		case dto.BuildInCallFunctionCall:
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, output.Name)
		}
	}
	info.ApplyVendorToolUsage(responseBody)

	imageCounter := &relaycommon.ImageGenerationCallCounter{}
	for i := range responsesResponse.Output {
		imageCounter.Observe(&responsesResponse.Output[i], &i)
	}
	imageCounter.Commit(info)

	return usage, nil
}

func OaiResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse)
	}

	defer service.CloseResponseBodyGracefully(resp)

	accumulator := service.NewResponsesUsageAccumulator(info)
	var failedFrameWrite *types.NewAPIError
	var undeliveredWrite *types.NewAPIError
	deliveredOutput := false

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {

		// 检查当前数据是否包含 completed 状态和 usage 信息
		var streamResponse dto.ResponsesStreamResponse
		if err := common.UnmarshalJsonStr(data, &streamResponse); err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal stream response: %s", err.Error()))
			sr.Error(err)
			return
		}
		if streamResponse.Response != nil {
			data = string(rewriteSGLangResponsesCreatedAt(info, []byte(data), "response.created_at", streamResponse.Response.CreatedAt))
		}
		failureEvent := streamResponse.Type == "response.failed" || streamResponse.Type == "response.error" || streamResponse.Type == "error"
		writeErr := helper.ResponseChunkData(c, streamResponse, data)
		if writeErr != nil || !helper.ResponseFrameWritten(writeErr) {
			clientGone := c != nil && c.Request != nil && c.Request.Context().Err() != nil
			if clientGone && info.StreamStatus != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, writeErr)
			}
			sr.Stop(writeErr)
			var apiErr *types.NewAPIError
			if clientGone {
				apiErr = types.NewOpenAIError(writeErr, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			} else {
				apiErr = types.NewOpenAIError(writeErr, types.ErrorCodeBadResponse, http.StatusBadGateway)
			}
			if failureEvent {
				failedFrameWrite = apiErr
			} else {
				undeliveredWrite = apiErr
			}
			return
		}
		// Usage, image commits, and completion are recorded only after the
		// frame has been flushed. A buffered frame whose flush failed is not
		// delivered, even when the event and data lines were written.
		accumulator.Observe(&streamResponse, common.StringToByteSlice(data))
		if !failureEvent {
			deliveredOutput = true
		}
		if (streamResponse.Type == "response.completed" || streamResponse.Type == "response.done") &&
			streamResponse.Response != nil && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) {
			sr.Done()
		}
	})

	info.StreamStatus.RequireTerminal()
	clientGone := info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone ||
		(c != nil && c.Request != nil && c.Request.Context().Err() != nil)
	// A frame that never fully reached the client, and no earlier event did,
	// is still an error: Relay refunds the pre-consume. A partial SSE line
	// does not count. Events already written keep the usage observed from
	// those events and must not refund the hold.
	if !deliveredOutput {
		if failedFrameWrite != nil {
			if clientGone && !types.IsSkipRetryError(failedFrameWrite) {
				return nil, types.NewOpenAIError(failedFrameWrite, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			return nil, failedFrameWrite
		}
		if undeliveredWrite != nil {
			info.StreamStatus.MarkResponseFailed()
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
			}
			if clientGone && !types.IsSkipRetryError(undeliveredWrite) {
				return nil, types.NewOpenAIError(undeliveredWrite, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			return nil, undeliveredWrite
		}
	}
	// Finish marks a missing terminal as failed, so read the transport outcome first.
	cutOff := info.StreamStatus.CutOff()
	if (cutOff || (clientGone && !info.StreamStatus.ResponseFailed())) && !deliveredOutput {
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		if clientGone {
			reqErr := info.StreamStatus.EndError
			if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
				reqErr = c.Request.Context().Err()
			}
			if reqErr == nil {
				reqErr = fmt.Errorf("upstream stream ended before a terminal event")
			}
			return nil, types.NewOpenAIError(reqErr, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		return nil, helper.UpstreamStreamCutOffError()
	}
	usage := accumulator.Finish()
	common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	if cutOff || (undeliveredWrite != nil && deliveredOutput) {
		format := info.RelayFormat
		if format == "" {
			format = types.RelayFormatOpenAIResponses
		}
		protocolErr := helper.UpstreamStreamCutOffError()
		if undeliveredWrite != nil {
			protocolErr = undeliveredWrite
		}
		if !clientGone {
			helper.WriteStreamProtocolError(c, format, protocolErr)
		}
		outcome := info.StreamStatus.ResponseOutcome()
		if outcome != string(relaycommon.ResponseOutcomeCompleted) && outcome != string(relaycommon.ResponseOutcomeIncomplete) {
			info.StreamStatus.MarkResponseFailed()
		}
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		return usage, nil
	}
	return usage, nil
}

func rewriteSGLangResponsesCreatedAt(info *relaycommon.RelayInfo, payload []byte, path string, createdAt dto.IntValue) []byte {
	if info.GetChannelType() != constant.ChannelTypeSGLang {
		return payload
	}
	if !ojson.GetBytes(payload, path).Exists() {
		return payload
	}
	patched, err := ojson.SetBytes(payload, path, int(createdAt))
	if err != nil {
		return payload
	}
	return patched
}
