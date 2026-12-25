package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestObserveStreamChoicesDedupesFunctionCallNames(t *testing.T) {
	info := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
	seen := make(map[string]struct{})
	var names []string

	chunks := []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"get_time","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{}"}}]}}]}`,
	}
	for _, chunk := range chunks {
		observeStreamChoices(info, chunk, seen, &names)
	}

	require.Len(t, names, 2)
	assert.Equal(t, []string{"get_weather", "get_time"}, names)
	assert.Empty(t, info.StreamStatus.ResponseOutcome(), "tool call deltas carry no finish reason")

	observeStreamChoices(info, `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, seen, &names)
	assert.Equal(t, "completed", info.StreamStatus.ResponseOutcome())
	assert.False(t, info.PerformanceBusinessRejection)

	filtered := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
	observeStreamChoices(filtered, `{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`, map[string]struct{}{}, &names)
	assert.True(t, filtered.PerformanceBusinessRejection)
}

func TestZeroOutputOpenAIAndResponsesStreamFailuresMarkFailedAndReturnZeroUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	for _, tc := range []struct {
		name      string
		responses bool
		sseBody   string
		wantErr   bool
	}{
		{
			name:    "chat empty stream abrupt EOF",
			sseBody: "",
			wantErr: true,
		},
		{
			name:    "chat role-only delta without finish_reason or DONE",
			sseBody: "data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n",
			wantErr: true,
		},
		{
			name:    "chat SSE error frame with zero output",
			sseBody: "data: {\"error\":{\"message\":\"upstream overloaded\",\"type\":\"server_error\",\"code\":\"503\"}}\n\n",
		},
		{
			name:      "responses created without terminal event and zero output",
			responses: true,
			sseBody:   "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n",
		},
		{
			name:      "responses invalid JSON frame with zero output",
			responses: true,
			sseBody:   "data: {corrupt-json\n\n",
			wantErr:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			path := "/v1/chat/completions"
			format := types.RelayFormatOpenAI
			mode := relayconstant.RelayModeChatCompletions
			if tc.responses {
				path = "/v1/responses"
				format = types.RelayFormatOpenAIResponses
				mode = relayconstant.RelayModeResponses
			}
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			info := &relaycommon.RelayInfo{
				OriginModelName: "gpt-4o",
				RelayFormat:     format,
				RelayMode:       mode,
				IsStream:        true,
				DisablePing:     true,
				StartTime:       time.Now(),
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
			}
			info.SetEstimatePromptTokens(420)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(tc.sseBody)),
			}

			var err *types.NewAPIError
			var promptTokens, completionTokens int
			if tc.responses {
				usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
				err = apiErr
				if usage != nil {
					promptTokens = usage.PromptTokens
					completionTokens = usage.CompletionTokens
				}
			} else {
				usage, apiErr := OaiStreamHandler(c, info, resp)
				err = apiErr
				if usage != nil {
					promptTokens = usage.PromptTokens
					completionTokens = usage.CompletionTokens
				}
			}
			if tc.wantErr {
				require.NotNil(t, err)
				assert.False(t, types.IsSkipRetryError(err))
				assert.NotContains(t, rec.Body.String(), "[DONE]")
				assert.Empty(t, rec.Body.String(), "zero-output cutoff must not write metadata frames that block retry")
				return
			}
			require.Nil(t, err)
			assert.Zero(t, promptTokens, "0-output stream failure must not bill estimated prompt tokens")
			assert.Zero(t, completionTokens)
			require.NotNil(t, info.StreamStatus)
			assert.True(t, info.StreamStatus.ResponseFailed())
			ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			assert.True(t, ctxStatus.ResponseFailed())
			assert.NotContains(t, rec.Body.String(), "[DONE]")
		})
	}
}

func TestOpenAIStreamCutOffWithoutBodyIsRetryable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		DisablePing:     true,
		StartTime:       time.Now(),
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}

	usage, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.False(t, types.IsSkipRetryError(apiErr))
	assert.Equal(t, "retry", service.DecideRelayRetry(c, apiErr, 1).Action)
	assert.Empty(t, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "[DONE]")
}

func TestOpenAIStreamClientGoneBeforeWriteDoesNotBill(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	c.Request = req.WithContext(ctx)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		DisablePing:     true,
		StartTime:       time.Now(),
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	body := "data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	usage, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	assert.True(t, types.IsSkipRetryError(apiErr))
	assert.NotContains(t, rec.Body.String(), "hello")
}

func TestOpenAIStreamEmptyDoneKeepsPromptEstimate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		DisablePing:     true,
		StartTime:       time.Now(),
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	info.SetEstimatePromptTokens(12)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}

	usage, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 12, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 12, usage.TotalTokens)
}

func TestOpenAIStreamConvertedFormatsEmptyDoneAndFinalWriteFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatGemini} {
		t.Run("empty DONE "+string(format), func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := &relaycommon.RelayInfo{
				OriginModelName: "gpt-4o",
				RelayFormat:     format,
				RelayMode:       relayconstant.RelayModeChatCompletions,
				IsStream:        true,
				DisablePing:     true,
				StartTime:       time.Now(),
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
			}
			info.SetEstimatePromptTokens(19)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}

			usage, apiErr := OaiStreamHandler(c, info, resp)
			require.Nil(t, usage)
			require.NotNil(t, apiErr)
			assert.Empty(t, rec.Body.String())
			assert.True(t, info.StreamStatus.ResponseFailed())
			ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			assert.True(t, ctxStatus.ResponseFailed())
		})
	}

	t.Run("claude single chunk finish_reason without DONE completes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatClaude,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(10)
		body := "data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n"
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}

		usage, apiErr := OaiStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Positive(t, usage.CompletionTokens)
		require.NotNil(t, info.ClaudeConvertInfo)
		assert.True(t, info.ClaudeConvertInfo.Done)
		assert.Contains(t, rec.Body.String(), "hello")
		assert.Contains(t, rec.Body.String(), "message_stop")
	})

	t.Run("claude final frame write failure does not commit unsent frame", func(t *testing.T) {
		writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: "UNSENT"}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatClaude,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(10)
		body := "data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"UNSENT\"},\"finish_reason\":\"stop\"}]}\n\n"
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}

		usage, apiErr := OaiStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Zero(t, usage.TotalTokens)
		require.NotNil(t, info.ClaudeConvertInfo)
		assert.False(t, info.ClaudeConvertInfo.Done)
		assert.True(t, info.StreamStatus.ResponseFailed())
		ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, ctxStatus.ResponseFailed())
	})

	t.Run("claude final frame write failure after chunk 1 bills only chunk 1", func(t *testing.T) {
		writer := &failOnNeedleWriter{ResponseRecorder: httptest.NewRecorder(), needle: "message_stop"}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatClaude,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(10)
		body := strings.Join([]string{
			`data: {"id":"chat_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"first"},"finish_reason":null}]}`,
			`data: {"id":"chat_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"second-long-tail-not-committed"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":99,"total_tokens":109}}`,
			`data: [DONE]`,
			``,
		}, "\n")
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}

		usage, apiErr := OaiStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 10, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Less(t, usage.CompletionTokens, 99)
		require.NotNil(t, info.ClaudeConvertInfo)
		assert.False(t, info.ClaudeConvertInfo.Done)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})

	t.Run("gemini final frame write failure before body start returns error", func(t *testing.T) {
		writer := &responsesLifecycleWriter{
			ResponseRecorder: httptest.NewRecorder(),
			failWrite:        1,
			writeErr:         io.ErrClosedPipe,
		}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-4o:streamGenerateContent", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatGemini,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(10)
		body := "data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"UNSENT\"},\"finish_reason\":\"stop\"}]}\n\n"
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}

		usage, apiErr := OaiStreamHandler(c, info, resp)
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.True(t, info.StreamStatus.ResponseFailed())
	})
}

func TestOpenAIStreamCutOffAfterTextWritesErrorWithoutDone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		DisablePing:     true,
		StartTime:       time.Now(),
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	info.SetEstimatePromptTokens(12)
	body := "data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	usage, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := rec.Body.String()
	assert.Contains(t, got, "hello")
	assert.Contains(t, got, `"error"`)
	assert.NotContains(t, got, "[DONE]")
	assert.NotContains(t, got, "\n{")
}

func TestResponsesStreamCutOffAfterEventWritesErrorWithoutDone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		RelayFormat:     types.RelayFormatOpenAIResponses,
		RelayMode:       relayconstant.RelayModeResponses,
		IsStream:        true,
		DisablePing:     true,
		StartTime:       time.Now(),
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	body := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	got := rec.Body.String()
	assert.Contains(t, got, "response.created")
	assert.Contains(t, got, "event: error")
	assert.NotContains(t, got, "[DONE]")
	assert.NotContains(t, got, "response.completed")
}

// One successful Realtime session is settled once. The wallet drop, used_quota,
// and consume log are the same amount; per-response charges must not add another.
func TestRealtimeSessionChargesOnce(t *testing.T) {
	openRealtimeBillingDB(t)
	const starting = 5_000_000
	user := model.User{Username: "rt_once", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "rt-once"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "rt-once-key", Name: "rt-once", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)
	channel := model.Channel{Name: "rt-once", Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&channel).Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	clientDial, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: "rt-once",
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: channel.Id, UpstreamModelName: "rt-bill-once"},
		OriginModelName: "rt-bill-once", UsingGroup: "default", UserGroup: "default",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		StartTime:   time.Now(),
		ClientWs:    clientAccepted, TargetWs: targetAccepted,
		PriceData: hosttypes.PriceData{
			ModelRatio: 1, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		},
	}
	require.Nil(t, service.PreConsumeBilling(ctx, 50, info))

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	var usage *dto.RealtimeUsage
	go func() {
		defer close(done)
		apiErr, usage = OpenaiRealtimeHandler(ctx, info)
	}()

	payload, err := common.Marshal(dto.RealtimeEvent{
		Type: dto.RealtimeEventTypeResponseDone,
		Response: &dto.RealtimeResponse{Usage: &dto.RealtimeUsage{
			TotalTokens: 200, InputTokens: 100, OutputTokens: 100,
			InputTokenDetails:  dto.InputTokenDetails{TextTokens: 100},
			OutputTokenDetails: dto.OutputTokenDetails{TextTokens: 100},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, payload))
	require.NoError(t, clientDial.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, forwarded, err := clientDial.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(forwarded), "response.done")
	require.NoError(t, targetDial.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.NotZero(t, usage.TotalTokens)
	service.PostWssConsumeQuota(ctx, info, info.OriginModelName, usage, nil)
	require.False(t, info.Billing.NeedsRefund(), "a settled session must not be refunded")

	require.NoError(t, model.DB.First(&user, user.Id).Error)
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ?", user.Id).Take(&log).Error)
	assert.Positive(t, log.Quota)
	assert.Equal(t, starting-user.Quota, user.UsedQuota)
	assert.Equal(t, user.UsedQuota, log.Quota)
}

func TestPostWssConsumeQuotaUsesAggregateTokensWhenDetailsMissing(t *testing.T) {
	openRealtimeBillingDB(t)
	const starting = 5_000_000
	user := model.User{Username: "rt_aggregate", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "rt-agg"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "rt-agg-key", Name: "rt-agg", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)
	channel := model.Channel{Name: "rt-agg", Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&channel).Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{
		UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: "rt-agg",
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: channel.Id, UpstreamModelName: "gpt-4o-realtime-preview"},
		OriginModelName: "gpt-4o-realtime-preview", UsingGroup: "default", UserGroup: "default",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		StartTime:   time.Now(),
		PriceData: hosttypes.PriceData{
			ModelRatio: 2.5, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		},
	}
	require.Nil(t, service.PreConsumeBilling(ctx, 50, info))

	service.PostWssConsumeQuota(ctx, info, info.OriginModelName, &dto.RealtimeUsage{
		TotalTokens: 1100, InputTokens: 1000, OutputTokens: 100,
	}, nil)

	require.NoError(t, model.DB.First(&user, user.Id).Error)
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ?", user.Id).Take(&log).Error)
	assert.Greater(t, log.Quota, 1)
	assert.Equal(t, starting-user.Quota, log.Quota)
}

func TestPostAudioAndWssConsumeQuotaPreserveTextTokensOnAsymmetricDetails(t *testing.T) {
	openRealtimeBillingDB(t)
	ratio_setting.InitRatioSettings()
	const starting = 5_000_000
	user := model.User{Username: "audio_asym", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "aud-asym"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "aud-asym-key", Name: "aud-asym", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)
	channel := model.Channel{Name: "aud-asym", Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&channel).Error)

	newInfo := func(modelName, reqID string) (*gin.Context, *relaycommon.RelayInfo) {
		gin.SetMode(gin.TestMode)
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ctx.Set(common.RequestIdKey, reqID)
		info := &relaycommon.RelayInfo{
			UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: reqID,
			ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: channel.Id, UpstreamModelName: modelName},
			OriginModelName: modelName, UsingGroup: "default", UserGroup: "default",
			UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
			StartTime:   time.Now(),
			PriceData: hosttypes.PriceData{
				ModelRatio: 2.0, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
			},
		}
		require.Nil(t, service.PreConsumeBilling(ctx, 10, info))
		return ctx, info
	}

	// Text prompt (audio=0, text_tokens omitted) -> audio reply (audio=100): prompt text tokens must still be billed.
	ctx1, info1 := newInfo("gpt-4o-audio-preview", "aud-text-in")
	service.PostAudioConsumeQuota(ctx1, info1, &dto.Usage{
		PromptTokens:     1000,
		CompletionTokens: 100,
		TotalTokens:      1100,
		CompletionTokenDetails: dto.OutputTokenDetails{
			AudioTokens: 100,
		},
	}, nil)
	var log1 model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", "aud-text-in").Take(&log1).Error)
	// 1000 prompt text * 2.0 = 2000 + 100 audio out * 16 * 1 * 2.0 = 3200 => 5200 (would be 3200 if prompt text dropped)
	assert.GreaterOrEqual(t, log1.Quota, 5000)

	// Pure-text aggregate-only call routed via Responses gpt-4o-audio-preview must not collapse to quota=1.
	ctx2, info2 := newInfo("gpt-4o-audio-preview", "aud-agg-only")
	service.PostAudioConsumeQuota(ctx2, info2, &dto.Usage{
		PromptTokens:     1000,
		CompletionTokens: 200,
		TotalTokens:      1200,
	}, nil)
	var log2 model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", "aud-agg-only").Take(&log2).Error)
	assert.Greater(t, log2.Quota, 2000)

	// Realtime mixed-modality with partial details (audio=400, text_tokens=0, total=1000) must bill remaining 600 text tokens.
	ctx3, info3 := newInfo("gpt-4o-realtime-preview", "rt-partial-text")
	service.PostWssConsumeQuota(ctx3, info3, info3.OriginModelName, &dto.RealtimeUsage{
		TotalTokens:  1000,
		InputTokens:  1000,
		OutputTokens: 0,
		InputTokenDetails: dto.InputTokenDetails{
			AudioTokens: 400,
		},
	}, nil)
	var log3 model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", "rt-partial-text").Take(&log3).Error)
	// 600 text * 2.0 (1200) + 400 audio * 8 * 2.0 (6400) = 7600 (would be 6400 if 600 text tokens dropped)
	assert.Equal(t, 7600, log3.Quota)
}

// A socket failure before settlement returns an error and refunds the
// pre-consume. It must not settle the in-flight usage.
func TestRealtimeSocketFailureRefundsUnsettledPreConsume(t *testing.T) {
	openRealtimeBillingDB(t)
	const starting = 1_000
	const reserved = 100
	user := model.User{Username: "rt_fail", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "rt-fail"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "rt-fail-key", Name: "rt-fail", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	_, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: "rt-fail",
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: 1, UpstreamModelName: "rt-bill-once"},
		OriginModelName: "rt-bill-once", UsingGroup: "default", UserGroup: "default",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		StartTime:   time.Now(),
		ClientWs:    clientAccepted, TargetWs: targetAccepted,
		PriceData: hosttypes.PriceData{
			ModelRatio: 1, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		},
	}
	require.Nil(t, service.PreConsumeBilling(ctx, reserved, info))
	held, err := model.GetUserQuota(user.Id, true)
	require.NoError(t, err)
	require.Equal(t, starting-reserved, held)

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	go func() {
		defer close(done)
		apiErr, _ = OpenaiRealtimeHandler(ctx, info)
	}()
	require.NoError(t, targetDial.UnderlyingConn().Close())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.NotNil(t, apiErr)
	require.True(t, info.Billing.NeedsRefund())
	info.Billing.Refund(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for {
		quota, quotaErr := model.GetUserQuota(user.Id, true)
		require.NoError(t, quotaErr)
		if quota == starting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unsettled pre-consume was not refunded, quota=%d", quota)
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, model.DB.First(&user, user.Id).Error)
	require.NoError(t, model.DB.First(&token, token.Id).Error)
	assert.Equal(t, starting, user.Quota)
	assert.Zero(t, user.UsedQuota)
	assert.Equal(t, starting, token.RemainQuota)
	var logs int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("user_id = ?", user.Id).Count(&logs).Error)
	assert.Zero(t, logs)
}

func TestOaiStreamHandlerLastFrameOrderingAndCacheIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	t.Run("include_usage false preserves tool_calls and finish_reason while stripping usage", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName:    "gpt-4o",
			RelayFormat:        types.RelayFormatOpenAI,
			RelayMode:          relayconstant.RelayModeChatCompletions,
			IsStream:           true,
			DisablePing:        true,
			ShouldIncludeUsage: false,
			StartTime:          time.Now(),
			ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o", ChannelType: constant.ChannelTypeOpenAI},
		}
		sse := "data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
			"data: [DONE]\n\n"
		usage, apiErr := OaiStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(sse)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 10, usage.PromptTokens)
		assert.Equal(t, 5, usage.CompletionTokens)
		body := rec.Body.String()
		assert.Contains(t, body, `"get_weather"`)
		assert.Contains(t, body, `"finish_reason":"tool_calls"`)
		assert.NotContains(t, body, `"usage"`)
		assert.Contains(t, body, "[DONE]")
		require.NotNil(t, info.StreamStatus)
		assert.Equal(t, "completed", info.StreamStatus.ResponseOutcome())
	})

	t.Run("include_usage false drops pure usage-only frame without committing it", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName:    "gpt-4o",
			RelayFormat:        types.RelayFormatOpenAI,
			RelayMode:          relayconstant.RelayModeChatCompletions,
			IsStream:           true,
			DisablePing:        true,
			ShouldIncludeUsage: false,
			StartTime:          time.Now(),
			ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o", ChannelType: constant.ChannelTypeOpenAI},
		}
		sse := "data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15}}\n\n" +
			"data: [DONE]\n\n"
		usage, apiErr := OaiStreamHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(sse)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 12, usage.PromptTokens)
		assert.Equal(t, 3, usage.CompletionTokens)
		assert.Contains(t, rec.Body.String(), `"content":"hi"`)
		assert.NotContains(t, rec.Body.String(), `"usage"`)
		assert.Contains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("deferred format cutoff does not leak cached_tokens from unsent last frame into local estimate", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			lastFrame string
		}{
			{
				name:      "unsent frame with valid usage and cached_tokens",
				lastFrame: `{"id":"chat_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"tail"}}],"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":900}}}`,
			},
			{
				name:      "unsent frame with partial usage and cached_tokens",
				lastFrame: `{"id":"chat_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"tail"}}],"usage":{"prompt_tokens_details":{"cached_tokens":900}}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				info := &relaycommon.RelayInfo{
					OriginModelName: "gpt-4o",
					RelayFormat:     types.RelayFormatClaude,
					RelayMode:       relayconstant.RelayModeChatCompletions,
					IsStream:        true,
					DisablePing:     true,
					StartTime:       time.Now(),
					ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o", ChannelType: constant.ChannelTypeOpenAI},
				}
				info.SetEstimatePromptTokens(100)
				sse := "data: {\"id\":\"chat_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" +
					"data: " + tc.lastFrame + "\n\n"
				usage, apiErr := OaiStreamHandler(c, info, &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(sse)),
				})
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 100, usage.PromptTokens)
				assert.Zero(t, usage.PromptTokensDetails.CachedTokens, "unsent frame cached_tokens must not leak into local estimate")
				require.NotNil(t, info.StreamStatus)
				assert.True(t, info.StreamStatus.ResponseFailed())
			})
		}
	})
}

// An empty response.done must not discard usage already written to the client.
func TestRealtimeEmptyDoneKeepsDeliveredUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	clientDial, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		StartTime:       time.Now(),
		ClientWs:        clientAccepted,
		TargetWs:        targetAccepted,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o-realtime-preview"},
		OriginModelName: "gpt-4o-realtime-preview",
	}

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	var usage *dto.RealtimeUsage
	go func() {
		defer close(done)
		apiErr, usage = OpenaiRealtimeHandler(ctx, info)
	}()

	delta, err := common.Marshal(dto.RealtimeEvent{
		Type:  dto.RealtimeEventResponseAudioTranscriptionDelta,
		Delta: "hello",
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, delta))
	require.NoError(t, clientDial.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, forwarded, err := clientDial.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(forwarded), "hello")

	emptyDone, err := common.Marshal(dto.RealtimeEvent{
		Type:     dto.RealtimeEventTypeResponseDone,
		Response: &dto.RealtimeResponse{Usage: &dto.RealtimeUsage{}},
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, emptyDone))
	_, _, err = clientDial.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.NotZero(t, usage.TotalTokens)
}

// Client input that reached upstream is not settled when no server frame
// was written back to the client.
func TestRealtimeUndeliveredServerFrameDoesNotSettleClientInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	clientDial, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		StartTime:       time.Now(),
		ClientWs:        clientAccepted,
		TargetWs:        targetAccepted,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o-realtime-preview"},
		OriginModelName: "gpt-4o-realtime-preview",
	}

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	var usage *dto.RealtimeUsage
	go func() {
		defer close(done)
		apiErr, usage = OpenaiRealtimeHandler(ctx, info)
	}()

	payload, err := common.Marshal(dto.RealtimeEvent{
		Type:    dto.RealtimeEventTypeSessionUpdate,
		Session: &dto.RealtimeSession{Instructions: "count this input"},
	})
	require.NoError(t, err)
	require.NoError(t, clientDial.WriteMessage(websocket.TextMessage, payload))
	require.NoError(t, targetDial.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err = targetDial.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, clientAccepted.Close())
	serverPayload, err := common.Marshal(dto.RealtimeEvent{Type: dto.RealtimeEventTypeSessionCreated})
	require.NoError(t, err)
	_ = targetDial.WriteMessage(websocket.TextMessage, serverPayload)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.NotNil(t, apiErr)
	assert.Nil(t, usage)
}

// Usage already forwarded to the client is settled once when the socket then fails.
// Returning an error would refund that delivery.
func TestRealtimeDeliveryThenSocketFailureSettlesOnce(t *testing.T) {
	openRealtimeBillingDB(t)
	const starting = 5_000_000
	user := model.User{Username: "rt_delivered", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "rt-delivered"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "rt-delivered-key", Name: "rt-delivered", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)
	channel := model.Channel{Name: "rt-delivered", Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&channel).Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	clientDial, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: "rt-delivered",
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: channel.Id, UpstreamModelName: "rt-bill-once"},
		OriginModelName: "rt-bill-once", UsingGroup: "default", UserGroup: "default",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		StartTime:   time.Now(),
		ClientWs:    clientAccepted, TargetWs: targetAccepted,
		PriceData: hosttypes.PriceData{
			ModelRatio: 1, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		},
	}
	require.Nil(t, service.PreConsumeBilling(ctx, 50, info))

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	var usage *dto.RealtimeUsage
	go func() {
		defer close(done)
		apiErr, usage = OpenaiRealtimeHandler(ctx, info)
	}()

	payload, err := common.Marshal(dto.RealtimeEvent{
		Type: dto.RealtimeEventTypeResponseDone,
		Response: &dto.RealtimeResponse{Usage: &dto.RealtimeUsage{
			TotalTokens: 200, InputTokens: 100, OutputTokens: 100,
			InputTokenDetails:  dto.InputTokenDetails{TextTokens: 100},
			OutputTokenDetails: dto.OutputTokenDetails{TextTokens: 100},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, payload))
	require.NoError(t, clientDial.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, forwarded, err := clientDial.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(forwarded), "response.done")
	require.NoError(t, targetDial.UnderlyingConn().Close())

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 200, usage.TotalTokens)
	service.PostWssConsumeQuota(ctx, info, info.OriginModelName, usage, nil)
	require.False(t, info.Billing.NeedsRefund())

	require.NoError(t, model.DB.First(&user, user.Id).Error)
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ?", user.Id).Take(&log).Error)
	assert.Positive(t, log.Quota)
	assert.Equal(t, starting-user.Quota, user.UsedQuota)
	assert.Equal(t, user.UsedQuota, log.Quota)
}

func openRealtimeBillingDB(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldRedis := common.RedisEnabled
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled = false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Log{}))
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.RedisEnabled = oldRedis
		common.SetDatabaseTypes(oldMain, oldLogType)
		_ = sqlDB.Close()
	})
}

func TestRealtimeOverQuotaBeforeDeliveryDoesNotForward(t *testing.T) {
	openRealtimeBillingDB(t)
	const starting = 80
	user := model.User{Username: "rt_over_early", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "rt-over-early"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "rt-over-early-key", Name: "rt-over-early", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	clientDial, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: "rt-over-early",
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: 1, UpstreamModelName: "rt-bill-once"},
		OriginModelName: "rt-bill-once", UsingGroup: "default", UserGroup: "default",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		StartTime:   time.Now(),
		ClientWs:    clientAccepted, TargetWs: targetAccepted,
		PriceData: hosttypes.PriceData{
			ModelRatio: 1, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		},
	}
	require.Nil(t, service.PreConsumeBilling(ctx, 50, info))

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	var usage *dto.RealtimeUsage
	go func() {
		defer close(done)
		apiErr, usage = OpenaiRealtimeHandler(ctx, info)
	}()
	payload, err := common.Marshal(dto.RealtimeEvent{
		Type: dto.RealtimeEventTypeResponseDone,
		Response: &dto.RealtimeResponse{Usage: &dto.RealtimeUsage{
			TotalTokens: 200, InputTokens: 100, OutputTokens: 100,
			InputTokenDetails:  dto.InputTokenDetails{TextTokens: 100},
			OutputTokenDetails: dto.OutputTokenDetails{TextTokens: 100},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, payload))
	require.NoError(t, clientDial.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, readErr := clientDial.ReadMessage()
	require.Error(t, readErr)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.NotNil(t, apiErr)
	assert.Nil(t, usage)
	assert.True(t, info.Billing.NeedsRefund())
}

func TestRealtimeOverQuotaAfterDeliverySettlesUsage(t *testing.T) {
	openRealtimeBillingDB(t)
	const starting = 80
	user := model.User{Username: "rt_over_late", Password: "password1", Quota: starting, Status: common.UserStatusEnabled, AffCode: "rt-over-late"}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "rt-over-late-key", Name: "rt-over-late", RemainQuota: starting, Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)
	channel := model.Channel{Name: "rt-over-late", Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&channel).Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	clientDial, clientAccepted := websocketPair(t)
	targetDial, targetAccepted := websocketPair(t)
	info := &relaycommon.RelayInfo{
		UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, RequestId: "rt-over-late",
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: channel.Id, UpstreamModelName: "rt-bill-once"},
		OriginModelName: "rt-bill-once", UsingGroup: "default", UserGroup: "default",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		StartTime:   time.Now(),
		ClientWs:    clientAccepted, TargetWs: targetAccepted,
		PriceData: hosttypes.PriceData{
			ModelRatio: 1, CompletionRatio: 1, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		},
	}
	require.Nil(t, service.PreConsumeBilling(ctx, 50, info))

	done := make(chan struct{})
	var apiErr *types.NewAPIError
	var usage *dto.RealtimeUsage
	go func() {
		defer close(done)
		apiErr, usage = OpenaiRealtimeHandler(ctx, info)
	}()
	delta, err := common.Marshal(dto.RealtimeEvent{
		Type:  dto.RealtimeEventResponseAudioTranscriptionDelta,
		Delta: "hello from the model",
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, delta))
	require.NoError(t, clientDial.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, forwarded, err := clientDial.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(forwarded), "hello from the model")

	payload, err := common.Marshal(dto.RealtimeEvent{
		Type: dto.RealtimeEventTypeResponseDone,
		Response: &dto.RealtimeResponse{Usage: &dto.RealtimeUsage{
			TotalTokens: 400, InputTokens: 100, OutputTokens: 300,
			InputTokenDetails:  dto.InputTokenDetails{TextTokens: 100},
			OutputTokenDetails: dto.OutputTokenDetails{TextTokens: 300},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, targetDial.WriteMessage(websocket.TextMessage, payload))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("realtime handler did not return")
	}
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Positive(t, usage.TotalTokens)
	assert.Less(t, usage.TotalTokens, 400)
	service.PostWssConsumeQuota(ctx, info, info.OriginModelName, usage, nil)
	assert.False(t, info.Billing.NeedsRefund())
}

func websocketPair(t *testing.T) (dialed, accepted *websocket.Conn) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	acceptedCh := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		require.NoError(t, err)
		acceptedCh <- conn
	}))
	t.Cleanup(server.Close)
	dialed, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	select {
	case accepted = <-acceptedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("websocket accept timed out")
	}
	t.Cleanup(func() {
		_ = dialed.Close()
		_ = accepted.Close()
	})
	return dialed, accepted
}

func TestRealtimePreConsumeUsagePreservesImageAndCachedDetailsWithoutAliasing(t *testing.T) {
	total := &dto.RealtimeUsage{}
	turn1 := &dto.RealtimeUsage{
		TotalTokens:  500,
		InputTokens:  400,
		OutputTokens: 100,
		InputTokenDetails: dto.InputTokenDetails{
			TextTokens:       100,
			ImageTokens:      300,
			CachedTokens:     200,
			CacheWriteTokens: 50,
			CachedTokensDetails: &dto.CachedTokenDetails{
				ImageTokens: common.GetPointer(150),
				TextTokens:  common.GetPointer(50),
			},
			CacheWriteTokensDetails: &dto.CacheWriteTokenDetails{
				TTL30mTokens: 30,
				TTL12hTokens: 20,
			},
		},
		OutputTokenDetails: dto.OutputTokenDetails{
			TextTokens:  80,
			ImageTokens: 20,
		},
	}
	_, err := preConsumeUsage(turn1, total)
	require.NoError(t, err)

	// Projecting a rejected next turn onto a shallow copy with cloned InputTokenDetails
	// must never mutate the committed session total.
	projected := *total
	projected.InputTokenDetails = total.InputTokenDetails.Clone()
	turn2 := &dto.RealtimeUsage{
		TotalTokens: 200,
		InputTokens: 200,
		InputTokenDetails: dto.InputTokenDetails{
			ImageTokens:  200,
			CachedTokens: 100,
			CachedTokensDetails: &dto.CachedTokenDetails{
				ImageTokens: common.GetPointer(100),
			},
		},
	}
	_, err = preConsumeUsage(turn2, &projected)
	require.NoError(t, err)
	assert.Equal(t, 500, projected.InputTokenDetails.ImageTokens)
	require.NotNil(t, projected.InputTokenDetails.CachedTokensDetails)
	require.NotNil(t, projected.InputTokenDetails.CachedTokensDetails.ImageTokens)
	assert.Equal(t, 250, *projected.InputTokenDetails.CachedTokensDetails.ImageTokens)

	// Committed total remains unchanged by projected mutation.
	assert.Equal(t, 300, total.InputTokenDetails.ImageTokens)
	assert.Equal(t, 20, total.OutputTokenDetails.ImageTokens)
	require.NotNil(t, total.InputTokenDetails.CachedTokensDetails)
	assert.Equal(t, 150, *total.InputTokenDetails.CachedTokensDetails.ImageTokens)
	assert.Equal(t, 50, *total.InputTokenDetails.CachedTokensDetails.TextTokens)
	require.NotNil(t, total.InputTokenDetails.CacheWriteTokensDetails)
	assert.Equal(t, 20, total.InputTokenDetails.CacheWriteTokensDetails.TTL12hTokens)
}
