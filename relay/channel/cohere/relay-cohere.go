package cohere

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

func requestOpenAI2Cohere(textRequest dto.GeneralOpenAIRequest) *CohereRequest {
	cohereReq := CohereRequest{
		Model:     textRequest.Model,
		Messages:  make([]CohereMessage, 0, len(textRequest.Messages)),
		Stream:    lo.FromPtrOr(textRequest.Stream, false),
		MaxTokens: textRequest.GetMaxTokens(),
	}
	// Command R7B and newer models reject safety_mode OFF. The historical
	// default NONE means "leave the upstream default", so omit the field.
	if common.CohereSafetySetting != "" && common.CohereSafetySetting != "NONE" {
		cohereReq.SafetyMode = common.CohereSafetySetting
	}
	if cohereReq.MaxTokens == 0 {
		cohereReq.MaxTokens = 4000
	}
	for _, msg := range textRequest.Messages {
		role := msg.Role
		switch role {
		case "system", "user", "assistant", "tool":
		default:
			role = "user"
		}
		cohereReq.Messages = append(cohereReq.Messages, CohereMessage{
			Role:    role,
			Content: msg.StringContent(),
		})
	}
	return &cohereReq
}

func cohereResponseText(contents []CohereResponseContent) string {
	var b strings.Builder
	for _, content := range contents {
		if content.Text == "" {
			continue
		}
		b.WriteString(content.Text)
	}
	return b.String()
}

func parseCohereStreamPayload(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
		return "", false
	}
	if payload, ok := strings.CutPrefix(line, "data:"); ok {
		return strings.TrimSpace(payload), true
	}
	return line, true
}

func requestConvertRerank2Cohere(rerankRequest dto.RerankRequest) *CohereRerankRequest {
	topN := lo.FromPtrOr(rerankRequest.TopN, 1)
	if topN <= 0 {
		topN = 1
	}
	cohereReq := CohereRerankRequest{
		Query:           rerankRequest.Query,
		Documents:       rerankRequest.Documents,
		Model:           rerankRequest.Model,
		TopN:            topN,
		ReturnDocuments: true,
	}
	return &cohereReq
}

func stopReasonCohere2OpenAI(reason string) string {
	switch reason {
	case "COMPLETE":
		return "stop"
	case "MAX_TOKENS":
		return "max_tokens"
	default:
		return reason
	}
}

// Cohere reports the stop reason on the final stream frame or in its
// nested response. An empty COMPLETE is a valid answer.
func observeCohereOutcome(info *relaycommon.RelayInfo, reason string, hasOutput bool) {
	if info == nil {
		return
	}
	info.Generation.HasOutput = info.Generation.HasOutput || hasOutput
	switch {
	case reason == "ERROR_TOXIC":
		info.PerformanceBusinessRejection = true
		info.StreamStatus.MarkCompleted()
	case strings.HasPrefix(reason, "ERROR") || reason == "TIMEOUT":
		if info.StreamStatus == nil {
			info.Generation.JSONUnfinished = true
		} else {
			info.StreamStatus.MarkFailed(reason, "", 0)
		}
	case reason == "USER_CANCEL":
		info.StreamStatus.MarkCancelled()
	default:
		info.StreamStatus.MarkCompleted()
	}
}

func cohereStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(errors.New("invalid response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	parent := context.Background()
	if c.Request != nil {
		parent = c.Request.Context()
	}
	readCtx, cancelRead := context.WithCancel(parent)
	var reader sync.WaitGroup
	defer func() {
		cancelRead()
		service.CloseResponseBodyGracefully(resp)
		reader.Wait()
	}()
	if err := readCtx.Err(); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}

	responseId := helper.GetResponseID(c)
	createdTime := common.GetTimestamp()
	usage := &dto.Usage{}
	responseText := ""
	var streamErr error
	wroteChunk := false
	sawFinished := false
	markFailed := func(apiErr *types.NewAPIError) {
		if info == nil {
			return
		}
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.MarkResponseFailed()
		if apiErr != nil {
			info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
		}
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	}
	scanner := helper.NewStreamScanner(resp.Body)
	defer helper.TrackGenerationStream(c, info, scanner)()
	scanner.Split(func(data []byte, atEOF bool) (advance int, token []byte, err error) {
		if atEOF && len(data) == 0 {
			return 0, nil, nil
		}
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[0:i], nil
		}
		if atEOF {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	dataChan := make(chan string)
	scanErr := make(chan error, 1)
	reader.Add(1)
	go func() {
		defer reader.Done()
		defer close(dataChan)
		for scanner.Scan() {
			data := scanner.Text()
			select {
			case dataChan <- data:
			case <-readCtx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			scanErr <- err
			common.SysLog(common.LogText("error reading stream: %s", err.Error()))
		}
	}()
	helper.SetEventStreamHeaders(c)
	isFirst := true
	clientGone := c.Stream(func(w io.Writer) bool {
		if err := readCtx.Err(); err != nil {
			if streamErr == nil {
				streamErr = err
			}
			return false
		}
		var data string
		var open bool
		select {
		case data, open = <-dataChan:
		case <-readCtx.Done():
			if streamErr == nil {
				streamErr = readCtx.Err()
			}
			return false
		}
		if err := readCtx.Err(); err != nil {
			if streamErr == nil {
				streamErr = err
			}
			return false
		}
		if !open {
			select {
			case err := <-scanErr:
				streamErr = err
			default:
			}
			if streamErr == nil && readCtx.Err() != nil {
				streamErr = readCtx.Err()
			}
			if streamErr != nil {
				if readCtx.Err() == nil {
					apiErr := types.NewOpenAIError(streamErr, types.ErrorCodeBadResponse, http.StatusBadGateway)
					markFailed(apiErr)
					if wroteChunk {
						helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
					}
				}
				return false
			}
			if !sawFinished {
				apiErr := helper.UpstreamStreamCutOffError()
				streamErr = apiErr
				markFailed(apiErr)
				if wroteChunk {
					helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
				}
				return false
			}
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
			c.Render(-1, common.CustomEvent{Data: "data: [DONE]"})
			return false
		}
		data = strings.TrimSuffix(data, "\r")
		payload, ok := parseCohereStreamPayload(data)
		if !ok {
			return true
		}
		var cohereResp CohereStreamEvent
		err := common.UnmarshalJsonStr(payload, &cohereResp)
		if err != nil {
			common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
			return true
		}
		finishReason := cohereResp.FinishReason
		deltaError := ""
		deltaText := ""
		var finishedUnits *CohereBilledUnits
		if cohereResp.Delta != nil {
			if cohereResp.Delta.FinishReason != "" {
				finishReason = cohereResp.Delta.FinishReason
			}
			deltaError = cohereResp.Delta.Error
			if cohereResp.Delta.Message != nil && cohereResp.Delta.Message.Content != nil {
				deltaText = cohereResp.Delta.Message.Content.Text
			}
			if cohereResp.Delta.Usage != nil {
				units := cohereResp.Delta.Usage.BilledUnits
				finishedUnits = &units
			}
		}
		isFinished := cohereResp.Type == "message-end"
		info.Generation.HasOutput = info.Generation.HasOutput || deltaText != ""
		if strings.HasPrefix(finishReason, "ERROR") || deltaError != "" || (cohereResp.Message != "" && deltaText == "" && !isFinished && cohereResp.Type == "") {
			if finishReason == "ERROR_TOXIC" || deltaError == "ERROR_TOXIC" {
				info.PerformanceBusinessRejection = true
			}
			errMsg := deltaError
			if errMsg == "" {
				errMsg = cohereResp.Message
			}
			if errMsg == "" {
				errMsg = "cohere stream finished with " + finishReason
			}
			streamErr = errors.New(errMsg)
			apiErr := types.NewOpenAIError(streamErr, types.ErrorCodeBadResponse, http.StatusBadGateway)
			markFailed(apiErr)
			if wroteChunk {
				helper.WriteStreamProtocolError(c, types.RelayFormatOpenAI, apiErr)
			}
			return false
		}
		if isFinished {
			observeCohereOutcome(info, finishReason, finishedUnits != nil && finishedUnits.OutputTokens > 0)
		}
		if !isFinished && deltaText == "" {
			return true
		}
		var openaiResp dto.ChatCompletionsStreamResponse
		openaiResp.Id = responseId
		openaiResp.Created = createdTime
		openaiResp.Object = "chat.completion.chunk"
		openaiResp.Model = info.UpstreamModelName
		if isFinished {
			mappedReason := stopReasonCohere2OpenAI(finishReason)
			openaiResp.Choices = []dto.ChatCompletionsStreamResponseChoice{
				{
					Delta:        dto.ChatCompletionsStreamResponseChoiceDelta{},
					Index:        0,
					FinishReason: &mappedReason,
				},
			}
		} else {
			openaiResp.Choices = []dto.ChatCompletionsStreamResponseChoice{
				{
					Delta: dto.ChatCompletionsStreamResponseChoiceDelta{
						Role:    "assistant",
						Content: &deltaText,
					},
					Index: 0,
				},
			}
			finishedUnits = nil
		}
		jsonStr, err := common.Marshal(openaiResp)
		if err != nil {
			common.SysLog(common.LogText("error marshalling stream response: %s", err.Error()))
			return true
		}
		event := common.CustomEvent{Data: "data: " + string(jsonStr)}
		if err := event.Render(c.Writer); err != nil {
			streamErr = err
			info.Generation.DownstreamStopped = true
			if readCtx.Err() == nil {
				markFailed(types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway))
			}
			return false
		}
		if err := helper.FlushWriter(c); err != nil {
			streamErr = err
			info.Generation.DownstreamStopped = true
			if readCtx.Err() == nil {
				markFailed(types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway))
			}
			return false
		}
		if isFirst {
			isFirst = false
			info.SetFirstResponseTime()
			if info.FirstResponseTime.IsZero() {
				info.FirstResponseTime = time.Now()
			}
		}
		if finishedUnits != nil {
			usage.PromptTokens = finishedUnits.InputTokens
			usage.CompletionTokens = finishedUnits.OutputTokens
			usage.TotalTokens = finishedUnits.InputTokens + finishedUnits.OutputTokens
		}
		if isFinished {
			sawFinished = true
		} else {
			responseText += deltaText
		}
		wroteChunk = true
		return true
	})
	info.Generation.DownstreamStopped = info.Generation.DownstreamStopped || clientGone
	if streamErr == nil {
		if err := readCtx.Err(); err != nil {
			streamErr = err
		} else if clientGone {
			streamErr = context.Canceled
		}
	}
	clientCanceled := readCtx.Err() != nil || clientGone
	if streamErr != nil && !wroteChunk {
		if clientCanceled {
			return nil, types.NewOpenAIError(streamErr, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		var apiErr *types.NewAPIError
		if errors.As(streamErr, &apiErr) {
			markFailed(apiErr)
			return nil, apiErr
		}
		apiErr = types.NewOpenAIError(streamErr, types.ErrorCodeBadResponse, http.StatusBadGateway)
		markFailed(apiErr)
		return nil, apiErr
	}
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		usage = service.ResponseText2Usage(c, responseText, info.UpstreamModelName, info.GetEstimatePromptTokens())
	} else if usage.PromptTokens == 0 && usage.CompletionTokens > 0 {
		usage.PromptTokens = info.GetEstimatePromptTokens()
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage, nil
}

func cohereHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(errors.New("invalid response"), types.ErrorCodeBadResponseBody)
	}
	defer service.CloseResponseBodyGracefully(resp)
	createdTime := common.GetTimestamp()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	var cohereResp CohereResponse
	err = common.Unmarshal(responseBody, &cohereResp)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	observeCohereOutcome(info, cohereResp.FinishReason, cohereResponseText(cohereResp.Message.Content) != "" || cohereResp.Usage.BilledUnits.OutputTokens > 0)
	usage := dto.Usage{}
	usage.PromptTokens = cohereResp.Usage.BilledUnits.InputTokens
	usage.CompletionTokens = cohereResp.Usage.BilledUnits.OutputTokens
	usage.TotalTokens = cohereResp.Usage.BilledUnits.InputTokens + cohereResp.Usage.BilledUnits.OutputTokens

	var openaiResp dto.TextResponse
	openaiResp.Id = cohereResp.ID
	openaiResp.Created = createdTime
	openaiResp.Object = "chat.completion"
	openaiResp.Model = info.UpstreamModelName
	openaiResp.Usage = usage

	openaiResp.Choices = []dto.OpenAITextResponseChoice{
		{
			Index:        0,
			Message:      dto.Message{Content: cohereResponseText(cohereResp.Message.Content), Role: "assistant"},
			FinishReason: stopReasonCohere2OpenAI(cohereResp.FinishReason),
		},
	}

	jsonResponse, err := common.Marshal(openaiResp)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, _ = c.Writer.Write(jsonResponse)
	return &usage, nil
}

func cohereRerankHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(errors.New("invalid response"), types.ErrorCodeBadResponseBody)
	}
	defer service.CloseResponseBodyGracefully(resp)
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	var cohereResp CohereRerankResponseResult
	err = common.Unmarshal(responseBody, &cohereResp)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	usage := dto.Usage{}
	if cohereResp.Meta.BilledUnits.InputTokens == 0 {
		usage.PromptTokens = info.GetEstimatePromptTokens()
		usage.CompletionTokens = 0
		usage.TotalTokens = info.GetEstimatePromptTokens()
	} else {
		usage.PromptTokens = cohereResp.Meta.BilledUnits.InputTokens
		usage.CompletionTokens = cohereResp.Meta.BilledUnits.OutputTokens
		usage.TotalTokens = cohereResp.Meta.BilledUnits.InputTokens + cohereResp.Meta.BilledUnits.OutputTokens
	}

	var rerankResp dto.RerankResponse
	rerankResp.Results = cohereResp.Results
	rerankResp.Usage = usage

	jsonResponse, err := common.Marshal(rerankResp)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err = c.Writer.Write(jsonResponse); err != nil {
		common.SysLog(common.LogText("failed to write rerank response: %s", err.Error()))
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	return &usage, nil
}
