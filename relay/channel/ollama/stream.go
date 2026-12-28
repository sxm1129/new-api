package ollama

import (
	"encoding/json"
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
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

type ollamaChatStreamChunk struct {
	Model     string `json:"model"`
	CreatedAt string `json:"created_at"`
	// chat
	Message *struct {
		Role      string           `json:"role"`
		Content   string           `json:"content"`
		Thinking  json.RawMessage  `json:"thinking"`
		ToolCalls []OllamaToolCall `json:"tool_calls"`
	} `json:"message"`
	// generate
	Response           string `json:"response"`
	Done               bool   `json:"done"`
	DoneReason         string `json:"done_reason"`
	TotalDuration      int64  `json:"total_duration"`
	LoadDuration       int64  `json:"load_duration"`
	PromptEvalCount    int    `json:"prompt_eval_count"`
	EvalCount          int    `json:"eval_count"`
	PromptEvalDuration int64  `json:"prompt_eval_duration"`
	EvalDuration       int64  `json:"eval_duration"`
}

// observeGeneration reads both /api/chat and /api/generate before a missing
// done_reason is filled with "stop" for the OpenAI response.
func (chunk *ollamaChatStreamChunk) observeGeneration(info *relaycommon.RelayInfo) {
	info.Generation.HasOutput = info.Generation.HasOutput || chunk.Response != "" || chunk.EvalCount > 0
	if msg := chunk.Message; msg != nil && !info.Generation.HasOutput {
		thinking := strings.TrimSpace(string(msg.Thinking))
		info.Generation.HasOutput = msg.Content != "" || len(msg.ToolCalls) != 0 ||
			thinking != "" && thinking != "null" && thinking != `""`
	}
	if info.StreamStatus == nil {
		info.Generation.JSONUnfinished = !chunk.Done || chunk.DoneReason == "error"
	} else if chunk.DoneReason == "error" {
		info.StreamStatus.MarkFailed(chunk.DoneReason, "", 0)
	} else if chunk.Done {
		info.StreamStatus.MarkCompleted()
	}
}

func ollamaToolCallsToOpenAI(toolCalls []OllamaToolCall, startIndex int, includeIndex bool) ([]dto.ToolCallResponse, int) {
	if len(toolCalls) == 0 {
		return nil, startIndex
	}
	result := make([]dto.ToolCallResponse, 0, len(toolCalls))
	for _, tc := range toolCalls {
		var argBytes []byte
		var err error
		if tc.Function.Arguments == nil {
			argBytes = []byte("{}")
		} else {
			argBytes, err = common.Marshal(tc.Function.Arguments)
			if err != nil || len(argBytes) == 0 {
				argBytes = []byte("{}")
			}
		}
		toolCallID := tc.ID
		if toolCallID == "" {
			toolCallID = fmt.Sprintf("call_%d", startIndex)
		}
		tr := dto.ToolCallResponse{
			ID:   toolCallID,
			Type: "function",
			Function: dto.FunctionResponse{
				Name:      tc.Function.Name,
				Arguments: string(argBytes),
			},
		}
		if includeIndex {
			tr.SetIndex(startIndex)
		}
		startIndex++
		result = append(result, tr)
	}
	return result, startIndex
}

func buildOllamaStreamDelta(chunk *ollamaChatStreamChunk, responseID string, created int64, model string, toolCallIndex *int) (dto.ChatCompletionsStreamResponse, bool) {
	delta := dto.ChatCompletionsStreamResponse{
		Id:      responseID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []dto.ChatCompletionsStreamResponseChoice{{
			Index: 0,
			Delta: dto.ChatCompletionsStreamResponseChoiceDelta{Role: "assistant"},
		}},
	}

	var content string
	if chunk.Message != nil {
		content = chunk.Message.Content
	} else {
		content = chunk.Response
	}
	if content != "" {
		delta.Choices[0].Delta.SetContentString(content)
	}

	hasPayload := content != ""
	if chunk.Message != nil && len(chunk.Message.Thinking) > 0 {
		raw := strings.TrimSpace(string(chunk.Message.Thinking))
		if raw != "" && raw != "null" {
			// Unmarshal the JSON string to get the actual content without quotes
			var thinkingContent string
			if err := common.Unmarshal(chunk.Message.Thinking, &thinkingContent); err == nil {
				delta.Choices[0].Delta.SetReasoningContent(thinkingContent)
			} else {
				// Fallback to raw string if it's not a JSON string
				delta.Choices[0].Delta.SetReasoningContent(raw)
			}
			hasPayload = true
		}
	}
	if chunk.Message != nil && len(chunk.Message.ToolCalls) > 0 {
		delta.Choices[0].Delta.ToolCalls, *toolCallIndex = ollamaToolCallsToOpenAI(chunk.Message.ToolCalls, *toolCallIndex, true)
		hasPayload = true
	}

	return delta, hasPayload
}

func toUnix(ts string) int64 {
	if ts == "" {
		return time.Now().Unix()
	}
	// try time.RFC3339 or with nanoseconds
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t2, err2 := time.Parse(time.RFC3339, ts)
		if err2 == nil {
			return t2.Unix()
		}
		return time.Now().Unix()
	}
	return t.Unix()
}

func ollamaStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("empty response"), types.ErrorCodeBadResponse, http.StatusBadRequest)
	}
	defer service.CloseResponseBodyGracefully(resp)

	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	info.StreamStatus.RequireTerminal()
	markFailed := func() {
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.MarkResponseFailed()
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	isClientGone := func() bool {
		return c != nil && c.Request != nil && c.Request.Context().Err() != nil
	}

	scanner := helper.NewStreamScanner(resp.Body)
	defer helper.TrackGenerationStream(c, info, scanner)()
	usage := &dto.Usage{}
	var model = info.UpstreamModelName
	var responseId = common.GetUUID()
	var created = time.Now().Unix()
	var toolCallIndex int
	var deliveredText strings.Builder
	var sawDone bool
	var startSent bool
	emitStart := func() error {
		if startSent {
			return nil
		}
		// Delay committing SSE headers and the empty start frame until a valid
		// upstream chunk arrives so immediate upstream failures remain retryable.
		helper.SetEventStreamHeaders(c)
		start := helper.GenerateStartEmptyResponse(responseId, created, model, nil)
		data, err := common.Marshal(start)
		if err != nil {
			return err
		}
		if err := helper.StringData(c, string(data)); err != nil {
			return err
		}
		startSent = true
		return nil
	}
	writeFailureResult := func(err error) (*dto.Usage, *types.NewAPIError) {
		clientGone := isClientGone()
		if clientGone {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
		} else {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
		}
		if deliveredText.Len() == 0 {
			markFailed()
			if clientGone {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			return nil, helper.UpstreamStreamCutOffError()
		}
		if !clientGone {
			markFailed()
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, helper.UpstreamStreamCutOffError())
		} else if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		return service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens()), nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var chunk ollamaChatStreamChunk
		if err := common.Unmarshal([]byte(line), &chunk); err != nil {
			logger.LogError(c, common.LogText("ollama stream json decode error: %s line=%s", err.Error(), line))
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
			markFailed()
			apiErr := types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			if deliveredText.Len() > 0 {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
				return service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens()), nil
			}
			return nil, apiErr
		}
		chunk.observeGeneration(info)
		if chunk.Model != "" {
			model = chunk.Model
		}
		created = toUnix(chunk.CreatedAt)

		if err := emitStart(); err != nil {
			return writeFailureResult(err)
		}

		if !chunk.Done {
			delta, hasPayload := buildOllamaStreamDelta(&chunk, responseId, created, model, &toolCallIndex)
			data, err := common.Marshal(delta)
			if err != nil {
				continue
			}
			if err := helper.StringData(c, string(data)); err != nil {
				return writeFailureResult(err)
			}
			if hasPayload {
				info.SetFirstResponseTime()
				appendOllamaDeliveredText(&deliveredText, &chunk)
			}
			continue
		}
		// done frame
		if delta, hasPayload := buildOllamaStreamDelta(&chunk, responseId, created, model, &toolCallIndex); hasPayload {
			data, err := common.Marshal(delta)
			if err != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
				markFailed()
				apiErr := types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
				if deliveredText.Len() > 0 {
					helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
					return service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens()), nil
				}
				return nil, apiErr
			}
			if err := helper.StringData(c, string(data)); err != nil {
				return writeFailureResult(err)
			}
			info.SetFirstResponseTime()
			appendOllamaDeliveredText(&deliveredText, &chunk)
		}
		sawDone = true
		info.StreamStatus.MarkCompleted()
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
		if chunk.PromptEvalCount == 0 && chunk.EvalCount == 0 {
			usage = service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens())
		} else {
			promptTokens := chunk.PromptEvalCount
			if promptTokens == 0 {
				promptTokens = info.GetEstimatePromptTokens()
			}
			usage.PromptTokens = promptTokens
			usage.CompletionTokens = chunk.EvalCount
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		finishReason := chunk.DoneReason
		if finishReason == "" {
			finishReason = constant.FinishReasonStop
		}
		if toolCallIndex > 0 && finishReason == constant.FinishReasonStop {
			finishReason = constant.FinishReasonToolCalls
		}
		// emit stop delta
		if stop := helper.GenerateStopResponse(responseId, created, model, finishReason); stop != nil {
			if data, err := common.Marshal(stop); err == nil {
				_ = helper.StringData(c, string(data))
			}
		}
		// emit usage frame
		if final := helper.GenerateFinalUsageResponse(responseId, created, model, *usage); final != nil {
			if data, err := common.Marshal(final); err == nil {
				_ = helper.StringData(c, string(data))
			}
		}
		// send [DONE]
		helper.Done(c)
		break
	}
	if err := scanner.Err(); err != nil && err != io.EOF {
		clientGone := isClientGone()
		if clientGone {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
		} else {
			logger.LogError(c, common.LogText("ollama stream scan error: %s", err.Error()))
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
		}
		markFailed()
		if deliveredText.Len() > 0 || usage.TotalTokens > 0 {
			if usage.TotalTokens == 0 {
				usage = service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens())
			}
			if !clientGone {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway))
			}
			return usage, nil
		}
		if clientGone {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	if !sawDone {
		clientGone := isClientGone()
		if clientGone {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, c.Request.Context().Err())
		} else {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
		}
		markFailed()
		if deliveredText.Len() == 0 {
			if clientGone {
				return nil, types.NewOpenAIError(c.Request.Context().Err(), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			cutOffErr := helper.UpstreamStreamCutOffError()
			if info.ChannelMeta != nil && !info.ChannelSetting.NoChargeEmptyFailure && startSent {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, cutOffErr)
				if usage.TotalTokens == 0 {
					usage = service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens())
				}
				return usage, nil
			}
			return nil, cutOffErr
		}
		if !clientGone {
			helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, helper.UpstreamStreamCutOffError())
		}
		return service.ResponseText2Usage(c, deliveredText.String(), model, info.GetEstimatePromptTokens()), nil
	}
	return usage, nil
}

func appendOllamaDeliveredText(dst *strings.Builder, chunk *ollamaChatStreamChunk) {
	if dst == nil || chunk == nil {
		return
	}
	if chunk.Message != nil {
		dst.WriteString(chunk.Message.Content)
		if len(chunk.Message.Thinking) > 0 {
			dst.Write(chunk.Message.Thinking)
		}
		for _, call := range chunk.Message.ToolCalls {
			dst.WriteString(call.Function.Name)
			if call.Function.Arguments != nil {
				if encoded, err := common.Marshal(call.Function.Arguments); err == nil {
					dst.Write(encoded)
				}
			}
		}
		return
	}
	dst.WriteString(chunk.Response)
}

// non-stream handler for chat/generate
func ollamaChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	raw := string(body)
	if common.DebugEnabled {
		println("ollama non-stream raw resp:", raw)
	}

	lines := strings.Split(raw, "\n")
	var (
		aggContent       strings.Builder
		reasoningBuilder strings.Builder
		lastChunk        ollamaChatStreamChunk
		parsedAny        bool
		toolCallIndex    int
		toolCalls        []dto.ToolCallResponse
	)
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var ck ollamaChatStreamChunk
		if err := common.Unmarshal([]byte(ln), &ck); err != nil {
			if len(lines) == 1 {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
			continue
		}
		ck.observeGeneration(info)
		parsedAny = true
		lastChunk = ck
		if ck.Message != nil && len(ck.Message.Thinking) > 0 {
			raw := strings.TrimSpace(string(ck.Message.Thinking))
			if raw != "" && raw != "null" {
				// Unmarshal the JSON string to get the actual content without quotes
				var thinkingContent string
				if err := common.Unmarshal(ck.Message.Thinking, &thinkingContent); err == nil {
					reasoningBuilder.WriteString(thinkingContent)
				} else {
					// Fallback to raw string if it's not a JSON string
					reasoningBuilder.WriteString(raw)
				}
			}
		}
		if ck.Message != nil && ck.Message.Content != "" {
			aggContent.WriteString(ck.Message.Content)
		} else if ck.Response != "" {
			aggContent.WriteString(ck.Response)
		}
		if ck.Message != nil && len(ck.Message.ToolCalls) > 0 {
			var converted []dto.ToolCallResponse
			converted, toolCallIndex = ollamaToolCallsToOpenAI(ck.Message.ToolCalls, toolCallIndex, false)
			toolCalls = append(toolCalls, converted...)
		}
	}

	if !parsedAny {
		var single ollamaChatStreamChunk
		if err := common.Unmarshal(body, &single); err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		single.observeGeneration(info)
		lastChunk = single
		if single.Message != nil {
			if len(single.Message.Thinking) > 0 {
				raw := strings.TrimSpace(string(single.Message.Thinking))
				if raw != "" && raw != "null" {
					// Unmarshal the JSON string to get the actual content without quotes
					var thinkingContent string
					if err := common.Unmarshal(single.Message.Thinking, &thinkingContent); err == nil {
						reasoningBuilder.WriteString(thinkingContent)
					} else {
						// Fallback to raw string if it's not a JSON string
						reasoningBuilder.WriteString(raw)
					}
				}
			}
			aggContent.WriteString(single.Message.Content)
			if len(single.Message.ToolCalls) > 0 {
				var converted []dto.ToolCallResponse
				converted, toolCallIndex = ollamaToolCallsToOpenAI(single.Message.ToolCalls, toolCallIndex, false)
				toolCalls = append(toolCalls, converted...)
			}
		} else {
			aggContent.WriteString(single.Response)
		}
	}

	model := lastChunk.Model
	if model == "" {
		model = info.UpstreamModelName
	}
	created := toUnix(lastChunk.CreatedAt)
	usage := &dto.Usage{PromptTokens: lastChunk.PromptEvalCount, CompletionTokens: lastChunk.EvalCount, TotalTokens: lastChunk.PromptEvalCount + lastChunk.EvalCount}
	content := aggContent.String()
	finishReason := lastChunk.DoneReason
	if finishReason == "" {
		finishReason = constant.FinishReasonStop
	}
	if len(toolCalls) > 0 && finishReason == constant.FinishReasonStop {
		finishReason = constant.FinishReasonToolCalls
	}

	msg := dto.Message{Role: "assistant", Content: contentPtr(content)}
	if len(toolCalls) > 0 {
		if rawToolCalls, err := common.Marshal(toolCalls); err == nil {
			msg.ToolCalls = rawToolCalls
		}
	}
	if rc := reasoningBuilder.String(); rc != "" {
		msg.ReasoningContent = &rc
	}
	full := dto.OpenAITextResponse{
		Id:      common.GetUUID(),
		Model:   model,
		Object:  "chat.completion",
		Created: created,
		Choices: []dto.OpenAITextResponseChoice{{
			Index:        0,
			Message:      msg,
			FinishReason: finishReason,
		}},
		Usage: *usage,
	}
	out, _ := common.Marshal(full)
	service.IOCopyBytesGracefully(c, resp, out)
	return usage, nil
}

func contentPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
