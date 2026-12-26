package newapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewAPIGetRequestURL(t *testing.T) {
	adaptor := &Adaptor{}
	tests := []struct {
		name string
		info *relaycommon.RelayInfo
		want string
	}{
		{
			name: "strips key query and maps gemini model segment",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatGemini,
				OriginModelName: "gemini-alias",
				RequestURLPath:  "/v1beta/models/gemini-alias:generateContent?key=sk-user-secret&foo=bar",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "gemini-2.5-flash",
				},
			},
			want: "https://upstream.example/v1beta/models/gemini-2.5-flash:generateContent?foo=bar",
		},
		{
			name: "handles percent-encoded slash in gemini model path and appends alt=sse",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatGemini,
				IsStream:        true,
				OriginModelName: "google/gemini-2.5-pro",
				RequestURLPath:  "/v1beta/models/google%2Fgemini-2.5-pro:streamGenerateContent?key=sk-user-secret",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "gemini-2.5-pro",
				},
			},
			want: "https://upstream.example/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name: "replaces engines path model segment",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatOpenAI,
				OriginModelName: "old-embed",
				RequestURLPath:  "/v1/engines/old-embed/embeddings?key=sk-user-secret",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "text-embedding-3-small",
				},
			},
			want: "https://upstream.example/v1/engines/text-embedding-3-small/embeddings",
		},
		{
			name: "appends beta=true for claude channel setting",
			info: &relaycommon.RelayInfo{
				RelayFormat:    types.RelayFormatClaude,
				RequestURLPath: "/v1/messages",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:    constant.ChannelTypeNewAPI,
					ChannelBaseUrl: "https://upstream.example",
					ChannelOtherSettings: dto.ChannelOtherSettings{
						ClaudeBetaQuery: true,
					},
				},
			},
			want: "https://upstream.example/v1/messages?beta=true",
		},
		{
			name: "rewrites realtime model query param and strips malformed key param",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatOpenAIRealtime,
				RelayMode:       relayconstant.RelayModeRealtime,
				OriginModelName: "rt-alias",
				RequestURLPath:  "/v1/realtime?model=rt-alias&key=sk-secret%ZZ",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "gpt-realtime-2026",
				},
			},
			want: "https://upstream.example/v1/realtime?model=gpt-realtime-2026",
		},
		{
			name: "strips invalid percent-encoded key param segment-by-segment",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatGemini,
				OriginModelName: "gemini-alias",
				RequestURLPath:  "/v1beta/models/gemini-alias:generateContent?key=sk-secret%ZZ&foo=bar",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "gemini-2.5-flash",
				},
			},
			want: "https://upstream.example/v1beta/models/gemini-2.5-flash:generateContent?foo=bar",
		},
		{
			name: "strips api_key param on valid URL",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatOpenAI,
				OriginModelName: "gpt-4o",
				RequestURLPath:  "/v1/chat/completions?api_key=sk-user-secret&foo=bar",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "gpt-4o",
				},
			},
			want: "https://upstream.example/v1/chat/completions?foo=bar",
		},
		{
			name: "strips key and api_key even when url.Parse fails",
			info: &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatGemini,
				OriginModelName: "gemini-alias",
				RequestURLPath:  "/v1beta/models/foo%ZZ:generateContent?key=sk-secret&api_key=sk-secret-2&foo=bar#frag",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:       constant.ChannelTypeNewAPI,
					ChannelBaseUrl:    "https://upstream.example",
					UpstreamModelName: "gemini-2.5-flash",
				},
			},
			want: "https://upstream.example/v1beta/models/foo%ZZ:generateContent?foo=bar#frag",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := adaptor.GetRequestURL(tt.info)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewAPISetupRequestHeaderClaude(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	t.Run("nil context does not panic", func(t *testing.T) {
		header := http.Header{}
		info := &relaycommon.RelayInfo{
			RelayFormat: types.RelayFormatClaude,
			ChannelMeta: &relaycommon.ChannelMeta{
				ApiKey: "sk-upstream",
			},
		}
		require.NoError(t, adaptor.SetupRequestHeader(nil, &header, info))
		assert.Equal(t, "Bearer sk-upstream", header.Get("Authorization"))
		assert.Equal(t, "sk-upstream", header.Get("x-api-key"))
		assert.Equal(t, "2023-06-01", header.Get("anthropic-version"))
	})

	t.Run("forwards anthropic-beta and protects anthropic-version from WriteHeaders concatenation", func(t *testing.T) {
		settings := model_setting.GetClaudeSettings()
		origHeaders := settings.HeadersSettings
		settings.HeadersSettings = map[string]map[string][]string{
			"claude-sonnet-4-6": {
				"anthropic-version": {"2024-01-01"},
				"anthropic-beta":    {"context-1m-2025-08-07"},
			},
		}
		t.Cleanup(func() { settings.HeadersSettings = origHeaders })

		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		ctx.Request.Header.Set("anthropic-version", "2023-06-01")
		ctx.Request.Header.Add("anthropic-beta", "prompt-caching-2024-07-31")

		header := http.Header{}
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatClaude,
			OriginModelName: "claude-sonnet-4-6",
			ChannelMeta: &relaycommon.ChannelMeta{
				ApiKey: "sk-upstream",
			},
		}
		require.NoError(t, adaptor.SetupRequestHeader(ctx, &header, info))
		assert.Equal(t, "2023-06-01", header.Get("anthropic-version"))
		assert.Contains(t, header.Get("anthropic-beta"), "prompt-caching-2024-07-31")
		assert.Contains(t, header.Get("anthropic-beta"), "context-1m-2025-08-07")
	})

	t.Run("avoids credential conflict when header override sets Authorization or x-api-key", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

		header := http.Header{}
		info := &relaycommon.RelayInfo{
			RelayFormat: types.RelayFormatClaude,
			ChannelMeta: &relaycommon.ChannelMeta{
				ApiKey:          "sk-channel",
				HeadersOverride: map[string]any{"x-api-key": "sk-override"},
			},
		}
		require.NoError(t, adaptor.SetupRequestHeader(ctx, &header, info))
		assert.Empty(t, header.Get("Authorization"))
		assert.Empty(t, header.Get("x-api-key"))
	})
}

func TestNewAPIConvertSyncsReasoningEffort(t *testing.T) {
	adaptor := &Adaptor{}

	chatInfo := &relaycommon.RelayInfo{}
	chatReq := &dto.GeneralOpenAIRequest{Model: "gpt-5", ReasoningEffort: "high"}
	_, err := adaptor.ConvertOpenAIRequest(nil, chatInfo, chatReq)
	require.NoError(t, err)
	assert.Equal(t, "high", chatInfo.ReasoningEffort)

	nestedInfo := &relaycommon.RelayInfo{}
	nestedReq := &dto.GeneralOpenAIRequest{Model: "gpt-5", Reasoning: json.RawMessage(`{"effort":"medium"}`)}
	_, err = adaptor.ConvertOpenAIRequest(nil, nestedInfo, nestedReq)
	require.NoError(t, err)
	assert.Equal(t, "medium", nestedInfo.ReasoningEffort)

	respInfo := &relaycommon.RelayInfo{}
	respReq := dto.OpenAIResponsesRequest{Model: "gpt-5", Reasoning: &dto.Reasoning{Effort: "xhigh"}}
	_, err = adaptor.ConvertOpenAIResponsesRequest(nil, respInfo, respReq)
	require.NoError(t, err)
	assert.Equal(t, "xhigh", respInfo.ReasoningEffort)
}
