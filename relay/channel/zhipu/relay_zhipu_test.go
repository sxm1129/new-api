package zhipu

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type streamWriter struct {
	*httptest.ResponseRecorder
}

func (w *streamWriter) CloseNotify() <-chan bool {
	return make(chan bool, 1)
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

func TestZhipuStreamDisconnectAfterChunkBillsDeliveredText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}
	info.SetEstimatePromptTokens(9)

	usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(&errAfterReader{
			data: []byte("data:hello\n"),
			err:  io.ErrUnexpectedEOF,
		}),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 9, usage.PromptTokens)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, recorder.Body.String(), "hello")
	assert.Contains(t, recorder.Body.String(), "error")
	assert.NotContains(t, recorder.Body.String(), "[DONE]")
	require.NotNil(t, info.StreamStatus)
	assert.True(t, info.StreamStatus.ResponseFailed())
}

func TestZhipuStreamCutoffCancelAndMetaComplete(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("eof without meta and zero output marks failed without DONE", func(t *testing.T) {
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}
		info.SetEstimatePromptTokens(9)

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data:\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.False(t, helper.ResponseBodyStarted(c))
		assert.Empty(t, recorder.Body.String())
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("client cancel before output returns SkipRetry", func(t *testing.T) {
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		c.Request = req.WithContext(ctx)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data:hello\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("meta terminal emits DONE and returns meta usage", func(t *testing.T) {
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data:hi\nmeta:{\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n")),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 5, usage.TotalTokens)
		assert.False(t, info.StreamStatus.ResponseFailed())
		assert.Contains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("event error before output returns error without content or billing", func(t *testing.T) {
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}
		info.SetEstimatePromptTokens(12)

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("event:error\ndata:The server is busy, please try again later.\n\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.False(t, helper.ResponseBodyStarted(c))
		assert.NotContains(t, recorder.Body.String(), "server is busy")
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("event error after output marks failed without forwarding error as content or DONE", func(t *testing.T) {
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}
		info.SetEstimatePromptTokens(9)

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("event:add\ndata:hello\n\nevent:error\ndata:server busy\n\n")),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.Contains(t, recorder.Body.String(), "hello")
		assert.NotContains(t, recorder.Body.String(), `"content":"server busy"`)
		assert.Contains(t, recorder.Body.String(), `"error":`)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("meta non-success task_status fails without DONE", func(t *testing.T) {
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("event:finish\nmeta:{\"task_status\":\"FAILED\"}\n\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("idle timeout stops stalled scanner with timeout end reason", func(t *testing.T) {
		origTimeout := constant.StreamingTimeout
		constant.StreamingTimeout = 1
		t.Cleanup(func() { constant.StreamingTimeout = origTimeout })

		reader, writer := io.Pipe()
		defer writer.Close()
		recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}

		usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       reader,
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.Equal(t, relaycommon.StreamEndReasonTimeout, info.StreamStatus.EndReason)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})
}
