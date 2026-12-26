package vertex

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/ext/maas"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetRequestURLWithAPIKey(t *testing.T) {
	tests := []struct {
		name      string
		projectID string
		region    string
		stream    bool
		want      string
	}{
		{
			name:      "project ID keeps the global region",
			projectID: "my-project",
			region:    `{"default":"global"}`,
			want:      "https://aiplatform.googleapis.com/v1/projects/my-project/locations/global/publishers/google/models/gemini-4-argon:generateContent?key=test-key",
		},
		{
			name:      "project ID keeps a regional endpoint when streaming",
			projectID: "my-project",
			region:    `{"default":"us-central1"}`,
			stream:    true,
			want:      "https://us-central1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-central1/publishers/google/models/gemini-4-argon:streamGenerateContent?alt=sse&key=test-key",
		},
		{
			name:   "no project ID keeps the express-mode URL",
			region: `{"default":"global"}`,
			want:   "https://aiplatform.googleapis.com/v1/publishers/google/models/gemini-4-argon:generateContent?key=test-key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				IsStream:        tt.stream,
				OriginModelName: "gemini-4-argon",
				ChannelMeta: &relaycommon.ChannelMeta{
					ApiVersion:        tt.region,
					ApiKey:            "test-key",
					UpstreamModelName: "gemini-4-argon",
					ChannelOtherSettings: dto.ChannelOtherSettings{
						VertexKeyType:   dto.VertexKeyTypeAPIKey,
						VertexProjectID: tt.projectID,
					},
				},
			}
			adaptor := &Adaptor{}
			adaptor.Init(info)

			got, err := adaptor.GetRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestVertexImagenOpenAIConversionBoundsImageN(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newReq := func(n *int, extra string) *dto.GeneralOpenAIRequest {
		req := &dto.GeneralOpenAIRequest{
			Model:    "imagen-3.0-generate-002",
			Messages: []dto.Message{{Role: "user", Content: "draw a lighthouse"}},
			N:        n,
		}
		if extra != "" {
			req.ExtraBody = json.RawMessage(extra)
		}
		return req
	}

	intPtr := func(v int) *int { return &v }
	for _, tc := range []struct {
		name    string
		n       *int
		extra   string
		maas    bool
		wantErr bool
	}{
		{name: "valid top-level n=4", n: intPtr(4)},
		{name: "reject top-level n=0", n: intPtr(0), wantErr: true},
		{name: "reject top-level n > MaxImageN", n: intPtr(dto.MaxImageN + 1), wantErr: true},
		{name: "reject extra_body.n > MaxImageN", extra: `{"n":129}`, wantErr: true},
		{name: "reject fractional extra_body.n", extra: `{"n":2.5}`, wantErr: true},
		{name: "reject extra_body.n smuggling on MaaS request", n: intPtr(1), extra: `{"n":4}`, maas: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			if tc.maas {
				c.Set("maas_admitted_operation", &maas.AdmittedLanguageOperation{Operation: maas.Operation{ID: 1}})
			}
			info := &relaycommon.RelayInfo{
				OriginModelName: "imagen-3.0-generate-002",
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "imagen-3.0-generate-002"},
			}
			adaptor := &Adaptor{RequestMode: RequestModeGemini}
			_, err := adaptor.ConvertOpenAIRequest(c, info, newReq(tc.n, tc.extra))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestVertexInitSelectsClaudeModeIgnoringASCIICase(t *testing.T) {
	adaptor := &Adaptor{}
	adaptor.Init(&relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "Claude-Sonnet-4"},
	})
	assert.Equal(t, RequestModeClaude, adaptor.RequestMode)
}

func TestVertexClaudeModelMapIgnoresASCIICase(t *testing.T) {
	mapped, ok := lookupClaudeModelMap("Claude-3-5-Sonnet-20241022")
	require.True(t, ok)
	assert.Equal(t, "claude-3-5-sonnet-v2@20241022", mapped)
}
