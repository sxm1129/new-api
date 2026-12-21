package xunfei

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// https://console.xfyun.cn/services/cbm
// https://www.xfyun.cn/doc/spark/Web.html

func requestOpenAI2Xunfei(request dto.GeneralOpenAIRequest, xunfeiAppId string, domain string) *XunfeiChatRequest {
	messages := make([]XunfeiMessage, 0, len(request.Messages))
	shouldCovertSystemMessage := !strings.HasSuffix(request.Model, "3.5")
	for _, message := range request.Messages {
		if message.Role == "system" && shouldCovertSystemMessage {
			messages = append(messages, XunfeiMessage{
				Role:    "user",
				Content: message.StringContent(),
			})
			messages = append(messages, XunfeiMessage{
				Role:    "assistant",
				Content: "Okay",
			})
		} else {
			messages = append(messages, XunfeiMessage{
				Role:    message.Role,
				Content: message.StringContent(),
			})
		}
	}
	xunfeiRequest := XunfeiChatRequest{}
	xunfeiRequest.Header.AppId = xunfeiAppId
	xunfeiRequest.Parameter.Chat.Domain = domain
	xunfeiRequest.Parameter.Chat.Temperature = request.Temperature
	xunfeiRequest.Parameter.Chat.TopK = lo.FromPtrOr(request.N, 0)
	xunfeiRequest.Parameter.Chat.MaxTokens = request.GetMaxTokens()
	xunfeiRequest.Payload.Message.Text = messages
	return &xunfeiRequest
}

func responseXunfei2OpenAI(response *XunfeiChatResponse) *dto.OpenAITextResponse {
	if len(response.Payload.Choices.Text) == 0 {
		response.Payload.Choices.Text = []XunfeiChatResponseTextItem{
			{
				Content: "",
			},
		}
	}
	choice := dto.OpenAITextResponseChoice{
		Index: 0,
		Message: dto.Message{
			Role:    "assistant",
			Content: response.Payload.Choices.Text[0].Content,
		},
		FinishReason: constant.FinishReasonStop,
	}
	fullTextResponse := dto.OpenAITextResponse{
		Object:  "chat.completion",
		Created: common.GetTimestamp(),
		Choices: []dto.OpenAITextResponseChoice{choice},
		Usage:   response.Payload.Usage.Text,
	}
	return &fullTextResponse
}

func streamResponseXunfei2OpenAI(xunfeiResponse *XunfeiChatResponse) *dto.ChatCompletionsStreamResponse {
	if len(xunfeiResponse.Payload.Choices.Text) == 0 {
		xunfeiResponse.Payload.Choices.Text = []XunfeiChatResponseTextItem{
			{
				Content: "",
			},
		}
	}
	var choice dto.ChatCompletionsStreamResponseChoice
	choice.Delta.SetContentString(xunfeiResponse.Payload.Choices.Text[0].Content)
	if xunfeiResponse.Payload.Choices.Status == 2 {
		choice.FinishReason = &constant.FinishReasonStop
	}
	response := dto.ChatCompletionsStreamResponse{
		Object:  "chat.completion.chunk",
		Created: common.GetTimestamp(),
		Model:   "SparkDesk",
		Choices: []dto.ChatCompletionsStreamResponseChoice{choice},
	}
	return &response
}

func buildXunfeiAuthUrl(hostUrl string, apiKey, apiSecret string) string {
	HmacWithShaToBase64 := func(algorithm, data, key string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(data))
		encodeData := mac.Sum(nil)
		return base64.StdEncoding.EncodeToString(encodeData)
	}
	ul, err := url.Parse(hostUrl)
	if err != nil {
		fmt.Println(err)
	}
	date := time.Now().UTC().Format(time.RFC1123)
	signString := []string{"host: " + ul.Host, "date: " + date, "GET " + ul.Path + " HTTP/1.1"}
	sign := strings.Join(signString, "\n")
	sha := HmacWithShaToBase64("hmac-sha256", sign, apiSecret)
	authUrl := fmt.Sprintf("hmac username=\"%s\", algorithm=\"%s\", headers=\"%s\", signature=\"%s\"", apiKey,
		"hmac-sha256", "host date request-line", sha)
	authorization := base64.StdEncoding.EncodeToString([]byte(authUrl))
	v := url.Values{}
	v.Add("host", ul.Host)
	v.Add("date", date)
	v.Add("authorization", authorization)
	callUrl := hostUrl + "?" + v.Encode()
	return callUrl
}

func xunfeiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, textRequest dto.GeneralOpenAIRequest, appId string, apiSecret string, apiKey string) (*dto.Usage, *types.NewAPIError) {
	reqCtx := context.Background()
	if c != nil && c.Request != nil {
		reqCtx = c.Request.Context()
	}
	streamCtx, cancel := context.WithCancel(reqCtx)
	defer cancel()

	domain, authUrl := getXunfeiAuthUrl(c, apiKey, apiSecret, textRequest.Model)
	dataChan, stopChan, errChan, err := xunfeiMakeRequest(streamCtx, textRequest, domain, authUrl, appId)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeDoRequestFailed)
	}
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.RequireTerminal()
	if c != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}

	helper.SetEventStreamHeaders(c)
	var (
		usage              dto.Usage
		sawTerminal        bool
		hasDeliveredOutput bool
		streamErr          error
		writeErr           error
	)
	c.Stream(func(w io.Writer) bool {
		select {
		case <-reqCtx.Done():
			return false
		case xunfeiResponse := <-dataChan:
			response := streamResponseXunfei2OpenAI(&xunfeiResponse)
			jsonResponse, err := common.Marshal(response)
			if err != nil {
				common.SysLog(common.LogText("error marshalling stream response: %s", err.Error()))
				streamErr = err
				return false
			}
			if err := helper.StringData(c, string(jsonResponse)); err != nil {
				common.SysLog(common.LogText("error sending stream response: %s", err.Error()))
				writeErr = err
				return false
			}
			usage.PromptTokens += xunfeiResponse.Payload.Usage.Text.PromptTokens
			usage.CompletionTokens += xunfeiResponse.Payload.Usage.Text.CompletionTokens
			usage.TotalTokens += xunfeiResponse.Payload.Usage.Text.TotalTokens
			if len(xunfeiResponse.Payload.Choices.Text) > 0 && xunfeiResponse.Payload.Choices.Text[0].Content != "" {
				hasDeliveredOutput = true
				info.SetFirstResponseTime()
			}
			return true
		case ok := <-stopChan:
			sawTerminal = ok
			select {
			case streamErr = <-errChan:
			default:
			}
			if !sawTerminal || streamErr != nil {
				return false
			}
			helper.Done(c)
			return false
		}
	})

	clientGone := reqCtx.Err() != nil
	if clientGone {
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, reqCtx.Err())
	} else if sawTerminal && streamErr == nil && writeErr == nil {
		info.StreamStatus.MarkCompleted()
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
	} else if writeErr != nil {
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, writeErr)
	} else if streamErr != nil {
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, streamErr)
	} else {
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	}

	if clientGone || writeErr != nil || streamErr != nil || !sawTerminal {
		info.StreamStatus.MarkResponseFailed()
		if !hasDeliveredOutput {
			if clientGone {
				return nil, types.NewError(reqCtx.Err(), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			if writeErr != nil {
				return nil, types.NewError(writeErr, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			return nil, helper.UpstreamStreamCutOffError()
		}
		if !clientGone && writeErr == nil {
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, helper.UpstreamStreamCutOffError())
		}
		return &usage, nil
	}
	return &usage, nil
}

func xunfeiHandler(c *gin.Context, textRequest dto.GeneralOpenAIRequest, appId string, apiSecret string, apiKey string) (*dto.Usage, *types.NewAPIError) {
	reqCtx := context.Background()
	if c != nil && c.Request != nil {
		reqCtx = c.Request.Context()
	}
	streamCtx, cancel := context.WithCancel(reqCtx)
	defer cancel()

	domain, authUrl := getXunfeiAuthUrl(c, apiKey, apiSecret, textRequest.Model)
	dataChan, stopChan, errChan, err := xunfeiMakeRequest(streamCtx, textRequest, domain, authUrl, appId)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeDoRequestFailed)
	}
	var usage dto.Usage
	var content string
	var xunfeiResponse XunfeiChatResponse
	var streamErr error
	sawTerminal := false
	stop := false
	for !stop {
		select {
		case <-reqCtx.Done():
			return nil, types.NewError(reqCtx.Err(), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
		case xunfeiResponse = <-dataChan:
			if len(xunfeiResponse.Payload.Choices.Text) == 0 {
				continue
			}
			content += xunfeiResponse.Payload.Choices.Text[0].Content
			usage.PromptTokens += xunfeiResponse.Payload.Usage.Text.PromptTokens
			usage.CompletionTokens += xunfeiResponse.Payload.Usage.Text.CompletionTokens
			usage.TotalTokens += xunfeiResponse.Payload.Usage.Text.TotalTokens
		case sawTerminal = <-stopChan:
			select {
			case streamErr = <-errChan:
			default:
			}
			stop = true
		}
	}
	if streamErr != nil || !sawTerminal {
		if streamErr == nil {
			streamErr = errors.New("xunfei stream ended before terminal frame")
		}
		return nil, types.NewError(streamErr, types.ErrorCodeBadResponse)
	}
	if len(xunfeiResponse.Payload.Choices.Text) == 0 {
		xunfeiResponse.Payload.Choices.Text = []XunfeiChatResponseTextItem{
			{
				Content: "",
			},
		}
	}
	xunfeiResponse.Payload.Choices.Text[0].Content = content

	response := responseXunfei2OpenAI(&xunfeiResponse)
	jsonResponse, err := json.Marshal(response)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	_, _ = c.Writer.Write(jsonResponse)
	return &usage, nil
}

func xunfeiMakeRequest(ctx context.Context, textRequest dto.GeneralOpenAIRequest, domain, authUrl, appId string) (chan XunfeiChatResponse, chan bool, chan error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
	}
	conn, resp, err := d.DialContext(ctx, authUrl, nil)
	if err != nil || resp == nil || resp.StatusCode != http.StatusSwitchingProtocols {
		if conn != nil {
			_ = conn.Close()
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			statusCode := 0
			if resp != nil {
				statusCode = resp.StatusCode
			}
			err = fmt.Errorf("xunfei websocket handshake failed with status %d", statusCode)
		} else if resp != nil {
			err = fmt.Errorf("xunfei websocket handshake failed (status %d): %w", resp.StatusCode, err)
		}
		return nil, nil, nil, err
	}

	data := requestOpenAI2Xunfei(textRequest, appId, domain)
	if err = conn.WriteJSON(data); err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}

	dataChan := make(chan XunfeiChatResponse)
	stopChan := make(chan bool, 1)
	errChan := make(chan error, 1)
	readerDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-readerDone:
		}
	}()
	go func() {
		defer func() {
			close(readerDone)
			_ = conn.Close()
		}()
		sawFinal := false
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				if ctx.Err() == nil {
					common.SysLog(common.LogText("error reading stream response: %s", err.Error()))
					errChan <- err
				}
				break
			}
			var response XunfeiChatResponse
			err = common.Unmarshal(msg, &response)
			if err != nil {
				common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
				errChan <- err
				break
			}
			select {
			case dataChan <- response:
			case <-ctx.Done():
				stopChan <- false
				return
			}
			if response.Payload.Choices.Status == 2 {
				sawFinal = true
				break
			}
		}
		if !sawFinal && ctx.Err() == nil {
			select {
			case errChan <- errors.New("xunfei stream ended before terminal frame"):
			default:
			}
		}
		stopChan <- sawFinal
	}()

	return dataChan, stopChan, errChan, nil
}

func apiVersion2domain(apiVersion string) string {
	switch apiVersion {
	case "v1.1":
		return "lite"
	case "v2.1":
		return "generalv2"
	case "v3.1":
		return "generalv3"
	case "v3.5":
		return "generalv3.5"
	case "v4.0":
		return "4.0Ultra"
	}
	return "general" + apiVersion
}

func getXunfeiAuthUrl(c *gin.Context, apiKey string, apiSecret string, modelName string) (string, string) {
	apiVersion := getAPIVersion(c, modelName)
	domain := apiVersion2domain(apiVersion)
	authUrl := buildXunfeiAuthUrl(fmt.Sprintf("wss://spark-api.xf-yun.com/%s/chat", apiVersion), apiKey, apiSecret)
	return domain, authUrl
}

func getAPIVersion(c *gin.Context, modelName string) string {
	query := c.Request.URL.Query()
	apiVersion := query.Get("api-version")
	if apiVersion != "" {
		return apiVersion
	}
	parts := strings.Split(modelName, "-")
	if len(parts) == 2 {
		apiVersion = parts[1]
		return apiVersion

	}
	apiVersion = c.GetString("api_version")
	if apiVersion != "" {
		return apiVersion
	}
	apiVersion = "v1.1"
	common.SysLog(common.LogText("api_version not found, using default: %s", apiVersion))
	return apiVersion
}
