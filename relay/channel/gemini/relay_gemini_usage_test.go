package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamResponseGeminiChat2OpenAIAttachesUsageMetadata(t *testing.T) {
	t.Parallel()

	withUsage, isStop := streamResponseGeminiChat2OpenAI(&dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{
				Role:  "model",
				Parts: []dto.GeminiPart{{Text: "hello"}},
			},
		}},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:     3868,
			CandidatesTokenCount: 0,
			TotalTokenCount:      3868,
		},
	})
	require.False(t, isStop)
	require.NotNil(t, withUsage)
	require.NotNil(t, withUsage.Usage)
	require.Equal(t, 3868, withUsage.Usage.PromptTokens)
	require.Equal(t, 3868, withUsage.Usage.TotalTokens)
	require.NotNil(t, withUsage.Usage.BillingUsage)
	require.Equal(t, dto.BillingUsageSourceGeminiChat, withUsage.Usage.BillingUsage.Source)
	require.Equal(t, dto.BillingUsageSemanticGemini, withUsage.Usage.BillingUsage.Semantic)
	require.NotNil(t, withUsage.Usage.BillingUsage.GeminiUsageMetadata)
	require.Equal(t, 3868, withUsage.Usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
	require.False(t, withUsage.Usage.BillingUsage.Estimated)

	withoutUsage, _ := streamResponseGeminiChat2OpenAI(&dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{
				Role:  "model",
				Parts: []dto.GeminiPart{{Text: "hello"}},
			},
		}},
	})
	require.NotNil(t, withoutUsage)
	require.Nil(t, withoutUsage.Usage)
}

func TestGeminiChatStreamHandlerClaudeFirstFrameUsesUpstreamUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatClaude,
		OriginModelName: "gemini-2.5-flash",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-2.5-flash",
		},
		ClaudeConvertInfo: &relaycommon.ClaudeConvertInfo{
			LastMessagesType: relaycommon.LastMessageTypeNone,
		},
	}
	info.SetEstimatePromptTokens(4994)

	chunkData, err := common.Marshal(dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{
				Role:  "model",
				Parts: []dto.GeminiPart{{Text: "hello"}},
			},
		}},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount: 3868,
			TotalTokenCount:  3868,
		},
	})
	require.NoError(t, err)
	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader([]byte("data: " + string(chunkData) + "\n" + "data: [DONE]\n"))),
	}

	usage, newAPIError := GeminiChatStreamHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 3868, usage.PromptTokens)

	var startUsage, deltaUsage *dto.ClaudeUsage
	for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok {
			continue
		}
		var event dto.ClaudeResponse
		if err := common.UnmarshalJsonStr(payload, &event); err != nil {
			continue
		}
		switch event.Type {
		case "message_start":
			if event.Message != nil {
				startUsage = event.Message.Usage
			}
		case "message_delta":
			deltaUsage = event.Usage
		}
	}

	require.NotNil(t, startUsage)
	require.Equal(t, 3868, startUsage.InputTokens)
	require.NotNil(t, startUsage.BillingUsage)
	require.Equal(t, dto.BillingUsageSourceGeminiChat, startUsage.BillingUsage.Source)
	require.Equal(t, dto.BillingUsageSemanticGemini, startUsage.BillingUsage.Semantic)
	require.NotNil(t, startUsage.BillingUsage.GeminiUsageMetadata)
	require.Equal(t, 3868, startUsage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
	require.False(t, startUsage.BillingUsage.Estimated)

	require.NotNil(t, deltaUsage)
	require.Equal(t, 3868, deltaUsage.InputTokens)
	require.NotNil(t, deltaUsage.BillingUsage)
	require.Equal(t, dto.BillingUsageSourceGeminiChat, deltaUsage.BillingUsage.Source)
	require.Equal(t, dto.BillingUsageSemanticGemini, deltaUsage.BillingUsage.Semantic)
	require.NotNil(t, deltaUsage.BillingUsage.GeminiUsageMetadata)
	require.Equal(t, 3868, deltaUsage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
}

func TestGeminiChatHandlerCompletionTokensExcludeToolUsePromptTokens(t *testing.T) {
	t.Parallel()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatGemini,
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}

	payload := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "ok"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:        151,
			ToolUsePromptTokenCount: 18329,
			CandidatesTokenCount:    1089,
			ThoughtsTokenCount:      1120,
			TotalTokenCount:         20689,
		},
	}

	body, err := common.Marshal(payload)
	require.NoError(t, err)

	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(body)),
	}

	usage, newAPIError := GeminiChatHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 18480, usage.PromptTokens)
	require.Equal(t, 2209, usage.CompletionTokens)
	require.Equal(t, 20689, usage.TotalTokens)
	require.Equal(t, 1120, usage.CompletionTokenDetails.ReasoningTokens)
}

func TestGeminiStreamHandlerCompletionTokensExcludeToolUsePromptTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}

	chunk := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "partial"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:        151,
			ToolUsePromptTokenCount: 18329,
			CandidatesTokenCount:    1089,
			ThoughtsTokenCount:      1120,
			TotalTokenCount:         20689,
		},
	}

	chunkData, err := common.Marshal(chunk)
	require.NoError(t, err)

	streamBody := []byte("data: " + string(chunkData) + "\n" + "data: [DONE]\n")
	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(streamBody)),
	}

	usage, newAPIError := geminiStreamHandler(c, info, resp, func(_ string, _ *dto.GeminiChatResponse) bool {
		return true
	})
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 18480, usage.PromptTokens)
	require.Equal(t, 2209, usage.CompletionTokens)
	require.Equal(t, 20689, usage.TotalTokens)
	require.Equal(t, 1120, usage.CompletionTokenDetails.ReasoningTokens)
}

func TestGeminiTextGenerationHandlerPromptTokensIncludeToolUsePromptTokens(t *testing.T) {
	t.Parallel()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3-flash-preview:generateContent", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}

	payload := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "ok"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:        151,
			ToolUsePromptTokenCount: 18329,
			CandidatesTokenCount:    1089,
			ThoughtsTokenCount:      1120,
			TotalTokenCount:         20689,
		},
	}

	body, err := common.Marshal(payload)
	require.NoError(t, err)

	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(body)),
	}

	usage, newAPIError := GeminiTextGenerationHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 18480, usage.PromptTokens)
	require.Equal(t, 2209, usage.CompletionTokens)
	require.Equal(t, 20689, usage.TotalTokens)
	require.Equal(t, 1120, usage.CompletionTokenDetails.ReasoningTokens)
}

func TestGeminiChatHandlerUsesEstimatedPromptTokensWhenUsagePromptMissing(t *testing.T) {
	t.Parallel()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatGemini,
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}
	info.SetEstimatePromptTokens(20)

	payload := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "ok"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:        0,
			ToolUsePromptTokenCount: 0,
			CandidatesTokenCount:    90,
			ThoughtsTokenCount:      10,
			TotalTokenCount:         110,
		},
	}

	body, err := common.Marshal(payload)
	require.NoError(t, err)

	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(body)),
	}

	usage, newAPIError := GeminiChatHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 20, usage.PromptTokens)
	require.Equal(t, 100, usage.CompletionTokens)
	require.Equal(t, 110, usage.TotalTokens)
}

func TestGeminiStreamHandlerUsesEstimatedPromptTokensWhenUsagePromptMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}
	info.SetEstimatePromptTokens(20)

	chunk := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "partial"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:        0,
			ToolUsePromptTokenCount: 0,
			CandidatesTokenCount:    90,
			ThoughtsTokenCount:      10,
			TotalTokenCount:         110,
		},
	}

	chunkData, err := common.Marshal(chunk)
	require.NoError(t, err)

	streamBody := []byte("data: " + string(chunkData) + "\n" + "data: [DONE]\n")
	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(streamBody)),
	}

	usage, newAPIError := geminiStreamHandler(c, info, resp, func(_ string, _ *dto.GeminiChatResponse) bool {
		return true
	})
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 20, usage.PromptTokens)
	require.Equal(t, 100, usage.CompletionTokens)
	require.Equal(t, 110, usage.TotalTokens)
}

func TestGeminiTextGenerationHandlerUsesEstimatedPromptTokensWhenUsagePromptMissing(t *testing.T) {
	t.Parallel()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3-flash-preview:generateContent", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}
	info.SetEstimatePromptTokens(20)

	payload := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "ok"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount:        0,
			ToolUsePromptTokenCount: 0,
			CandidatesTokenCount:    90,
			ThoughtsTokenCount:      10,
			TotalTokenCount:         110,
		},
	}

	body, err := common.Marshal(payload)
	require.NoError(t, err)

	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(body)),
	}

	usage, newAPIError := GeminiTextGenerationHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 20, usage.PromptTokens)
	require.Equal(t, 100, usage.CompletionTokens)
	require.Equal(t, 110, usage.TotalTokens)
}

func TestGeminiChatHandlerMissingUsageMetadataBuildsEstimatedBillingUsage(t *testing.T) {
	t.Parallel()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatGemini,
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}
	info.SetEstimatePromptTokens(20)

	body := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)
	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(body)),
	}

	usage, newAPIError := GeminiChatHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 20, usage.PromptTokens)
	require.NotNil(t, usage.BillingUsage)
	require.True(t, usage.BillingUsage.Estimated)
	require.Equal(t, dto.BillingUsageSourceGeminiChat, usage.BillingUsage.Source)
	require.Equal(t, dto.BillingUsageSemanticGemini, usage.BillingUsage.Semantic)
	require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
	require.Equal(t, usage.PromptTokens, usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
	require.Equal(t, usage.CompletionTokens, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
	require.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
}

func TestGeminiStreamHandlerPromptOnlyUsageMetadataEstimatesCompletionTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	for _, tc := range []struct {
		name      string
		part      dto.GeminiPart
		usageText string
	}{
		{"text", dto.GeminiPart{Text: "partial streamed answer before disconnect"}, "partial streamed answer before disconnect"},
		// An agent turn that only calls a tool still produced output tokens.
		{"function call", dto.GeminiPart{FunctionCall: &dto.FunctionCall{FunctionName: "read_file", Arguments: map[string]any{"path": "main.go"}}}, `read_file{"path":"main.go"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			info := &relaycommon.RelayInfo{
				OriginModelName: "gemini-3-flash-preview",
				ChannelMeta: &relaycommon.ChannelMeta{
					UpstreamModelName: "gemini-3-flash-preview",
				},
			}
			info.SetEstimatePromptTokens(20)

			// Simulates a client aborting the stream before the final chunk: output was
			// streamed but the last observed usageMetadata only carries prompt tokens.
			chunk := dto.GeminiChatResponse{
				Candidates: []dto.GeminiChatCandidate{
					{
						Content: dto.GeminiChatContent{
							Role:  "model",
							Parts: []dto.GeminiPart{tc.part},
						},
					},
				},
				UsageMetadata: dto.GeminiUsageMetadata{
					PromptTokenCount: 151,
					TotalTokenCount:  151,
				},
			}

			chunkData, err := common.Marshal(chunk)
			require.NoError(t, err)

			streamBody := []byte("data: " + string(chunkData) + "\n" + "data: [DONE]\n")
			resp := &http.Response{
				Body: io.NopCloser(bytes.NewReader(streamBody)),
			}

			usage, newAPIError := geminiStreamHandler(c, info, resp, func(_ string, _ *dto.GeminiChatResponse) bool {
				return true
			})
			require.Nil(t, newAPIError)
			require.NotNil(t, usage)
			require.Equal(t, 151, usage.PromptTokens)
			require.Equal(t, tokenkit.Estimate("gemini-3-flash-preview", tc.usageText), usage.CompletionTokens)
			require.Greater(t, usage.CompletionTokens, 0)
			require.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
			require.NotNil(t, usage.BillingUsage)
			require.True(t, usage.BillingUsage.Estimated)
			require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
			require.Equal(t, usage.CompletionTokens, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
		})
	}
}

func TestGeminiChatHandlerPromptOnlyUsageMetadataEstimatesCompletionTokens(t *testing.T) {
	t.Parallel()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatGemini,
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}

	payload := dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{
			{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "answer text without candidate token count"},
					},
				},
			},
		},
		UsageMetadata: dto.GeminiUsageMetadata{
			PromptTokenCount: 151,
			TotalTokenCount:  151,
		},
	}

	body, err := common.Marshal(payload)
	require.NoError(t, err)

	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(body)),
	}

	usage, newAPIError := GeminiChatHandler(c, info, resp)
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 151, usage.PromptTokens)
	require.Greater(t, usage.CompletionTokens, 0)
	require.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
	require.NotNil(t, usage.BillingUsage)
	require.True(t, usage.BillingUsage.Estimated)
}

func TestGeminiStreamHandlerEmptyUsageMetadataBuildsEstimatedBillingUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-3-flash-preview",
		},
	}
	info.SetEstimatePromptTokens(20)

	streamBody := []byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}],\"usageMetadata\":{}}\n" + "data: [DONE]\n")
	resp := &http.Response{
		Body: io.NopCloser(bytes.NewReader(streamBody)),
	}

	usage, newAPIError := geminiStreamHandler(c, info, resp, func(_ string, _ *dto.GeminiChatResponse) bool {
		return true
	})
	require.Nil(t, newAPIError)
	require.NotNil(t, usage)
	require.Equal(t, 20, usage.PromptTokens)
	require.NotNil(t, usage.BillingUsage)
	require.True(t, usage.BillingUsage.Estimated)
	require.Equal(t, dto.BillingUsageSourceGeminiChat, usage.BillingUsage.Source)
	require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
	require.Equal(t, usage.PromptTokens, usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
	require.Equal(t, usage.CompletionTokens, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
	require.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
}

func TestGeminiStreamHandlerEmptyDoneKeepsPromptEstimate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamingTimeout })

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-3-flash-preview",
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-3-flash-preview"},
	}
	info.SetEstimatePromptTokens(20)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}

	usage, apiErr := geminiStreamHandler(c, info, resp, func(string, *dto.GeminiChatResponse) bool { return true })
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 20, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 20, usage.TotalTokens)
}

// geminiInlineFrame is one stream frame carrying a single inlineData part.
func geminiInlineFrame(mimeType, data string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"` + mimeType + `","data":"` + data + `"}}]},"index":0}],"modelVersion":"gemini-3.8-flash-lite-tts"}`
}

// pcm100ms is 4800 bytes of base64 PCM: 100 ms of 16-bit mono audio at 24 kHz.
var pcm100ms = strings.Repeat("A", 6400)

// Without billable usageMetadata, inline output is estimated from the payload:
// 1400 tokens per image, and 25 tokens per second of PCM audio (the Gemini TTS
// rate) with the length taken from the PCM byte count. Audio whose length
// cannot be measured, and non-image media, add nothing. A relay that answered
// a text request with audio/l16 chunks must not bill each chunk as an image.
func TestGeminiStreamHandlerWithoutUsageMetadataEstimatesInlineOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	l16Chunk := geminiInlineFrame("audio/l16; rate=24000; channels=1", pcm100ms)
	for _, tc := range []struct {
		name                 string
		frames               []string
		wantCompletionTokens int
		wantAudioTokens      int
	}{
		{
			// 0.3 s of audio: ceil(0.3 * 25) = 8.
			name: "pcm audio chunks then in-stream error",
			frames: []string{
				l16Chunk,
				l16Chunk,
				l16Chunk,
				`{"error":{"code":504,"message":"context deadline exceeded","status":"DEADLINE_EXCEEDED"}}`,
			},
			wantCompletionTokens: 8,
			wantAudioTokens:      8,
		},
		{
			// 1 s of audio in the Gemini API's own mimeType form.
			name:                 "pcm audio with codec parameter",
			frames:               []string{geminiInlineFrame("audio/L16;codec=pcm;rate=24000", strings.Repeat(pcm100ms, 10))},
			wantCompletionTokens: 25,
			wantAudioTokens:      25,
		},
		{
			name:                 "audio without a measurable length",
			frames:               []string{geminiInlineFrame("audio/mpeg", pcm100ms), geminiInlineFrame("audio/l16; rate=1", pcm100ms)},
			wantCompletionTokens: 0,
		},
		{
			// One byte is not a whole 16-bit sample.
			name:                 "pcm audio with a partial sample",
			frames:               []string{geminiInlineFrame("audio/l16; rate=24000; channels=1", "AA==")},
			wantCompletionTokens: 0,
		},
		{
			// Invalid base64 is not audio, so its length bills nothing.
			name:                 "pcm audio with invalid base64",
			frames:               []string{geminiInlineFrame("audio/l16; rate=24000; channels=1", strings.Repeat("A!", 3200))},
			wantCompletionTokens: 0,
		},
		{
			name:                 "image chunks",
			frames:               []string{geminiInlineFrame("image/png", "iVBORw0KGgo="), geminiInlineFrame("image/png", "iVBORw0KGgo=")},
			wantCompletionTokens: 2 * 1400,
		},
		{
			// MIME types are case-insensitive (RFC 2045).
			name:                 "uppercase image mimeType",
			frames:               []string{geminiInlineFrame("IMAGE/PNG", "iVBORw0KGgo=")},
			wantCompletionTokens: 1400,
		},
		{
			// Payload-less image parts bill nothing.
			name:                 "image chunk without payload",
			frames:               []string{geminiInlineFrame("image/png", "")},
			wantCompletionTokens: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			info := &relaycommon.RelayInfo{
				OriginModelName: "gemini-3.8-flash",
				ChannelMeta: &relaycommon.ChannelMeta{
					UpstreamModelName: "gemini-3.8-flash",
				},
			}
			info.SetEstimatePromptTokens(20)

			var streamBody strings.Builder
			for _, frame := range tc.frames {
				streamBody.WriteString("data: " + frame + "\n")
			}
			resp := &http.Response{
				Body: io.NopCloser(strings.NewReader(streamBody.String())),
			}

			usage, newAPIError := geminiStreamHandler(c, info, resp, func(_ string, _ *dto.GeminiChatResponse) bool {
				return true
			})
			require.Nil(t, newAPIError)
			require.NotNil(t, usage)
			assert.Equal(t, tc.wantCompletionTokens, usage.CompletionTokens)
			assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
			require.NotNil(t, usage.BillingUsage)
			require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
			assert.Equal(t, usage.CompletionTokens, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
			// Tiered expressions price ao from the settled audio output detail.
			settled, ok := usage.BillingUsage.CanonicalUsage()
			require.True(t, ok)
			assert.Equal(t, tc.wantAudioTokens, settled.CompletionTokenDetails.AudioTokens)
		})
	}
}

// When upstream reports no completion tokens, with prompt-only usageMetadata or
// none at all, the stream and non-stream paths apply the same inline output
// estimate.
func TestGeminiHandlersWithoutCompletionUsageEstimateInlineOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})

	audioPart := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "audio/l16; rate=24000; channels=1", Data: pcm100ms}}
	imagePart := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "iVBORw0KGgo="}}

	for _, tc := range []struct {
		name                 string
		parts                []dto.GeminiPart
		wantCompletionTokens int
		wantAudioTokens      int
		upstreamCompTokens   int
	}{
		{"audio", []dto.GeminiPart{audioPart, audioPart, audioPart}, 8, 8, 42},
		{"image", []dto.GeminiPart{imagePart, imagePart}, 2 * 1400, 0, 2580},
	} {
		for _, metadata := range []struct {
			name                 string
			usageMetadata        dto.GeminiUsageMetadata
			wantPromptTokens     int
			overrideCompletion   int
			hasUpstreamUsageComp bool
		}{
			{"prompt-only usage", dto.GeminiUsageMetadata{PromptTokenCount: 151, TotalTokenCount: 151}, 151, 0, false},
			{"no usage", dto.GeminiUsageMetadata{}, 20, 0, false},
			{"upstream completion usage", dto.GeminiUsageMetadata{PromptTokenCount: 151, CandidatesTokenCount: tc.upstreamCompTokens, TotalTokenCount: 151 + tc.upstreamCompTokens}, 151, tc.upstreamCompTokens, true},
		} {
			payload := dto.GeminiChatResponse{
				Candidates: []dto.GeminiChatCandidate{
					{Content: dto.GeminiChatContent{Role: "model", Parts: tc.parts}},
				},
				UsageMetadata: metadata.usageMetadata,
			}
			body, err := common.Marshal(payload)
			require.NoError(t, err)

			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, metadata.name, stream), func(t *testing.T) {
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

					info := &relaycommon.RelayInfo{
						RelayFormat:     types.RelayFormatGemini,
						OriginModelName: "gemini-3.8-flash",
						ChannelMeta: &relaycommon.ChannelMeta{
							UpstreamModelName: "gemini-3.8-flash",
						},
					}
					info.SetEstimatePromptTokens(20)

					var usage *dto.Usage
					var newAPIError *types.NewAPIError
					if stream {
						resp := &http.Response{
							Body: io.NopCloser(strings.NewReader("data: " + string(body) + "\n" + "data: [DONE]\n")),
						}
						usage, newAPIError = geminiStreamHandler(c, info, resp, func(_ string, _ *dto.GeminiChatResponse) bool {
							return true
						})
					} else {
						resp := &http.Response{
							Body: io.NopCloser(bytes.NewReader(body)),
						}
						usage, newAPIError = GeminiChatHandler(c, info, resp)
					}
					require.Nil(t, newAPIError)
					require.NotNil(t, usage)
					wantCompletion := tc.wantCompletionTokens
					wantAudio := tc.wantAudioTokens
					if metadata.hasUpstreamUsageComp {
						wantCompletion = metadata.overrideCompletion
						wantAudio = 0
					}
					assert.Equal(t, metadata.wantPromptTokens, usage.PromptTokens)
					assert.Equal(t, wantCompletion, usage.CompletionTokens)
					assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
					require.NotNil(t, usage.BillingUsage)
					require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
					assert.Equal(t, usage.CompletionTokens, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
					settled, ok := usage.BillingUsage.CanonicalUsage()
					require.True(t, ok)
					assert.Equal(t, wantAudio, settled.CompletionTokenDetails.AudioTokens)
				})
			}
		}
	}
}

// Prompt-only usageMetadata that already lists an AUDIO candidate detail
// without a candidate token count settles with the inline estimate once
// (replacing it for audio, or clearing it when only images were estimated).
func TestGeminiChatHandlerPromptOnlyUsageReplacesAudioCandidateDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)

	audioPart := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "audio/l16; rate=24000; channels=1", Data: pcm100ms}}
	imagePart := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "iVBORw0KGgo="}}

	for _, tc := range []struct {
		name                 string
		parts                []dto.GeminiPart
		wantCompletionTokens int
		wantAudioTokens      int
	}{
		{"audio replaces stale detail", []dto.GeminiPart{audioPart, audioPart, audioPart}, 8, 8},
		{"image clears stale audio detail", []dto.GeminiPart{imagePart}, 1400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			info := &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatGemini,
				OriginModelName: "gemini-3.8-flash",
				ChannelMeta: &relaycommon.ChannelMeta{
					UpstreamModelName: "gemini-3.8-flash",
				},
			}

			payload := dto.GeminiChatResponse{
				Candidates: []dto.GeminiChatCandidate{
					{Content: dto.GeminiChatContent{Role: "model", Parts: tc.parts}},
				},
				UsageMetadata: dto.GeminiUsageMetadata{
					PromptTokenCount:        151,
					TotalTokenCount:         151,
					CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{{Modality: "audio", TokenCount: 5}},
				},
			}
			body, err := common.Marshal(payload)
			require.NoError(t, err)

			usage, newAPIError := GeminiChatHandler(c, info, &http.Response{Body: io.NopCloser(bytes.NewReader(body))})
			require.Nil(t, newAPIError)
			require.NotNil(t, usage)
			assert.Equal(t, tc.wantCompletionTokens, usage.CompletionTokens)
			assert.Equal(t, tc.wantAudioTokens, usage.CompletionTokenDetails.AudioTokens)
			require.NotNil(t, usage.BillingUsage)
			settled, ok := usage.BillingUsage.CanonicalUsage()
			require.True(t, ok)
			assert.Equal(t, tc.wantCompletionTokens, settled.CompletionTokens)
			assert.Equal(t, tc.wantAudioTokens, settled.CompletionTokenDetails.AudioTokens)
		})
	}
}

// Google Search grounding records the unique trimmed non-empty queries
// (webSearchQueries and imageSearchQueries of every candidate, across every
// stream frame) under google_search and one grounded prompt when any query
// exists; the tool price table decides which of the two a model pays for.
func TestGeminiHandlersCountGroundingQueries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
	})
	const text = `"content":{"role":"model","parts":[{"text":"ok"}]}`
	grounded := func(queries int) map[string]int {
		return map[string]int{dto.BuildInToolGoogleSearch: queries, relaycommon.GoogleSearchGroundedPromptTool: 1}
	}

	tests := []struct {
		name   string
		stream bool
		frames []string
		want   map[string]int
	}{
		{
			name:   "native non-stream",
			frames: []string{`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["Shanghai weather today","current weather in Shanghai"],"groundingChunks":[{"web":{"uri":"https://a.example"}}]}}]}`},
			want:   grounded(2),
		},
		{
			name:   "duplicates, whitespace and empty queries",
			frames: []string{`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["go release",""," go release ","   ","tokyo"]}}]}`},
			want:   grounded(2),
		},
		{
			name:   "union across candidates",
			frames: []string{`{"candidates":[{"index":0,` + text + `,"groundingMetadata":{"webSearchQueries":["q1","q2"]}},{"index":1,` + text + `,"groundingMetadata":{"webSearchQueries":["q2","q3"]}}]}`},
			want:   grounded(3),
		},
		{
			name:   "image queries count like web queries",
			frames: []string{`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["cat breeds","orange cat"],"imageSearchQueries":["orange tabby cat photo","orange cat"]}}]}`},
			want:   grounded(3),
		},
		{
			name:   "only empty queries",
			frames: []string{`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["","  "],"imageSearchQueries":[""]}}]}`},
			want:   map[string]int{},
		},
		{
			name:   "no grounding metadata",
			frames: []string{`{"candidates":[{` + text + `,"finishReason":"STOP"}]}`},
			want:   map[string]int{},
		},
		{
			name:   "stream union across frames",
			stream: true,
			frames: []string{
				`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["q1"]}}]}`,
				`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["q2","q1 "]}}]}`,
				`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["q3"]}}]}`,
			},
			want: grounded(3),
		},
		{
			name:   "stream repeats are not added up",
			stream: true,
			frames: []string{
				`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["q1","q2"]}}]}`,
				`{"candidates":[{` + text + `,"groundingMetadata":{"webSearchQueries":["q1","q2"]}}]}`,
			},
			want: grounded(2),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.7-flash:generateContent", nil)
			info := &relaycommon.RelayInfo{
				OriginModelName: "gemini-3.7-flash",
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-3.7-flash"},
			}
			var apiErr *types.NewAPIError
			if tt.stream {
				body := "data: " + strings.Join(tt.frames, "\ndata: ") + "\ndata: [DONE]\n"
				_, apiErr = geminiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, func(string, *dto.GeminiChatResponse) bool {
					return true
				})
			} else {
				_, apiErr = GeminiTextGenerationHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(tt.frames[0]))})
			}
			require.Nil(t, apiErr)
			counts := map[string]int{}
			if info.ResponsesUsageInfo != nil {
				for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
					counts[name] = tool.CallCount
				}
			}
			assert.Equal(t, tt.want, counts)
		})
	}
}

func TestGeminiChatEmptyCandidatesAndZeroOutputStreamFailures(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	t.Run("GeminiChatHandler returns formatted error status and preserves upstream usage for settlement on safety block and empty candidates", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			body       string
			wantStatus int
			wantCode   types.ErrorCode
			wantReject bool
			wantPrompt int
		}{
			{
				name:       "prompt safety block returns 400 and preserves prompt tokens",
				body:       `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":50,"totalTokenCount":50}}`,
				wantStatus: http.StatusBadRequest,
				wantCode:   types.ErrorCodePromptBlocked,
				wantReject: true,
				wantPrompt: 50,
			},
			{
				name:       "empty candidates without block reason returns 500 and marks unfinished for settlement",
				body:       `{"candidates":[]}`,
				wantStatus: http.StatusInternalServerError,
				wantCode:   types.ErrorCodeEmptyResponse,
				wantReject: false,
				wantPrompt: 120,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := &relaycommon.RelayInfo{
					OriginModelName: "gemini-2.5-flash",
					RelayFormat:     types.RelayFormatOpenAI,
					ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash"},
				}
				info.SetEstimatePromptTokens(120)

				usage, apiErr := GeminiChatHandler(c, info, &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				})
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, tc.wantPrompt, usage.PromptTokens)
				assert.Zero(t, usage.CompletionTokens)
				assert.Equal(t, tc.wantStatus, rec.Code)
				assert.Contains(t, rec.Body.String(), string(tc.wantCode))
				assert.Equal(t, tc.wantReject, info.PerformanceBusinessRejection)
				assert.True(t, info.Generation.JSONUnfinished)
				assert.False(t, info.Generation.HasOutput)
			})
		}
	})

	t.Run("GeminiChatStreamHandler marks stream failed on zero-output failures while preserving safety-block prompt usage", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			sse        string
			wantErr    bool
			wantPrompt int
		}{
			{
				name:       "corrupt JSON frame before output",
				sse:        "data: {not-valid-json\n\n",
				wantErr:    true,
				wantPrompt: 0,
			},
			{
				name:       "safety block with zero candidates",
				sse:        "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\"},\"usageMetadata\":{\"promptTokenCount\":99,\"totalTokenCount\":99}}\n\n",
				wantErr:    false,
				wantPrompt: 99,
			},
			{
				name:       "empty EOF stream without output",
				sse:        "",
				wantErr:    true,
				wantPrompt: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := &relaycommon.RelayInfo{
					OriginModelName: "gemini-2.5-flash",
					RelayFormat:     types.RelayFormatOpenAI,
					IsStream:        true,
					DisablePing:     true,
					ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash"},
				}
				info.SetEstimatePromptTokens(333)

				usage, apiErr := GeminiChatStreamHandler(c, info, &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.sse)),
				})
				if tc.wantErr {
					require.NotNil(t, apiErr)
				} else {
					require.Nil(t, apiErr)
				}
				require.NotNil(t, usage)
				assert.Equal(t, tc.wantPrompt, usage.PromptTokens)
				assert.Zero(t, usage.CompletionTokens)
				require.NotNil(t, info.StreamStatus)
				assert.True(t, info.StreamStatus.ResponseFailed())
				ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
				require.True(t, ok)
				assert.True(t, ctxStatus.ResponseFailed())
				assert.NotContains(t, rec.Body.String(), "[DONE]")
			})
		}
	})
}

func TestGeminiChatStreamHandlerBillsDeliveredTextAfterLaterFrameFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamingTimeout })
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-2.5-flash",
		RelayFormat:     types.RelayFormatOpenAI,
		IsStream:        true,
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash"},
	}
	info.SetEstimatePromptTokens(20)
	chunk, err := common.Marshal(dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "hello"}}},
		}},
	})
	require.NoError(t, err)
	sse := "data: " + string(chunk) + "\n\ndata: {not-valid-json\n\n"

	usage, apiErr := GeminiChatStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(sse)),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, rec.Body.String(), "hello")
	assert.Contains(t, rec.Body.String(), "error")
}

type geminiFailWriteRecorder struct {
	*httptest.ResponseRecorder
}

func (w *geminiFailWriteRecorder) Write([]byte) (int, error) {
	return 0, errors.New("downstream write failed")
}

func (w *geminiFailWriteRecorder) WriteString(string) (int, error) {
	return 0, errors.New("downstream write failed")
}

func TestGeminiChatStreamHandlerWriteFailureDoesNotBillChunk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamingTimeout })
	writer := &geminiFailWriteRecorder{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-2.5-flash",
		RelayFormat:     types.RelayFormatOpenAI,
		IsStream:        true,
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash"},
	}
	info.SetEstimatePromptTokens(20)
	chunk, err := common.Marshal(dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "secret"}}},
		}},
	})
	require.NoError(t, err)

	usage, apiErr := GeminiChatStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("data: " + string(chunk) + "\n\n")),
	})
	require.NotNil(t, apiErr)
	assert.NotContains(t, writer.Body.String(), "secret")
	if usage != nil {
		assert.Zero(t, usage.CompletionTokens)
	}
}

func TestGeminiNativeStreamCutoffAfterFrameWritesProtocolError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamingTimeout })
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini:streamGenerateContent", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gemini-2.5-flash",
		RelayFormat:     types.RelayFormatGemini,
		IsStream:        true,
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash"},
	}
	info.SetEstimatePromptTokens(20)
	chunk, err := common.Marshal(dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "hello"}}},
		}},
	})
	require.NoError(t, err)

	usage, apiErr := GeminiTextGenerationStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(&errAfterReader{
			data: []byte("data: " + string(chunk) + "\n\n"),
			err:  io.ErrUnexpectedEOF,
		}),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, rec.Body.String(), "hello")
	assert.Contains(t, rec.Body.String(), "error")
	require.NotNil(t, info.StreamStatus)
	assert.True(t, info.StreamStatus.ResponseFailed())
	ctxStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	require.True(t, ok)
	assert.True(t, ctxStatus.ResponseFailed())

	recChat := httptest.NewRecorder()
	cChat, _ := gin.CreateTestContext(recChat)
	cChat.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	infoChat := &relaycommon.RelayInfo{
		OriginModelName: "gemini-2.5-flash",
		RelayFormat:     types.RelayFormatOpenAI,
		IsStream:        true,
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash"},
	}
	infoChat.SetEstimatePromptTokens(20)
	usageChat, apiErrChat := GeminiChatStreamHandler(cChat, infoChat, &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(&errAfterReader{
			data: []byte("data: " + string(chunk) + "\n\n"),
			err:  io.ErrUnexpectedEOF,
		}),
	})
	require.Nil(t, apiErrChat)
	require.NotNil(t, usageChat)
	assert.Greater(t, usageChat.CompletionTokens, 0)
	assert.Contains(t, recChat.Body.String(), "error")
	require.NotNil(t, infoChat.StreamStatus)
	assert.True(t, infoChat.StreamStatus.ResponseFailed())
	ctxChatStatus, ok := common.GetContextKeyType[*relaycommon.StreamStatus](cChat, constant.ContextKeyResponseStreamStatus)
	require.True(t, ok)
	assert.True(t, ctxChatStatus.ResponseFailed())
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

func TestGeminiImageGenerationRoutingConvertAndResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	t.Run("GetRequestURL honors ApiVersion and routes non-imagen images to generateContent", func(t *testing.T) {
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesGenerations,
			IsStream:  true, // even if set, non-imagen image gen uses generateContent
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelBaseUrl:    "https://generativelanguage.googleapis.com",
				ApiVersion:        "v1alpha",
				UpstreamModelName: "gemini-nano-banana-3",
			},
		}
		got, err := adaptor.GetRequestURL(info)
		require.NoError(t, err)
		assert.Equal(t, "https://generativelanguage.googleapis.com/v1alpha/models/gemini-nano-banana-3:generateContent", got)

		editInfo := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesEdits,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelBaseUrl:    "https://generativelanguage.googleapis.com",
				UpstreamModelName: "gemini-2.5-flash-image",
			},
		}
		gotEdit, err := adaptor.GetRequestURL(editInfo)
		require.NoError(t, err)
		assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash-image:generateContent", gotEdit)

		embedInfo := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeEmbeddings,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelBaseUrl:    "https://generativelanguage.googleapis.com",
				UpstreamModelName: "Gemini-embedding-001",
			},
		}
		gotEmbed, err := adaptor.GetRequestURL(embedInfo)
		require.NoError(t, err)
		assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models/Gemini-embedding-001:embedContent", gotEmbed)
	})

	t.Run("ConvertImageRequest rejects stream=true and n > MaxImageN", func(t *testing.T) {
		streamTrue := true
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}
		_, err := adaptor.ConvertImageRequest(nil, info, dto.ImageRequest{
			Model:  "gemini-nano-banana-3",
			Prompt: "a cat",
			Stream: &streamTrue,
		})
		require.Error(t, err)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.True(t, types.IsSkipRetryError(apiErr))

		tooMany := uint(dto.MaxImageN + 1)
		_, err = adaptor.ConvertImageRequest(nil, info, dto.ImageRequest{
			Model:  "gemini-nano-banana-3",
			Prompt: "a cat",
			N:      &tooMany,
		})
		require.Error(t, err)
	})

	t.Run("ConvertImageRequest builds native imageConfig for 4K/2K/1K and 10 ratios plus multipart edits", func(t *testing.T) {
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}
		two := uint(2)
		converted, err := adaptor.ConvertImageRequest(nil, info, dto.ImageRequest{
			Model:   "gemini-nano-banana-3",
			Prompt:  "mountain lake",
			Size:    "4:5",
			Quality: "4K",
			N:       &two,
		})
		require.NoError(t, err)
		geminiReq, ok := converted.(dto.GeminiChatRequest)
		require.True(t, ok)
		require.NotNil(t, geminiReq.GenerationConfig.CandidateCount)
		assert.Equal(t, 2, *geminiReq.GenerationConfig.CandidateCount)
		assert.JSONEq(t, `{"aspectRatio":"4:5","imageSize":"4K"}`, string(geminiReq.GenerationConfig.ImageConfig))

		// OutboundImageCount parses candidateCount when instances == nil
		bodyBytes, err := common.Marshal(geminiReq)
		require.NoError(t, err)
		count, err := adaptor.OutboundImageCount(bodyBytes)
		require.NoError(t, err)
		require.NotNil(t, count)
		assert.Equal(t, uint(2), *count)

		// Multipart edits convert uploaded file to inlineData part
		var formBuf bytes.Buffer
		mw := multipart.NewWriter(&formBuf)
		require.NoError(t, mw.WriteField("prompt", "make sky sunset"))
		part, err := mw.CreateFormFile("image", "pic.png")
		require.NoError(t, err)
		_, err = part.Write([]byte("fake-png-bytes"))
		require.NoError(t, err)
		require.NoError(t, mw.Close())

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(formBuf.Bytes()))
		c.Request.Header.Set("Content-Type", mw.FormDataContentType())
		editInfo := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesEdits,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}
		editConverted, err := adaptor.ConvertImageRequest(c, editInfo, dto.ImageRequest{
			Model:  "gemini-nano-banana-3",
			Prompt: "make sky sunset",
			Extra:  map[string]json.RawMessage{"aspect_ratio": json.RawMessage(`"21:9"`), "image_size": json.RawMessage(`"2K"`)},
		})
		require.NoError(t, err)
		editReq, ok := editConverted.(dto.GeminiChatRequest)
		require.True(t, ok)
		require.Len(t, editReq.Contents, 1)
		require.Len(t, editReq.Contents[0].Parts, 2)
		assert.Equal(t, "make sky sunset", editReq.Contents[0].Parts[0].Text)
		require.NotNil(t, editReq.Contents[0].Parts[1].InlineData)
		assert.Equal(t, "image/png", editReq.Contents[0].Parts[1].InlineData.MimeType)
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("fake-png-bytes")), editReq.Contents[0].Parts[1].InlineData.Data)
		assert.JSONEq(t, `{"aspectRatio":"21:9","imageSize":"2K"}`, string(editReq.GenerationConfig.ImageConfig))
	})

	t.Run("DoResponse native image filters thought/invalid parts, updates count and returns full usage", func(t *testing.T) {
		validB64 := base64.StdEncoding.EncodeToString([]byte("valid-image-payload"))
		payload := dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
						{InlineData: &dto.GeminiInlineData{MimeType: "text/plain", Data: validB64}},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "%%%invalid-base64%%%"}},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
					},
				},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     50,
				CandidatesTokenCount: 1290,
				TotalTokenCount:      1340,
			},
		}
		raw, err := common.Marshal(payload)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}
		info.PriceData.UsePrice = true

		usageAny, apiErr := adaptor.DoResponse(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(raw)),
		}, info)
		require.Nil(t, apiErr)
		usage, ok := usageAny.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 50, usage.PromptTokens)
		assert.Equal(t, 1290, usage.CompletionTokens)
		assert.Equal(t, 1340, usage.TotalTokens)
		assert.Equal(t, 1.0, info.PriceData.OtherRatios()["n"])

		var out dto.ImageResponse
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &out))
		require.Len(t, out.Data, 1)
		assert.Equal(t, validB64, out.Data[0].B64Json)
		assert.Empty(t, out.Data[0].Url)
	})

	t.Run("DoResponse native image returns error before writing 200 when zero valid images", func(t *testing.T) {
		validB64 := base64.StdEncoding.EncodeToString([]byte("thought-only"))
		payload := dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
						{Text: "I cannot generate that image."},
					},
				},
			}},
		}
		raw, err := common.Marshal(payload)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}

		usage, apiErr := adaptor.DoResponse(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(raw)),
		}, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.False(t, c.Writer.Written())
	})

	t.Run("Imagen GeminiImageHandler errors when all predictions filtered and updates count otherwise", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "imagen-3.0-generate-002"},
		}
		_, apiErr := adaptor.DoResponse(c, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"predictions":[{"raiFilteredReason":"safety"}]}`)),
		}, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodePromptBlocked, apiErr.GetErrorCode())
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.False(t, c.Writer.Written())

		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		info2 := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "imagen-3.0-generate-002"},
		}
		info2.PriceData.UsePrice = true
		_, apiErr2 := adaptor.DoResponse(c2, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"predictions":[{"bytesBase64Encoded":"aGVsbG8="},{"bytesBase64Encoded":"d29ybGQ="}]}`)),
		}, info2)
		require.Nil(t, apiErr2)
		assert.Equal(t, 2.0, info2.PriceData.OtherRatios()["n"])
	})

	t.Run("ConvertImageRequest prevents duplicate multipart image fetch, orders keys with mask last, and enforces 16-image cap", func(t *testing.T) {
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("img-text"))
		var formBuf bytes.Buffer
		mw := multipart.NewWriter(&formBuf)
		require.NoError(t, mw.WriteField("prompt", "edit"))
		require.NoError(t, mw.WriteField("image", dataURL))
		require.NoError(t, mw.WriteField("resolution", "2K"))
		require.NoError(t, mw.Close())

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(formBuf.Bytes()))
		c.Request.Header.Set("Content-Type", mw.FormDataContentType())
		editInfo := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesEdits,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}
		encodedImage, err := common.Marshal(dataURL)
		require.NoError(t, err)
		converted, err := adaptor.ConvertImageRequest(c, editInfo, dto.ImageRequest{
			Model:  "gemini-2.5-flash-image",
			Prompt: "edit",
			Image:  encodedImage, // mirrors GetAndValidOpenAIImageRequest
		})
		require.NoError(t, err)
		geminiReq := converted.(dto.GeminiChatRequest)
		require.Len(t, geminiReq.Contents[0].Parts, 2, "multipart text image must not be fetched twice")
		assert.JSONEq(t, `{"imageSize":"2K"}`, string(geminiReq.GenerationConfig.ImageConfig))

		// quality="auto" preserves inferredSize from 4096x4096
		autoConv, err := adaptor.ConvertImageRequest(nil, &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-3-pro-image-preview"},
		}, dto.ImageRequest{
			Model:   "gemini-3-pro-image-preview",
			Prompt:  "castle",
			Size:    "4096x4096",
			Quality: "auto",
		})
		require.NoError(t, err)
		autoReq := autoConv.(dto.GeminiChatRequest)
		assert.JSONEq(t, `{"aspectRatio":"1:1","imageSize":"4K"}`, string(autoReq.GenerationConfig.ImageConfig))

		// Deterministic ordering with mask last
		var orderBuf bytes.Buffer
		omw := multipart.NewWriter(&orderBuf)
		require.NoError(t, omw.WriteField("prompt", "compose"))
		for _, item := range []struct{ field, content string }{
			{"mask", "mask-bytes"},
			{"image[10]", "img-10"},
			{"image[2]", "img-2"},
			{"image[0]", "img-0"},
		} {
			part, partErr := omw.CreateFormFile(item.field, item.field+".png")
			require.NoError(t, partErr)
			_, partErr = part.Write([]byte(item.content))
			require.NoError(t, partErr)
		}
		require.NoError(t, omw.Close())
		oc, _ := gin.CreateTestContext(httptest.NewRecorder())
		oc.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(orderBuf.Bytes()))
		oc.Request.Header.Set("Content-Type", omw.FormDataContentType())
		orderConv, err := adaptor.ConvertImageRequest(oc, editInfo, dto.ImageRequest{Model: "gemini-2.5-flash-image", Prompt: "compose"})
		require.NoError(t, err)
		orderParts := orderConv.(dto.GeminiChatRequest).Contents[0].Parts
		require.Len(t, orderParts, 5)
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("img-0")), orderParts[1].InlineData.Data)
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("img-2")), orderParts[2].InlineData.Data)
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("img-10")), orderParts[3].InlineData.Data)
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("mask-bytes")), orderParts[4].InlineData.Data)

		// Enforces maxGeminiReferenceImages before fetching any URLs
		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		urls := make([]string, maxGeminiReferenceImages+1)
		for i := range urls {
			urls[i] = srv.URL + "/ref.png"
		}
		rawURLs, err := common.Marshal(urls)
		require.NoError(t, err)
		_, err = adaptor.ConvertImageRequest(nil, editInfo, dto.ImageRequest{
			Model:  "gemini-2.5-flash-image",
			Prompt: "too many",
			Images: rawURLs,
		})
		require.Error(t, err)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.Zero(t, hits, "must reject oversized reference count before downloading URLs")
	})

	t.Run("GeminiGenerateContentImageHandler falls back completion tokens for pure inline images without usageMetadata and maps IMAGE_SAFETY to 400 SkipRetry", func(t *testing.T) {
		validB64 := base64.StdEncoding.EncodeToString([]byte("pure-image-payload"))
		payload := dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
					},
				},
			}},
		}
		raw, err := common.Marshal(payload)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		// Deliberately nil ChannelMeta to verify safe model lookup too
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeImagesGenerations,
			OriginModelName: "gemini-2.5-flash-image",
		}
		info.SetEstimatePromptTokens(25)

		usage, apiErr := GeminiGenerateContentImageHandler(c, info, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(raw)),
		})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 25, usage.PromptTokens)
		assert.Equal(t, 2*1400, usage.CompletionTokens)
		assert.Equal(t, 2*1400, usage.CompletionTokenDetails.ImageTokens)
		assert.Equal(t, 25+2*1400, usage.TotalTokens)
		require.NotNil(t, usage.BillingUsage)
		require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
		assert.Equal(t, 2*1400, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
		canonical, ok := usage.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 2*1400, canonical.CompletionTokenDetails.ImageTokens)

		// IMAGE_SAFETY rejection returns 400 + ErrorCodePromptBlocked + SkipRetry
		safetyReason := "IMAGE_SAFETY"
		safetyRaw, err := common.Marshal(dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				FinishReason: &safetyReason,
				Content:      dto.GeminiChatContent{Role: "model"},
			}},
		})
		require.NoError(t, err)
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		info2 := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}
		_, safetyErr := GeminiGenerateContentImageHandler(c2, info2, &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(safetyRaw)),
		})
		require.NotNil(t, safetyErr)
		assert.Equal(t, http.StatusBadRequest, safetyErr.StatusCode)
		assert.Equal(t, types.ErrorCodePromptBlocked, safetyErr.GetErrorCode())
		assert.True(t, types.IsSkipRetryError(safetyErr))
		assert.True(t, info2.PerformanceBusinessRejection)
	})

	t.Run("mixed text and inline image fallback adds 1400 per valid base64 image without usageMetadata", func(t *testing.T) {
		validB64 := base64.StdEncoding.EncodeToString([]byte("mixed-image-payload"))
		payload := dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{
					Role: "model",
					Parts: []dto.GeminiPart{
						{Text: "Here is your generated image."},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "%%%invalid-base64%%%"}},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
						{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
					},
				},
			}},
		}
		assert.Equal(t, 2, geminiResponseInlineImageCount(&payload))

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeImagesGenerations,
			OriginModelName: "gemini-2.5-flash-image",
		}
		info.SetEstimatePromptTokens(20)

		usage := buildUsageFromGeminiResponse(c, info, &payload)
		assert.Equal(t, 20, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 2*1400, "mixed text+image fallback must include both text tokens and 1400/img")
		assert.Equal(t, 2*1400, usage.CompletionTokenDetails.ImageTokens)
		assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
		canonical, ok := usage.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 2*1400, canonical.CompletionTokenDetails.ImageTokens)

		patched := &dto.Usage{PromptTokens: 20, BillingUsage: dto.NewGeminiChatBillingUsage(&dto.GeminiUsageMetadata{PromptTokenCount: 20, TotalTokenCount: 20})}
		patchGeminiZeroCompletionUsage(c, info, patched, "Here is your generated image.", geminiInlineOutput{images: 2})
		assert.Greater(t, patched.CompletionTokens, 2*1400)
		assert.Equal(t, 2*1400, patched.CompletionTokenDetails.ImageTokens)
		assert.Equal(t, patched.PromptTokens+patched.CompletionTokens, patched.TotalTokens)
		patchedCanonical, ok := patched.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 2*1400, patchedCanonical.CompletionTokenDetails.ImageTokens)
	})

	t.Run("ConvertImageRequest rejects imagen models on RelayModeImagesEdits with 400 SkipRetry", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeImagesEdits,
			OriginModelName: "imagen-3.0-generate-002",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "imagen-3.0-generate-002"},
		}
		_, err := (&Adaptor{}).ConvertImageRequest(c, info, dto.ImageRequest{
			Model:  "imagen-3.0-generate-002",
			Prompt: "edit sky",
		})
		require.Error(t, err)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodeInvalidRequest, apiErr.GetErrorCode())
		assert.True(t, types.IsSkipRetryError(apiErr))

		info.UpstreamModelName = "Imagen-3.0-generate-002"
		_, err = (&Adaptor{}).ConvertImageRequest(c, info, dto.ImageRequest{
			Model:  "Imagen-3.0-generate-002",
			Prompt: "edit sky",
		})
		require.Error(t, err)
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	})
}

func TestGeminiStreamHandlerUnaccountedInlineImagesOnAbortAndCompleteResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

	validB64 := base64.StdEncoding.EncodeToString([]byte("streamed-image-bytes"))

	marshalChunk := func(t *testing.T, resp dto.GeminiChatResponse) string {
		t.Helper()
		raw, err := common.Marshal(resp)
		require.NoError(t, err)
		return "data: " + string(raw) + "\n"
	}

	t.Run("partial stream abort after inline image without candidatesTokenCount increase bills 1400 per unaccounted image", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}
		info.SetEstimatePromptTokens(20)

		chunk1 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "Here is your image:"}}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 12,
				TotalTokenCount:      112,
			},
		})
		// Image chunk arrives without usageMetadata, then stream ends abruptly before final usage.
		chunk2 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
		})
		// Even a tiny text follow-up chunk (+3 tokens) does not account for the image.
		chunk3 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "Done!"}}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 15,
				TotalTokenCount:      115,
			},
		})

		usage, apiErr := geminiStreamHandler(c, info, &http.Response{
			Body: io.NopCloser(strings.NewReader(chunk1 + chunk2 + chunk3)),
		}, func(string, *dto.GeminiChatResponse) bool { return true })
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 100, usage.PromptTokens)
		assert.Equal(t, 15+1400, usage.CompletionTokens)
		assert.Equal(t, 1400, usage.CompletionTokenDetails.ImageTokens)
		assert.Equal(t, 100+15+1400, usage.TotalTokens)
		require.NotNil(t, usage.BillingUsage)
		assert.True(t, usage.BillingUsage.Estimated)
		require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
		assert.Equal(t, 15+1400, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
		canonical, ok := usage.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 1400, canonical.CompletionTokenDetails.ImageTokens)
		assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
	})

	t.Run("complete stream whose usageMetadata accounts for inline image is never double-counted", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			finalMeta   dto.GeminiUsageMetadata
			wantCompTok int
		}{
			{
				name: "candidatesTokenCount jump covers image without modality details",
				finalMeta: dto.GeminiUsageMetadata{
					PromptTokenCount:     100,
					CandidatesTokenCount: 1302,
					TotalTokenCount:      1402,
				},
				wantCompTok: 1302,
			},
			{
				name: "explicit IMAGE modality details cover image",
				finalMeta: dto.GeminiUsageMetadata{
					PromptTokenCount:     100,
					CandidatesTokenCount: 1302,
					TotalTokenCount:      1402,
					CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{
						{Modality: "TEXT", TokenCount: 12},
						{Modality: "IMAGE", TokenCount: 1290},
					},
				},
				wantCompTok: 1302,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := &relaycommon.RelayInfo{
					OriginModelName: "gemini-2.5-flash-image",
					ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
				}
				stopReason := "STOP"
				chunk1 := marshalChunk(t, dto.GeminiChatResponse{
					Candidates: []dto.GeminiChatCandidate{{
						Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "Here is your image:"}}},
					}},
					UsageMetadata: dto.GeminiUsageMetadata{
						PromptTokenCount:     100,
						CandidatesTokenCount: 12,
						TotalTokenCount:      112,
					},
				})
				chunk2 := marshalChunk(t, dto.GeminiChatResponse{
					Candidates: []dto.GeminiChatCandidate{{
						Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
							{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
						}},
					}},
				})
				chunk3 := marshalChunk(t, dto.GeminiChatResponse{
					Candidates: []dto.GeminiChatCandidate{{
						FinishReason: &stopReason,
						Content:      dto.GeminiChatContent{Role: "model"},
					}},
					UsageMetadata: tc.finalMeta,
				})

				usage, apiErr := geminiStreamHandler(c, info, &http.Response{
					Body: io.NopCloser(strings.NewReader(chunk1 + chunk2 + chunk3 + "data: [DONE]\n")),
				}, func(string, *dto.GeminiChatResponse) bool { return true })
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 100, usage.PromptTokens)
				assert.Equal(t, tc.wantCompTok, usage.CompletionTokens)
				require.NotNil(t, usage.BillingUsage)
				assert.False(t, usage.BillingUsage.Estimated)
				assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens), "complete stream with upstream image usage must not pollute local_count_tokens")
			})
		}
	})

	t.Run("pre-image text flushed alongside inline image does not prematurely clear unaccountedImageCount", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}

		longPreImageText := strings.Repeat("Detailed design notes before generating the inline illustration. ", 30)
		estPreText := tokenkit.Estimate("gemini-2.5-flash-image", longPreImageText)
		require.Greater(t, estPreText, minGeminiImageTokenDelta, "pre-image text must exceed minGeminiImageTokenDelta to test false clearing")

		// Chunk 1 streams >200 tokens of text without usageMetadata (unaccountedImageCount is still 0).
		chunk1 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: longPreImageText}}},
			}},
		})
		// Chunk 2 emits the inline image while usageMetadata only flushes Chunk 1's text tokens, then stream aborts.
		chunk2 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: estPreText,
				TotalTokenCount:      100 + estPreText,
			},
		})

		usage, apiErr := geminiStreamHandler(c, info, &http.Response{
			Body: io.NopCloser(strings.NewReader(chunk1 + chunk2)),
		}, func(string, *dto.GeminiChatResponse) bool { return true })
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 100, usage.PromptTokens)
		assert.Equal(t, estPreText+1400, usage.CompletionTokens)
		assert.Equal(t, 1400, usage.CompletionTokenDetails.ImageTokens)
		canonical, ok := usage.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 1400, canonical.CompletionTokenDetails.ImageTokens)
		assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
	})

	t.Run("complete stream with uncounted pre-image text and final upstream image usage does not set local_count_tokens", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}
		stopReason := "STOP"
		chunk1 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "Here is the requested diagram:"}}},
			}},
		})
		chunk2 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				FinishReason: &stopReason,
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     80,
				CandidatesTokenCount: 1300,
				TotalTokenCount:      1380,
			},
		})

		usage, apiErr := geminiStreamHandler(c, info, &http.Response{
			Body: io.NopCloser(strings.NewReader(chunk1 + chunk2 + "data: [DONE]\n")),
		}, func(string, *dto.GeminiChatResponse) bool { return true })
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 1300, usage.CompletionTokens)
		assert.False(t, usage.BillingUsage.Estimated)
		assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
	})

	t.Run("proportional IMAGE modality decrement keeps remaining unaccounted images when stream aborts mid-multi-image", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}

		// Chunk 1 emits two inline images without usageMetadata.
		chunk1 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
		})
		// Chunk 2 only accounts for one 258-token IMAGE modality before stream aborts.
		chunk2 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model"},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     60,
				CandidatesTokenCount: 258,
				TotalTokenCount:      318,
				CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{
					{Modality: "IMAGE", TokenCount: 258},
				},
			},
		})

		usage, apiErr := geminiStreamHandler(c, info, &http.Response{
			Body: io.NopCloser(strings.NewReader(chunk1 + chunk2)),
		}, func(string, *dto.GeminiChatResponse) bool { return true })
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 60, usage.PromptTokens)
		assert.Equal(t, 258+1400, usage.CompletionTokens)
		assert.Equal(t, 258+1400, usage.CompletionTokenDetails.ImageTokens)
		canonical, ok := usage.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 258+1400, canonical.CompletionTokenDetails.ImageTokens)
		assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
	})

	t.Run("missing-metadata stream inline image fallback populates IMAGE output modality", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}
		info.SetEstimatePromptTokens(40)

		chunk := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{Text: "hi"},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
		})
		usage, apiErr := geminiStreamHandler(c, info, &http.Response{
			Body: io.NopCloser(strings.NewReader(chunk + "data: [DONE]\n")),
		}, func(string, *dto.GeminiChatResponse) bool { return true })
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 1400, usage.CompletionTokenDetails.ImageTokens)
		canonical, ok := usage.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 1400, canonical.CompletionTokenDetails.ImageTokens)
		assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
	})

	t.Run("non-stream inline image fallback parity when usageMetadata omits image tokens", func(t *testing.T) {
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}

		// 1. thoughtsTokenCount > 0 with zero candidatesTokenCount + 1 inline image -> +1400 IMAGE tokens.
		c1, _ := gin.CreateTestContext(httptest.NewRecorder())
		c1.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		respThoughtsOnly := &dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:   100,
				ThoughtsTokenCount: 85,
				TotalTokenCount:    185,
			},
		}
		u1 := buildUsageFromGeminiResponse(c1, info, respThoughtsOnly)
		assert.Equal(t, 100, u1.PromptTokens)
		assert.Equal(t, 85+1400, u1.CompletionTokens)
		assert.Equal(t, 1400, u1.CompletionTokenDetails.ImageTokens)
		canon1, ok := u1.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 1400, canon1.CompletionTokenDetails.ImageTokens)
		assert.True(t, common.GetContextKeyBool(c1, constant.ContextKeyLocalCountTokens))

		// 2. Small text-only candidatesTokenCount + thoughtsTokenCount + 2 inline images with zero IMAGE modality -> +2800 IMAGE tokens.
		c2, _ := gin.CreateTestContext(httptest.NewRecorder())
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		respTextAndThoughtsOnly := &dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{Text: "Here are two variations:"},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 14,
				ThoughtsTokenCount:   300,
				TotalTokenCount:      414,
			},
		}
		u2 := buildUsageFromGeminiResponseWithImageCount(c2, info, respTextAndThoughtsOnly, 2)
		assert.Equal(t, 314+2800, u2.CompletionTokens)
		assert.Equal(t, 2800, u2.CompletionTokenDetails.ImageTokens)
		canon2, ok := u2.BillingUsage.CanonicalUsage()
		require.True(t, ok)
		assert.Equal(t, 2800, canon2.CompletionTokenDetails.ImageTokens)
		assert.True(t, common.GetContextKeyBool(c2, constant.ContextKeyLocalCountTokens))

		// 3. Full upstream candidatesTokenCount covering the image is untouched and does not set local_count_tokens.
		c3, _ := gin.CreateTestContext(httptest.NewRecorder())
		c3.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		respComplete := &dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 1290,
				ThoughtsTokenCount:   200,
				TotalTokenCount:      1590,
			},
		}
		u3 := buildUsageFromGeminiResponseWithImageCount(c3, info, respComplete, 1)
		assert.Equal(t, 1490, u3.CompletionTokens)
		assert.False(t, u3.BillingUsage.Estimated)
		assert.False(t, common.GetContextKeyBool(c3, constant.ContextKeyLocalCountTokens))

		// 4. Thinking parts (part.Thought == true) + 1 billed inline image must NEVER trigger +1400 double-charge.
		c4, _ := gin.CreateTestContext(httptest.NewRecorder())
		c4.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		longThought := strings.Repeat("Step-by-step internal reasoning before drawing the requested scene. ", 80)
		respThoughtPlusImage := &dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{Text: longThought, Thought: true},
					{Text: "Done."},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 500,
				ThoughtsTokenCount:   900,
				TotalTokenCount:      1500,
			},
		}
		u4 := buildUsageFromGeminiResponse(c4, info, respThoughtPlusImage)
		assert.Equal(t, 1400, u4.CompletionTokens)
		assert.False(t, u4.BillingUsage.Estimated)
		assert.False(t, common.GetContextKeyBool(c4, constant.ContextKeyLocalCountTokens))

		// 5. Long CJK text + 1 billed 1290-token image must NOT double-charge when candidatesTokenCount >= 1000.
		c5, _ := gin.CreateTestContext(httptest.NewRecorder())
		c5.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		longCJK := strings.Repeat("这是一段较长的中文说明文字，用于描述生成的图像细节和构图方案。", 60)
		respLongCJKPlusImage := &dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{Text: longCJK},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 1350,
				TotalTokenCount:      1450,
			},
		}
		u5 := buildUsageFromGeminiResponse(c5, info, respLongCJKPlusImage)
		assert.Equal(t, 1350, u5.CompletionTokens)
		assert.False(t, u5.BillingUsage.Estimated)
		assert.False(t, common.GetContextKeyBool(c5, constant.ContextKeyLocalCountTokens))

		// 6. 2 inline images with only 1 standard 1290-token image billed -> +1400 for the 2nd image.
		c6, _ := gin.CreateTestContext(httptest.NewRecorder())
		c6.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		respTwoImagesOneBilled := &dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 1290,
				TotalTokenCount:      1390,
				CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{
					{Modality: "IMAGE", TokenCount: 1290},
				},
			},
		}
		u6 := buildUsageFromGeminiResponse(c6, info, respTwoImagesOneBilled)
		assert.Equal(t, 1290+1400, u6.CompletionTokens)
		assert.Equal(t, 1290+1400, u6.CompletionTokenDetails.ImageTokens)
		assert.True(t, u6.BillingUsage.Estimated)
	})

	t.Run("stream with thought parts and billed inline image does not double-charge", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gemini-2.5-flash-image",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-2.5-flash-image"},
		}
		stopReason := "STOP"
		longThought := strings.Repeat("Internal thinking text that belongs in thoughtsTokenCount not candidatesTokenCount. ", 80)
		chunk1 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: longThought, Thought: true}}},
			}},
		})
		chunk2 := marshalChunk(t, dto.GeminiChatResponse{
			Candidates: []dto.GeminiChatCandidate{{
				FinishReason: &stopReason,
				Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: validB64}},
				}},
			}},
			UsageMetadata: dto.GeminiUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 500,
				ThoughtsTokenCount:   900,
				TotalTokenCount:      1500,
			},
		})

		usage, apiErr := geminiStreamHandler(c, info, &http.Response{
			Body: io.NopCloser(strings.NewReader(chunk1 + chunk2 + "data: [DONE]\n")),
		}, func(string, *dto.GeminiChatResponse) bool { return true })
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 1400, usage.CompletionTokens)
		assert.False(t, usage.BillingUsage.Estimated)
		assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
	})

	t.Run("patchGeminiUnaccountedImages syncs OpenAIUsage when GeminiUsageMetadata is nil", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		usage := &dto.Usage{
			PromptTokens:     100,
			CompletionTokens: 20,
			TotalTokens:      120,
			BillingUsage: &dto.BillingUsage{
				Source:   dto.BillingUsageSourceOAIChat,
				Semantic: dto.BillingUsageSemanticOpenAI,
				OpenAIUsage: &dto.Usage{
					PromptTokens:        100,
					InputTokens:         100,
					CompletionTokens:    20,
					OutputTokens:        20,
					TotalTokens:         120,
					OutputTokensDetails: &dto.OutputTokenDetails{},
				},
			},
		}
		patchGeminiUnaccountedImages(c, usage, 1)
		assert.Equal(t, 1420, usage.CompletionTokens)
		assert.Equal(t, 1520, usage.TotalTokens)
		require.NotNil(t, usage.BillingUsage)
		require.NotNil(t, usage.BillingUsage.OpenAIUsage)
		assert.True(t, usage.BillingUsage.Estimated)
		assert.Equal(t, 1420, usage.BillingUsage.OpenAIUsage.CompletionTokens)
		assert.Equal(t, 1420, usage.BillingUsage.OpenAIUsage.OutputTokens)
		assert.Equal(t, 1520, usage.BillingUsage.OpenAIUsage.TotalTokens)
		assert.Equal(t, 1400, usage.BillingUsage.OpenAIUsage.CompletionTokenDetails.ImageTokens)
		assert.Equal(t, 1400, usage.BillingUsage.OpenAIUsage.OutputTokensDetails.ImageTokens)
	})
}

func TestGeminiInlineImageRemainderBoundaries(t *testing.T) {
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })
	const model = "gemini-2.5-flash-image"
	image := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("image"))}}
	invalid := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "%%%"}}
	for _, tc := range []struct{ extra, missing int }{{199, 3}, {200, 2}, {999, 2}, {1000, 2}, {1999, 2}, {2000, 1}} {
		for _, stream := range []bool{false, true} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{OriginModelName: model, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: model}}
			resp := dto.GeminiChatResponse{Candidates: []dto.GeminiChatCandidate{{Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{image, invalid, image, image}}}}}
			meta := dto.GeminiUsageMetadata{PromptTokenCount: 10, CandidatesTokenCount: tc.extra, ThoughtsTokenCount: 80, TotalTokenCount: tc.extra + 90}
			var usage dto.Usage
			if stream {
				data, err := common.Marshal(resp)
				require.NoError(t, err)
				tail, err := common.Marshal(dto.GeminiChatResponse{UsageMetadata: meta})
				require.NoError(t, err)
				got, apiErr := geminiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader("data: " + string(data) + "\ndata: " + string(tail) + "\n"))}, func(string, *dto.GeminiChatResponse) bool { return true })
				require.Nil(t, apiErr)
				require.NotNil(t, got)
				usage = *got
			} else {
				resp.UsageMetadata = meta
				usage = buildUsageFromGeminiResponse(c, info, &resp)
			}
			assert.Equal(t, tc.extra+80+1400*tc.missing, usage.CompletionTokens, "remainder %d, stream %t", tc.extra, stream)
			assert.True(t, usage.BillingUsage.Estimated)
		}
	}
}

type geminiStreamCancelOnClose struct {
	io.Reader
	cancel context.CancelFunc
}

func (s geminiStreamCancelOnClose) Close() error {
	s.cancel()
	return nil
}

func TestNativeImageQuotaAtSettlement(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })

	const image = `{"inlineData":{"mimeType":"image/png","data":"aQ=="}}`
	const draft = `{"thought":true,"inlineData":{"mimeType":"image/jpeg","data":"YQ=="}}`
	const empty = `{"inlineData":{"mimeType":"image/png","data":" "}}`
	const pattern = `{"candidates":[{"content":{"parts":[%s]}}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":8,"totalTokenCount":10}}`
	const expr = `tier("render", fixed(0.01)) * image_count`
	frame := fmt.Sprintf(pattern, image)
	mixed := fmt.Sprintf(pattern, strings.Join([]string{image, draft, empty, image, image}, ","))
	const end = "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"
	single := "data: " + frame + "\n\n"
	for _, tc := range []struct {
		name     string
		body     string
		reserved int
		want     int
	}{
		{"metadata does not hide rendered images", mixed, 1, 15000},
		{"only drafts and placeholders", fmt.Sprintf(pattern, draft+","+empty), 2, 10000},
		{"untrusted excess", fmt.Sprintf(pattern, strings.Repeat(image+",", dto.MaxImageN)+image), 2, 10000},
		{"no token metadata", geminiInlineFrame("image/jpeg", "Zg=="), 3, 5000},
		{"complete stream", single + single + end, 3, 10000},
		{"done marker", single + "data: [DONE]\n\n", 2, 5000},
		{"cut short", single, 2, 10000},
		{"cut after additional output", single + single, 1, 10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/test:generateContent", nil)
			info := &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeGemini, IsStream: strings.HasPrefix(tc.body, "data:"),
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"},
				TieredBillingSnapshot: &billingexpr.BillingSnapshot{
					BillingMode: "tiered_expr", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr),
					QuotaPerUnit: 500000, GroupRatio: 1, EstimatedImageCount: new(tc.reserved),
				},
			}
			_, apiErr := new(Adaptor).DoResponse(c, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}, info)
			require.Nil(t, apiErr)
			ok, cost, result := service.TryTieredSettle(info, billingexpr.TokenParams{})
			require.True(t, ok)
			require.NotNil(t, result)
			assert.Equal(t, tc.want, cost)
			assert.Equal(t, tc.reserved, info.RequestedImageCount())
			assert.Contains(t, w.Body.String(), "inlineData")
		})
	}

	for _, tc := range []struct {
		name     string
		first    string
		reserved int
		want     int
	}{
		{"disconnect keeps reservation after buffered DONE", frame, 3, 15000},
		{"disconnect charges additional images already seen", mixed, 1, 15000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1beta/models/test:streamGenerateContent", nil)
			info := &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeGemini, IsStream: true,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"},
				TieredBillingSnapshot: &billingexpr.BillingSnapshot{
					BillingMode: "tiered_expr", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr),
					QuotaPerUnit: 500000, GroupRatio: 1, EstimatedImageCount: new(tc.reserved),
				},
			}
			body := "data: " + tc.first + "\n\n" + single + single + "data: [DONE]\n\n"
			resp := &http.Response{Body: geminiStreamCancelOnClose{strings.NewReader(body), cancel}}
			_, apiErr := geminiStreamHandler(c, info, resp, func(string, *dto.GeminiChatResponse) bool {
				// Stall the first write until the scanner has buffered the rest and closed the upstream.
				<-ctx.Done()
				return false
			})
			require.Nil(t, apiErr)
			ok, cost, _ := service.TryTieredSettle(info, billingexpr.TokenParams{})
			require.True(t, ok)
			assert.Equal(t, tc.want, cost)
		})
	}

	t.Run("flat price stays per request", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/test:generateContent", nil)
		info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeGemini, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"}}
		info.PriceData.UsePrice = true
		_, err := GeminiTextGenerationHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(mixed))})
		require.Nil(t, err)
		assert.NotContains(t, info.PriceData.OtherRatios(), "n")
	})
	t.Run("conversion can discard image candidates", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := newGeminiResponsesRelayInfo(false)
		info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", EstimatedImageCount: new(1)}
		_, err := GeminiResponsesHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(mixed))})
		require.Nil(t, err)
		assert.Nil(t, info.BillingImageCount)
	})
}
