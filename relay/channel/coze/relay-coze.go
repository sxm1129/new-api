package coze

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
)

func convertCozeChatRequest(c *gin.Context, request dto.GeneralOpenAIRequest) *CozeChatRequest {
	var messages []CozeEnterMessage
	// 将 request的messages的role为user的content转换为CozeMessage
	for _, message := range request.Messages {
		if message.Role == "user" {
			messages = append(messages, CozeEnterMessage{
				Role:    "user",
				Content: message.Content,
				// TODO: support more content type
				ContentType: "text",
			})
		}
	}
	user := request.User
	if len(user) == 0 {
		user = json.RawMessage(helper.GetResponseID(c))
	}
	cozeRequest := &CozeChatRequest{
		BotId:              c.GetString("bot_id"),
		UserId:             user,
		AdditionalMessages: messages,
		Stream:             lo.FromPtrOr(request.Stream, false),
	}
	return cozeRequest
}

func cozeChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(errors.New("invalid response"), types.ErrorCodeBadResponseBody)
	}
	defer service.CloseResponseBodyGracefully(resp)
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	// convert coze response to openai response
	var response dto.TextResponse
	var cozeResponse CozeChatDetailResponse
	response.Model = info.UpstreamModelName
	err = common.Unmarshal(responseBody, &cozeResponse)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if cozeResponse.Code != 0 {
		return nil, types.NewError(errors.New(cozeResponse.Msg), types.ErrorCodeBadResponseBody)
	}
	// 从上下文获取 usage
	var usage dto.Usage
	usage.PromptTokens = c.GetInt("coze_input_count")
	usage.CompletionTokens = c.GetInt("coze_output_count")
	usage.TotalTokens = c.GetInt("coze_token_count")
	response.Usage = usage
	response.Id = helper.GetResponseID(c)

	var responseContent json.RawMessage
	for _, data := range cozeResponse.Data {
		if data.Type == "answer" {
			responseContent = data.Content
			response.Created = data.CreatedAt
		}
	}
	// 添加 response.Choices
	response.Choices = []dto.OpenAITextResponseChoice{
		{
			Index:        0,
			Message:      dto.Message{Role: "assistant", Content: responseContent},
			FinishReason: "stop",
		},
	}
	jsonResponse, err := common.Marshal(response)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, _ = c.Writer.Write(jsonResponse)

	return &usage, nil
}

func cozeChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(errors.New("invalid response"), types.ErrorCodeBadResponseBody)
	}
	defer service.CloseResponseBodyGracefully(resp)
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.RequireTerminal()
	scanner := helper.NewStreamScanner(resp.Body)
	scanner.Split(bufio.ScanLines)
	helper.SetEventStreamHeaders(c)
	id := helper.GetResponseID(c)
	var responseText string
	var eventErr error
	sawCompleted := false
	clientCanceled := c != nil && c.Request != nil && c.Request.Context().Err() != nil

	var currentEvent string
	var currentData string
	var usage = &dto.Usage{}

	for !clientCanceled && scanner.Scan() {
		if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
			clientCanceled = true
			break
		}
		line := scanner.Text()

		if line == "" {
			if currentEvent != "" && currentData != "" {
				// handle last event
				if err := handleCozeEvent(c, currentEvent, currentData, &responseText, usage, id, info, &sawCompleted); err != nil {
					eventErr = err
					break
				}
				currentEvent = ""
				currentData = ""
			}
			continue
		}

		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(line[6:])
			continue
		}

		if strings.HasPrefix(line, "data:") {
			currentData = strings.TrimSpace(line[5:])
			continue
		}
	}

	if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
		clientCanceled = true
	}

	// Last event
	if !clientCanceled && eventErr == nil && currentEvent != "" && currentData != "" {
		if err := handleCozeEvent(c, currentEvent, currentData, &responseText, usage, id, info, &sawCompleted); err != nil {
			eventErr = err
		}
	}

	promptTokens := c.GetInt("coze_input_count")
	if promptTokens == 0 {
		promptTokens = info.GetEstimatePromptTokens()
	}

	scanErr := scanner.Err()
	if scanErr != nil && eventErr == nil {
		eventErr = scanErr
	}
	if clientCanceled || (c != nil && c.Request != nil && c.Request.Context().Err() != nil) {
		clientCanceled = true
		if eventErr == nil {
			eventErr = c.Request.Context().Err()
		}
		if eventErr == nil {
			eventErr = context.Canceled
		}
	}
	if eventErr != nil || !sawCompleted {
		var apiErr *types.NewAPIError
		switch {
		case clientCanceled:
			apiErr = types.NewOpenAIError(eventErr, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, eventErr)
		case eventErr != nil:
			apiErr = types.NewError(eventErr, types.ErrorCodeBadResponseBody)
			if scanErr != nil && errors.Is(eventErr, scanErr) {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, scanErr)
			} else {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, eventErr)
			}
			info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
		default:
			apiErr = helper.UpstreamStreamCutOffError()
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
		}
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		if responseText == "" && usage.TotalTokens == 0 {
			if clientCanceled || !helper.ResponseBodyStarted(c) {
				return nil, apiErr
			}
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
			return &dto.Usage{}, nil
		}
		if usage.TotalTokens == 0 {
			usage = service.ResponseText2Usage(c, responseText, info.UpstreamModelName, promptTokens)
		}
		if !clientCanceled {
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
		}
		return usage, nil
	}
	info.StreamStatus.MarkCompleted()
	info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
	if c != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	helper.Done(c)

	if usage.TotalTokens == 0 {
		usage = service.ResponseText2Usage(c, responseText, info.UpstreamModelName, promptTokens)
	}

	return usage, nil
}

func handleCozeEvent(c *gin.Context, event string, data string, responseText *string, usage *dto.Usage, id string, info *relaycommon.RelayInfo, sawCompleted *bool) error {
	switch event {
	case "conversation.chat.completed":
		// 将 data 解析为 CozeChatResponseData
		var chatData CozeChatResponseData
		err := common.Unmarshal([]byte(data), &chatData)
		if err != nil {
			common.SysLog(common.LogText("error_unmarshalling_stream_response: %s", err.Error()))
			return err
		}
		if chatData.Status == "failed" || chatData.Status == "canceled" || chatData.Status == "requires_action" {
			if chatData.LastError.Message != "" {
				return fmt.Errorf("chat status %s: %d %s", chatData.Status, chatData.LastError.Code, chatData.LastError.Message)
			}
			return fmt.Errorf("chat status: %s", chatData.Status)
		}

		finishReason := "stop"
		stopResponse := helper.GenerateStopResponse(id, common.GetTimestamp(), info.UpstreamModelName, finishReason)
		if err := helper.ObjectData(c, stopResponse); err != nil {
			return err
		}

		usage.PromptTokens = chatData.Usage.InputCount
		usage.CompletionTokens = chatData.Usage.OutputCount
		usage.TotalTokens = chatData.Usage.TokenCount
		if sawCompleted != nil {
			*sawCompleted = true
		}
		return nil

	case "conversation.chat.failed", "conversation.chat.canceled", "conversation.chat.requires_action":
		var chatData CozeChatResponseData
		if err := common.Unmarshal([]byte(data), &chatData); err != nil {
			common.SysLog(common.LogText("error_unmarshalling_stream_response: %s", err.Error()))
			return err
		}
		if chatData.LastError.Message != "" {
			return fmt.Errorf("coze chat %s: %d %s", event, chatData.LastError.Code, chatData.LastError.Message)
		}
		return fmt.Errorf("coze chat %s: status=%s", event, chatData.Status)

	case "conversation.message.delta":
		// 将 data 解析为 CozeChatV3MessageDetail
		var messageData CozeChatV3MessageDetail
		err := common.Unmarshal([]byte(data), &messageData)
		if err != nil {
			common.SysLog(common.LogText("error_unmarshalling_stream_response: %s", err.Error()))
			return err
		}

		var content string
		err = common.Unmarshal(messageData.Content, &content)
		if err != nil {
			common.SysLog(common.LogText("error_unmarshalling_stream_response: %s", err.Error()))
			return err
		}
		if content == "" {
			return nil
		}

		openaiResponse := dto.ChatCompletionsStreamResponse{
			Id:      id,
			Object:  "chat.completion.chunk",
			Created: common.GetTimestamp(),
			Model:   info.UpstreamModelName,
		}

		choice := dto.ChatCompletionsStreamResponseChoice{
			Index: 0,
		}
		choice.Delta.SetContentString(content)
		openaiResponse.Choices = append(openaiResponse.Choices, choice)

		if err := helper.ObjectData(c, openaiResponse); err != nil {
			return err
		}
		*responseText += content
		return nil

	case "error":
		if info != nil && info.IsChannelTest {
			return nil
		}
		var errorData CozeError
		err := common.Unmarshal([]byte(data), &errorData)
		if err != nil {
			common.SysLog(common.LogText("error_unmarshalling_stream_response: %s", err.Error()))
			return err
		}

		common.SysLog(common.LogText("stream event error: %v %v", errorData.Code, errorData.Message))
		if errorData.Message != "" {
			return fmt.Errorf("coze stream error %d: %s", errorData.Code, errorData.Message)
		}
		return fmt.Errorf("coze stream error %d", errorData.Code)
	}
	return nil
}

func checkIfChatComplete(a *Adaptor, c *gin.Context, info *relaycommon.RelayInfo) (error, bool) {
	requestURL := fmt.Sprintf("%s/v3/chat/retrieve", info.ChannelBaseUrl)

	requestURL = requestURL + "?conversation_id=" + c.GetString("coze_conversation_id") + "&chat_id=" + c.GetString("coze_chat_id")
	// 将 conversationId和chatId作为参数发送get请求
	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return err, false
	}
	err = a.SetupRequestHeader(c, &req.Header, info)
	if err != nil {
		return err, false
	}

	resp, err := doRequest(req, info) // 调用 doRequest
	if err != nil {
		return err, false
	}
	if resp == nil { // 确保在 doRequest 失败时 resp 不为 nil 导致 panic
		return fmt.Errorf("resp is nil"), false
	}
	defer service.CloseResponseBodyGracefully(resp) // 确保响应体被关闭

	// 解析 resp 到 CozeChatResponse
	var cozeResponse CozeChatResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response body failed: %w", err), false
	}
	err = common.Unmarshal(responseBody, &cozeResponse)
	if err != nil {
		return fmt.Errorf("unmarshal response body failed: %w", err), false
	}
	if cozeResponse.Data.Status == "completed" {
		// 在上下文设置 usage
		c.Set("coze_token_count", cozeResponse.Data.Usage.TokenCount)
		c.Set("coze_output_count", cozeResponse.Data.Usage.OutputCount)
		c.Set("coze_input_count", cozeResponse.Data.Usage.InputCount)
		return nil, true
	} else if cozeResponse.Data.Status == "failed" || cozeResponse.Data.Status == "canceled" || cozeResponse.Data.Status == "requires_action" {
		return fmt.Errorf("chat status: %s", cozeResponse.Data.Status), false
	} else {
		return nil, false
	}
}

func getChatDetail(a *Adaptor, c *gin.Context, info *relaycommon.RelayInfo) (*http.Response, error) {
	requestURL := fmt.Sprintf("%s/v3/chat/message/list", info.ChannelBaseUrl)

	requestURL = requestURL + "?conversation_id=" + c.GetString("coze_conversation_id") + "&chat_id=" + c.GetString("coze_chat_id")
	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("new request failed: %w", err)
	}
	err = a.SetupRequestHeader(c, &req.Header, info)
	if err != nil {
		return nil, fmt.Errorf("setup request header failed: %w", err)
	}
	resp, err := doRequest(req, info)
	if err != nil {
		return nil, fmt.Errorf("do request failed: %w", err)
	}
	return resp, nil
}

func doRequest(req *http.Request, info *relaycommon.RelayInfo) (*http.Response, error) {
	client, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return nil, fmt.Errorf("new proxy http client failed: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil { // 增加对 client.Do(req) 返回错误的检查
		return nil, fmt.Errorf("client.Do failed: %w", err)
	}
	// _ = resp.Body.Close()
	return resp, nil
}
