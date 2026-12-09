package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	}{
		{
			name:    "chat empty stream abrupt EOF",
			sseBody: "",
		},
		{
			name:    "chat role-only delta without finish_reason or DONE",
			sseBody: "data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n",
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
