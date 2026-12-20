package cloudflare

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cfFailWriter struct {
	gin.ResponseWriter
	cancel func()
}

func (w *cfFailWriter) Write([]byte) (int, error) {
	if w.cancel != nil {
		w.cancel()
	}
	return 0, errors.New("write failed")
}

func (w *cfFailWriter) WriteString(string) (int, error) {
	if w.cancel != nil {
		w.cancel()
	}
	return 0, errors.New("write failed")
}

type cfTrackingErrReader struct {
	closed atomic.Bool
}

func (r *cfTrackingErrReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

func (r *cfTrackingErrReader) Close() error {
	r.closed.Store(true)
	return nil
}

func TestCloudflareEmptyStreamCutoffDoesNotEmitUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		StartTime:          time.Now(),
		ShouldIncludeUsage: true,
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "cf-model"},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}

	apiErr, usage := cfStreamHandler(c, info, resp)
	require.NotNil(t, apiErr)
	require.Nil(t, usage)
	assert.NotContains(t, rec.Body.String(), "usage")
	assert.NotContains(t, rec.Body.String(), "[DONE]")
	status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	require.True(t, ok)
	assert.True(t, status.ResponseFailed())
}

func TestCloudflareStreamWriteErrorAndCancelStopAndRefund(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("first write failure cancels and returns skip-retry error without billing DONE", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		reqCtx, cancel := context.WithCancel(context.Background())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
		c.Writer = &cfFailWriter{ResponseWriter: c.Writer, cancel: cancel}
		info := &relaycommon.RelayInfo{
			StartTime:   time.Now(),
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "cf-model"},
		}
		info.SetEstimatePromptTokens(42)
		stream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n"

		apiErr, usage := cfStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.NotContains(t, rec.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
		assert.Equal(t, relaycommon.StreamEndReasonClientGone, status.EndReason)
	})

	t.Run("partial output cutoff marks failed and emits protocol error without usage or DONE", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			StartTime:          time.Now(),
			ShouldIncludeUsage: true,
			ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "cf-model"},
		}
		info.SetEstimatePromptTokens(11)
		stream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"

		apiErr, usage := cfStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 11, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Contains(t, rec.Body.String(), "hello")
		assert.Contains(t, rec.Body.String(), "error")
		assert.NotContains(t, rec.Body.String(), "[DONE]")
		assert.NotContains(t, rec.Body.String(), `"usage":{`)
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("cfHandler and cfSTTHandler close body on read error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "cf-model"}}

		body1 := &cfTrackingErrReader{}
		apiErr, usage := cfHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body1})
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.True(t, body1.closed.Load())

		body2 := &cfTrackingErrReader{}
		apiErr, usage = cfSTTHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body2})
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.True(t, body2.closed.Load())
	})
}
