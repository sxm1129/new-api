package dify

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

func TestDifyStreamFailureStopsBeforeMessageEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	t.Run("write failure on second chunk skips message_end usage and DONE", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Writer = &selectiveFailWriter{
			ResponseWriter: c.Writer,
			failOn: func(s string) bool {
				return strings.Contains(s, "second")
			},
		}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
		info.SetEstimatePromptTokens(14)

		stream := "data: {\"event\":\"message\",\"answer\":\"first\"}\n\n" +
			"data: {\"event\":\"message\",\"answer\":\"second\"}\n\n" +
			"data: {\"event\":\"message_end\",\"metadata\":{\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":300,\"total_tokens\":800}}}\n\n"
		body := &trackingReadCloser{reader: strings.NewReader(stream)}
		usage, apiErr := difyStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.True(t, body.closed.Load())
		assert.Equal(t, 14, usage.PromptTokens)
		assert.NotEqual(t, 300, usage.CompletionTokens)
		assert.NotEqual(t, 800, usage.TotalTokens)
		assert.Contains(t, recorder.Body.String(), "first")
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("write failure on first chunk skips message_end and returns error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Writer = &selectiveFailWriter{
			ResponseWriter: c.Writer,
			failOn: func(string) bool {
				return true
			},
		}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
		info.SetEstimatePromptTokens(14)

		stream := "data: {\"event\":\"message\",\"answer\":\"first\"}\n\n" +
			"data: {\"event\":\"message_end\",\"metadata\":{\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":300,\"total_tokens\":800}}}\n\n"
		usage, apiErr := difyStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("unmarshal failure stops scan before message_end", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
		info.SetEstimatePromptTokens(10)

		stream := "data: {invalid-json}\n\n" +
			"data: {\"event\":\"message_end\",\"metadata\":{\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":300,\"total_tokens\":800}}}\n\n"
		usage, apiErr := difyStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("error event after text emits no DONE and bills only delivered text", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
		info.SetEstimatePromptTokens(9)

		stream := "data: {\"event\":\"message\",\"answer\":\"hello\"}\n\n" +
			"data: {\"event\":\"error\",\"message\":\"upstream failed\"}\n\n"
		usage, apiErr := difyStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 9, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("workflow_started only EOF marks ResponseFailed and returns retryable cutoff", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
		info.SetEstimatePromptTokens(12)

		usage, apiErr := difyStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"event\":\"workflow_started\",\"data\":{\"workflow_id\":\"wf_1\"}}\n\n")),
		})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.False(t, types.IsSkipRetryError(apiErr))
		assert.Empty(t, recorder.Body.String())
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("zero-output client cancel marks ResponseFailed and sets SkipRetry", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		reqCtx, cancel := context.WithCancel(context.Background())
		cancel()
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
		info.SetEstimatePromptTokens(12)

		usage, apiErr := difyStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"event\":\"message\",\"answer\":\"ignored\"}\n\n")),
		})
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})
}

func TestDifyStreamNodeTokenRecomputesTotalTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })
	prevDebug := constant.DifyDebug
	constant.DifyDebug = true
	t.Cleanup(func() { constant.DifyDebug = prevDebug })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}

	stream := "data: {\"event\":\"node_finished\",\"data\":{\"node_type\":\"llm\",\"status\":\"succeeded\"}}\n\n" +
		"data: {\"event\":\"message\",\"answer\":\"ok\"}\n\n" +
		"data: {\"event\":\"message_end\",\"metadata\":{\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}}\n\n"
	usage, apiErr := difyStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(stream)),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 10, usage.PromptTokens)
	assert.Equal(t, 6, usage.CompletionTokens)
	assert.Equal(t, 16, usage.TotalTokens)
	assert.Contains(t, recorder.Body.String(), "[DONE]")
}

func TestDifyHandlerClosesBodyOnReadError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "dify"}}
	body := &trackingReadCloser{reader: errReader{err: errors.New("read failed")}}

	usage, apiErr := difyHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
	assert.Nil(t, usage)
	require.NotNil(t, apiErr)
	assert.True(t, body.closed.Load())
}
