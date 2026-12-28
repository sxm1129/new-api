package volcengine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/QuantumNous/new-api/common"
	channelconstant "github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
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

type trackingReadCloser struct {
	io.Reader
	closed bool
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

type failAfterFirstWriteRecorder struct {
	gin.ResponseWriter
	writes int
}

func (w *failAfterFirstWriteRecorder) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(p)
}

func TestConvertAudioRequestMappedModelAndCustomHTTPSBase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeAudioSpeech,
		OriginModelName: "public-tts",
		Request:         &dto.AudioRequest{Model: "mapped-tts", Input: "hello world"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ApiKey:         "app123|tok456",
			ChannelBaseUrl: "https://custom-tts.example.com/",
		},
	}
	reader, err := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{
		Model:          "mapped-tts",
		Input:          "hello world",
		Voice:          "alloy",
		ResponseFormat: "mp3",
	})
	require.NoError(t, err)
	raw, err := io.ReadAll(reader)
	require.NoError(t, err)
	var out VolcengineTTSRequest
	require.NoError(t, common.Unmarshal(raw, &out))
	assert.Equal(t, "mapped-tts", out.Request.Model)
	assert.False(t, info.IsStream, "custom HTTPS base_url must not enable WebSocket streaming")

	reqURL, err := adaptor.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://custom-tts.example.com/v1/audio/speech", reqURL)

	// DoResponse routes HTTP base_url to handleTTSResponse (closing resp.Body) even if IsStream was set,
	// and falls back to CountRequestToken when EstimatePromptTokens is 0 (COUNT_TOKEN=false).
	info.IsStream = true
	body := &trackingReadCloser{Reader: strings.NewReader(`{"code":3000,"message":"ok","data":"` + base64.StdEncoding.EncodeToString([]byte("mp3bytes")) + `"}`)}
	usageAny, apiErr := adaptor.DoResponse(c, &http.Response{StatusCode: http.StatusOK, Body: body}, info)
	require.Nil(t, apiErr)
	assert.True(t, body.closed, "resp.Body must be closed")
	usage, ok := usageAny.(*dto.Usage)
	require.True(t, ok)
	assert.Greater(t, usage.PromptTokens, 0, "COUNT_TOKEN=false must still count AudioRequest.Input")
	assert.Equal(t, usage.PromptTokens, usage.TotalTokens)

	// Custom wss:// base_url keeps WebSocket streaming enabled.
	wsInfo := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeAudioSpeech,
		OriginModelName: "public-tts",
		ChannelMeta: &relaycommon.ChannelMeta{
			ApiKey:         "app123|tok456",
			ChannelBaseUrl: "wss://custom-ws.example.com/tts",
		},
	}
	_, err = adaptor.ConvertAudioRequest(c, wsInfo, dto.AudioRequest{Model: "mapped-tts", Input: "hello"})
	require.NoError(t, err)
	assert.True(t, wsInfo.IsStream)
	wsURL, err := adaptor.GetRequestURL(wsInfo)
	require.NoError(t, err)
	assert.Equal(t, "wss://custom-ws.example.com/tts", wsURL)

	// Whitespace-only base_url falls back to the default WebSocket endpoint.
	blankInfo := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeAudioSpeech,
		OriginModelName: "public-tts",
		ChannelMeta: &relaycommon.ChannelMeta{
			ApiKey:         "app123|tok456",
			ChannelBaseUrl: "   ",
		},
	}
	_, err = adaptor.ConvertAudioRequest(c, blankInfo, dto.AudioRequest{Model: "mapped-tts", Input: "hello"})
	require.NoError(t, err)
	assert.True(t, blankInfo.IsStream)
	blankURL, err := adaptor.GetRequestURL(blankInfo)
	require.NoError(t, err)
	assert.Equal(t, "wss://openspeech.bytedance.com/api/v1/tts/ws_binary", blankURL)
}

func TestHandleTTSWebSocketMidStreamDisconnectAndCountTokenFalseFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, err = conn.ReadMessage()
		if err != nil {
			return
		}
		for i, chunk := range [][]byte{[]byte("audio-1"), []byte("audio-2")} {
			msg, err := NewMessage(MsgTypeAudioOnlyServer, MsgTypeFlagPositiveSeq)
			if err != nil {
				return
			}
			msg.Sequence = int32(i + 1)
			msg.Payload = chunk
			frame, err := msg.Marshal()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				return
			}
		}
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	}))
	defer srv.Close()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
	c.Writer = &failAfterFirstWriteRecorder{ResponseWriter: c.Writer}

	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeAudioSpeech,
		OriginModelName: "volc-tts-v1",
		Request:         &dto.AudioRequest{Model: "volc-tts-v1", Input: "hello world"},
		ChannelMeta:     &relaycommon.ChannelMeta{ApiKey: "app123|tok456"},
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	usageAny, apiErr := handleTTSWebSocketResponse(c, wsURL, VolcengineTTSRequest{}, info, "mp3")
	require.Nil(t, apiErr, "mid-stream client disconnect after sending audio must not return error or refund")
	assert.Equal(t, "audio-1", rec.Body.String())
	usage, ok := usageAny.(*dto.Usage)
	require.True(t, ok)
	assert.Greater(t, usage.PromptTokens, 0, "COUNT_TOKEN=false must still count AudioRequest.Input")
	assert.Equal(t, usage.PromptTokens, usage.TotalTokens)
}
