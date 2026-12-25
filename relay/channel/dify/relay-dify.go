package dify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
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

func uploadDifyFile(c *gin.Context, info *relaycommon.RelayInfo, user string, media dto.MediaContent) *DifyFile {
	uploadUrl := fmt.Sprintf("%s/v1/files/upload", info.ChannelBaseUrl)
	switch media.Type {
	case dto.ContentTypeImageURL:
		// Decode base64 data
		imageMedia := media.GetImageMedia()
		base64Data := imageMedia.Url
		// Remove base64 prefix if exists (e.g., "data:image/jpeg;base64,")
		if idx := strings.Index(base64Data, ","); idx != -1 {
			base64Data = base64Data[idx+1:]
		}

		// Decode base64 string
		decodedData, err := base64.StdEncoding.DecodeString(base64Data)
		if err != nil {
			common.SysLog(common.LogText("failed to decode base64: %s", err.Error()))
			return nil
		}

		// Create temporary file
		tempFile, err := os.CreateTemp("", "dify-upload-*")
		if err != nil {
			common.SysLog(common.LogText("failed to create temp file: %s", err.Error()))
			return nil
		}
		defer tempFile.Close()
		defer os.Remove(tempFile.Name())

		// Write decoded data to temp file
		if _, err := tempFile.Write(decodedData); err != nil {
			common.SysLog(common.LogText("failed to write to temp file: %s", err.Error()))
			return nil
		}

		// Create multipart form
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)

		// Add user field
		if err := writer.WriteField("user", user); err != nil {
			common.SysLog(common.LogText("failed to add user field: %s", err.Error()))
			return nil
		}

		// Create form file with proper mime type
		mimeType := imageMedia.MimeType
		if mimeType == "" {
			mimeType = "image/jpeg" // default mime type
		}

		// Create form file
		part, err := writer.CreateFormFile("file", fmt.Sprintf("image.%s", strings.TrimPrefix(mimeType, "image/")))
		if err != nil {
			common.SysLog(common.LogText("failed to create form file: %s", err.Error()))
			return nil
		}

		// Copy file content to form
		if _, err = io.Copy(part, bytes.NewReader(decodedData)); err != nil {
			common.SysLog(common.LogText("failed to copy file content: %s", err.Error()))
			return nil
		}
		writer.Close()

		// Create HTTP request
		req, err := http.NewRequest("POST", uploadUrl, body)
		if err != nil {
			common.SysLog(common.LogText("failed to create request: %s", err.Error()))
			return nil
		}

		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", info.ApiKey))

		// Send request
		client := service.GetHttpClient()
		resp, err := client.Do(req)
		if err != nil {
			common.SysLog(common.LogText("failed to send request: %s", err.Error()))
			return nil
		}
		defer service.CloseResponseBodyGracefully(resp)

		// Parse response
		var result struct {
			Id string `json:"id"`
		}
		if err := common.DecodeJson(resp.Body, &result); err != nil {
			common.SysLog(common.LogText("failed to decode response: %s", err.Error()))
			return nil
		}

		return &DifyFile{
			UploadFileId: result.Id,
			Type:         "image",
			TransferMode: "local_file",
		}
	}
	return nil
}

func requestOpenAI2Dify(c *gin.Context, info *relaycommon.RelayInfo, request dto.GeneralOpenAIRequest) *DifyChatRequest {
	difyReq := DifyChatRequest{
		Inputs:           make(map[string]interface{}),
		AutoGenerateName: false,
	}

	user := request.User
	if len(user) == 0 {
		user = json.RawMessage(helper.GetResponseID(c))
	}
	var stringUser string
	err := common.Unmarshal(user, &stringUser)
	if err != nil {
		common.SysLog(common.LogText("failed to unmarshal user: %s", err.Error()))
		stringUser = helper.GetResponseID(c)
	}
	difyReq.User = stringUser

	files := make([]DifyFile, 0)
	var content strings.Builder
	for _, message := range request.Messages {
		if message.Role == "system" {
			content.WriteString("SYSTEM: \n" + message.StringContent() + "\n")
		} else if message.Role == "assistant" {
			content.WriteString("ASSISTANT: \n" + message.StringContent() + "\n")
		} else {
			parseContent := message.ParseContent()
			for _, mediaContent := range parseContent {
				switch mediaContent.Type {
				case dto.ContentTypeText:
					content.WriteString("USER: \n" + mediaContent.Text + "\n")
				case dto.ContentTypeImageURL:
					media := mediaContent.GetImageMedia()
					var file *DifyFile
					if media.IsRemoteImage() {
						// 修复 #2083: 远程图片分支此前未初始化 file，
						// 导致 file.Type = ... 触发 nil pointer dereference
						// 而 panic（500: "invalid memory address or nil pointer dereference"）。
						file = &DifyFile{
							Type:         media.MimeType,
							TransferMode: "remote_url",
							URL:          media.Url,
						}
					} else {
						file = uploadDifyFile(c, info, difyReq.User, mediaContent)
					}
					if file != nil {
						files = append(files, *file)
					}
				}
			}
		}
	}
	difyReq.Query = content.String()
	difyReq.Files = files
	mode := "blocking"
	if lo.FromPtrOr(request.Stream, false) {
		mode = "streaming"
	}
	difyReq.ResponseMode = mode
	return &difyReq
}

func streamResponseDify2OpenAI(difyResponse DifyChunkChatCompletionResponse) *dto.ChatCompletionsStreamResponse {
	response := dto.ChatCompletionsStreamResponse{
		Object:  "chat.completion.chunk",
		Created: common.GetTimestamp(),
		Model:   "dify",
	}
	var choice dto.ChatCompletionsStreamResponseChoice
	if strings.HasPrefix(difyResponse.Event, "workflow_") {
		if constant.DifyDebug {
			text := "Workflow: " + difyResponse.Data.WorkflowId
			if difyResponse.Event == "workflow_finished" {
				text += " " + difyResponse.Data.Status
			}
			choice.Delta.SetReasoningContent(text + "\n")
		}
	} else if strings.HasPrefix(difyResponse.Event, "node_") {
		if constant.DifyDebug {
			text := "Node: " + difyResponse.Data.NodeType
			if difyResponse.Event == "node_finished" {
				text += " " + difyResponse.Data.Status
			}
			choice.Delta.SetReasoningContent(text + "\n")
		}
	} else if difyResponse.Event == "message" || difyResponse.Event == "agent_message" {
		if difyResponse.Answer == "<details style=\"color:gray;background-color: #f8f8f8;padding: 8px;border-radius: 4px;\" open> <summary> Thinking... </summary>\n" {
			difyResponse.Answer = "<think>"
		} else if difyResponse.Answer == "</details>" {
			difyResponse.Answer = "</think>"
		}

		choice.Delta.SetContentString(difyResponse.Answer)
	}
	response.Choices = append(response.Choices, choice)
	return &response
}

func difyStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponseBody)
	}
	defer service.CloseResponseBodyGracefully(resp)
	var responseText string
	var deliveredUsage *dto.Usage
	var nodeToken int
	helper.SetEventStreamHeaders(c)
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.RequireTerminal()
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var difyResponse DifyChunkChatCompletionResponse
		if err := common.UnmarshalJsonStr(data, &difyResponse); err != nil {
			common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
			if info.StreamStatus != nil {
				info.StreamStatus.MarkResponseFailed()
				if c != nil {
					common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
				}
			}
			sr.Stop(types.NewError(err, types.ErrorCodeBadResponseBody))
			return
		}
		info.Generation.HasOutput = info.Generation.HasOutput || difyResponse.Answer != "" ||
			service.UsageHasOutputTokens(&difyResponse.MetaData.Usage)
		switch difyResponse.Event {
		case "message_end":
			if info.StreamStatus != nil && (info.StreamStatus.HasErrors() || info.StreamStatus.ResponseFailed()) {
				sr.Stop(types.NewError(fmt.Errorf("dify stream failed before message_end"), types.ErrorCodeBadResponseBody))
				return
			}
			endUsage := difyResponse.MetaData.Usage
			deliveredUsage = &endUsage
			if info.StreamStatus != nil {
				info.StreamStatus.MarkCompleted()
			}
			sr.Done()
			return
		case "error":
			if info.StreamStatus != nil {
				info.StreamStatus.MarkFailed("error", "", 0)
				if c != nil {
					common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
				}
			}
			sr.Stop(types.NewError(fmt.Errorf("dify error event"), types.ErrorCodeBadResponseBody))
			return
		case "workflow_finished":
			if difyResponse.Data.Status == "failed" {
				if info.StreamStatus != nil {
					info.StreamStatus.MarkFailed("failed", "", 0)
					if c != nil {
						common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
					}
				}
			} else if info.StreamStatus != nil {
				info.StreamStatus.MarkCompleted()
			}
		}
		openaiResponse := *streamResponseDify2OpenAI(difyResponse)
		var chunkText string
		hasReasoning := false
		if len(openaiResponse.Choices) != 0 {
			chunkText = openaiResponse.Choices[0].Delta.GetContentString()
			hasReasoning = openaiResponse.Choices[0].Delta.ReasoningContent != nil
		}
		if chunkText == "" && !hasReasoning {
			return
		}
		if err := helper.ObjectData(c, openaiResponse); err != nil {
			common.SysLog(err.Error())
			info.Generation.DownstreamStopped = true
			if info.StreamStatus != nil {
				info.StreamStatus.MarkResponseFailed()
				if c != nil {
					common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
				}
			}
			sr.Stop(types.NewError(err, types.ErrorCodeBadResponseBody))
			return
		}
		responseText += chunkText
		if hasReasoning {
			nodeToken += 1
		}
	})
	if info.StreamStatus != nil {
		info.StreamStatus.RequireTerminal()
	}
	if c != nil && info.StreamStatus != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	clientCanceled := (info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone) ||
		(c != nil && c.Request != nil && c.Request.Context().Err() != nil)
	failed := info.StreamStatus != nil && (info.StreamStatus.HasErrors() || info.StreamStatus.ResponseFailed())
	cutoff := info.StreamStatus != nil && info.StreamStatus.CutOff()
	if failed || cutoff || (clientCanceled && responseText == "" && nodeToken == 0) {
		if info.StreamStatus != nil {
			info.StreamStatus.MarkResponseFailed()
			if c != nil {
				common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
			}
		}
		if clientCanceled && responseText == "" && nodeToken == 0 {
			return nil, types.NewOpenAIError(fmt.Errorf("client disconnected before the response was written"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		if !clientCanceled && helper.ResponseBodyStarted(c) {
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, helper.UpstreamStreamCutOffError())
		} else if !clientCanceled {
			return nil, helper.UpstreamStreamCutOffError()
		}
		if responseText == "" && nodeToken == 0 {
			return &dto.Usage{}, nil
		}
		usage := service.ResponseText2Usage(c, responseText, info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += nodeToken
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		return usage, nil
	}
	if !clientCanceled {
		helper.EndOpenAIStream(c, info, nil)
	}
	usage := deliveredUsage
	if usage == nil || usage.TotalTokens == 0 {
		usage = service.ResponseText2Usage(c, responseText, info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	usage.CompletionTokens += nodeToken
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage, nil
}

func difyHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponseBody)
	}
	defer service.CloseResponseBodyGracefully(resp)
	var difyResponse DifyChatCompletionResponse
	responseBody, err := io.ReadAll(resp.Body)

	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	err = common.Unmarshal(responseBody, &difyResponse)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	// Workflow data can have other shapes. Observing status must not make
	// an otherwise valid message fail to decode.
	info.Generation.JSONUnfinished = ojson.GetBytes(responseBody, "event").Str == "error" ||
		ojson.GetBytes(responseBody, "data.status").Str == "failed"
	info.Generation.HasOutput = difyResponse.Answer != ""
	fullTextResponse := dto.OpenAITextResponse{
		Id:      difyResponse.ConversationId,
		Object:  "chat.completion",
		Created: common.GetTimestamp(),
		Usage:   difyResponse.MetaData.Usage,
	}
	choice := dto.OpenAITextResponseChoice{
		Index: 0,
		Message: dto.Message{
			Role:    "assistant",
			Content: difyResponse.Answer,
		},
		FinishReason: "stop",
	}
	fullTextResponse.Choices = append(fullTextResponse.Choices, choice)
	jsonResponse, err := common.Marshal(fullTextResponse)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	c.Writer.Write(jsonResponse)
	return &difyResponse.MetaData.Usage, nil
}
