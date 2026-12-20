package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newResponsesChatTestContext(t *testing.T, body string, isStream bool) (*gin.Context, *httptest.ResponseRecorder, *http.Response, *relaycommon.RelayInfo) {
	t.Helper()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set(common.RequestIdKey, "responses-test")

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	info := &relaycommon.RelayInfo{
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
		IsStream:           isStream,
		RelayFormat:        types.RelayFormatOpenAI,
		ShouldIncludeUsage: true,
		DisablePing:        true,
	}
	return c, recorder, resp, info
}

// primeStreamWithPing installs keepalive and writes one ping without waiting
// for the ticker. Written/Size become true; the business body has not started.
func primeStreamWithPing(t *testing.T, c *gin.Context) {
	t.Helper()
	stop := helper.StartStreamKeepAlive(c, time.Hour)
	t.Cleanup(stop)
	require.NoError(t, helper.PingData(c))
	require.True(t, c.Writer.Written())
	require.Greater(t, c.Writer.Size(), 0)
	require.False(t, helper.ResponseBodyStarted(c))
}

func TestOaiResponsesToChatStreamHandlerConvertsSSEOrderAndUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"q\":\"x\"}"}`,
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 2, usage.PromptTokens)
	require.Equal(t, 3, usage.CompletionTokens)
	require.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	require.Contains(t, got, `"role":"assistant"`)
	require.Contains(t, got, `"content":"hello"`)
	require.Contains(t, got, `"name":"lookup"`)
	require.Contains(t, got, `"arguments":"{\"q\":\"x\"}"`)
	require.Contains(t, got, `"finish_reason":"tool_calls"`)
	require.Contains(t, got, `"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5`)
	require.Contains(t, got, `data: [DONE]`)
	requireOrderedSubstrings(t, got,
		`"role":"assistant"`,
		`"content":"hello"`,
		`"name":"lookup"`,
		`"arguments":"{\"q\":\"x\"}"`,
		`"finish_reason":"tool_calls"`,
		`"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5`,
		`data: [DONE]`,
	)
}

func TestOaiResponsesToChatStreamHandlerConvertsClaudeSSETerminalsAndUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 2, usage.PromptTokens)
	assert.Equal(t, 3, usage.CompletionTokens)
	assert.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	assert.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	assert.Equal(t, 1, strings.Count(got, "event: message_start\n"))
	assert.Equal(t, 1, strings.Count(got, "event: content_block_stop\n"))
	assert.Equal(t, 1, strings.Count(got, "event: message_delta\n"))
	assert.Equal(t, 1, strings.Count(got, "event: message_stop\n"))

	messageDeltaFrame := ""
	for frame := range strings.SplitSeq(got, "\n\n") {
		if strings.HasPrefix(frame, "event: message_delta\n") {
			messageDeltaFrame = frame
			break
		}
	}
	require.NotEmpty(t, messageDeltaFrame)
	assert.Contains(t, messageDeltaFrame, `"type":"message_delta"`)
	assert.Contains(t, messageDeltaFrame, `"stop_reason":"end_turn"`)
	assert.Contains(t, messageDeltaFrame, `"input_tokens":2`)
	assert.Contains(t, messageDeltaFrame, `"output_tokens":3`)
	requireOrderedSubstrings(t, got,
		"event: message_start\n",
		"event: content_block_stop\n",
		"event: message_delta\n",
		"event: message_stop\n",
	)
}

func TestOaiResponsesToChatStreamHandlerFailedAfterDeltaWritesSSEError(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"message":"boom","type":"server_error","code":"server_error"}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	assert.Contains(t, got, "hello")
	assert.Contains(t, got, `"error"`)
	assert.Contains(t, got, "data:")
	assert.NotContains(t, got, "\n{")
	assert.NotContains(t, recorder.Header().Get("Content-Type"), "application/json")
	assert.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
}

func TestOaiResponsesToChatStreamHandlerUnwrittenCompletionDoesNotBillUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test"}}`,
		`data: {"type":"response.output_text.delta","delta":"VISIBLE"}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":5,"output_tokens":80,"total_tokens":85}}}`,
		``,
	}, "\n")
	writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: "VISIBLE"}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set(common.RequestIdKey, "responses-test")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	info := &relaycommon.RelayInfo{
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
		IsStream:           true,
		RelayFormat:        types.RelayFormatOpenAI,
		ShouldIncludeUsage: true,
		DisablePing:        true,
		StartTime:          time.Now(),
	}
	info.SetEstimatePromptTokens(5)

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.NotNil(t, err)
	assert.Nil(t, usage)
	assert.NotContains(t, writer.Body.String(), "VISIBLE")
}

func TestOaiResponsesToChatStreamHandlerEmptySuccessKeepsPromptEstimate(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`,
		`data: [DONE]`,
		``,
	}, "\n")
	c, _, resp, info := newResponsesChatTestContext(t, body, true)
	info.SetEstimatePromptTokens(5)

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 5, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 5, usage.TotalTokens)
}

func TestNoteDeliveredClaudeTextIncludesToolName(t *testing.T) {
	var delivered strings.Builder
	noteDeliveredClaudeText(&delivered, &dto.ClaudeResponse{
		Type:         "content_block_start",
		ContentBlock: &dto.ClaudeMediaMessage{Type: "tool_use", Name: "read_file"},
	})
	partial := `{"path":"main.go"}`
	noteDeliveredClaudeText(&delivered, &dto.ClaudeResponse{
		Type:  "content_block_delta",
		Delta: &dto.ClaudeMediaMessage{PartialJson: &partial},
	})
	assert.Equal(t, `read_file{"path":"main.go"}`, delivered.String())
}

func TestNoteDeliveredGeminiTextIncludesFunctionCall(t *testing.T) {
	var delivered strings.Builder
	noteDeliveredGeminiText(&delivered, &dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{
				{Text: "think", Thought: true},
				{FunctionCall: &dto.FunctionCall{FunctionName: "lookup", Arguments: map[string]any{"q": "x"}}},
			}},
		}},
	})
	assert.Equal(t, "think"+`lookup{"q":"x"}`, delivered.String())
}

func TestOaiResponsesToChatStreamHandlerGeminiToolCallStaysBillable(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	toolEvents := []string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"q\":\"x\"}"}`,
	}

	t.Run("failure after the tool frame", func(t *testing.T) {
		body := strings.Join(append(append([]string{}, toolEvents...),
			`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`,
			`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"message":"boom","type":"server_error","code":"server_error"}}}`,
			``,
		), "\n")
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		info.RelayFormat = types.RelayFormatGemini
		info.SetEstimatePromptTokens(5)

		usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, err)
		require.NotNil(t, usage)
		assert.Positive(t, usage.CompletionTokens)
		got := recorder.Body.String()
		assert.Contains(t, got, `"functionCall"`)
		assert.Contains(t, got, `"name":"lookup"`)
	})

	t.Run("final frame without official usage", func(t *testing.T) {
		body := strings.Join(append(append([]string{}, toolEvents...), `data: [DONE]`, ``), "\n")
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		info.RelayFormat = types.RelayFormatGemini
		info.SetEstimatePromptTokens(5)

		usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, err)
		require.NotNil(t, usage)
		assert.Positive(t, usage.CompletionTokens)
		got := recorder.Body.String()
		assert.Contains(t, got, `"functionCall"`)
		assert.Contains(t, got, `"name":"lookup"`)
	})

	t.Run("unwritten tool frame is not billed", func(t *testing.T) {
		body := strings.Join(append(append([]string{}, toolEvents...), `data: [DONE]`, ``), "\n")
		writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: `"name":"lookup"`}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(common.RequestIdKey, "responses-test")
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
			IsStream:    true,
			RelayFormat: types.RelayFormatGemini,
			DisablePing: true,
			StartTime:   time.Now(),
		}
		info.SetEstimatePromptTokens(5)

		usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
		require.NotNil(t, err)
		assert.Nil(t, usage)
		assert.NotContains(t, writer.Body.String(), `"name":"lookup"`)
	})
}

func TestOaiResponsesToChatStreamHandlerPingIsNotAReceivedBody(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	t.Run("empty cutoff", func(t *testing.T) {
		c, recorder, resp, info := newResponsesChatTestContext(t, "", true)
		info.StreamStatus = relaycommon.NewStreamStatus()
		info.StreamStatus.RequireTerminal()
		primeStreamWithPing(t, c)

		usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, err)
		assert.False(t, types.IsSkipRetryError(err))
		assert.Equal(t, http.StatusBadGateway, err.StatusCode)
		assert.False(t, helper.ResponseBodyStarted(c))
		assert.True(t, c.Writer.Written())
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.NotContains(t, recorder.Body.String(), "upstream stream ended")
	})

	t.Run("stream error before output", func(t *testing.T) {
		body := "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"message\":\"boom\",\"type\":\"server_error\",\"code\":\"server_error\"}}}\n\n"
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		primeStreamWithPing(t, c)

		usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, err)
		assert.False(t, types.IsSkipRetryError(err))
		assert.False(t, helper.ResponseBodyStarted(c))
		assert.True(t, c.Writer.Written())
		got := recorder.Body.String()
		assert.NotContains(t, got, "[DONE]")
		assert.NotContains(t, got, "boom")
	})

	t.Run("delta after ping is delivered", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"type":"response.output_text.delta","delta":"hello"}`,
			`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"message":"boom","type":"server_error","code":"server_error"}}}`,
			``,
		}, "\n")
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		primeStreamWithPing(t, c)

		usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, err)
		require.NotNil(t, usage)
		assert.Positive(t, usage.TotalTokens)
		assert.True(t, helper.ResponseBodyStarted(c))
		got := recorder.Body.String()
		assert.Contains(t, got, "hello")
		assert.Contains(t, got, `"error"`)
		assert.Contains(t, got, "data:")
	})
}

func TestOaiResponsesToChatBufferedStreamHandlerReturnsJSONFromSSE(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	body := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"buffered text"}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"q\":\"x\"}"}`,
		`data: {"type":"response.done","response":{"model":"gpt-test","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)

	usage, err := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 3, usage.TotalTokens)

	got := recorder.Body.String()
	require.NotContains(t, got, `data:`)
	require.Contains(t, got, `"object":"chat.completion"`)
	require.Contains(t, got, `"content":"buffered text"`)
	require.Contains(t, got, `"name":"lookup"`)
	require.Contains(t, got, `"arguments":"{\"q\":\"x\"}"`)
	require.Contains(t, got, `"finish_reason":"tool_calls"`)
}

func TestOaiResponsesToChatBufferedStreamHandlerPreservesInterleavedClaudeContent(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_1","delta":"**Planning file inspection**"}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
		`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"I’ll inspect the starter repository."}`,
		`data: {"type":"response.output_item.added","output_index":2,"item":{"type":"reasoning","id":"rs_2","summary":[]}}`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":2,"item_id":"rs_2","delta":"**Clarifying environment task requirements**"}`,
		`data: {"type":"response.output_item.added","output_index":3,"item":{"type":"message","id":"msg_2","role":"assistant","content":[]}}`,
		`data: {"type":"response.output_text.delta","output_index":3,"item_id":"msg_2","delta":"What would you like me to build?"}`,
		`data: {"type":"response.done","response":{"id":"resp_1","model":"gpt-test","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 3, usage.TotalTokens)

	var claudeResponse dto.ClaudeResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &claudeResponse))
	require.Len(t, claudeResponse.Content, 4)
	assert.Equal(t, []string{"thinking", "text", "thinking", "text"}, []string{
		claudeResponse.Content[0].Type,
		claudeResponse.Content[1].Type,
		claudeResponse.Content[2].Type,
		claudeResponse.Content[3].Type,
	})
	require.NotNil(t, claudeResponse.Content[0].Thinking)
	require.NotNil(t, claudeResponse.Content[2].Thinking)
	assert.Equal(t, "**Planning file inspection**", *claudeResponse.Content[0].Thinking)
	assert.Equal(t, "I’ll inspect the starter repository.", claudeResponse.Content[1].GetText())
	assert.Equal(t, "**Clarifying environment task requirements**", *claudeResponse.Content[2].Thinking)
	assert.Equal(t, "What would you like me to build?", claudeResponse.Content[3].GetText())
}

func TestOaiChatToResponsesStreamHandlerConvertsSSEOrderAndUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":\"x\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 2, usage.PromptTokens)
	require.Equal(t, 3, usage.CompletionTokens)
	require.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	require.Contains(t, got, `event: response.created`)
	require.Contains(t, got, `event: response.output_text.delta`)
	require.Contains(t, got, `"delta":"hello"`)
	require.Contains(t, got, `event: response.function_call_arguments.delta`)
	require.Contains(t, got, `"delta":"{\"q\":\"x\"}"`)
	require.Contains(t, got, `event: response.completed`)
	require.Contains(t, got, `"input_tokens":2`)
	require.Contains(t, got, `"output_tokens":3`)
	requireOrderedSubstrings(t, got,
		`event: response.created`,
		`event: response.output_item.added`,
		`event: response.output_text.delta`,
		`event: response.output_item.added`,
		`event: response.function_call_arguments.delta`,
		`event: response.output_text.done`,
		`event: response.function_call_arguments.done`,
		`event: response.completed`,
	)
}

func TestOaiChatToResponsesStreamHandlerEmptyDoneKeepsPromptEstimate(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	c, _, resp, info := newResponsesChatTestContext(t, "data: [DONE]\n\n", true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info.SetEstimatePromptTokens(9)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 9, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 9, usage.TotalTokens)
}

func TestOaiChatToResponsesStreamHandlerFirstWriteFailureDoesNotBill(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		``,
	}, "\n")
	writer := &responsesLifecycleWriter{
		ResponseRecorder: httptest.NewRecorder(),
		failWrite:        1,
		writeErr:         errors.New("downstream write failed"),
	}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "responses-test")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	info := &relaycommon.RelayInfo{
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
		IsStream:           true,
		RelayFormat:        types.RelayFormatOpenAIResponses,
		ShouldIncludeUsage: true,
		DisablePing:        true,
		StartTime:          time.Now(),
	}
	info.SetEstimatePromptTokens(3)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.NotNil(t, err)
	assert.Nil(t, usage)
	assert.NotContains(t, writer.Body.String(), "hello")
}

type failOnNeedleWriter struct {
	*httptest.ResponseRecorder
	needle string
}

func (w *failOnNeedleWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.needle) {
		return 0, errors.New("downstream write failed")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *failOnNeedleWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func TestOaiChatToResponsesStreamHandlerUnsentUsageChunkKeepsEarlierText(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"TAIL"},"finish_reason":null}],"usage":{"prompt_tokens":11,"completion_tokens":40,"total_tokens":51,"prompt_tokens_details":{"cached_tokens":9}}}`,
		``,
	}, "\n")
	writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: "TAIL"}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "responses-test")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	info := &relaycommon.RelayInfo{
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
		IsStream:           true,
		RelayFormat:        types.RelayFormatOpenAIResponses,
		ShouldIncludeUsage: true,
		DisablePing:        true,
		StartTime:          time.Now(),
	}
	info.SetEstimatePromptTokens(4)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 4, usage.PromptTokens)
	assert.Less(t, usage.CompletionTokens, 40)
	assert.Zero(t, usage.PromptTokensDetails.CachedTokens)
	assert.Contains(t, writer.Body.String(), "hello")
	assert.NotContains(t, writer.Body.String(), "TAIL")
}

func TestOaiChatToResponsesStreamHandlerErrorBeforeOutputReturnsEmptyUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"error":{"message":"upstream overloaded","type":"server_error","code":"server_error"}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 0, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 0, usage.TotalTokens)
	require.NotNil(t, info.StreamStatus)
	assert.True(t, info.StreamStatus.ResponseFailed())
	snap := info.StreamStatus.OutcomeSnapshot()
	assert.Equal(t, "server_error", snap.ErrorCode)
	assert.Equal(t, "server_error", snap.ErrorType)
	assert.Equal(t, http.StatusInternalServerError, snap.ErrorStatus)
	status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	require.True(t, ok)
	assert.True(t, status.ResponseFailed())

	got := recorder.Body.String()
	assert.Contains(t, got, "response.failed")
	assert.NotContains(t, got, `data: {"error"`)
	assert.NotContains(t, got, "[DONE]")
}

func TestOaiChatToResponsesStreamHandlerErrorAfterOutputKeepsUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`data: {"error":{"message":"boom","type":"server_error","code":"server_error"}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Positive(t, usage.CompletionTokens)
	assert.Positive(t, usage.TotalTokens)
	got := recorder.Body.String()
	assert.Contains(t, got, "hello")
	assert.Contains(t, got, "response.failed")
	assert.NotContains(t, got, `data: {"error"`)
	assert.NotContains(t, got, "[DONE]")
}

func TestOaiChatToResponsesStreamHandlerRestoresCodexCustomToolCall(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_exec","type":"function","function":{"name":"exec","arguments":"{\"input\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls -la\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	tools, marshalErr := common.Marshal([]map[string]any{
		{"type": "custom", "name": "exec", "description": "Run a shell command", "format": map[string]any{"type": "text"}},
	})
	require.NoError(t, marshalErr)
	converted, convertErr := service.ConvertRequestByID(c, info, relayconvert.ConverterOpenAIResponsesToOpenAIChat, &dto.OpenAIResponsesRequest{
		Model: "gpt-test",
		Input: []byte(`"list files"`),
		Tools: tools,
	})
	require.NoError(t, convertErr)
	chatRequest, ok := converted.Value.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	require.Len(t, chatRequest.Tools, 1)
	assert.Equal(t, "function", chatRequest.Tools[0].Type)
	assert.Equal(t, "exec", chatRequest.Tools[0].Function.Name)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	completed := completedResponseUsage(t, recorder.Body.String())
	assert.Equal(t, usage.CompletionTokens, completed.OutputTokens)
	assert.Equal(t, usage.TotalTokens, completed.TotalTokens)
	assert.Positive(t, usage.CompletionTokens)

	got := recorder.Body.String()
	assert.NotContains(t, got, `event: response.function_call_arguments`)
	assert.Contains(t, got, `"delta":"ls -la"`)
	assert.Contains(t, got, `"input":"ls -la"`)
	requireOrderedSubstrings(t, got,
		`event: response.output_item.added`,
		`"type":"custom_tool_call"`,
		`event: response.custom_tool_call_input.delta`,
		`event: response.custom_tool_call_input.done`,
		`event: response.output_item.done`,
		`event: response.completed`,
		`"type":"custom_tool_call"`,
	)
}

func completedResponseUsage(t *testing.T, body string) dto.Usage {
	t.Helper()
	marker := "event: response.completed"
	index := strings.Index(body, marker)
	require.NotEqual(t, -1, index)
	rest := body[index+len(marker):]
	dataIndex := strings.Index(rest, "data: ")
	require.NotEqual(t, -1, dataIndex)
	line := rest[dataIndex+len("data: "):]
	if end := strings.Index(line, "\n"); end >= 0 {
		line = line[:end]
	}
	var payload struct {
		Response struct {
			Usage dto.Usage `json:"usage"`
		} `json:"response"`
	}
	require.NoError(t, common.Unmarshal([]byte(line), &payload))
	return payload.Response.Usage
}

func requireOrderedSubstrings(t *testing.T, s string, parts ...string) {
	t.Helper()

	offset := 0
	for _, part := range parts {
		idx := strings.Index(s[offset:], part)
		require.NotEqualf(t, -1, idx, "missing %q after byte offset %d", part, offset)
		offset += idx + len(part)
	}
}

func TestOaiChatToResponsesStreamHandlerCutoffsDoNotFabricateCompleted(t *testing.T) {
	oldMode, oldTimeout := gin.Mode(), constant.StreamingTimeout
	gin.SetMode(gin.TestMode)
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		gin.SetMode(oldMode)
		constant.StreamingTimeout = oldTimeout
	})

	roleOnly := "data: {\"id\":\"chatcmpl_1\",\"object\":\"chat.completion.chunk\",\"created\":1710000000,\"model\":\"gpt-test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n"
	textDelta := "data: {\"id\":\"chatcmpl_1\",\"object\":\"chat.completion.chunk\",\"created\":1710000000,\"model\":\"gpt-test\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n"

	for _, tc := range []struct {
		name          string
		body          io.ReadCloser
		cancelCtx     bool
		wantSkipRetry bool
		wantBilled    bool
		wantErrEvent  bool
	}{
		{
			name: "empty EOF",
			body: io.NopCloser(strings.NewReader("")),
		},
		{
			name: "role-only EOF without output delta",
			body: io.NopCloser(strings.NewReader(roleOnly)),
		},
		{
			name: "role-only scanner error without output delta",
			body: io.NopCloser(&responsesLifecycleBody{
				data:     strings.NewReader(roleOnly),
				waiting:  make(chan struct{}),
				closed:   make(chan struct{}),
				readErr:  io.ErrUnexpectedEOF,
				closeErr: io.ErrUnexpectedEOF,
			}),
		},
		{
			name:          "role-only client cancel does not bill prompt",
			body:          io.NopCloser(strings.NewReader(roleOnly)),
			cancelCtx:     true,
			wantSkipRetry: true,
		},
		{
			name:         "partial text EOF emits error without completed",
			body:         io.NopCloser(strings.NewReader(textDelta)),
			wantBilled:   true,
			wantErrEvent: true,
		},
		{
			name: "partial text scanner error emits error without completed",
			body: io.NopCloser(&responsesLifecycleBody{
				data:     strings.NewReader(textDelta),
				waiting:  make(chan struct{}),
				closed:   make(chan struct{}),
				readErr:  io.ErrUnexpectedEOF,
				closeErr: io.ErrUnexpectedEOF,
			}),
			wantBilled:   true,
			wantErrEvent: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			if tc.cancelCtx {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			c.Request = req
			c.Set(common.RequestIdKey, "responses-cutoff-test")
			info := &relaycommon.RelayInfo{
				ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
				IsStream:           true,
				RelayFormat:        types.RelayFormatOpenAIResponses,
				ShouldIncludeUsage: true,
				DisablePing:        true,
				StartTime:          time.Now(),
			}
			info.SetEstimatePromptTokens(17)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       tc.body,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			}

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
			got := recorder.Body.String()
			assert.NotContains(t, got, "event: response.completed")
			require.NotNil(t, info.StreamStatus)
			assert.True(t, info.StreamStatus.ResponseFailed())
			ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			assert.True(t, ctxStatus.ResponseFailed())
			if tc.wantBilled {
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 17, usage.PromptTokens)
				assert.Positive(t, usage.CompletionTokens)
				if tc.wantErrEvent {
					assert.Contains(t, got, "event: error")
				}
				return
			}
			require.NotNil(t, apiErr)
			assert.Nil(t, usage)
			assert.Equal(t, tc.wantSkipRetry, types.IsSkipRetryError(apiErr))
		})
	}

	t.Run("finish_reason without DONE completes normally", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			``,
		}, "\n")
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info.SetEstimatePromptTokens(7)

		usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Contains(t, recorder.Body.String(), "event: response.completed")
		assert.False(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("post-scan finalResults write failure marks failed", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
			``,
		}, "\n")
		writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: "response.completed"}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set(common.RequestIdKey, "responses-final-fail")
		info := &relaycommon.RelayInfo{
			ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
			IsStream:           true,
			RelayFormat:        types.RelayFormatOpenAIResponses,
			ShouldIncludeUsage: true,
			DisablePing:        true,
			StartTime:          time.Now(),
		}
		info.SetEstimatePromptTokens(7)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}

		usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Positive(t, usage.CompletionTokens)
		assert.True(t, info.StreamStatus.ResponseFailed())
		ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, ctxStatus.ResponseFailed())
	})
}

func TestOaiResponsesToChatCutoffAndTerminalHandling(t *testing.T) {
	oldMode, oldTimeout := gin.Mode(), constant.StreamingTimeout
	gin.SetMode(gin.TestMode)
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		gin.SetMode(oldMode)
		constant.StreamingTimeout = oldTimeout
	})

	t.Run("stream empty EOF does not emit DONE or bill prompt", func(t *testing.T) {
		c, recorder, resp, info := newResponsesChatTestContext(t, "", true)
		info.SetEstimatePromptTokens(21)

		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.False(t, types.IsSkipRetryError(apiErr))
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.NotContains(t, recorder.Body.String(), `"finish_reason"`)
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
		ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, ctxStatus.ResponseFailed())
	})

	t.Run("stream response.completed without DONE completes normally", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
			`data: {"type":"response.output_text.delta","delta":"ok"}`,
			`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`,
			``,
		}, "\n")
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 5, usage.TotalTokens)
		assert.Contains(t, recorder.Body.String(), "data: [DONE]")
		assert.False(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("stream client cancel before output sets skip retry", func(t *testing.T) {
		c, _, resp, info := newResponsesChatTestContext(t, `data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\n", true)
		ctx, cancel := context.WithCancel(c.Request.Context())
		cancel()
		c.Request = c.Request.WithContext(ctx)

		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("stream final usage write failure before body start returns error", func(t *testing.T) {
		writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: `"usage"`}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(common.RequestIdKey, "responses-usage-fail")
		info := &relaycommon.RelayInfo{
			ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
			IsStream:           true,
			RelayFormat:        types.RelayFormatOpenAI,
			ShouldIncludeUsage: true,
			DisablePing:        true,
			StartTime:          time.Now(),
		}
		info.SetEstimatePromptTokens(9)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}

		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("stream type error before output fails without DONE or billing", func(t *testing.T) {
		body := "data: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"overloaded\"}\n\n"
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		info.SetEstimatePromptTokens(21)

		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.Contains(t, apiErr.Error(), "overloaded")
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.NotContains(t, recorder.Body.String(), `"finish_reason"`)
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("stream type error after delta bills delivered text and emits error without DONE", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"type":"response.output_text.delta","delta":"hello"}`,
			`data: {"type":"error","code":"server_error","message":"overloaded"}`,
			``,
		}, "\n")
		c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
		info.SetEstimatePromptTokens(12)

		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 12, usage.PromptTokens)
		assert.Positive(t, usage.CompletionTokens)
		got := recorder.Body.String()
		assert.Contains(t, got, "hello")
		assert.Contains(t, got, "overloaded")
		assert.NotContains(t, got, "[DONE]")
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("buffered handler rejects clean EOF, bare DONE, type error, and cancelled without terminal", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "empty EOF", body: ""},
			{name: "partial delta EOF", body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"},
			{name: "bare DONE without terminal", body: "data: [DONE]\n\n"},
			{name: "partial delta then DONE without terminal", body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\ndata: [DONE]\n\n"},
			{name: "top-level type error", body: "data: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"overloaded\"}\n\n"},
			{name: "response cancelled", body: "data: {\"type\":\"response.cancelled\",\"response\":{\"id\":\"resp_1\",\"status\":\"cancelled\"}}\n\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, recorder, resp, info := newResponsesChatTestContext(t, tc.body, false)

				usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
				require.Nil(t, usage)
				require.NotNil(t, apiErr)
				assert.Empty(t, recorder.Body.String())
				require.NotNil(t, info.StreamStatus)
				assert.True(t, info.StreamStatus.ResponseFailed())
				ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
				require.True(t, ok)
				assert.True(t, ctxStatus.ResponseFailed())
			})
		}
	})

	t.Run("buffered handler records client gone and skip retry on canceled context", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body io.Reader
		}{
			{
				name: "scanner error with canceled context",
				body: iotest.ErrReader(context.Canceled),
			},
			{
				name: "clean EOF without terminal with canceled context",
				body: strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, recorder, resp, info := newResponsesChatTestContext(t, "", false)
				ctx, cancel := context.WithCancel(c.Request.Context())
				cancel()
				c.Request = c.Request.WithContext(ctx)
				resp.Body = io.NopCloser(tc.body)

				usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
				require.Nil(t, usage)
				require.NotNil(t, apiErr)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
				assert.Empty(t, recorder.Body.String())
				require.NotNil(t, info.StreamStatus)
				assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
				assert.True(t, info.StreamStatus.ResponseFailed())
			})
		}
	})
}
