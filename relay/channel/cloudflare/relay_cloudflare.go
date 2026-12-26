package cloudflare

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
)

func convertCf2CompletionsRequest(textRequest dto.GeneralOpenAIRequest) *CfRequest {
	p, _ := textRequest.Prompt.(string)
	return &CfRequest{
		Prompt:      p,
		MaxTokens:   textRequest.GetMaxTokens(),
		Stream:      lo.FromPtrOr(textRequest.Stream, false),
		Temperature: textRequest.Temperature,
	}
}

func cfStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*types.NewAPIError, *dto.Usage) {
	if resp == nil || resp.Body == nil {
		return types.NewError(errors.New("invalid response"), types.ErrorCodeBadResponseBody), nil
	}
	defer service.CloseResponseBodyGracefully(resp)

	scanner := helper.NewStreamScanner(resp.Body)
	defer helper.TrackGenerationStream(c, info, scanner)()
	scanner.Split(bufio.ScanLines)

	helper.SetEventStreamHeaders(c)
	id := helper.GetResponseID(c)
	var responseText string
	isFirst := true
	sawTerminal := false
	var writeErr error
	clientCanceled := c != nil && c.Request != nil && c.Request.Context().Err() != nil

	for !clientCanceled && scanner.Scan() {
		if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
			clientCanceled = true
			break
		}
		data := scanner.Text()
		if len(data) < len("data: ") {
			continue
		}
		data = strings.TrimPrefix(data, "data: ")
		data = strings.TrimSuffix(data, "\r")

		if data == "[DONE]" {
			sawTerminal = true
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
			break
		}

		openai.ObserveChatStreamOutcome(info, data)
		var response dto.ChatCompletionsStreamResponse
		err := common.UnmarshalJsonStr(data, &response)
		if err != nil {
			logger.LogError(c, common.LogText("error_unmarshalling_stream_response: %s", err.Error()))
			continue
		}
		var deliveredText string
		for _, choice := range response.Choices {
			choice.Delta.Role = "assistant"
			deliveredText += choice.Delta.GetContentString()
		}
		response.Id = id
		response.Model = info.UpstreamModelName
		err = helper.ObjectData(c, response)
		if err != nil {
			logger.LogError(c, common.LogText("error_rendering_stream_response: %s", err.Error()))
			writeErr = err
			info.Generation.DownstreamStopped = true
			if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
				clientCanceled = true
			}
			break
		}
		responseText += deliveredText
		if isFirst {
			isFirst = false
			info.FirstResponseTime = time.Now()
		}
	}

	if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
		clientCanceled = true
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		logger.LogError(c, common.LogText("error_scanning_stream_response: %s", scanErr.Error()))
	}
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.RequireTerminal()
	switch {
	case clientCanceled:
		cancelErr := writeErr
		if cancelErr == nil {
			cancelErr = scanErr
		}
		if cancelErr == nil && c != nil && c.Request != nil {
			cancelErr = c.Request.Context().Err()
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, cancelErr)
	case writeErr != nil:
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, writeErr)
		info.StreamStatus.MarkFailed(string(types.ErrorCodeBadResponseBody), "server_error", http.StatusBadGateway)
	case sawTerminal:
		if info.Generation.HasOutput || responseText != "" {
			info.StreamStatus.MarkCompleted()
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
	case scanErr != nil:
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, scanErr)
	default:
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	}
	if c != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	// A usage frame is itself a body write. Emitting it before the cutoff
	// check makes an empty failed stream look delivered and keeps the hold.
	if clientCanceled || writeErr != nil || info.StreamStatus.CutOff() {
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		if responseText == "" {
			if clientCanceled {
				err := writeErr
				if err == nil && c != nil && c.Request != nil {
					err = c.Request.Context().Err()
				}
				if err == nil {
					err = errors.New("client disconnected before the response was written")
				}
				return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry()), nil
			}
			if !helper.ResponseBodyStarted(c) {
				return helper.UpstreamStreamCutOffError(), nil
			}
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, helper.UpstreamStreamCutOffError())
			return nil, &dto.Usage{}
		}
		if !clientCanceled {
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, helper.UpstreamStreamCutOffError())
		}
		return nil, service.ResponseText2Usage(c, responseText, info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	usage := service.ResponseText2Usage(c, responseText, info.UpstreamModelName, info.GetEstimatePromptTokens())
	if info.ShouldIncludeUsage {
		usageResponse := helper.GenerateFinalUsageResponse(id, info.StartTime.Unix(), info.UpstreamModelName, *usage)
		if err := helper.ObjectData(c, usageResponse); err != nil {
			logger.LogError(c, common.LogText("error_rendering_final_usage_response: %s", err.Error()))
		}
	}
	if helper.EndOpenAIStream(c, info, nil) && !helper.ResponseBodyStarted(c) {
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		return helper.UpstreamStreamCutOffError(), nil
	}

	return nil, usage
}

func cfHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*types.NewAPIError, *dto.Usage) {
	defer service.CloseResponseBodyGracefully(resp)
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}
	var response dto.TextResponse
	err = common.Unmarshal(responseBody, &response)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}
	openai.ObserveChatOutcome(c, info, responseBody, response.Choices, &response.Usage)
	response.Model = info.UpstreamModelName
	var responseText string
	for _, choice := range response.Choices {
		responseText += choice.Message.StringContent()
	}
	usage := service.ResponseText2Usage(c, responseText, info.UpstreamModelName, info.GetEstimatePromptTokens())
	response.Usage = *usage
	response.Id = helper.GetResponseID(c)
	jsonResponse, err := common.Marshal(response)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, _ = c.Writer.Write(jsonResponse)
	return nil, usage
}

func cfSTTHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*types.NewAPIError, *dto.Usage) {
	defer service.CloseResponseBodyGracefully(resp)
	var cfResp CfAudioResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}
	err = common.Unmarshal(responseBody, &cfResp)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}

	audioResp := &dto.AudioResponse{
		Text: cfResp.Result.Text,
	}

	jsonResponse, err := common.Marshal(audioResp)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, _ = c.Writer.Write(jsonResponse)

	usage := service.ResponseText2Usage(c, cfResp.Result.Text, info.UpstreamModelName, info.GetEstimatePromptTokens())
	return nil, usage
}
