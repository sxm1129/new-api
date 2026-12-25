package claude

import (
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func ClaudeResponsesStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	stream := NewStream(c, info)
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatClaude, types.RelayFormatOpenAIResponses, relayconvert.ResponseStreamOptions{
		ID:                 stream.ResponseId,
		Model:              stream.Model,
		Created:            stream.Created,
		EmitSequenceNumber: true,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	hostedBridge := relayconvert.NewClaudeHostedStreamBridge()
	var upstreamErr, writeErr *types.NewAPIError
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var claudeResponse dto.ClaudeResponse
		_, upstreamErr = stream.decodeEvent(c, info, data, &claudeResponse)
		if upstreamErr != nil {
			sr.Stop(upstreamErr)
			return
		}
		if info.HasChannelMeta() && claudeResponse.Type == "message_start" && claudeResponse.Message != nil && claudeResponse.Message.Model != "" {
			info.UpstreamModelName = claudeResponse.Message.Model
		}
		hostedEvents, consumed, err := hostedBridge.Convert(&claudeResponse, state)
		if err != nil {
			upstreamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			sr.Stop(upstreamErr)
			return
		}
		for _, event := range hostedEvents {
			if writeErr = stream.sendResponsesEvent(c, info, event); writeErr != nil {
				sr.Stop(writeErr)
				return
			}
		}
		if consumed {
			stream.acceptBlock(info, &claudeResponse)
			return
		}

		results, err := service.ConvertStreamResponseChunk(c, info, state, &claudeResponse)
		if err != nil {
			upstreamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			sr.Stop(upstreamErr)
			return
		}
		if writeErr = stream.sendResponsesResults(c, info, results); writeErr != nil {
			sr.Stop(writeErr)
			return
		}
		stream.acceptBlock(info, &claudeResponse)
	})
	info.StreamStatus.RequireTerminal()
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	if info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		info.Generation.DownstreamStopped = true
		if upstreamErr == nil && writeErr == nil {
			if !stream.sentOutput {
				cancelErr := types.NewOpenAIError(fmt.Errorf("client disconnected before response output"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				markStreamFailed(c, info, cancelErr)
				return nil, cancelErr
			}
			completeClaudeStreamUsage(c, info, stream.ClaudeResponseInfo)
			info.StreamStatus.MarkResponseFailed()
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
			return stream.Usage, nil
		}
	}
	if upstreamErr == nil && writeErr == nil && info.StreamStatus != nil && info.StreamStatus.CutOff() {
		upstreamErr = helper.UpstreamStreamCutOffError()
		info.StreamStatus.RecordError(upstreamErr.Error())
		markStreamFailed(c, info, upstreamErr)
	}
	if stream.sentOutput || upstreamErr == nil && writeErr == nil {
		completeClaudeStreamUsage(c, info, stream.ClaudeResponseInfo)
	}
	if upstreamErr == nil && writeErr == nil {
		usage := buildOpenAIStyleUsageFromClaudeUsage(stream.Usage)
		state.SetUsage(&usage)
		results, err := service.FinalizeStreamResponse(c, info, state)
		if err == nil {
			writeErr = stream.sendResponsesResults(c, info, results)
		} else {
			upstreamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			markStreamFailed(c, info, upstreamErr)
		}
	}

	if upstreamErr != nil {
		markStreamFailed(c, info, upstreamErr)
		if !stream.started || info.Generation.DownstreamStopped {
			if info.Generation.DownstreamStopped {
				types.ErrOptionWithSkipRetry()(upstreamErr)
			}
			if !stream.sentOutput {
				return nil, upstreamErr
			}
			return stream.Usage, nil
		}
		types.ErrOptionWithSkipRetry()(upstreamErr)
		results, handled := service.FailResponsesStream(c, state, upstreamErr)
		if !handled {
			return nil, upstreamErr
		}
		writeErr = stream.sendResponsesResults(c, info, results)
		if writeErr == nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		// A zero usage object can still incur a fixed charge. Return the
		// actual failure so the relay refunds the reservation.
		if !stream.sentOutput {
			return nil, upstreamErr
		}
	}
	if writeErr != nil {
		// A failed terminal write cannot undo output delivered earlier.
		markStreamFailed(c, info, writeErr)
		if !stream.sentOutput {
			return nil, writeErr
		}
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	return stream.Usage, nil
}

func (s *Stream) sendResponsesResults(c *gin.Context, info *relaycommon.RelayInfo, results []relayconvert.ResponseResult) *types.NewAPIError {
	for _, result := range results {
		event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
		if !ok {
			return types.NewOpenAIError(fmt.Errorf("expected OpenAI Responses stream event, got %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
		}
		if err := s.sendResponsesEvent(c, info, event); err != nil {
			return err
		}
	}
	return nil
}

func (s *Stream) sendResponsesEvent(c *gin.Context, info *relaycommon.RelayInfo, event relayconvert.ChatToResponsesStreamEvent) *types.NewAPIError {
	event.Payload.Type = event.Type
	data, err := common.Marshal(event.Payload)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ResponseChunkData(c, event.Payload, string(data)); err != nil {
		if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
			if info != nil && info.StreamStatus != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			}
			if info != nil {
				info.Generation.DownstreamStopped = true
			}
			return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	s.started = true
	// Text and reasoning items start as empty placeholders. Tool calls
	// carry their identity on the item itself, before the first argument.
	if event.Payload.Delta != "" {
		s.sentOutput = true
	}
	if item := event.Payload.Item; event.Type == dto.ResponsesOutputTypeItemAdded && item != nil && item.Type != "message" && item.Type != "reasoning" {
		s.sentOutput = true
	}
	return nil
}
