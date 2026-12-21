package xai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestXAIStreamHandlerEmptyFrameCutoffAndCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 10
	t.Cleanup(func() { constant.StreamingTimeout = origStreamingTimeout })

	t.Run("empty role delta followed by eof marks failed without billing or DONE", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "grok-3"}}
		info.SetEstimatePromptTokens(20)

		body := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"
		usage, apiErr := xAIStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.NotContains(t, rec.Body.String(), `"error":`)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("empty finish_reason string followed by eof marks failed without billing or DONE", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "grok-3"}}
		info.SetEstimatePromptTokens(20)

		body := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":\"\"}]}\n\n"
		usage, apiErr := xAIStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
		assert.NotContains(t, rec.Body.String(), `"error":`)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("client cancel before output returns SkipRetry", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		c.Request = req.WithContext(ctx)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "grok-3"}}

		usage, apiErr := xAIStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")),
		})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		require.NotNil(t, info.StreamStatus)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("total_tokens below prompt_tokens clamps completion_tokens to zero", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "grok-3"}}

		body := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"total_tokens\":6}}\n\n"
		usage, apiErr := xAIStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 10, usage.PromptTokens)
		assert.Equal(t, 0, usage.CompletionTokens)
		assert.Contains(t, rec.Body.String(), "[DONE]")
	})
}
