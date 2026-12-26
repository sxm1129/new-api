package baidu

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBaiduGetRequestURLMatchesASCIICase(t *testing.T) {
	apiKey := "case-client|case-secret"
	baiduTokenStore.Store(apiKey, BaiduAccessToken{
		AccessToken: "cached-token",
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	})
	t.Cleanup(func() { baiduTokenStore.Delete(apiKey) })

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl:    "https://aip.baidubce.com",
			ApiKey:            apiKey,
			UpstreamModelName: "ernie-4.0-8k",
		},
	}
	got, err := (&Adaptor{}).GetRequestURL(info)
	require.NoError(t, err)
	assert.Contains(t, got, "/chat/completions_pro?")
}

func TestBaiduStreamHandlerCutoffCancelAndComplete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 10
	t.Cleanup(func() { constant.StreamingTimeout = origStreamingTimeout })

	t.Run("all invalid json zero output marks failed and returns error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "ernie-bot"}}
		info.SetEstimatePromptTokens(12)

		apiErr, _ := baiduStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {broken\n\n")),
		})
		require.NotNil(t, apiErr)
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("client cancel before output returns SkipRetry and marks failed", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		c.Request = req.WithContext(ctx)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "ernie-bot"}}

		apiErr, _ := baiduStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"id\":\"1\",\"result\":\"hi\",\"is_end\":true}\n\n")),
		})
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("is_end completes cleanly with DONE and clamped usage", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "ernie-bot"}}

		apiErr, usage := baiduStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"id\":\"1\",\"result\":\"hello\",\"is_end\":true,\"usage\":{\"prompt_tokens\":10,\"total_tokens\":6}}\n\n")),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 10, usage.PromptTokens)
		assert.Equal(t, 0, usage.CompletionTokens)
		assert.False(t, info.StreamStatus.ResponseFailed())
		assert.Contains(t, rec.Body.String(), "hello")
		assert.Contains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("non-cancel write error before output returns SkipRetry", func(t *testing.T) {
		rec := &failingResponseWriter{ResponseRecorder: httptest.NewRecorder(), err: errors.New("broken pipe")}
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "ernie-bot"}}

		apiErr, usage := baiduStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"id\":\"1\",\"result\":\"hi\",\"is_end\":true}\n\n")),
		})
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.True(t, types.IsSkipRetryError(apiErr))
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("empty frame cutoff does not emit duplicate inline error frame", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "ernie-bot"}}

		apiErr, usage := baiduStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"id\":\"1\",\"result\":\"\"}\n\n")),
		})
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.NotContains(t, rec.Body.String(), `"error":`)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})
}

type failingResponseWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func (w *failingResponseWriter) WriteString(string) (int, error) {
	return 0, w.err
}
