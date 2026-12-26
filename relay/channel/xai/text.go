package xai

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func streamResponseXAI2OpenAI(xAIResp *dto.ChatCompletionsStreamResponse, usage *dto.Usage) *dto.ChatCompletionsStreamResponse {
	if xAIResp == nil {
		return nil
	}
	if xAIResp.Usage != nil {
		xAIResp.Usage.CompletionTokens = usage.CompletionTokens
	}
	openAIResp := &dto.ChatCompletionsStreamResponse{
		Id:      xAIResp.Id,
		Object:  xAIResp.Object,
		Created: xAIResp.Created,
		Model:   xAIResp.Model,
		Choices: xAIResp.Choices,
		Usage:   xAIResp.Usage,
	}

	return openAIResp
}

func xAIStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	usage := &dto.Usage{}
	var responseTextBuilder strings.Builder
	var toolCount int
	var containStreamUsage bool
	var hasDeliveredOutput bool
	var writeErr error

	helper.SetEventStreamHeaders(c)
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.RequireTerminal()

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var xAIResp *dto.ChatCompletionsStreamResponse
		if err := common.UnmarshalJsonStr(data, &xAIResp); err != nil {
			common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
			sr.Error(err)
			return
		}

		openai.ObserveChatStreamOutcome(info, data)
		// 把 xAI 的usage转换为 OpenAI 的usage
		frameUsage := *usage
		if xAIResp.Usage != nil {
			frameUsage.PromptTokens = xAIResp.Usage.PromptTokens
			frameUsage.TotalTokens = xAIResp.Usage.TotalTokens
			frameUsage.CompletionTokens = max(frameUsage.TotalTokens-frameUsage.PromptTokens, 0)
			frameUsage.PromptTokensDetails = xAIResp.Usage.PromptTokensDetails
			frameUsage.CompletionTokenDetails = xAIResp.Usage.CompletionTokenDetails
		}
		openaiResponse := streamResponseXAI2OpenAI(xAIResp, &frameUsage)
		if err := helper.ObjectData(c, openaiResponse); err != nil {
			common.SysLog(err.Error())
			writeErr = err
			info.Generation.DownstreamStopped = true
			sr.Stop(err)
			return
		}
		*usage = frameUsage
		if xAIResp.Usage != nil {
			containStreamUsage = true
		}
		if openaiResponse != nil {
			for _, choice := range openaiResponse.Choices {
				if choice.Delta.GetContentString() != "" ||
					choice.Delta.GetReasoningContent() != "" ||
					len(choice.Delta.ToolCalls) > 0 ||
					len(choice.Delta.Annotations) > 0 {
					hasDeliveredOutput = true
				}
				if choice.FinishReason != nil && *choice.FinishReason != "" {
					info.StreamStatus.MarkCompleted()
				}
			}
			_ = openai.ProcessStreamResponse(*openaiResponse, &responseTextBuilder, &toolCount)
		}
	})

	if info.StreamStatus != nil {
		info.StreamStatus.RequireTerminal()
	}
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	var reqCtxErr error
	if c != nil && c.Request != nil {
		reqCtxErr = c.Request.Context().Err()
	}
	clientGone := reqCtxErr != nil || (info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone)
	wasCutOff := info.StreamStatus != nil && info.StreamStatus.CutOff()
	responseFailed := info.StreamStatus != nil && info.StreamStatus.ResponseFailed()
	hasErrors := info.StreamStatus != nil && info.StreamStatus.HasErrors()
	handlerStopped := info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonHandlerStop
	failed := wasCutOff || responseFailed || hasErrors || handlerStopped
	if clientGone || failed {
		if info.StreamStatus != nil {
			info.StreamStatus.MarkResponseFailed()
		}
		if !hasDeliveredOutput {
			if clientGone {
				if reqCtxErr == nil {
					reqCtxErr = errors.New("client disconnected before response output")
				}
				return nil, types.NewError(reqCtxErr, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			if writeErr != nil {
				return nil, types.NewError(writeErr, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			cutOffErr := helper.UpstreamStreamCutOffError()
			// When NoChargeEmptyFailure is off and headers/events were already sent on a
			// bare upstream cut-off, emit a protocol error and return usage so settlement
			// charges upstream prompt tokens instead of unconditionally refunding.
			if info.ChannelMeta != nil && !info.ChannelSetting.NoChargeEmptyFailure &&
				helper.ResponseBodyStarted(c) && wasCutOff && !responseFailed && !hasErrors && !handlerStopped {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, cutOffErr)
				if !containStreamUsage {
					usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
					usage.CompletionTokens += toolCount * 7
				}
				return usage, nil
			}
			return nil, cutOffErr
		}
	}
	if !containStreamUsage {
		usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += toolCount * 7
	}
	if clientGone || writeErr != nil {
		return usage, nil
	}
	if helper.EndOpenAIStream(c, info, nil) && !helper.ResponseBodyStarted(c) {
		return nil, helper.UpstreamStreamCutOffError()
	}
	return usage, nil
}

func xAIHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	var xaiResponse ChatCompletionResponse
	err = common.Unmarshal(responseBody, &xaiResponse)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	openai.ObserveChatOutcome(c, info, responseBody, xaiResponse.Choices, xaiResponse.Usage)
	if xaiResponse.Usage != nil {
		xaiResponse.Usage.CompletionTokens = max(xaiResponse.Usage.TotalTokens-xaiResponse.Usage.PromptTokens, 0)
		xaiResponse.Usage.CompletionTokenDetails.TextTokens = max(xaiResponse.Usage.CompletionTokens-xaiResponse.Usage.CompletionTokenDetails.ReasoningTokens, 0)
	}

	// new body
	encodeJson, err := common.Marshal(xaiResponse)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}

	service.IOCopyBytesGracefully(c, resp, encodeJson)

	if xaiResponse.Usage != nil {
		return xaiResponse.Usage, nil
	}
	// 缺少 usage 时，已交付的内容仍要计费。估算只用于结算，保留响应里的 null。
	if !info.Generation.HasOutput && info.Generation.JSONUnfinished {
		return &dto.Usage{}, nil
	}
	var output strings.Builder
	for _, choice := range xaiResponse.Choices {
		output.WriteString(choice.Message.StringContent())
		output.WriteString(choice.Message.GetReasoningContent())
		for _, tool := range choice.Message.ParseToolCalls() {
			output.WriteString(tool.Function.Name)
			output.WriteString(tool.Function.Arguments)
		}
	}
	return service.ResponseText2Usage(c, output.String(), info.UpstreamModelName, info.GetEstimatePromptTokens()), nil
}
