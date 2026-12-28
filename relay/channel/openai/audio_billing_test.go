package openai

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenaiTTSHandlerStreamPopulatesAudioTokensAndFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("sse_done_usage_populates_audio_output_tokens_for_tiered_and_legacy_billing", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream: true,
			Request:  &dto.AudioRequest{Model: "gpt-4o-mini-tts-2025-03-20", Input: "hello", StreamFormat: "sse"},
		}
		info.SetEstimatePromptTokens(800)

		sseBody := strings.Join([]string{
			`data: {"type":"speech.audio.delta","audio":"AAAA"}`,
			`data: {"type":"speech.audio.done","usage":{"input_tokens":800,"output_tokens":15000,"total_tokens":15800}}`,
			``,
		}, "\n\n")

		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 800, usage.PromptTokens)
		assert.Equal(t, 800, usage.PromptTokensDetails.TextTokens)
		assert.Equal(t, 15000, usage.CompletionTokens)
		assert.Equal(t, 15000, usage.CompletionTokenDetails.AudioTokens)
		assert.Equal(t, 15800, usage.TotalTokens)

		// Verify tiered billing expression `tier("standard", p * 0.6 + ao * 12)` charges ao=15000 (not 0).
		const exprStr = `tier("standard", p * 0.6 + ao * 12)`
		params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(exprStr))
		assert.Equal(t, float64(800), params.P)
		assert.Equal(t, float64(15000), params.AO)
		assert.Equal(t, float64(0), params.C)
		snap := &billingexpr.BillingSnapshot{
			ExprString:   exprStr,
			ExprHash:     billingexpr.ExprHashString(exprStr),
			GroupRatio:   1,
			QuotaPerUnit: common.QuotaPerUnit,
			ExprVersion:  1,
		}
		res, err := billingexpr.ComputeTieredQuota(snap, params)
		require.NoError(t, err)
		// $0.00048 + $0.18 = $0.18048 -> 90,240 quota at 500,000 quota/USD
		expectedQuota, _ := common.QuotaRoundChecked(0.18048 * common.QuotaPerUnit)
		assert.Equal(t, expectedQuota, res.ActualQuotaAfterGroup)
	})

	t.Run("sse_missing_usage_estimates_audio_tokens_from_streamed_pcm_deltas", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream: true,
			Request: &dto.AudioRequest{
				Model:          "gpt-4o-mini-tts-2025-03-20",
				Input:          "hello",
				ResponseFormat: "pcm",
				StreamFormat:   "sse",
			},
		}
		info.SetEstimatePromptTokens(120)

		// 3 seconds of 24kHz 16-bit mono PCM = 144,000 bytes -> ceil(3)/60*1000 = 50 audio tokens.
		chunk := base64.StdEncoding.EncodeToString(make([]byte, 72000))
		sseBody := strings.Join([]string{
			`data: {"type":"speech.audio.delta","audio":"` + chunk + `"}`,
			`data: {"type":"speech.audio.delta","audio":"` + chunk + `"}`,
			``,
		}, "\n\n")

		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 120, usage.PromptTokens)
		assert.Equal(t, 50, usage.CompletionTokens)
		assert.Equal(t, 50, usage.CompletionTokenDetails.AudioTokens)
		assert.Equal(t, 170, usage.TotalTokens)
	})

	t.Run("sse_input_only_done_usage_still_falls_back_to_streamed_audio_bytes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream: true,
			Request: &dto.AudioRequest{
				Model:          "gpt-4o-mini-tts-2025-03-20",
				Input:          "hello",
				ResponseFormat: "pcm",
				StreamFormat:   "sse",
			},
		}
		info.SetEstimatePromptTokens(100)

		chunk := base64.StdEncoding.EncodeToString(make([]byte, 144000))
		sseBody := strings.Join([]string{
			`data: {"type":"speech.audio.delta","audio":"` + chunk + `"}`,
			`data: {"type":"speech.audio.done","usage":{"input_tokens":800,"output_tokens":0,"total_tokens":800}}`,
			``,
		}, "\n\n")

		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 800, usage.PromptTokens)
		assert.Equal(t, 800, usage.PromptTokensDetails.TextTokens)
		assert.Equal(t, 50, usage.CompletionTokens)
		assert.Equal(t, 50, usage.CompletionTokenDetails.AudioTokens)
		assert.Equal(t, 850, usage.TotalTokens)
	})

	t.Run("sse_mode_falls_back_to_binary_audio_when_content_type_is_audio_mpeg", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream: true,
			Request: &dto.AudioRequest{
				Model:          "tts-1",
				Input:          "hello",
				ResponseFormat: "pcm",
				StreamFormat:   "sse",
			},
		}
		info.SetEstimatePromptTokens(10)

		rawPCM := make([]byte, 48000) // 1s of 24kHz 16-bit mono PCM -> 17 tokens
		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/mpeg"}},
			Body:       io.NopCloser(strings.NewReader(string(rawPCM))),
		}, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, rawPCM, rec.Body.Bytes())
		assert.Equal(t, 17, usage.CompletionTokens)
		assert.Equal(t, 17, usage.CompletionTokenDetails.AudioTokens)
	})

	t.Run("sse_zero_event_cutoff_returns_error_and_marks_stream_status", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream:    true,
			DisablePing: true,
			Request:     &dto.AudioRequest{Model: "gpt-4o-mini-tts", Input: "hello", StreamFormat: "sse"},
		}
		info.SetEstimatePromptTokens(50)

		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, info)
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.Equal(t, helper.UpstreamStreamCutOffError().GetErrorCode(), apiErr.GetErrorCode())
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("sse_error_event_with_done_returns_zero_usage_and_no_trailing_done", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream:    true,
			DisablePing: true,
			Request:     &dto.AudioRequest{Model: "gpt-4o-mini-tts", Input: "hello", StreamFormat: "sse"},
		}
		info.SetEstimatePromptTokens(50)

		sseBody := strings.Join([]string{
			`data: {"type":"error","error":{"message":"upstream boom"}}`,
			`data: [DONE]`,
			``,
		}, "\n\n")
		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Zero(t, usage.TotalTokens)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})

	t.Run("sse_empty_done_event_with_done_marker_returns_zero_usage_and_no_trailing_done", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			IsStream:    true,
			DisablePing: true,
			Request:     &dto.AudioRequest{Model: "gpt-4o-mini-tts", Input: "hello", StreamFormat: "sse"},
		}
		info.SetEstimatePromptTokens(50)

		sseBody := strings.Join([]string{
			`data: {"type":"speech.audio.done","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}`,
			`data: [DONE]`,
			``,
		}, "\n\n")
		usage, apiErr := OpenaiTTSHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Zero(t, usage.TotalTokens)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})
}

func TestOpenaiSTTHandlerPopulatesAudioTokensFromSingularAndPluralInputDetails(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name            string
		body            string
		wantPrompt      int
		wantCompletion  int
		wantAudioTokens int
		wantTextTokens  int
	}{
		{
			name:            "openai_singular_input_token_details",
			body:            `{"text":"hello","usage":{"type":"tokens","total_tokens":1200,"input_tokens":1000,"input_token_details":{"text_tokens":50,"audio_tokens":950},"output_tokens":200}}`,
			wantPrompt:      1000,
			wantCompletion:  200,
			wantAudioTokens: 950,
			wantTextTokens:  50,
		},
		{
			name:            "plural_input_tokens_details",
			body:            `{"text":"hello","usage":{"type":"tokens","total_tokens":1200,"input_tokens":1000,"input_tokens_details":{"text_tokens":100,"audio_tokens":900},"output_tokens":200}}`,
			wantPrompt:      1000,
			wantCompletion:  200,
			wantAudioTokens: 900,
			wantTextTokens:  100,
		},
		{
			name:            "audio_tokens_clamped_to_prompt_tokens",
			body:            `{"text":"hello","usage":{"type":"tokens","total_tokens":500,"input_tokens":400,"input_token_details":{"text_tokens":0,"audio_tokens":999},"output_tokens":100}}`,
			wantPrompt:      400,
			wantCompletion:  100,
			wantAudioTokens: 400,
			wantTextTokens:  0,
		},
		{
			name:            "omitted_total_tokens_still_parses_input_and_output_tokens",
			body:            `{"text":"hello","usage":{"type":"tokens","input_tokens":1000,"input_token_details":{"text_tokens":50,"audio_tokens":950},"output_tokens":200}}`,
			wantPrompt:      1000,
			wantCompletion:  200,
			wantAudioTokens: 950,
			wantTextTokens:  50,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)

			apiErr, usage := OpenaiSTTHandler(c, &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}, &relaycommon.RelayInfo{}, "json")
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, tt.wantPrompt, usage.PromptTokens)
			assert.Equal(t, tt.wantCompletion, usage.CompletionTokens)
			assert.Equal(t, tt.wantAudioTokens, usage.PromptTokensDetails.AudioTokens)
			assert.Equal(t, tt.wantTextTokens, usage.PromptTokensDetails.TextTokens)

			// Verify gpt-4o-transcribe expression bills audio tokens at $6/M and text prompt tokens at $2.5/M.
			if tt.name == "openai_singular_input_token_details" {
				const exprStr = `tier("standard", p * 2.5 + c * 10 + ai * 6)`
				params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(exprStr))
				assert.Equal(t, float64(50), params.P)
				assert.Equal(t, float64(950), params.AI)
				assert.Equal(t, float64(200), params.C)
				snap := &billingexpr.BillingSnapshot{
					ExprString:   exprStr,
					ExprHash:     billingexpr.ExprHashString(exprStr),
					GroupRatio:   1,
					QuotaPerUnit: common.QuotaPerUnit,
					ExprVersion:  1,
				}
				res, err := billingexpr.ComputeTieredQuota(snap, params)
				require.NoError(t, err)
				// ($50*2.5 + $200*10 + $950*6)/1e6 = $0.007825 -> 3913 quota at 500,000 quota/USD
				expectedQuota, _ := common.QuotaRoundChecked(0.007825 * common.QuotaPerUnit)
				assert.Equal(t, expectedQuota, res.ActualQuotaAfterGroup)
			}
		})
	}
}

func TestOpenaiSTTHandlerStreamSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("forwards_sse_frames_and_bills_output_and_audio_tokens", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		info := &relaycommon.RelayInfo{DisablePing: true}
		info.SetEstimatePromptTokens(12)

		sseBody := strings.Join([]string{
			`data: {"type":"transcript.text.delta","delta":"hello"}`,
			`data: {"type":"transcript.text.done","text":"hello","usage":{"type":"tokens","input_tokens":1000,"input_token_details":{"text_tokens":50,"audio_tokens":950},"output_tokens":200,"total_tokens":1200}}`,
			``,
		}, "\n\n")

		apiErr, usage := OpenaiSTTHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info, "json")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Contains(t, rec.Body.String(), `"transcript.text.delta"`)
		assert.Contains(t, rec.Body.String(), `"transcript.text.done"`)
		assert.Equal(t, 1000, usage.PromptTokens)
		assert.Equal(t, 200, usage.CompletionTokens)
		assert.Equal(t, 950, usage.PromptTokensDetails.AudioTokens)
		assert.Equal(t, 50, usage.PromptTokensDetails.TextTokens)
		assert.Equal(t, 1200, usage.TotalTokens)
	})

	t.Run("missing_usage_falls_back_to_duration_then_estimate", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		info := &relaycommon.RelayInfo{DisablePing: true}
		info.SetEstimatePromptTokens(77)

		sseBody := `data: {"type":"transcript.text.delta","delta":"hi"}` + "\n\n"
		apiErr, usage := OpenaiSTTHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, info, "json")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 77, usage.PromptTokens)
		assert.Equal(t, 77, usage.TotalTokens)
	})

	t.Run("zero_event_cutoff_returns_error_and_marks_stream_status", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		info := &relaycommon.RelayInfo{DisablePing: true}

		apiErr, usage := OpenaiSTTHandler(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, info, "json")
		assert.Nil(t, usage)
		require.NotNil(t, apiErr)
		assert.Equal(t, helper.UpstreamStreamCutOffError().GetErrorCode(), apiErr.GetErrorCode())
		status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
		require.True(t, ok)
		assert.True(t, status.ResponseFailed())
	})
}
