package coze

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestCozeStreamDisconnectAfterDeltaBillsDeliveredText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
	c.Set("coze_input_count", 7)

	body := "event:conversation.message.delta\ndata:{\"content\":\"hello\"}\n\n"
	usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(&errAfterReader{
			data: []byte(body),
			err:  io.ErrUnexpectedEOF,
		}),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.PromptTokens)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, recorder.Body.String(), "hello")
	assert.Contains(t, recorder.Body.String(), "error")
}

func TestCozeStreamBadDeltaWithoutTextReturnsError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}

	_, apiErr := cozeChatStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("event:conversation.message.delta\ndata:{not-json}\n\n")),
	})
	require.NotNil(t, apiErr)
	assert.NotContains(t, recorder.Body.String(), "[DONE]")
	status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	require.True(t, ok)
	assert.True(t, status.ResponseFailed())
}

type trackingReadCloser struct {
	reader io.Reader
	closed atomic.Bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

type errReader struct {
	err error
}

func (r errReader) Read([]byte) (int, error) {
	return 0, r.err
}

type selectiveFailWriter struct {
	gin.ResponseWriter
	failOn func(string) bool
}

func (w *selectiveFailWriter) Write(p []byte) (int, error) {
	if w.failOn != nil && w.failOn(string(p)) {
		return 0, errors.New("write failed")
	}
	return w.ResponseWriter.Write(p)
}

func (w *selectiveFailWriter) WriteString(s string) (int, error) {
	if w.failOn != nil && w.failOn(s) {
		return 0, errors.New("write failed")
	}
	return w.ResponseWriter.WriteString(s)
}

func TestCozeStreamErrorEventStopsLoopAndMarksFailed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("error event before delta returns api error and closes body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
		info.SetEstimatePromptTokens(13)

		stream := "event:error\ndata:{\"code\":4000,\"message\":\"boom\"}\n\n" +
			"event:conversation.chat.completed\ndata:{\"status\":\"completed\",\"usage\":{\"input_count\":99,\"output_count\":88,\"token_count\":187}}\n\n"
		body := &trackingReadCloser{reader: strings.NewReader(stream)}
		usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, body.closed.Load())
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.NotContains(t, recorder.Body.String(), `"finish_reason":"stop"`)
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("error event after delta stops before completed and uses estimate prompt tokens", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
		info.SetEstimatePromptTokens(17)

		stream := "event:conversation.message.delta\ndata:{\"content\":\"hello\"}\n\n" +
			"event:error\ndata:{\"code\":4001,\"message\":\"mid fail\"}\n\n" +
			"event:conversation.chat.completed\ndata:{\"status\":\"completed\",\"usage\":{\"input_count\":99,\"output_count\":88,\"token_count\":187}}\n\n"
		body := &trackingReadCloser{reader: strings.NewReader(stream)}
		usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.True(t, body.closed.Load())
		assert.Equal(t, 17, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.NotEqual(t, 187, usage.TotalTokens)
		assert.Contains(t, recorder.Body.String(), "hello")
		assert.Contains(t, recorder.Body.String(), "error")
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("failed chat status returns api error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}

		stream := "event:conversation.chat.failed\ndata:{\"status\":\"failed\",\"last_error\":{\"code\":5000,\"message\":\"chat failed\"}}\n\n"
		body := &trackingReadCloser{reader: strings.NewReader(stream)}
		usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, body.closed.Load())
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})
}

func TestCozeStreamWriteFailureAndFallbackUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("stop response write failure does not assign final usage", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Writer = &selectiveFailWriter{
			ResponseWriter: c.Writer,
			failOn: func(s string) bool {
				return strings.Contains(s, `"finish_reason":"stop"`)
			},
		}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
		info.SetEstimatePromptTokens(12)

		stream := "event:conversation.message.delta\ndata:{\"content\":\"hi\"}\n\n" +
			"event:conversation.chat.completed\ndata:{\"status\":\"completed\",\"usage\":{\"input_count\":500,\"output_count\":300,\"token_count\":800}}\n\n"
		usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 12, usage.PromptTokens)
		assert.NotEqual(t, 300, usage.CompletionTokens)
		assert.NotEqual(t, 800, usage.TotalTokens)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("clean completed stream fallback uses estimate prompt tokens when coze_input_count is zero", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
		info.SetEstimatePromptTokens(19)

		stream := "event:conversation.message.delta\ndata:{\"content\":\"world\"}\n\n" +
			"event:conversation.chat.completed\ndata:{\"status\":\"completed\",\"usage\":{\"input_count\":0,\"output_count\":0,\"token_count\":0}}\n\n"
		usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 19, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Contains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("missing terminal event on empty or delta EOF marks failed without DONE", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			stream      string
			wantErr     bool
			wantContent string
		}{
			{
				name:    "empty body EOF returns cutoff error",
				stream:  "",
				wantErr: true,
			},
			{
				name:    "chat created only EOF returns cutoff error",
				stream:  "event:conversation.chat.created\ndata:{\"status\":\"in_progress\"}\n\n",
				wantErr: true,
			},
			{
				name:    "empty delta then error event returns error and refunds",
				stream:  "event:conversation.message.delta\ndata:{\"content\":\"\"}\n\nevent:error\ndata:{\"code\":4000,\"message\":\"boom\"}\n\n",
				wantErr: true,
			},
			{
				name:        "partial delta then clean EOF bills delivered text with protocol error",
				stream:      "event:conversation.message.delta\ndata:{\"content\":\"world\"}\n\n",
				wantContent: "world",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
				info.SetEstimatePromptTokens(19)

				usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.stream)),
				})
				assert.NotContains(t, recorder.Body.String(), "[DONE]")
				status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
				require.True(t, ok)
				assert.True(t, status.ResponseFailed())
				if tc.wantErr {
					assert.Nil(t, usage)
					require.NotNil(t, apiErr)
					return
				}
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 19, usage.PromptTokens)
				assert.Greater(t, usage.CompletionTokens, 0)
				assert.Contains(t, recorder.Body.String(), tc.wantContent)
				assert.Contains(t, recorder.Body.String(), "error")
			})
		}
	})

	t.Run("zero-output client cancel returns skip-retry error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		reqCtx, cancel := context.WithCancel(context.Background())
		cancel()
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
		info.SetEstimatePromptTokens(19)

		usage, apiErr := cozeChatStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("event:conversation.message.delta\ndata:{\"content\":\"ignored\"}\n\n")),
		})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
		assert.Equal(t, relaycommon.StreamEndReasonClientGone, status.EndReason)
	})

	t.Run("non-stream read error closes response body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "coze-bot"}}
		body := &trackingReadCloser{reader: errReader{err: errors.New("read failed")}}

		usage, apiErr := cozeChatHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, body.closed.Load())
	})

	t.Run("DoRequest returns unmarshal error instead of ignoring invalid JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{not-json"))
		}))
		t.Cleanup(srv.Close)

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelBaseUrl: srv.URL,
				ApiKey:         "test-key",
			},
			IsStream: false,
		}
		a := &Adaptor{}
		resp, err := a.DoRequest(c, info, strings.NewReader(`{}`))
		assert.Nil(t, resp)
		require.Error(t, err)
	})
}
