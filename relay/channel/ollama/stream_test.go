package ollama

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOllamaChatHandlerNonStreamToolCalls(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name   string
		raw    string
		wantID string
	}{
		{
			name:   "compact json per-line parse path",
			raw:    `{"model":"llama3.1","created_at":"2026-05-27T12:00:00Z","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_upstream","function":{"name":"get_weather","arguments":{"city":"Paris","days":0}}}]},"done":true,"done_reason":"stop","prompt_eval_count":5,"eval_count":7}`,
			wantID: "call_upstream",
		},
		{
			name: "pretty json fallback parse path",
			raw: `{
  "model": "llama3.1",
  "created_at": "2026-05-27T12:00:00Z",
  "message": {
    "role": "assistant",
    "content": "",
    "tool_calls": [
      {
        "function": {
          "name": "get_weather",
          "arguments": {
            "city": "Paris",
            "days": 0
          }
        }
      }
    ]
  },
  "done": true,
  "done_reason": "stop",
  "prompt_eval_count": 5,
  "eval_count": 7
}`,
			wantID: "call_0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(tt.raw)),
			}

			usage, apiErr := ollamaChatHandler(c, &relaycommon.RelayInfo{
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "fallback-model"},
			}, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 12, usage.TotalTokens)

			var out dto.OpenAITextResponse
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &out))
			require.Len(t, out.Choices, 1)
			assert.Equal(t, constant.FinishReasonToolCalls, out.Choices[0].FinishReason)

			var toolCalls []dto.ToolCallResponse
			require.NoError(t, common.Unmarshal(out.Choices[0].Message.ToolCalls, &toolCalls))
			require.Len(t, toolCalls, 1)
			assert.Equal(t, tt.wantID, toolCalls[0].ID)
			assert.Equal(t, "function", toolCalls[0].Type)
			assert.Equal(t, "get_weather", toolCalls[0].Function.Name)
			assert.Nil(t, toolCalls[0].Index)

			var args map[string]any
			require.NoError(t, common.Unmarshal([]byte(toolCalls[0].Function.Arguments), &args))
			assert.Equal(t, "Paris", args["city"])
			assert.Equal(t, float64(0), args["days"])
		})
	}
}

func TestBuildOllamaStreamDelta(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		startIndex    int
		wantContent   string
		wantReasoning string
		wantToolCalls []struct {
			id        string
			name      string
			index     int
			arguments string
		}
		wantNextIndex int
		wantPayload   bool
	}{
		{
			name:        "chat content",
			raw:         `{"message":{"content":"hello"}}`,
			wantContent: "hello",
			wantPayload: true,
		},
		{
			name:        "generate content",
			raw:         `{"response":"hello"}`,
			wantContent: "hello",
			wantPayload: true,
		},
		{
			name:          "thinking json string",
			raw:           `{"message":{"thinking":"consider this"}}`,
			wantReasoning: "consider this",
			wantPayload:   true,
		},
		{
			name:          "thinking raw fallback",
			raw:           `{"message":{"thinking":{"step":"consider this"}}}`,
			wantReasoning: `{"step":"consider this"}`,
			wantPayload:   true,
		},
		{
			name:       "multiple tool calls",
			raw:        `{"message":{"tool_calls":[{"id":"call_upstream","function":{"name":"get_weather","arguments":{"city":"Paris"}}},{"function":{"name":"get_time","arguments":{"timezone":"UTC"}}}]}}`,
			startIndex: 2,
			wantToolCalls: []struct {
				id        string
				name      string
				index     int
				arguments string
			}{
				{id: "call_upstream", name: "get_weather", index: 2, arguments: `{"city":"Paris"}`},
				{id: "call_3", name: "get_time", index: 3, arguments: `{"timezone":"UTC"}`},
			},
			wantNextIndex: 4,
			wantPayload:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var chunk ollamaChatStreamChunk
			require.NoError(t, common.Unmarshal([]byte(tt.raw), &chunk))

			toolCallIndex := tt.startIndex
			delta, hasPayload := buildOllamaStreamDelta(&chunk, "response-id", 123, "model", &toolCallIndex)
			assert.Equal(t, tt.wantPayload, hasPayload)
			assert.Equal(t, tt.wantContent, delta.Choices[0].Delta.GetContentString())
			assert.Equal(t, tt.wantReasoning, delta.Choices[0].Delta.GetReasoningContent())
			assert.Equal(t, tt.wantNextIndex, toolCallIndex)

			if tt.wantToolCalls == nil {
				assert.Empty(t, delta.Choices[0].Delta.ToolCalls)
				return
			}
			require.Len(t, delta.Choices[0].Delta.ToolCalls, len(tt.wantToolCalls))
			for i, want := range tt.wantToolCalls {
				got := delta.Choices[0].Delta.ToolCalls[i]
				assert.Equal(t, want.id, got.ID)
				assert.Equal(t, "function", got.Type)
				assert.Equal(t, want.name, got.Function.Name)
				assert.Equal(t, want.arguments, got.Function.Arguments)
				require.NotNil(t, got.Index)
				assert.Equal(t, want.index, *got.Index)
			}
		})
	}
}

func TestOllamaStreamHandlerDoneToolCalls(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"model":"qwen3-coder","created_at":"2026-05-27T12:00:00Z","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"get_weather","arguments":{"city":"北京"}}},{"function":{"name":"get_time","arguments":{"timezone":"Asia/Shanghai"}}}]},"done":true,"done_reason":"stop","prompt_eval_count":5,"eval_count":7}`)),
	}

	usage, apiErr := ollamaStreamHandler(c, &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "fallback-model"},
	}, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 12, usage.TotalTokens)

	var chunks []dto.ChatCompletionsStreamResponse
	for _, line := range strings.Split(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk dto.ChatCompletionsStreamResponse
		require.NoError(t, common.Unmarshal([]byte(data), &chunk))
		chunks = append(chunks, chunk)
	}

	var toolChunkIndex, stopChunkIndex int = -1, -1
	for i := range chunks {
		if len(chunks[i].Choices) == 0 {
			continue
		}
		if len(chunks[i].Choices[0].Delta.ToolCalls) > 0 {
			toolChunkIndex = i
		}
		if chunks[i].Choices[0].FinishReason != nil {
			stopChunkIndex = i
		}
	}
	require.NotEqual(t, -1, toolChunkIndex)
	require.NotEqual(t, -1, stopChunkIndex)
	assert.Less(t, toolChunkIndex, stopChunkIndex)

	toolCalls := chunks[toolChunkIndex].Choices[0].Delta.ToolCalls
	require.Len(t, toolCalls, 2)
	assert.Equal(t, "call_0", toolCalls[0].ID)
	assert.Equal(t, "call_1", toolCalls[1].ID)
	require.NotNil(t, toolCalls[0].Index)
	require.NotNil(t, toolCalls[1].Index)
	assert.Equal(t, 0, *toolCalls[0].Index)
	assert.Equal(t, 1, *toolCalls[1].Index)
	assert.Equal(t, constant.FinishReasonToolCalls, *chunks[stopChunkIndex].Choices[0].FinishReason)
	assert.Contains(t, w.Body.String(), "data: [DONE]")
}

type errAfterReader struct {
	data []byte
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.err == nil {
			return 0, io.EOF
		}
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

type cancelAfterFlushWriter struct {
	*httptest.ResponseRecorder
	needle    string
	sawNeedle bool
	cancel    context.CancelFunc
}

func (w *cancelAfterFlushWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.needle) {
		w.sawNeedle = true
	}
	return w.ResponseRecorder.Write(p)
}

func (w *cancelAfterFlushWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *cancelAfterFlushWriter) Flush() {
	w.ResponseRecorder.Flush()
	if w.sawNeedle && w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
}

func TestOllamaStreamDisconnectBeforeDoneBillsDeliveredText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := &errAfterReader{
		data: []byte("{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},\"done\":false}\n"),
		err:  io.ErrUnexpectedEOF,
	}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
	info.SetEstimatePromptTokens(11)

	usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(body),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 11, usage.PromptTokens)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, w.Body.String(), "hello")
	assert.Contains(t, w.Body.String(), "error")
}

func TestOllamaStreamEmptyDoneKeepsPromptEstimate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = prev })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "llama"},
		IsStream:    true,
		StartTime:   time.Now(),
	}
	info.SetEstimatePromptTokens(7)
	body := `{"model":"llama","done":true,"done_reason":"stop","prompt_eval_count":7,"eval_count":0}` + "\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/x-ndjson"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	usage, apiErr := ollamaStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 7, usage.TotalTokens)
	assert.Contains(t, rec.Body.String(), "[DONE]")
}

func TestOllamaStreamCutoffAndErrorHandling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = prev })

	t.Run("empty EOF does not commit start chunk and fails retryably", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
		info.SetEstimatePromptTokens(9)

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.False(t, types.IsSkipRetryError(apiErr))
		assert.False(t, helper.ResponseBodyStarted(c))
		assert.Empty(t, rec.Body.String())
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
		ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, ctxStatus.ResponseFailed())
	})

	t.Run("bad json on first line does not commit start chunk", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("{bad-json\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.Empty(t, rec.Body.String())
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("partial text followed by clean EOF marks failed and bills delivered text", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
		info.SetEstimatePromptTokens(11)

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},\"done\":false}\n")),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 11, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Contains(t, rec.Body.String(), "hello")
		assert.Contains(t, rec.Body.String(), `"error"`)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
		assert.True(t, info.StreamStatus.ResponseFailed())
		ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, ctxStatus.ResponseFailed())
	})

	t.Run("done with zero counts estimates delivered text and prompt", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
		info.SetEstimatePromptTokens(13)
		body := strings.Join([]string{
			`{"message":{"role":"assistant","content":"hello world"},"done":false}`,
			`{"model":"qwen","done":true,"done_reason":"stop","prompt_eval_count":0,"eval_count":0}`,
			``,
		}, "\n")

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 13, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
		assert.False(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("done with eval count and zero prompt count keeps prompt estimate", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
		info.SetEstimatePromptTokens(15)
		body := strings.Join([]string{
			`{"message":{"role":"assistant","content":"hello"},"done":false}`,
			`{"model":"qwen","done":true,"done_reason":"stop","prompt_eval_count":0,"eval_count":9}`,
			``,
		}, "\n")

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 15, usage.PromptTokens)
		assert.Equal(t, 9, usage.CompletionTokens)
		assert.Equal(t, 24, usage.TotalTokens)
	})

	t.Run("client cancel before output sets skip retry and marks failed", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		c.Request = req.WithContext(ctx)
		info := relaycommon.GenRelayInfoOpenAI(c, nil)
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},\"done\":false}\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
		assert.False(t, info.HasSendResponse())
	})

	t.Run("scanner error with canceled context records client gone and skip retry", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		c.Request = req.WithContext(ctx)
		info := relaycommon.GenRelayInfoOpenAI(c, nil)
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(&errAfterReader{err: context.Canceled}),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
		assert.False(t, info.HasSendResponse())
	})

	t.Run("scanner error with canceled context after output bills delivered text without error event", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(req.Context())
		writer := &cancelAfterFlushWriter{ResponseRecorder: rec, needle: "hello", cancel: cancel}
		c, _ := gin.CreateTestContext(writer)
		c.Request = req.WithContext(ctx)
		info := relaycommon.GenRelayInfoOpenAI(c, nil)
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}
		info.SetEstimatePromptTokens(9)
		body := &errAfterReader{
			data: []byte("{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},\"done\":false}\n"),
			err:  context.Canceled,
		}

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(body),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 9, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.True(t, info.HasSendResponse())
		assert.NotContains(t, rec.Body.String(), `"error"`)
	})

	t.Run("first response time is set only after a payload chunk flushes", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			body     string
			needle   string
			wantSent bool
		}{
			{
				name:     "empty EOF",
				body:     "",
				wantSent: false,
			},
			{
				name:     "empty done frame",
				body:     `{"model":"qwen","done":true,"done_reason":"stop","prompt_eval_count":3,"eval_count":0}` + "\n",
				wantSent: false,
			},
			{
				name:     "write error on first payload chunk",
				body:     `{"message":{"role":"assistant","content":"FIRST"},"done":false}` + "\n",
				needle:   "FIRST",
				wantSent: false,
			},
			{
				name:     "streaming content chunk",
				body:     `{"message":{"role":"assistant","content":"hello"},"done":false}` + "\n" + `{"model":"qwen","done":true,"done_reason":"stop"}` + "\n",
				wantSent: true,
			},
			{
				name:     "single done chunk with tool call",
				body:     `{"model":"qwen","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"ping","arguments":{}}}]},"done":true,"done_reason":"stop"}` + "\n",
				wantSent: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				var c *gin.Context
				if tc.needle != "" {
					c, _ = gin.CreateTestContext(&ollamaFailOnNeedleWriter{ResponseRecorder: rec, needle: tc.needle})
				} else {
					c, _ = gin.CreateTestContext(rec)
				}
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := relaycommon.GenRelayInfoOpenAI(c, nil)
				info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}
				info.StartTime = time.Now().Add(-time.Millisecond)
				require.False(t, info.HasSendResponse())

				_, _ = ollamaStreamHandler(c, info, &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				})
				assert.Equal(t, tc.wantSent, info.HasSendResponse())
			})
		}
	})

	t.Run("midstream invalid json and scanner error mark failed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body io.ReadCloser
		}{
			{
				name: "bad json after text",
				body: io.NopCloser(strings.NewReader("{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},\"done\":false}\n{bad-json\n")),
			},
			{
				name: "scanner error after text",
				body: io.NopCloser(&errAfterReader{
					data: []byte("{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},\"done\":false}\n"),
					err:  io.ErrUnexpectedEOF,
				}),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
				info.SetEstimatePromptTokens(8)

				usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       tc.body,
				})
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 8, usage.PromptTokens)
				assert.Greater(t, usage.CompletionTokens, 0)
				assert.True(t, info.StreamStatus.ResponseFailed())
				ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
				require.True(t, ok)
				assert.True(t, ctxStatus.ResponseFailed())
			})
		}
	})

	t.Run("midstream write failure after text marks failed", func(t *testing.T) {
		writer := &ollamaFailOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: "SECOND"}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}}
		info.SetEstimatePromptTokens(6)
		body := strings.Join([]string{
			`{"message":{"role":"assistant","content":"FIRST"},"done":false}`,
			`{"message":{"role":"assistant","content":"SECOND"},"done":false}`,
			``,
		}, "\n")

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 6, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.True(t, info.StreamStatus.ResponseFailed())
		ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, ctxStatus.ResponseFailed())
	})
}

type ollamaFailOnNeedleWriter struct {
	*httptest.ResponseRecorder
	needle string
}

func (w *ollamaFailOnNeedleWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.needle) {
		return 0, errors.New("downstream write failed")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *ollamaFailOnNeedleWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func TestPullOllamaModelUsesChannelProxy(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	proxyHits := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxy.Close)

	err := PullOllamaModel(upstream.URL, "ollama-key", "llama3", dto.ChannelSettings{Proxy: proxy.URL})
	require.NoError(t, err)
	assert.Equal(t, 1, proxyHits)
	assert.Zero(t, upstreamHits)
}

func TestOllamaStreamBareEOFAfterStartHonorsNoChargeEmptyFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 10
	t.Cleanup(func() { constant.StreamingTimeout = origStreamingTimeout })

	streamBody := "{\"message\":{\"role\":\"assistant\",\"content\":\"\"},\"done\":false}\n"
	t.Run("disabled emits error and returns prompt usage", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := relaycommon.GenRelayInfoOpenAI(c, nil)
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}
		info.SetEstimatePromptTokens(15)

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(streamBody)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 15, usage.PromptTokens)
		assert.Contains(t, rec.Body.String(), `"error":`)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("enabled returns cutoff error for refund", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := relaycommon.GenRelayInfoOpenAI(c, nil)
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "qwen"}
		info.ChannelSetting.NoChargeEmptyFailure = true
		info.SetEstimatePromptTokens(15)

		usage, apiErr := ollamaStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(streamBody)),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.Equal(t, helper.UpstreamStreamCutOffError().GetErrorCode(), apiErr.GetErrorCode())
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})
}

func TestFetchOllamaVersionBoundsBodyAndHidesUpstreamErrorPayload(t *testing.T) {
	t.Run("non-200 error omits raw upstream body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("internal-secret-backend-stack-trace"))
		}))
		defer srv.Close()

		_, err := FetchOllamaVersion(srv.URL, "", dto.ChannelSettings{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "status 502")
		assert.NotContains(t, err.Error(), "internal-secret-backend-stack-trace")
	})

	t.Run("oversized response body is rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":"` + strings.Repeat("a", 70*1024) + `"}`))
		}))
		defer srv.Close()

		_, err := FetchOllamaVersion(srv.URL, "", dto.ChannelSettings{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded")
	})
}

func TestOllamaToolCallFinishReason(t *testing.T) {
	const body = `{"message":{"tool_calls":[{"function":{"name":"lookup","arguments":{"q":"x"}}}]},"done":false}
{"done":true,"done_reason":"length"}`
	for _, stream := range []bool{false, true} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		info := &relaycommon.RelayInfo{
			IsStream:    stream,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "llama3.1"},
		}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
		_, apiErr := (&Adaptor{}).DoResponse(c, resp, info)
		require.Nil(t, apiErr)
		assert.Contains(t, w.Body.String(), `"name":"lookup"`, "stream=%t", stream)
		assert.Contains(t, w.Body.String(), `"finish_reason":"length"`, "stream=%t", stream)
	}
}
