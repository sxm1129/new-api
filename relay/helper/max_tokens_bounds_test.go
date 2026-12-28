package helper

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/ext/maas"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestMaxTokensBounds guards the billing invariant that user-supplied max
// token fields are bounded on every relay format. These values feed
// pre-consume quota math (preConsumedTokens * ratio); a huge or
// wrapped-negative value (e.g. 18446744073686646784 parsed into *uint) must
// be rejected at validation instead of corrupting the pre-charge.
func TestMaxTokensBounds(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newJSONContext := func(t *testing.T, body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/relay", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		return c
	}

	const hugeN = "18446744073686646784"

	t.Run("openai max_tokens overflow rejected", func(t *testing.T) {
		c := newJSONContext(t, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":`+hugeN+`}`)
		_, err := GetAndValidateTextRequest(c, relayconstant.RelayModeChatCompletions)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_tokens is invalid")
	})

	t.Run("openai max_completion_tokens overflow rejected", func(t *testing.T) {
		c := newJSONContext(t, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":`+hugeN+`}`)
		_, err := GetAndValidateTextRequest(c, relayconstant.RelayModeChatCompletions)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_tokens is invalid")
	})

	t.Run("claude max_tokens overflow rejected", func(t *testing.T) {
		c := newJSONContext(t, `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hi"}],"max_tokens":`+hugeN+`}`)
		_, err := GetAndValidateClaudeRequest(c)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_tokens is invalid")
	})

	t.Run("claude normal max_tokens accepted", func(t *testing.T) {
		c := newJSONContext(t, `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hi"}],"max_tokens":8192}`)
		req, err := GetAndValidateClaudeRequest(c)
		require.NoError(t, err)
		require.EqualValues(t, 8192, *req.MaxTokens)
	})

	t.Run("gemini candidateCount above the chat bound is rejected", func(t *testing.T) {
		c := newJSONContext(t, `{"contents":[{"parts":[{"text":"hi"}]}],"generationConfig":{"candidateCount":17}}`)
		_, err := GetAndValidateGeminiRequest(c)
		require.Error(t, err)
		require.Contains(t, err.Error(), "candidateCount must be an integer between 1 and 16")
	})

	t.Run("gemini maxOutputTokens overflow rejected", func(t *testing.T) {
		c := newJSONContext(t, `{"contents":[{"parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":`+hugeN+`}}`)
		_, err := GetAndValidateGeminiRequest(c)
		require.Error(t, err)
		require.Contains(t, err.Error(), "maxOutputTokens is invalid")
	})

	t.Run("responses max_output_tokens overflow rejected", func(t *testing.T) {
		c := newJSONContext(t, `{"model":"gpt-4o","input":"hi","max_output_tokens":`+hugeN+`}`)
		_, err := GetAndValidateResponsesRequest(c)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_output_tokens is invalid")
	})

	t.Run("maas admitted operations reject explicit zero max tokens across formats", func(t *testing.T) {
		admitted := &maas.AdmittedLanguageOperation{Operation: maas.Operation{ID: 1}}

		cChat := newJSONContext(t, `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":0,"max_tokens":64000}`)
		cChat.Set("maas_admitted_operation", admitted)
		_, err := GetAndValidateTextRequest(cChat, relayconstant.RelayModeChatCompletions)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_tokens is invalid")

		cClaude := newJSONContext(t, `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hi"}],"max_tokens":0}`)
		cClaude.Set("maas_admitted_operation", admitted)
		_, err = GetAndValidateClaudeRequest(cClaude)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_tokens is invalid")

		cResp := newJSONContext(t, `{"model":"gpt-5","input":"hi","max_output_tokens":0}`)
		cResp.Set("maas_admitted_operation", admitted)
		_, err = GetAndValidateResponsesRequest(cResp)
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_output_tokens is invalid")
	})

	t.Run("maas omitted max tokens injects bounded ceiling and validates chat n bounds", func(t *testing.T) {
		admitted := &maas.AdmittedLanguageOperation{Operation: maas.Operation{ID: 2}}

		cChat := newJSONContext(t, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
		cChat.Set("maas_admitted_operation", admitted)
		cChat.Set(service.MaaSBoundedMaxTokensContextKey, int64(2048))
		chatReq, err := GetAndValidateTextRequest(cChat, relayconstant.RelayModeChatCompletions)
		require.NoError(t, err)
		require.NotNil(t, chatReq.MaxTokens)
		require.EqualValues(t, 2048, *chatReq.MaxTokens)

		cBadN := newJSONContext(t, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"n":17}`)
		cBadN.Set("maas_admitted_operation", admitted)
		_, err = GetAndValidateTextRequest(cBadN, relayconstant.RelayModeChatCompletions)
		require.Error(t, err)
		require.Contains(t, err.Error(), "n must be an integer between 1 and 16")

		cClaudeOmit := newJSONContext(t, `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hi"}]}`)
		cClaudeOmit.Set("maas_admitted_operation", admitted)
		cClaudeOmit.Set(service.MaaSBoundedMaxTokensContextKey, int64(1536))
		claudeReq, err := GetAndValidateClaudeRequest(cClaudeOmit)
		require.NoError(t, err)
		require.NotNil(t, claudeReq.MaxTokens)
		require.EqualValues(t, 1536, *claudeReq.MaxTokens)

		cClaudeSample := newJSONContext(t, `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hi"}],"max_tokens_to_sample":600}`)
		cClaudeSample.Set("maas_admitted_operation", admitted)
		claudeSampleReq, err := GetAndValidateClaudeRequest(cClaudeSample)
		require.NoError(t, err)
		require.NotNil(t, claudeSampleReq.MaxTokens)
		require.EqualValues(t, 600, *claudeSampleReq.MaxTokens)

		cResp := newJSONContext(t, `{"model":"gpt-5","input":"hi"}`)
		cResp.Set("maas_admitted_operation", admitted)
		cResp.Set(service.MaaSBoundedMaxTokensContextKey, int64(3072))
		respReq, err := GetAndValidateResponsesRequest(cResp)
		require.NoError(t, err)
		require.NotNil(t, respReq.MaxOutputTokens)
		require.EqualValues(t, 3072, *respReq.MaxOutputTokens)
	})
}

func TestSGLangMinTokensBounds(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"0", true}, {"8192", true}, {"-1", false}, {"18446744073686646784", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"served-model","messages":[{"role":"user","content":"hi"}],"min_tokens":`+tc.value+`}`))
			c.Request.Header.Set("Content-Type", "application/json")
			request, err := GetAndValidateTextRequest(c, relayconstant.RelayModeChatCompletions)
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, request.MinTokens)
		})
	}
}
