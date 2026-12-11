package providerplugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagedModelsPlugin exchanges its key for a numbered token, signs every
// request with it and reads the vendor's model list page by page.
const pagedModelsPlugin = `
export const meta = {
  apiVersion: 1, key: "mgmt-paged-models", name: "Paged models", version: "1.0.0", author: {name: "Test"},
  relay: [
    {incoming_path: "/v1/chat/completions", upstream_path: "/chat"},
    {incoming_path: "/v1/models", upstream_path: "/models", converter: "plugin"},
  ],
};
let exchanges = 0;
export function exchangeKey(ctx) {
  exchanges++;
  return {token: {value: ctx.apiKey + "-" + exchanges}, expiresAt: Math.floor(Date.now() / 1000) + 3600};
}
export function signRequest(ctx) { return {headers: {"X-Token": ctx.token.value}}; }
export function convertResponse(ctx, res) {
  const page = JSON.parse(res.body);
  const ids = (ctx.state || []).concat(page.items);
  if (page.next) return {next: {path: "/models?page=" + page.next}, state: ids};
  return {body: {object: "list", data: ids.map((id) => ({id: id, object: "model"}))}};
}
`

// A model list fetch follows the plugin's pages, and a 401 exchanges the key
// again once and sends the rejected page again.
func TestFetchModelListPagesAndExchangesAgainOn401(t *testing.T) {
	plugin, err := jsplugin.NewRegistry().Register(pagedModelsPlugin, jsplugin.Options{})
	require.NoError(t, err)
	var mutex sync.Mutex
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("X-Token"))
		mutex.Unlock()
		if r.Header.Get("X-Token") == "sk-paged-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`{"items":["model-b"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":["model-a"],"next":"2"}`))
	}))
	t.Cleanup(upstream.Close)
	info := &relaycommon.RelayInfo{
		RelayFormat:    types.RelayFormatOpenAI,
		RelayMode:      relayconstant.RelayModeUnknown,
		RequestURLPath: dto.AdvancedCustomModelListPath,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          constant.ChannelTypeTaskPlugin,
			ChannelId:            910_001,
			ChannelBaseUrl:       upstream.URL,
			ApiKey:               "sk-paged",
			ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil)},
		},
	}

	body, err := FetchModelList(context.Background(), plugin, info, ManagementClient{
		Override: func(http.Header, string) error { return nil },
		Send:     http.DefaultClient.Do,
	})

	require.NoError(t, err)
	assert.JSONEq(t, `{"object":"list","data":[{"id":"model-a","object":"model"},{"id":"model-b","object":"model"}]}`, string(body))
	assert.Equal(t, []string{
		"GET /models sk-paged-1",
		"GET /models sk-paged-2",
		"GET /models?page=2 sk-paged-2",
	}, seen)
}

// A plugin that keeps chaining fails the fetch after MaxFollowUps requests.
func TestFetchModelListStopsAtTheFollowUpLimit(t *testing.T) {
	plugin, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "mgmt-endless-models", name: "Endless", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/models", upstream_path: "/models", converter: "plugin"}],
};
export function convertResponse() { return {next: {path: "/models"}}; }
`, jsplugin.Options{})
	require.NoError(t, err)
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(upstream.Close)
	info := &relaycommon.RelayInfo{
		RelayFormat:    types.RelayFormatOpenAI,
		RequestURLPath: dto.AdvancedCustomModelListPath,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          constant.ChannelTypeTaskPlugin,
			ChannelId:            910_002,
			ChannelBaseUrl:       upstream.URL,
			ApiKey:               "sk-endless",
			ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil)},
		},
	}

	_, err = FetchModelList(context.Background(), plugin, info, ManagementClient{
		Override: func(http.Header, string) error { return nil },
		Send:     http.DefaultClient.Do,
	})

	require.ErrorContains(t, err, "chained more than 32 model list requests")
	assert.Equal(t, int32(MaxFollowUps+1), requests.Load())
}

// A balance request's url must be on the channel base URL host or a host of
// meta.allowedHosts, as the credential goes with it.
func TestQueryBalanceURLNeedsAnAllowedHost(t *testing.T) {
	var vendorRequests atomic.Int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vendorRequests.Add(1)
		_, _ = w.Write([]byte(`{"usd":7}`))
	}))
	t.Cleanup(vendor.Close)
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(base.Close)
	query := func(t *testing.T, key, allowedHosts string) (jsplugin.BalanceResult, error) {
		plugin, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: %q, name: "Balance", version: "1.0.0", author: {name: "Test"}, allowedHosts: %s,
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}],
};
export function buildBalanceRequest() { return {url: %q}; }
export function parseBalance(ctx, res) { return {amount: JSON.parse(res.body).usd, currency: "USD"}; }
`, key, allowedHosts, vendor.URL+"/balance"), jsplugin.Options{})
		require.NoError(t, err)
		info := &relaycommon.RelayInfo{
			RelayFormat: types.RelayFormatOpenAI,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelId:            910_003,
				ChannelBaseUrl:       base.URL,
				ApiKey:               "sk-balance",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil)},
			},
		}
		return QueryBalance(context.Background(), plugin, info, ManagementClient{
			Override: func(http.Header, string) error { return nil },
			Send:     http.DefaultClient.Do,
		})
	}

	t.Run("another host", func(t *testing.T) {
		_, err := query(t, "mgmt-balance-elsewhere", "[]")

		require.ErrorContains(t, err, "is not allowed")
		assert.Zero(t, vendorRequests.Load())
	})

	t.Run("an allowed host", func(t *testing.T) {
		balance, err := query(t, "mgmt-balance-allowed", fmt.Sprintf("[%q]", strings.TrimPrefix(vendor.URL, "http://")))

		require.NoError(t, err)
		require.NotNil(t, balance.Amount)
		assert.Equal(t, 7.0, *balance.Amount)
		assert.Equal(t, int32(1), vendorRequests.Load())
	})
}

func TestProviderPluginPreservesRawJSONAndSupportsMultipartSpeechAndTTSChars(t *testing.T) {
	gin.SetMode(gin.TestMode)
	plugin, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "relay-raw-tts", name: "Relay Raw TTS", version: "1.0.0", author: {name: "Test"},
  relay: [
    {incoming_path: "/v1/images/generations", upstream_path: "/images", converter: "plugin"},
    {incoming_path: "/v1/audio/speech", upstream_path: "/speech", converter: "plugin"},
  ],
};
export function convertRequest(ctx, req) {
  if (req.form) {
    return {
      body: {
        kind: "form",
        model: req.model,
        fields: req.form.fields,
        files: req.form.files.map((f) => ({field: f.field, filename: f.filename})),
      },
      contentType: "application/json",
    };
  }
  return {body: req.body, contentType: "application/json"};
}
export function convertResponse(ctx, res) {
  if (ctx.path === "/v1/audio/speech") {
    return {
      bodyBase64: res.bodyBase64 || res.body,
      contentType: "audio/pcm",
      headers: {"X-New-API-TTS-Billable-Chars": "128"},
    };
  }
  return {body: JSON.parse(res.body)};
}
export function convertStreamEvent() { return {}; }
`, jsplugin.Options{})
	require.NoError(t, err)

	t.Run("ConvertImageRequest preserves extra JSON fields and rewrites model", func(t *testing.T) {
		rawReq := `{"model":"client-img","prompt":"a cat","n":2,"seed":42,"guidance_scale":7.5,"aspect_ratio":"16:9"}`
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(rawReq))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: plugin})

		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIImage,
			RelayMode:       relayconstant.RelayModeImagesGenerations,
			OriginModelName: "client-img",
			RequestURLPath:  "/v1/images/generations",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				UpstreamModelName:    "upstream-img",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil)},
			},
		}
		adaptor := &Adaptor{}
		adaptor.Init(info)

		converted, convErr := adaptor.ConvertImageRequest(c, info, dto.ImageRequest{Model: "upstream-img", Prompt: "a cat"})
		require.NoError(t, convErr)
		encoded, marshalErr := common.Marshal(converted)
		require.NoError(t, marshalErr)
		var out map[string]any
		require.NoError(t, common.Unmarshal(encoded, &out))
		assert.Equal(t, "upstream-img", out["model"])
		assert.Equal(t, float64(42), out["seed"])
		assert.Equal(t, 7.5, out["guidance_scale"])
		assert.Equal(t, "16:9", out["aspect_ratio"])
	})

	t.Run("ConvertAudioRequest preserves JSON extra fields and rewrites model", func(t *testing.T) {
		rawReq := `{"model":"client-tts","input":"hello","lang":"zh","voice_id":"v1","emo_alpha":0.6}`
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(rawReq))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: plugin})

		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIAudio,
			RelayMode:       relayconstant.RelayModeAudioSpeech,
			OriginModelName: "client-tts",
			RequestURLPath:  "/v1/audio/speech",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				UpstreamModelName:    "indextts-2.5",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil)},
			},
		}
		adaptor := &Adaptor{}
		adaptor.Init(info)

		reader, convErr := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{Model: "indextts-2.5", Input: "hello"})
		require.NoError(t, convErr)
		body, readErr := io.ReadAll(reader)
		require.NoError(t, readErr)
		var out map[string]any
		require.NoError(t, common.Unmarshal(body, &out))
		assert.Equal(t, "indextts-2.5", out["model"])
		assert.Equal(t, "zh", out["lang"])
		assert.Equal(t, "v1", out["voice_id"])
		assert.Equal(t, 0.6, out["emo_alpha"])
	})

	t.Run("multipart /v1/audio/speech validates text input and reaches plugin form hook + TTS header billing", func(t *testing.T) {
		var capturedBody []byte
		pcmBytes := make([]byte, 48000)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedBody, _ = io.ReadAll(r.Body)
			// Upstream spoofing this header must be stripped before plugin headers apply.
			w.Header().Set("X-New-API-TTS-Billable-Chars", "999999")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString(pcmBytes)))
		}))
		t.Cleanup(upstream.Close)

		var formBuf bytes.Buffer
		mw := multipart.NewWriter(&formBuf)
		require.NoError(t, mw.WriteField("model", "client-clone"))
		require.NoError(t, mw.WriteField("text", "你好世界"))
		require.NoError(t, mw.WriteField("voice", "clone-voice"))
		require.NoError(t, mw.WriteField("response_format", "pcm"))
		require.NoError(t, mw.WriteField("speed", "1.25"))
		part, err := mw.CreateFormFile("ref_audio", "ref.wav")
		require.NoError(t, err)
		_, err = part.Write([]byte("RIFFwav"))
		require.NoError(t, err)
		require.NoError(t, mw.Close())

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewReader(formBuf.Bytes()))
		c.Request.Header.Set("Content-Type", mw.FormDataContentType())
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: plugin})

		audioReq, validErr := helper.GetAndValidAudioRequest(c, relayconstant.RelayModeAudioSpeech)
		require.NoError(t, validErr)
		assert.Equal(t, "client-clone", audioReq.Model)
		assert.Equal(t, "你好世界", audioReq.Input)
		assert.Equal(t, "clone-voice", audioReq.Voice)
		assert.Equal(t, "pcm", audioReq.ResponseFormat)
		require.NotNil(t, audioReq.Speed)
		assert.InDelta(t, 1.25, *audioReq.Speed, 1e-9)

		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIAudio,
			RelayMode:       relayconstant.RelayModeAudioSpeech,
			OriginModelName: "client-clone",
			RequestURLPath:  "/v1/audio/speech",
			Request:         audioReq,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       upstream.URL,
				UpstreamModelName:    "indextts-2.5",
				ApiKey:               "sk-tts",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil)},
			},
		}
		info.SetEstimatePromptTokens(4)

		adaptor := &Adaptor{}
		adaptor.Init(info)
		reader, convErr := adaptor.ConvertAudioRequest(c, info, *audioReq)
		require.NoError(t, convErr)
		assert.Equal(t, http.NoBody, reader)

		respAny, doErr := adaptor.DoRequest(c, info, reader)
		require.NoError(t, doErr)
		httpResp, ok := respAny.(*http.Response)
		require.True(t, ok)
		assert.Equal(t, "128", httpResp.Header.Get("X-New-API-TTS-Billable-Chars"))

		var sent map[string]any
		require.NoError(t, common.Unmarshal(capturedBody, &sent))
		assert.Equal(t, "form", sent["kind"])
		assert.Equal(t, "indextts-2.5", sent["model"])
		rawFiles, err := common.Marshal(sent["files"])
		require.NoError(t, err)
		assert.Contains(t, string(rawFiles), "ref_audio")

		usage, apiErr := openai.OpenaiTTSHandler(c, httpResp, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 128, usage.PromptTokens)
		assert.Empty(t, rec.Header().Get("X-New-API-TTS-Billable-Chars"), "internal billing header must not leak to client")
	})

	t.Run("OpenaiTTSHandler strips invalid or non-plugin X-New-API-TTS-Billable-Chars headers", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			channelType int
			headerVal   string
			wantPrompt  int
		}{
			{name: "zero ignored", channelType: constant.ChannelTypeTaskPlugin, headerVal: "0", wantPrompt: 15},
			{name: "negative ignored", channelType: constant.ChannelTypeTaskPlugin, headerVal: "-7", wantPrompt: 15},
			{name: "oversized ignored", channelType: constant.ChannelTypeTaskPlugin, headerVal: "10000001", wantPrompt: 15},
			{name: "non-numeric ignored", channelType: constant.ChannelTypeTaskPlugin, headerVal: "abc", wantPrompt: 15},
			{name: "non-plugin openai upstream cannot spoof", channelType: constant.ChannelTypeOpenAI, headerVal: "1", wantPrompt: 15},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
				info := &relaycommon.RelayInfo{
					RelayMode: relayconstant.RelayModeAudioSpeech,
					Request:   &dto.AudioRequest{ResponseFormat: "pcm"},
					ChannelMeta: &relaycommon.ChannelMeta{
						ChannelType: tc.channelType,
					},
				}
				info.SetEstimatePromptTokens(15)
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type":                 {"audio/pcm"},
						"X-New-API-TTS-Billable-Chars": {tc.headerVal},
					},
					Body: io.NopCloser(bytes.NewReader(make([]byte, 48000))),
				}
				usage, apiErr := openai.OpenaiTTSHandler(c, resp, info)
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, tc.wantPrompt, usage.PromptTokens)
				assert.Empty(t, rec.Header().Get("X-New-API-TTS-Billable-Chars"))
			})
		}
	})
}
