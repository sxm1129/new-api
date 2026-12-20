package cohere

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestCohereStreamFlushFailureReleasesReader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Writer = failingStreamWriter{ResponseWriter: ctx.Writer}
	body := &closeUnblocksReader{release: make(chan struct{})}
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}

	done := make(chan *types.NewAPIError, 1)
	go func() {
		_, apiErr := cohereStreamHandler(ctx, info, resp)
		done <- apiErr
	}()
	select {
	case apiErr := <-done:
		require.NotNil(t, apiErr)
	case <-time.After(2 * time.Second):
		t.Fatal("reader remained blocked after flush failure")
	}
	assert.True(t, body.closed.Load())
}

func TestCohereStreamClientCancelBeforeFirstChunk(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("already canceled context skips DONE and returns skip-retry error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		reqCtx, cancel := context.WithCancel(context.Background())
		cancel()
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
		body := &closeUnblocksReader{release: make(chan struct{})}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(11)

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.True(t, body.closed.Load())
	})

	t.Run("canceled while waiting for first chunk skips DONE and releases reader", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		reqCtx, cancel := context.WithCancel(context.Background())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		body := &blockingFirstReadReader{entered: make(chan struct{}), release: make(chan struct{})}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(11)

		type result struct {
			err *types.NewAPIError
		}
		done := make(chan result, 1)
		go func() {
			usage, apiErr := cohereStreamHandler(ctx, info, resp)
			assert.Nil(t, usage)
			done <- result{err: apiErr}
		}()
		select {
		case <-body.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("reader did not start")
		}
		cancel()
		select {
		case res := <-done:
			require.NotNil(t, res.err)
			assert.True(t, types.IsSkipRetryError(res.err))
		case <-time.After(2 * time.Second):
			t.Fatal("handler remained blocked after client cancel")
		}
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.True(t, body.closed.Load())
	})
}

func TestCohereStreamClientCancelMidStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	reqCtx, cancel := context.WithCancel(context.Background())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
	var flushes atomic.Int32
	ctx.Writer = &hookStreamWriter{
		ResponseWriter: ctx.Writer,
		onFlush: func() {
			if flushes.Add(1) == 1 {
				cancel()
			}
		},
	}
	body := &closeUnblocksReader{release: make(chan struct{})}
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
	info.SetEstimatePromptTokens(9)

	done := make(chan struct{})
	go func() {
		defer close(done)
		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		assert.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 9, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler remained blocked after mid-stream cancel")
	}
	assert.Contains(t, recorder.Body.String(), `"content":"hi"`)
	assert.NotContains(t, recorder.Body.String(), "[DONE]")
	assert.True(t, body.closed.Load())
}

func TestCohereStreamIsFinishedUsageOnlyAfterFlush(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("flush failure on IsFinished does not bill undelivered billed_units", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		var writes atomic.Int32
		ctx.Writer = &failAfterNWriteWriter{
			ResponseWriter: ctx.Writer,
			failOn: func(s string) bool {
				return strings.Contains(s, `"finish_reason":"stop"`) || writes.Load() > 0 && strings.Contains(s, `"choices"`)
			},
			onSuccess: func() { writes.Add(1) },
		}
		payload := "{\"text\":\"hi\"}\n" +
			"{\"is_finished\":true,\"finish_reason\":\"COMPLETE\",\"response\":{\"meta\":{\"billed_units\":{\"input_tokens\":500,\"output_tokens\":300}}}}\n"
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(7)

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		assert.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 7, usage.PromptTokens)
		assert.NotEqual(t, 300, usage.CompletionTokens)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("flush failure on IsFinished after render does not bill undelivered billed_units", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		reqCtx, cancel := context.WithCancel(context.Background())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)
		ctx.Writer = &failAfterNWriteWriter{
			ResponseWriter: ctx.Writer,
			failOn:         func(string) bool { return false },
			onWrite: func(s string) {
				if strings.Contains(s, `"finish_reason":"stop"`) {
					cancel()
				}
			},
		}
		payload := "{\"text\":\"hi\"}\n" +
			"{\"is_finished\":true,\"finish_reason\":\"COMPLETE\",\"response\":{\"meta\":{\"billed_units\":{\"input_tokens\":500,\"output_tokens\":300}}}}\n"
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(7)

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		assert.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 7, usage.PromptTokens)
		assert.NotEqual(t, 300, usage.CompletionTokens)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
	})

	t.Run("successful IsFinished applies billed_units including total tokens", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		payload := "{\"text\":\"hi\"}\n" +
			"{\"is_finished\":true,\"finish_reason\":\"COMPLETE\",\"response\":{\"meta\":{\"billed_units\":{\"input_tokens\":12,\"output_tokens\":5}}}}\n"
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(7)

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 12, usage.PromptTokens)
		assert.Equal(t, 5, usage.CompletionTokens)
		assert.Equal(t, 17, usage.TotalTokens)
		assert.Contains(t, recorder.Body.String(), "[DONE]")
	})
}

func TestCohereStreamEOFAndErrorHandling(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("empty EOF returns error without DONE and marks response failed", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.True(t, info.FirstResponseTime.IsZero())
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](ctx, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("truncated EOF after chunk emits protocol error without DONE", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{\"text\":\"hi\"}\n"))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(8)

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 8, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.False(t, info.FirstResponseTime.IsZero())
		assert.Contains(t, recorder.Body.String(), "error")
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](ctx, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("FirstResponseTime set via GenRelayInfo after first flushed chunk", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{\"text\":\"hi\"}\n{\"is_finished\":true,\"finish_reason\":\"COMPLETE\"}\n"))}
		info, err := relaycommon.GenRelayInfo(ctx, types.RelayFormatOpenAI, nil, nil)
		require.NoError(t, err)
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "command"}
		require.False(t, info.HasSendResponse())

		_, apiErr := cohereStreamHandler(ctx, info, resp)
		require.Nil(t, apiErr)
		assert.True(t, info.HasSendResponse())
		assert.False(t, info.FirstResponseTime.Before(info.StartTime))
	})

	t.Run("FirstResponseTime not set on unmarshal or write failure", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{bad-json}\n"))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}

		_, apiErr := cohereStreamHandler(ctx, info, resp)
		require.NotNil(t, apiErr)
		assert.True(t, info.FirstResponseTime.IsZero())

		recorder2 := httptest.NewRecorder()
		ctx2, _ := gin.CreateTestContext(recorder2)
		ctx2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx2.Writer = failingStreamWriter{ResponseWriter: ctx2.Writer}
		resp2 := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{\"text\":\"hi\"}\n"))}
		info2 := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}

		_, apiErr2 := cohereStreamHandler(ctx2, info2, resp2)
		require.NotNil(t, apiErr2)
		assert.True(t, info2.FirstResponseTime.IsZero())
	})

	t.Run("finish_reason ERROR fails stream without DONE or billed_units", func(t *testing.T) {
		for _, reason := range []string{"ERROR", "ERROR_TOXIC", "ERROR_LIMIT"} {
			t.Run(reason, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
				payload := "{\"text\":\"hi\"}\n" +
					"{\"is_finished\":true,\"finish_reason\":\"" + reason + "\",\"response\":{\"meta\":{\"billed_units\":{\"input_tokens\":500,\"output_tokens\":300}}}}\n"
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
				info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
				info.SetEstimatePromptTokens(6)

				usage, apiErr := cohereStreamHandler(ctx, info, resp)
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 6, usage.PromptTokens)
				assert.NotEqual(t, 300, usage.CompletionTokens)
				assert.Contains(t, recorder.Body.String(), "error")
				assert.NotContains(t, recorder.Body.String(), "[DONE]")
				status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](ctx, constant.ContextKeyResponseStreamStatus)
				require.True(t, ok)
				assert.True(t, status.ResponseFailed())
			})
		}
	})

	t.Run("stream-start metadata frame does not write chunk or bill zero-text failure", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
		}{
			{
				name:    "stream-start then EOF",
				payload: "{\"event_type\":\"stream-start\",\"generation_id\":\"gen_1\",\"is_finished\":false}\n",
			},
			{
				name:    "stream-start then ERROR_TOXIC",
				payload: "{\"event_type\":\"stream-start\",\"generation_id\":\"gen_1\",\"is_finished\":false}\n{\"event_type\":\"stream-end\",\"is_finished\":true,\"finish_reason\":\"ERROR_TOXIC\"}\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.payload))}
				info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
				info.SetEstimatePromptTokens(25)

				usage, apiErr := cohereStreamHandler(ctx, info, resp)
				assert.Nil(t, usage)
				require.NotNil(t, apiErr)
				assert.Empty(t, recorder.Body.String())
				assert.True(t, info.FirstResponseTime.IsZero())
				status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](ctx, constant.ContextKeyResponseStreamStatus)
				require.True(t, ok)
				assert.True(t, status.ResponseFailed())
			})
		}
	})

	t.Run("error message JSON fails stream before output", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{\"message\":\"invalid api token\"}\n"))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.NotContains(t, recorder.Body.String(), "[DONE]")
		assert.True(t, info.FirstResponseTime.IsZero())
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](ctx, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("zero input tokens preserves output tokens and fills estimate", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Writer = &hookStreamWriter{ResponseWriter: ctx.Writer}
		payload := "{\"text\":\"hi\"}\n" +
			"{\"is_finished\":true,\"finish_reason\":\"COMPLETE\",\"response\":{\"meta\":{\"billed_units\":{\"input_tokens\":0,\"output_tokens\":14}}}}\n"
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}
		info.SetEstimatePromptTokens(9)

		usage, apiErr := cohereStreamHandler(ctx, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 9, usage.PromptTokens)
		assert.Equal(t, 14, usage.CompletionTokens)
		assert.Equal(t, 23, usage.TotalTokens)
		assert.Contains(t, recorder.Body.String(), "[DONE]")
	})
}

func TestCohereNonStreamClosesBodyAndChecksWriteError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("cohereHandler closes body on ReadAll error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		body := &trackingErrReader{}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "command"}}

		usage, apiErr := cohereHandler(ctx, info, resp)
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, body.closed.Load())
	})

	t.Run("cohereRerankHandler closes body on ReadAll error and returns write error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/rerank", nil)
		body := &trackingErrReader{}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "rerank-v3.5"}}

		usage, apiErr := cohereRerankHandler(ctx, resp, info)
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, body.closed.Load())

		recorder2 := httptest.NewRecorder()
		ctx2, _ := gin.CreateTestContext(recorder2)
		ctx2.Request = httptest.NewRequest(http.MethodPost, "/v1/rerank", nil)
		ctx2.Writer = failingStreamWriter{ResponseWriter: ctx2.Writer}
		resp2 := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"results":[],"meta":{"billed_units":{"input_tokens":5,"output_tokens":0}}}`)),
		}
		usage2, apiErr2 := cohereRerankHandler(ctx2, resp2, info)
		assert.Nil(t, usage2)
		require.NotNil(t, apiErr2)
	})
}

type trackingErrReader struct {
	closed atomic.Bool
}

func (r *trackingErrReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

func (r *trackingErrReader) Close() error {
	r.closed.Store(true)
	return nil
}

type hookStreamWriter struct {
	gin.ResponseWriter
	onFlush func()
}

func (w *hookStreamWriter) CloseNotify() <-chan bool {
	return make(chan bool)
}

func (w *hookStreamWriter) Flush() {
	w.ResponseWriter.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
}

type failAfterNWriteWriter struct {
	gin.ResponseWriter
	failOn    func(string) bool
	onWrite   func(string)
	onSuccess func()
}

func (w *failAfterNWriteWriter) CloseNotify() <-chan bool {
	return make(chan bool)
}

func (w *failAfterNWriteWriter) Write(p []byte) (int, error) {
	s := string(p)
	if w.failOn(s) {
		return 0, errors.New("write failed")
	}
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		if w.onSuccess != nil {
			w.onSuccess()
		}
		if w.onWrite != nil {
			w.onWrite(s)
		}
	}
	return n, err
}

func (w *failAfterNWriteWriter) WriteString(s string) (int, error) {
	if w.failOn(s) {
		return 0, errors.New("write failed")
	}
	n, err := w.ResponseWriter.WriteString(s)
	if err == nil {
		if w.onSuccess != nil {
			w.onSuccess()
		}
		if w.onWrite != nil {
			w.onWrite(s)
		}
	}
	return n, err
}

type blockingFirstReadReader struct {
	entered     chan struct{}
	enteredOnce sync.Once
	release     chan struct{}
	closeOnce   sync.Once
	closed      atomic.Bool
}

func (r *blockingFirstReadReader) Read([]byte) (int, error) {
	r.enteredOnce.Do(func() { close(r.entered) })
	<-r.release
	return 0, io.EOF
}

func (r *blockingFirstReadReader) Close() error {
	r.closed.Store(true)
	r.closeOnce.Do(func() { close(r.release) })
	return nil
}

type failingStreamWriter struct {
	gin.ResponseWriter
}

func (failingStreamWriter) CloseNotify() <-chan bool {
	return make(chan bool)
}

func (failingStreamWriter) Write([]byte) (int, error) {
	return 0, errors.New("flush failed")
}

func (failingStreamWriter) WriteString(string) (int, error) {
	return 0, errors.New("flush failed")
}

type closeUnblocksReader struct {
	reads   atomic.Int32
	closed  atomic.Bool
	once    sync.Once
	release chan struct{}
}

func (r *closeUnblocksReader) Read(p []byte) (int, error) {
	if r.reads.Add(1) == 1 {
		payload := []byte("{\"text\":\"hi\"}\n")
		return copy(p, payload), nil
	}
	<-r.release
	return 0, io.EOF
}

func (r *closeUnblocksReader) Close() error {
	r.closed.Store(true)
	r.once.Do(func() { close(r.release) })
	return nil
}
