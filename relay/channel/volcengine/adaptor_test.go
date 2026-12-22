package volcengine

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	channelconstant "github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertAudioRequestProtectsAppAndRequestFieldsFromMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	newInfo := func() *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeAudioSpeech,
			OriginModelName: "volc-tts-v1",
			ChannelMeta: &relaycommon.ChannelMeta{
				ApiKey: "app123|tok456",
			},
		}
	}

	t.Run("allows benign audio and extra_param metadata while keeping protected fields", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := newInfo()
		reader, err := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{
			Model:          "volc-tts-v1",
			Input:          "hello world",
			Voice:          "alloy",
			ResponseFormat: "mp3",
			Metadata:       json.RawMessage(`{"audio":{"emotion":"happy","enable_emotion":true},"request":{"text_type":"ssml"}}`),
		})
		require.NoError(t, err)
		raw, err := io.ReadAll(reader)
		require.NoError(t, err)

		var out VolcengineTTSRequest
		require.NoError(t, common.Unmarshal(raw, &out))
		assert.Equal(t, "app123", out.App.AppID)
		assert.Equal(t, "tok456", out.App.Token)
		assert.Equal(t, "volcano_tts", out.App.Cluster)
		assert.Equal(t, "hello world", out.Request.Text)
		assert.Equal(t, "volc-tts-v1", out.Request.Model)
		assert.Equal(t, "submit", out.Request.Operation)
		assert.Equal(t, "ssml", out.Request.TextType)
		assert.Equal(t, "happy", out.Audio.Emotion)
		require.NotNil(t, out.Audio.EnableEmotion)
		assert.True(t, *out.Audio.EnableEmotion)
		assert.True(t, info.IsStream)

		zeroReader, zeroErr := adaptor.ConvertAudioRequest(c, newInfo(), dto.AudioRequest{
			Model:          "volc-tts-v1",
			Input:          "hello world",
			Voice:          "alloy",
			ResponseFormat: "mp3",
			Metadata:       json.RawMessage(`{"audio":{"enable_emotion":false,"bitrate":0}}`),
		})
		require.NoError(t, zeroErr)
		zeroRaw, zeroErr := io.ReadAll(zeroReader)
		require.NoError(t, zeroErr)
		assert.Contains(t, string(zeroRaw), `"enable_emotion":false`)
		assert.Contains(t, string(zeroRaw), `"bitrate":0`)
	})

	for _, tc := range []struct {
		name     string
		metadata string
	}{
		{name: "request.text overwrite", metadata: `{"request":{"text":"spoofed 500k payload"}}`},
		{name: "request.TEXT case-folded overwrite", metadata: `{"Request":{"TEXT":"spoofed"}}`},
		{name: "request.model overwrite", metadata: `{"request":{"model":"expensive-tts"}}`},
		{name: "request.operation overwrite", metadata: `{"request":{"operation":"query"}}`},
		{name: "app credential overwrite", metadata: `{"app":{"appid":"evil","token":"evil","cluster":"other"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			_, err := adaptor.ConvertAudioRequest(c, newInfo(), dto.AudioRequest{
				Model:    "volc-tts-v1",
				Input:    "a",
				Metadata: json.RawMessage(tc.metadata),
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "protected")
		})
	}
}

func TestConvertClaudeRequestPreservesStreamOptionsForNonSpecialBase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}
	maxTokens := uint(1024)
	streamTrue := true

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatClaude,
		IsStream:        true,
		OriginModelName: "doubao-seed-1-6",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          channelconstant.ChannelTypeVolcEngine,
			ChannelBaseUrl:       "https://ark.cn-beijing.volces.com",
			UpstreamModelName:    "doubao-seed-1-6",
			SupportStreamOptions: true,
		},
	}
	req := &dto.ClaudeRequest{
		Model:     "doubao-seed-1-6",
		MaxTokens: &maxTokens,
		Stream:    &streamTrue,
		Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hello"}},
	}

	converted, err := adaptor.ConvertClaudeRequest(c, info, req)
	require.NoError(t, err)
	oaiReq, ok := converted.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	require.NotNil(t, oaiReq.StreamOptions, "Volcengine non-special base streaming /v1/messages must keep StreamOptions")
	require.NotNil(t, oaiReq.StreamOptions.IncludeUsage)
	assert.True(t, *oaiReq.StreamOptions.IncludeUsage)
}
