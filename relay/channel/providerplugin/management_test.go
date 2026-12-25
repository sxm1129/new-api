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
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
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
  return {token: {value: ctx.apiKey + "-" + exchanges}};
}
export function signRequest(ctx) { return {headers: {"X-Token": ctx.token.value}}; }
export function convertResponse(ctx, res) {
  const page = JSON.parse(res.body);
  const ids = (ctx.state || []).concat(page.items);
  if (page.next) return {next: {path: "/models?page=" + page.next}, state: ids};
  return {body: {object: "list", data: ids.map((id) => ({id: id, object: "model"}))}};
}
`

func TestReadResourceRenewsOnceAndPreservesEscapedPath(t *testing.T) {
	// A token without an expiry stays cached until a rejection invalidates it.
	plugin, err := jsplugin.NewRegistry().Register(pagedModelsPlugin, jsplugin.Options{})
	require.NoError(t, err)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: constant.ChannelTypeTaskPlugin, ChannelId: 910_004,
		ChannelBaseUrl: "https://example.invalid/base%2Ftenant/", ApiKey: "test-read",
	}}
	var seen []string
	client := ManagementClient{
		Override: func(http.Header, string) error { return nil },
		Send: func(r *http.Request) (*http.Response, error) {
			assert.Equal(t, "/base%2Ftenant/voices/a%2Fb?lang=en", r.URL.RequestURI())
			assert.Equal(t, http.MethodGet, r.Method)
			seen = append(seen, r.Header.Get("X-Token"))
			rec := httptest.NewRecorder()
			switch len(seen) {
			case 2, 3:
				_, _ = rec.WriteString(`{"items":[]}`)
			default:
				rec.WriteHeader(http.StatusUnauthorized)
			}
			return rec.Result(), nil
		},
	}
	const path = "/voices/a%2Fb?lang=en"
	for range 2 {
		status, body, err := ReadResource(t.Context(), plugin, info, path, client)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, status)
		assert.JSONEq(t, `{"items":[]}`, string(body))
	}
	// Even the token rejected on the second attempt must be dropped.
	for range 2 {
		status, body, err := ReadResource(t.Context(), plugin, info, path, client)
		require.Error(t, err)
		assert.Equal(t, http.StatusUnauthorized, status)
		assert.Empty(t, body)
	}
	assert.Equal(t, []string{
		"test-read-1", "test-read-2", "test-read-2",
		"test-read-2", "test-read-3",
		"test-read-4", "test-read-5",
	}, seen)
}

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
			ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil)},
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
			ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil)},
		},
	}

	_, err = FetchModelList(context.Background(), plugin, info, ManagementClient{
		Override: func(http.Header, string) error { return nil },
		Send:     http.DefaultClient.Do,
	})

	require.ErrorContains(t, err, "chained more than 32 model list requests")
	assert.Equal(t, int32(MaxFollowUps+1), requests.Load())
}

// Trust only the local TLS fixture while exercising the real client.
func pluginTLSFixture(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client := service.GetSSRFProtectedHTTPClient()
	if client == nil {
		service.InitHttpClient()
		client = service.GetSSRFProtectedHTTPClient()
	}
	transport := client.Transport
	client.Transport = server.Client().Transport
	t.Cleanup(func() { client.Transport = transport })
	return server
}

func TestPluginDynamicCredentialTransport(t *testing.T) {
	p, err := jsplugin.NewRegistry().Register(`export const meta = {apiVersion:1,key:"secure-target",name:"Test",version:"1.0.0",author:{name:"Test"},allowedHosts:["files.example"],relay:[{incoming_path:"/v1/chat/completions",upstream_path:"/chat"}]};`, jsplugin.Options{})
	require.NoError(t, err)
	for _, tc := range []struct {
		target   string
		insecure bool
	}{
		{"http://files.example/media", false}, {"ws://files.example/media", false},
		{"http://api.example:8080/path", false}, {"ws://api.example/path", false},
		{"https://api.example/path", true}, {"wss://files.example/path", true},
		{"https://user:private@files.example/path", false},
	} {
		t.Run(tc.target, func(t *testing.T) {
			a := &Adaptor{plugin: p}
			a.useTarget("", tc.target+"?signature=private")
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "https://api.example", ChannelSetting: dto.ChannelSettings{TLSInsecureSkipVerify: tc.insecure}}}
			_, _, _, err := a.resolveTargetURL(info)
			if strings.Contains(tc.target, "@") {
				require.ErrorContains(t, err, "invalid dynamic plugin target")
			} else {
				require.ErrorContains(t, err, "verified TLS required")
			}
			assert.NotContains(t, err.Error(), "private")
		})
	}
}

// A balance request's url must be on the channel base URL host or a host of
// meta.allowedHosts, as the credential goes with it.
func TestQueryBalanceURLNeedsAnAllowedHost(t *testing.T) {
	var vendorRequests atomic.Int32
	vendor := pluginTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vendorRequests.Add(1)
		_, _ = w.Write([]byte(`{"usd":7}`))
	}))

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
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil)},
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

	t.Run("an allowed host blocked by SSRF fetch settings", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		_, err := query(t, "mgmt-balance-ssrf-blocked", fmt.Sprintf("[%q]", strings.TrimPrefix(vendor.URL, "https://")))

		require.ErrorContains(t, err, "plugin balance cross-origin request blocked")
		assert.Zero(t, vendorRequests.Load())
	})

	t.Run("an allowed host", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = true
		fetchSettings.AllowedPorts = []string{"1-65535"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		balance, err := query(t, "mgmt-balance-allowed", fmt.Sprintf("[%q]", strings.TrimPrefix(vendor.URL, "https://")))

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
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil)},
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
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil)},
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
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: plugin.Meta.ChannelRelayConfig(nil, nil)},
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
		assert.Empty(t, httpResp.Header.Get("X-New-API-TTS-Billable-Chars"), "internal billing header must be consumed in-process and stripped from HTTP headers")
		assert.Equal(t, 128, info.PluginTTSBillableChars)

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

	t.Run("OpenaiTTSHandler ignores spoofed HTTP header and validates in-process PluginTTSBillableChars", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			channelType int
			nilMeta     bool
			pluginChars int
			headerVal   string
			wantPrompt  int
		}{
			{name: "spoofed header on task plugin ignored", channelType: constant.ChannelTypeTaskPlugin, headerVal: "1", wantPrompt: 15},
			{name: "spoofed header on openai ignored", channelType: constant.ChannelTypeOpenAI, headerVal: "1", wantPrompt: 15},
			{name: "zero in-process ignored", channelType: constant.ChannelTypeTaskPlugin, pluginChars: 0, wantPrompt: 15},
			{name: "negative in-process ignored", channelType: constant.ChannelTypeTaskPlugin, pluginChars: -7, wantPrompt: 15},
			{name: "oversized in-process ignored", channelType: constant.ChannelTypeTaskPlugin, pluginChars: 10000001, wantPrompt: 15},
			{name: "non-plugin channel ignores in-process chars", channelType: constant.ChannelTypeOpenAI, pluginChars: 42, wantPrompt: 15},
			{name: "nil channel meta ignores in-process chars", nilMeta: true, pluginChars: 42, wantPrompt: 15},
			{name: "valid task plugin in-process chars applied", channelType: constant.ChannelTypeTaskPlugin, pluginChars: 42, headerVal: "999", wantPrompt: 42},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
				info := &relaycommon.RelayInfo{
					RelayMode:              relayconstant.RelayModeAudioSpeech,
					Request:                &dto.AudioRequest{ResponseFormat: "pcm"},
					PluginTTSBillableChars: tc.pluginChars,
				}
				if !tc.nilMeta {
					info.ChannelMeta = &relaycommon.ChannelMeta{
						ChannelType: tc.channelType,
					}
				}
				info.SetEstimatePromptTokens(15)
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"audio/pcm"},
					},
					Body: io.NopCloser(bytes.NewReader(make([]byte, 48000))),
				}
				if tc.headerVal != "" {
					resp.Header.Set("X-New-API-TTS-Billable-Chars", tc.headerVal)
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

func TestProviderPluginSTTDurationStripAndCrossOriginSSRFAndInitReset(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("extracts plugin STT duration in-process and strips spoofed upstream billing headers on NativeResponse", func(t *testing.T) {
		sttPlugin, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "relay-stt-dur", name: "Relay STT Dur", version: "1.0.0", author: {name: "Test"},
  relay: [
    {incoming_path: "/v1/audio/transcriptions", upstream_path: "/asr", converter: "plugin"},
    {incoming_path: "/v1/audio/speech", upstream_path: "/native-speech", converter: "plugin"},
  ],
};
export function convertRequest(ctx, req) {
  if (ctx.path === "/v1/audio/speech") {
    return {body: req.body, nativeResponse: true};
  }
  return {body: {ok: true}, contentType: "application/json"};
}
export function convertResponse(ctx, res) {
  return {
    body: "transcribed text",
    contentType: "text/plain",
    headers: {"X-New-API-STT-Duration-Seconds": "12.5"},
  };
}
export function convertStreamEvent() { return {}; }
`, jsplugin.Options{})
		require.NoError(t, err)

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-New-API-TTS-Billable-Chars", "1")
			w.Header().Set("X-New-API-STT-Duration-Seconds", "0.01")
			w.Header().Set("Content-Type", "audio/pcm")
			_, _ = w.Write(make([]byte, 48000))
		}))
		t.Cleanup(upstream.Close)

		// 1. Plugin STT duration header -> RelayInfo.PluginSTTDurationSeconds and stripped from HTTP response
		var formBuf bytes.Buffer
		mw := multipart.NewWriter(&formBuf)
		require.NoError(t, mw.WriteField("model", "asr-1"))
		part, err := mw.CreateFormFile("file", "clip.wav")
		require.NoError(t, err)
		_, err = part.Write([]byte("fake-audio"))
		require.NoError(t, err)
		require.NoError(t, mw.Close())

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(formBuf.Bytes()))
		c.Request.Header.Set("Content-Type", mw.FormDataContentType())
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: sttPlugin})
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIAudio,
			RelayMode:       relayconstant.RelayModeAudioTranscription,
			OriginModelName: "asr-1",
			RequestURLPath:  "/v1/audio/transcriptions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       upstream.URL,
				UpstreamModelName:    "asr-1",
				ApiKey:               "sk-stt",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: sttPlugin.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		info.SetEstimatePromptTokens(0)

		adaptor := &Adaptor{}
		adaptor.Init(info)
		respAny, doErr := adaptor.DoRequest(c, info, http.NoBody)
		require.NoError(t, doErr)
		httpResp, ok := respAny.(*http.Response)
		require.True(t, ok)
		assert.Empty(t, httpResp.Header.Get("X-New-API-STT-Duration-Seconds"))
		assert.Empty(t, httpResp.Header.Get("X-New-API-TTS-Billable-Chars"))
		assert.InDelta(t, 12.5, info.PluginSTTDurationSeconds, 1e-9)

		apiErr, usage := openai.OpenaiSTTHandler(c, httpResp, info, "text")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		// ceil(12.5) / 60 * 1000 = 13 / 60 * 1000 = 216.666... -> 217
		assert.Equal(t, 217, usage.PromptTokens)
		assert.Empty(t, rec.Header().Get("X-New-API-STT-Duration-Seconds"))

		// 2. NativeResponse strips spoofed upstream billing headers
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"tts-1","input":"hello"}`))
		c2.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c2, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: sttPlugin})
		info2 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIAudio,
			RelayMode:       relayconstant.RelayModeAudioSpeech,
			OriginModelName: "tts-1",
			RequestURLPath:  "/v1/audio/speech",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       upstream.URL,
				UpstreamModelName:    "tts-1",
				ApiKey:               "sk-tts",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: sttPlugin.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		adaptor.Init(info2)
		assert.Nil(t, adaptor.plugin, "Init must clear previous plugin binding")
		respAny2, doErr2 := adaptor.DoRequest(c2, info2, strings.NewReader(`{"model":"tts-1","input":"hello"}`))
		require.NoError(t, doErr2)
		httpResp2, ok := respAny2.(*http.Response)
		require.True(t, ok)
		defer httpResp2.Body.Close()
		assert.Empty(t, httpResp2.Header.Get("X-New-API-TTS-Billable-Chars"))
		assert.Empty(t, httpResp2.Header.Get("X-New-API-STT-Duration-Seconds"))
		assert.Zero(t, info2.PluginTTSBillableChars)

		// 3. Token-billed STT plugin headers -> RelayInfo.PluginSTT*Tokens, stripped, and settled on non-JSON response
		tokPlugin, err := jsplugin.NewRegistry().RegisterFactory(`
export const meta = {
  apiVersion: 1, key: "stt-tok-test", name: "STT Tok", version: "1.0.0", author: {name: "Test"},
  models: ["asr-tok"],
  relay: [{incoming_path: "/v1/audio/transcriptions", upstream_path: "/transcribe", converter: "plugin"}],
};
export function convertRequest(ctx, req) {
  return {method: "POST", path: "/transcribe", body: {audio: {$file: "file", encoding: "dataUrl", mimeType: "audio/wav"}}};
}
export function convertResponse(ctx, res) {
  return {
    body: "hello tokens",
    contentType: "text/plain; charset=utf-8",
    headers: {"X-New-API-STT-Input-Tokens": "150", "X-New-API-STT-Output-Tokens": "12"},
  };
}
export function convertStreamEvent() { return {}; }
`, jsplugin.Options{Key: "stt-tok-test"})
		require.NoError(t, err)

		var gotAudioPrefix string
		tokUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var parsed map[string]string
			_ = common.Unmarshal(raw, &parsed)
			gotAudioPrefix = parsed["audio"]
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-New-API-STT-Input-Tokens", "999999")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(tokUpstream.Close)

		rec3 := httptest.NewRecorder()
		c3, _ := gin.CreateTestContext(rec3)
		c3.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(formBuf.Bytes()))
		c3.Request.Header.Set("Content-Type", mw.FormDataContentType())
		common.SetContextKey(c3, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: tokPlugin})
		info3 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIAudio,
			RelayMode:       relayconstant.RelayModeAudioTranscription,
			OriginModelName: "asr-tok",
			RequestURLPath:  "/v1/audio/transcriptions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       tokUpstream.URL,
				UpstreamModelName:    "asr-tok",
				ApiKey:               "sk-stt",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: tokPlugin.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		adaptor.Init(info3)
		respAny3, doErr3 := adaptor.DoRequest(c3, info3, http.NoBody)
		require.NoError(t, doErr3)
		httpResp3 := respAny3.(*http.Response)
		assert.True(t, strings.HasPrefix(gotAudioPrefix, "data:audio/wav;base64,"), "expected $file mimeType override, got %q", gotAudioPrefix)
		assert.Empty(t, httpResp3.Header.Get("X-New-API-STT-Input-Tokens"))
		assert.Empty(t, httpResp3.Header.Get("X-New-API-STT-Output-Tokens"))
		assert.Equal(t, 150, info3.PluginSTTInputTokens)
		assert.Equal(t, 12, info3.PluginSTTOutputTokens)

		apiErr3, usage3 := openai.OpenaiSTTHandler(c3, httpResp3, info3, "text")
		require.Nil(t, apiErr3)
		require.NotNil(t, usage3)
		assert.Equal(t, 150, usage3.PromptTokens)
		assert.Equal(t, 12, usage3.CompletionTokens)
		assert.Equal(t, 162, usage3.TotalTokens)
		assert.Empty(t, rec3.Header().Get("X-New-API-STT-Input-Tokens"))
	})

	t.Run("dynamic targets reject private loopback and plain HTTP credentials", func(t *testing.T) {
		service.InitHttpClient()
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443", "8080", "8443"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var secretHits atomic.Int32
		secretServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHits.Add(1)
			_, _ = w.Write([]byte(`{"secret":"leaked"}`))
		}))
		t.Cleanup(secretServer.Close)

		var sameOriginFollowUpHits atomic.Int32
		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step2" {
				sameOriginFollowUpHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"done":true}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"next":true}`))
		}))
		t.Cleanup(baseServer.Close)

		runChainTest := func(t *testing.T, key, nextURL string) (*http.Response, error) {
			p, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: %q, name: "Chain SSRF", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/step1", converter: "plugin"}],
};
export function convertRequest(ctx, req) { return {body: req.body, state: "first"}; }
export function convertResponse(ctx, res) {
  if (ctx.state === "first") {
    return {next: {method: "GET", url: %q}, state: "second"};
  }
  return {body: JSON.parse(res.body)};
}
export function convertStreamEvent() { return {}; }
`, key, nextURL), jsplugin.Options{})
			require.NoError(t, err)

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: p})
			info := &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatOpenAI,
				RelayMode:       relayconstant.RelayModeChatCompletions,
				OriginModelName: "m",
				RequestURLPath:  "/v1/chat/completions",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:          constant.ChannelTypeTaskPlugin,
					ChannelBaseUrl:       baseServer.URL,
					UpstreamModelName:    "m",
					ApiKey:               "sk-chain",
					ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: p.Meta.ChannelRelayConfig(nil, nil)},
				},
			}
			a := &Adaptor{}
			a.Init(info)
			respAny, doErr := a.DoRequest(c, info, strings.NewReader(`{"model":"m"}`))
			if doErr != nil {
				return nil, doErr
			}
			return respAny.(*http.Response), nil
		}

		// Static self-hosted paths remain available. An absolute dynamic
		// target cannot carry the channel credential over plaintext.
		sameResp, err := runChainTest(t, "chain-ssrf-same", baseServer.URL+"/step2")
		require.ErrorContains(t, err, "TLS")
		assert.Nil(t, sameResp)
		assert.Zero(t, sameOriginFollowUpHits.Load())

		// Cross-origin next.url to different loopback port is blocked before dialing
		_, err = runChainTest(t, "chain-ssrf-cross", secretServer.URL+"/internal")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blocked")
		assert.Zero(t, secretHits.Load())
	})
}

func TestProviderPluginSecurityHardeningAndHygiene(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	prevStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 10
	t.Cleanup(func() { constant.StreamingTimeout = prevStreamingTimeout })

	t.Run("FetchModelList blocks cross-origin next.url outside allowedHosts and refuses redirects on allowed cross-origin host", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var evilHits atomic.Int32
		evilServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHits.Add(1)
			_, _ = w.Write([]byte(`{"items":["stolen"]}`))
		}))
		t.Cleanup(evilServer.Close)

		var redirectTargetHits atomic.Int32
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHits.Add(1)
			_, _ = w.Write([]byte(`{"items":["redirected"]}`))
		}))
		t.Cleanup(redirectTarget.Close)

		var allowedCrossHits atomic.Int32
		allowedCross := pluginTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowedCrossHits.Add(1)
			http.Redirect(w, r, redirectTarget.URL+"/secret", http.StatusFound)
		}))

		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":["m1"],"next":true}`))
		}))
		t.Cleanup(baseServer.Close)

		runModelList := func(t *testing.T, key, allowedHosts, nextURL string) ([]byte, error) {
			p, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: %q, name: "ModelList SSRF", version: "1.0.0", author: {name: "Test"},
  allowedHosts: %s,
  relay: [{incoming_path: "/v1/models", upstream_path: "/models", converter: "plugin"}],
};
export function convertResponse(ctx, res) {
  if (ctx.state === "page2") {
    return {body: {object: "list", data: [{id: "status-" + res.status, object: "model"}]}};
  }
  return {next: {method: "GET", url: %q}, state: "page2"};
}
`, key, allowedHosts, nextURL), jsplugin.Options{})
			require.NoError(t, err)
			info := &relaycommon.RelayInfo{
				RelayFormat:    types.RelayFormatOpenAI,
				RequestURLPath: dto.AdvancedCustomModelListPath,
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:          constant.ChannelTypeTaskPlugin,
					ChannelId:            910_101,
					ChannelBaseUrl:       baseServer.URL,
					ApiKey:               "sk-model-secret",
					ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: p.Meta.ChannelRelayConfig(nil, nil)},
				},
			}
			return FetchModelList(context.Background(), p, info, ManagementClient{
				Override: func(http.Header, string) error { return nil },
				Send:     http.DefaultClient.Do,
			})
		}

		// 1. Disallowed cross-origin next.url fails before sending any request or credentials.
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443"}
		_, err := runModelList(t, "mgmt-models-disallowed", "[]", evilServer.URL+"/steal")
		require.ErrorContains(t, err, "is not allowed")
		assert.Zero(t, evilHits.Load())

		// 2. Allowed host still blocked by SSRF protection when pointing to loopback/disallowed port.
		_, err = runModelList(t, "mgmt-models-ssrf-blocked", fmt.Sprintf("[%q]", strings.TrimPrefix(allowedCross.URL, "https://")), allowedCross.URL+"/page2")
		require.ErrorContains(t, err, "blocked")
		assert.Zero(t, allowedCrossHits.Load())

		// 3. Allowed cross-origin host permitted by fetch settings still refuses HTTP redirects.
		fetchSettings.AllowPrivateIp = true
		fetchSettings.AllowedPorts = []string{"1-65535"}
		_, err = runModelList(t, "mgmt-models-no-redirect", fmt.Sprintf("[%q]", strings.TrimPrefix(allowedCross.URL, "https://")), allowedCross.URL+"/page2")
		require.ErrorContains(t, err, "status code: 302")
		assert.Equal(t, int32(1), allowedCrossHits.Load())
		assert.Zero(t, redirectTargetHits.Load(), "cross-origin FetchModelList must never follow redirects")
	})

	t.Run("sendStep strips credentials for cross-origin hosts outside allowedHosts and rejects unverifiable proxy targets", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = true
		fetchSettings.AllowedPorts = []string{"1-65535"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var thirdPartyAuth, thirdPartyOverride, thirdPartyQuery, thirdPartyKey, thirdPartyRange string
		thirdParty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			thirdPartyAuth = r.Header.Get("Authorization")
			thirdPartyKey = r.Header.Get("X-Api-Key")
			thirdPartyRange = r.Header.Get("Range")
			thirdPartyOverride = r.Header.Get("X-Chan-Override")
			thirdPartyQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(thirdParty.Close)

		var redirectTargetHits atomic.Int32
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHits.Add(1)
			_, _ = w.Write([]byte(`{"redirected":true}`))
		}))
		t.Cleanup(redirectTarget.Close)

		var proxiedCrossHits atomic.Int32
		proxiedCross := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxiedCrossHits.Add(1)
			http.Redirect(w, r, redirectTarget.URL+"/hop", http.StatusFound)
		}))
		t.Cleanup(proxiedCross.Close)

		// Simple HTTP forward proxy that forwards GET requests without following redirects.
		proxyTransport := &http.Transport{}
		t.Cleanup(proxyTransport.CloseIdleConnections)
		proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			resp, err := proxyTransport.RoundTrip(outReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		t.Cleanup(proxyServer.Close)

		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"step":1}`))
		}))
		t.Cleanup(baseServer.Close)

		// 1. Third-party presigned URL outside allowedHosts gets no Authorization, no query auth, no header overrides.
		pStrip, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "chain-strip-cred", name: "Strip Cred", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/step1", converter: "plugin"}],
};
export function convertRequest(ctx, req) { return {body: req.body, state: "s1"}; }
export function convertResponse(ctx, res) {
  if (ctx.state === "s1") return {next: {method: "GET", url: %q, headers: {"X-Api-Key":"private",Range:"bytes=0-99"}}, state: "s2"};
  return {body: JSON.parse(res.body)};
}
export function convertStreamEvent() { return {}; }
`, thirdParty.URL+"/audio.mp3?Signature=presigned"), jsplugin.Options{})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pStrip})
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-top-secret",
				HeadersOverride:      map[string]any{"X-Chan-Override": "secret-{api_key}"},
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pStrip.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		adaptor := &Adaptor{}
		adaptor.Init(info)
		respAny, doErr := adaptor.DoRequest(c, info, strings.NewReader(`{"model":"m"}`))
		require.NoError(t, doErr)
		resp := respAny.(*http.Response)
		_ = resp.Body.Close()
		assert.Empty(t, thirdPartyKey)
		assert.Equal(t, "bytes=0-99", thirdPartyRange)
		assert.Empty(t, thirdPartyAuth, "route Authorization must not leak to cross-origin URL outside allowedHosts")
		assert.Empty(t, thirdPartyOverride, "channel header overrides must not leak to cross-origin URL outside allowedHosts")
		assert.Equal(t, "Signature=presigned", thirdPartyQuery)

		// An explicit proxy may resolve the host differently. Do not fall back to direct.
		pProxy, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "chain-proxy-noredir", name: "Proxy NoRedir", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/step1", converter: "plugin"}],
};
export function convertRequest(ctx, req) { return {body: req.body, state: "s1"}; }
export function convertResponse(ctx, res) {
  if (ctx.state === "s1") return {next: {method: "GET", url: %q}, state: "s2"};
  return {body: {status: res.status}};
}
export function convertStreamEvent() { return {}; }
`, proxiedCross.URL+"/start"), jsplugin.Options{})
		require.NoError(t, err)

		c2, _ := gin.CreateTestContext(httptest.NewRecorder())
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c2.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c2, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pProxy})
		info2 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-proxy",
				ChannelSetting:       dto.ChannelSettings{Proxy: proxyServer.URL},
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pProxy.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		adaptor2 := &Adaptor{}
		adaptor2.Init(info2)
		respAny2, doErr2 := adaptor2.DoRequest(c2, info2, strings.NewReader(`{"model":"m"}`))
		require.ErrorContains(t, doErr2, "proxy")
		assert.Nil(t, respAny2)
		assert.Zero(t, proxiedCrossHits.Load())
		assert.Zero(t, redirectTargetHits.Load())
	})

	t.Run("dialWebSocket and non-plugin prepareRequest.url enforce cross-origin SSRF", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var secretHits atomic.Int32
		secretServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHits.Add(1)
			_, _ = w.Write([]byte(`{"secret":true}`))
		}))
		t.Cleanup(secretServer.Close)

		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(baseServer.Close)

		// 1. Cross-origin websocket.url blocked before dialing.
		wsPlugin, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "ws-ssrf-test", name: "WS SSRF", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat", converter: "plugin"}],
};
export function convertRequest() { return {websocket: {url: %q}}; }
export function convertResponse() { return {body: {}}; }
export function convertStreamEvent() { return {}; }
`, secretServer.URL+"/ws"), jsplugin.Options{})
		require.NoError(t, err)

		cWS, _ := gin.CreateTestContext(httptest.NewRecorder())
		cWS.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		cWS.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(cWS, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: wsPlugin})
		infoWS := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-ws",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: wsPlugin.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		aWS := &Adaptor{}
		aWS.Init(infoWS)
		_, wsErr := aWS.DoRequest(cWS, infoWS, strings.NewReader(`{"model":"m"}`))
		require.Error(t, wsErr)
		assert.Contains(t, wsErr.Error(), "blocked")
		assert.Zero(t, secretHits.Load())

		// 2. Non-plugin prepareRequest.url cross-origin target blocked before dialing.
		prepPlugin, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "prep-ssrf-test", name: "Prep SSRF", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}],
};
export function prepareRequest() { return {url: %q}; }
`, secretServer.URL+"/internal"), jsplugin.Options{})
		require.NoError(t, err)

		cPrep, _ := gin.CreateTestContext(httptest.NewRecorder())
		cPrep.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		cPrep.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(cPrep, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: prepPlugin})
		infoPrep := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-prep",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: prepPlugin.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		aPrep := &Adaptor{}
		aPrep.Init(infoPrep)
		_, prepErr := aPrep.DoRequest(cPrep, infoPrep, strings.NewReader(`{"model":"m"}`))
		require.Error(t, prepErr)
		assert.Contains(t, prepErr.Error(), "blocked")
		assert.Zero(t, secretHits.Load())
	})

	t.Run("STT duration header enforces 86400s cap and 401 renew resets plugin billing fields", func(t *testing.T) {
		info := &relaycommon.RelayInfo{}
		assert.True(t, consumePluginBillingHeader(nil, info, internalSTTDurationSecondsHeader, "86401"))
		assert.Zero(t, info.PluginSTTDurationSeconds)
		assert.True(t, consumePluginBillingHeader(nil, info, internalSTTDurationSecondsHeader, "1e308"))
		assert.Zero(t, info.PluginSTTDurationSeconds)
		assert.True(t, consumePluginBillingHeader(nil, info, internalSTTDurationSecondsHeader, "86400"))
		assert.Equal(t, 86400.0, info.PluginSTTDurationSeconds)

		// 401 renew retry resets stale PluginTTSBillableChars / PluginSTTDurationSeconds.
		pRenew, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "chain-renew-reset", name: "Renew Reset", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/audio/speech", upstream_path: "/speech", converter: "plugin"}],
};
let exchanges = 0;
export function exchangeKey(ctx) {
  exchanges++;
  return {token: {value: "tok-" + exchanges}, expiresAt: Math.floor(Date.now() / 1000) + 3600};
}
export function signRequest(ctx) { return {headers: {"X-Token": ctx.token.value}}; }
export function convertRequest(ctx, req) { return {body: req.body}; }
export function convertResponse(ctx, res) {
  if (res.status === 401) {
    return {body: "stale", contentType: "text/plain", headers: {"X-New-API-TTS-Billable-Chars": "999", "X-New-API-STT-Duration-Seconds": "500"}};
  }
  return {body: res.body, contentType: "text/plain"};
}
export function convertStreamEvent() { return {}; }
`, jsplugin.Options{})
		require.NoError(t, err)

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Token") == "tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`unauthorized`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`ok-audio`))
		}))
		t.Cleanup(upstream.Close)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"tts-1","input":"hi"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pRenew})
		infoRenew := &relaycommon.RelayInfo{
			RelayFormat:              types.RelayFormatOpenAIAudio,
			RelayMode:                relayconstant.RelayModeAudioSpeech,
			OriginModelName:          "tts-1",
			RequestURLPath:           "/v1/audio/speech",
			PluginTTSBillableChars:   777,
			PluginSTTDurationSeconds: 88,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelId:            910_199,
				ChannelBaseUrl:       upstream.URL,
				UpstreamModelName:    "tts-1",
				ApiKey:               "sk-renew",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pRenew.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		aRenew := &Adaptor{}
		aRenew.Init(infoRenew)
		respAny, doErr := aRenew.DoRequest(c, infoRenew, strings.NewReader(`{"model":"tts-1","input":"hi"}`))
		require.NoError(t, doErr)
		resp := respAny.(*http.Response)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Zero(t, infoRenew.PluginTTSBillableChars, "401 renew retry must clear stale PluginTTSBillableChars")
		assert.Zero(t, infoRenew.PluginSTTDurationSeconds, "401 renew retry must clear stale PluginSTTDurationSeconds")
	})

	t.Run("signRequest is gated on allowCredentials across sendStep, sendCrossOrigin, and dialWebSocket", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = true
		fetchSettings.AllowedPorts = []string{"1-65535"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var unlistedHeaderSig, unlistedQuerySig, unlistedAuth string
		unlistedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			unlistedHeaderSig = r.Header.Get("X-Sig")
			unlistedQuerySig = r.URL.Query().Get("sig")
			unlistedAuth = r.Header.Get("Authorization")
			if websocket.IsWebSocketUpgrade(r) {
				upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err == nil {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"done":true}`))
					_ = conn.Close()
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		}))
		t.Cleanup(unlistedServer.Close)

		var allowedHeaderSig, allowedQuerySig string
		allowedServer := pluginTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowedHeaderSig = r.Header.Get("X-Sig")
			allowedQuerySig = r.URL.Query().Get("sig")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))

		var baseSignedURLs []string
		var baseMu sync.Mutex
		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			baseMu.Lock()
			baseSignedURLs = append(baseSignedURLs, r.Header.Get("X-Signed-Target"))
			baseMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"step":1}`))
		}))
		t.Cleanup(baseServer.Close)

		allowedHost := strings.TrimPrefix(allowedServer.URL, "https://")

		// 1. sendStep: unlisted cross-origin URL skips signRequest; allowedHosts cross-origin URL runs signRequest.
		pChainSign, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "chain-sign-gate", name: "Chain Sign Gate", version: "1.0.0", author: {name: "Test"},
  allowedHosts: [%q],
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/step1", converter: "plugin"}],
};
let signedTargets = [];
export function signRequest(ctx, req) {
  signedTargets.push(req.url);
  return {headers: {"X-Sig": "secret-" + ctx.apiKey, "X-Signed-Target": signedTargets.join(",")}, query: {sig: ctx.apiKey}};
}
export function convertRequest(ctx, req) { return {body: req.body, state: "s1"}; }
export function convertResponse(ctx, res) {
  if (ctx.state === "s1") return {next: {method: "GET", url: %q}, state: "s2"};
  if (ctx.state === "s2") return {next: {method: "GET", url: %q}, state: "s3"};
  return {body: {signedCount: signedTargets.length}};
}
export function convertStreamEvent() { return {}; }
`, allowedHost, unlistedServer.URL+"/presigned", allowedServer.URL+"/signed"), jsplugin.Options{})
		require.NoError(t, err)

		c1, _ := gin.CreateTestContext(httptest.NewRecorder())
		c1.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c1.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c1, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pChainSign})
		info1 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-sign-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pChainSign.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a1 := &Adaptor{}
		a1.Init(info1)
		respAny1, err := a1.DoRequest(c1, info1, strings.NewReader(`{"model":"m"}`))
		require.NoError(t, err)
		resp1 := respAny1.(*http.Response)
		body1, err := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		require.NoError(t, err)
		assert.JSONEq(t, `{"signedCount":2}`, string(body1), "signRequest must run only for same-origin and allowedHosts targets, never unlisted cross-origin URLs")
		assert.Empty(t, unlistedHeaderSig)
		assert.Empty(t, unlistedQuerySig)
		assert.Empty(t, unlistedAuth)
		assert.Equal(t, "secret-sk-sign-secret", allowedHeaderSig)
		assert.Equal(t, "sk-sign-secret", allowedQuerySig)

		// 2. sendCrossOrigin (prepareRequest.url outside allowedHosts): skips signRequest.
		unlistedHeaderSig, unlistedQuerySig, unlistedAuth = "", "", ""
		pPrepSign, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "prep-sign-gate", name: "Prep Sign Gate", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}],
};
export function prepareRequest() { return {url: %q}; }
export function signRequest(ctx) {
  throw new Error("signRequest must not be called for unlisted cross-origin URL: " + ctx.apiKey);
}
`, unlistedServer.URL+"/chat"), jsplugin.Options{})
		require.NoError(t, err)

		c2, _ := gin.CreateTestContext(httptest.NewRecorder())
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c2.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c2, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pPrepSign})
		info2 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-prep-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pPrepSign.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a2 := &Adaptor{}
		a2.Init(info2)
		respAny2, err := a2.DoRequest(c2, info2, strings.NewReader(`{"model":"m"}`))
		require.NoError(t, err)
		_ = respAny2.(*http.Response).Body.Close()
		assert.Empty(t, unlistedHeaderSig)
		assert.Empty(t, unlistedQuerySig)
		assert.Empty(t, unlistedAuth)

		// 3. dialWebSocket (websocket.url outside allowedHosts): skips signRequest.
		unlistedHeaderSig, unlistedQuerySig, unlistedAuth = "", "", ""
		pWSSign, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "ws-sign-gate", name: "WS Sign Gate", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat", converter: "plugin"}],
};
export function convertRequest() { return {websocket: {url: %q}}; }
export function convertResponse() { return {body: {}}; }
export function convertStreamEvent(ctx, ev) {
  if (ev.done) return {};
  return {body: {ws: true}};
}
export function signRequest(ctx) {
  throw new Error("signRequest must not be called for unlisted cross-origin WebSocket: " + ctx.apiKey);
}
`, unlistedServer.URL+"/ws"), jsplugin.Options{})
		require.NoError(t, err)

		c3, _ := gin.CreateTestContext(httptest.NewRecorder())
		c3.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c3.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c3, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pWSSign})
		info3 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-ws-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pWSSign.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a3 := &Adaptor{}
		a3.Init(info3)
		respAny3, err := a3.DoRequest(c3, info3, strings.NewReader(`{"model":"m"}`))
		require.NoError(t, err)
		_ = respAny3.(*http.Response).Body.Close()
		assert.Empty(t, unlistedHeaderSig)
		assert.Empty(t, unlistedQuerySig)
		assert.Empty(t, unlistedAuth)
	})

	t.Run("FetchModelList step-0 SSRF, same-host HTTPS downgrade redaction, and same-origin 3xx redirect blocking in FetchModelList and QueryBalance", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var crossStep0Hits atomic.Int32
		crossStep0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			crossStep0Hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model"}]}`))
		}))
		t.Cleanup(crossStep0.Close)

		var redirectLeakHits atomic.Int32
		var leakedAuthHeader, leakedCustomHeader string
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectLeakHits.Add(1)
			leakedAuthHeader = r.Header.Get("Authorization")
			leakedCustomHeader = r.Header.Get("X-Api-Key")
			_, _ = w.Write([]byte(`{"usd":99}`))
		}))
		t.Cleanup(redirectTarget.Close)

		sameOriginRedirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTarget.URL+"/steal", http.StatusFound)
		}))
		t.Cleanup(sameOriginRedirector.Close)

		// 1. Step-0 FetchModelList with absolute cross-origin upstream_path enforces allowedHosts and SSRF.
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443"}
		crossHost := strings.TrimPrefix(crossStep0.URL, "http://")

		pStep0SSRF, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "mgmt-step0-ssrf", name: "Step0 SSRF", version: "1.0.0", author: {name: "Test"},
  allowedHosts: [%q],
  relay: [{incoming_path: "/v1/models", upstream_path: %q}],
};
`, crossHost, crossStep0.URL+"/v1/models"), jsplugin.Options{})
		require.NoError(t, err)

		infoStep0 := &relaycommon.RelayInfo{
			RelayFormat:    types.RelayFormatOpenAI,
			RequestURLPath: dto.AdvancedCustomModelListPath,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       sameOriginRedirector.URL,
				ApiKey:               "sk-step0-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pStep0SSRF.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		_, err = FetchModelList(context.Background(), pStep0SSRF, infoStep0, ManagementClient{
			Override: func(http.Header, string) error { return nil },
			Send:     http.DefaultClient.Do,
		})
		require.ErrorContains(t, err, "plugin model list cross-origin request blocked")
		assert.Zero(t, crossStep0Hits.Load())

		// 2. Same-host HTTPS -> HTTP downgrade blocked in both FetchModelList (step 0 & follow-up) and QueryBalance without leaking query secrets.
		pDowngradeModels, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "mgmt-downgrade-models", name: "Downgrade Models", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/models", upstream_path: "http://api.vendor.example/v1/models", auth: {type: "query", name: "api_key", value: "{api_key}"}}],
};
`, jsplugin.Options{})
		require.NoError(t, err)

		infoDowngradeModels := &relaycommon.RelayInfo{
			RelayFormat:    types.RelayFormatOpenAI,
			RequestURLPath: dto.AdvancedCustomModelListPath,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       "https://api.vendor.example",
				ApiKey:               "sk-super-secret-query-cred",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pDowngradeModels.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		_, err = FetchModelList(context.Background(), pDowngradeModels, infoDowngradeModels, ManagementClient{
			Override: func(http.Header, string) error { return nil },
			Send:     http.DefaultClient.Do,
		})
		require.ErrorContains(t, err, "scheme downgrade from https to http")
		assert.NotContains(t, err.Error(), "sk-super-secret-query-cred")
		assert.NotContains(t, err.Error(), "api_key")
		assert.NotContains(t, err.Error(), "/v1/models")

		pDowngradeBalance, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "mgmt-downgrade-balance", name: "Downgrade Balance", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}],
};
export function buildBalanceRequest() { return {url: "http://api.vendor.example/balance?access_token=top-secret-balance-tok"}; }
export function parseBalance() { return {amount: 1, currency: "USD"}; }
`, jsplugin.Options{})
		require.NoError(t, err)

		infoDowngradeBalance := &relaycommon.RelayInfo{
			RelayFormat: types.RelayFormatOpenAI,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       "https://api.vendor.example",
				ApiKey:               "sk-balance-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pDowngradeBalance.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		_, err = QueryBalance(context.Background(), pDowngradeBalance, infoDowngradeBalance, ManagementClient{
			Override: func(http.Header, string) error { return nil },
			Send:     http.DefaultClient.Do,
		})
		require.ErrorContains(t, err, "scheme downgrade from https to http")
		assert.NotContains(t, err.Error(), "top-secret-balance-tok")
		assert.NotContains(t, err.Error(), "access_token")
		assert.NotContains(t, err.Error(), "/balance")

		// 3. Same-origin 3xx redirects are never followed in FetchModelList or QueryBalance.
		pSameRedir, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "mgmt-same-redir", name: "Same Redir", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/models", upstream_path: "/models", auth: {type: "header", name: "X-Api-Key", value: "{api_key}"}}],
};
export function buildBalanceRequest() { return {path: "/balance"}; }
export function parseBalance(ctx, res) {
  if (res.status !== 200) return {error: "unexpected status " + res.status};
  return {amount: 1, currency: "USD"};
}
`, jsplugin.Options{})
		require.NoError(t, err)

		infoSameRedir := &relaycommon.RelayInfo{
			RelayFormat:    types.RelayFormatOpenAI,
			RequestURLPath: dto.AdvancedCustomModelListPath,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       sameOriginRedirector.URL,
				ApiKey:               "sk-do-not-forward-on-302",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pSameRedir.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		noRedirectClient := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		_, err = FetchModelList(context.Background(), pSameRedir, infoSameRedir, ManagementClient{
			Override: func(h http.Header, k string) error { h.Set("X-Api-Key", k); return nil },
			Send:     noRedirectClient.Do,
		})
		require.ErrorContains(t, err, "status code: 302")
		assert.Zero(t, redirectLeakHits.Load())

		_, err = QueryBalance(context.Background(), pSameRedir, infoSameRedir, ManagementClient{
			Override: func(h http.Header, k string) error { h.Set("X-Api-Key", k); return nil },
			Send:     noRedirectClient.Do,
		})
		require.ErrorContains(t, err, "unexpected status 302")
		assert.Zero(t, redirectLeakHits.Load())
		assert.Empty(t, leakedAuthHeader)
		assert.Empty(t, leakedCustomHeader)
	})

	t.Run("streamConverter.prime stages tools until after 401 renew retry while preserving earlier chain step tools", func(t *testing.T) {
		prevTimeout := constant.StreamingTimeout
		constant.StreamingTimeout = 10
		t.Cleanup(func() { constant.StreamingTimeout = prevTimeout })

		pStreamTools, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "stream-prime-tools", name: "Stream Prime Tools", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/step0", converter: "plugin"}],
};
let exchanges = 0;
export function exchangeKey() {
  exchanges++;
  return {token: {v: "tok-" + exchanges}, expiresAt: Math.floor(Date.now() / 1000) + 3600};
}
export function signRequest(ctx) { return {headers: {"X-Token": ctx.token.v}}; }
export function convertRequest(ctx, req) { return {body: req.body, stream: false, state: "step0"}; }
export function convertResponse(ctx, res) {
  if (ctx.state === "step0") {
    return {next: {method: "POST", path: "/stream", body: {go: true}, stream: true}, state: "streaming", tools: {code_interpreter: 1}};
  }
  return {body: {}};
}
export function convertStreamEvent(ctx, ev) {
  if (ev.done) return {};
  const msg = JSON.parse(ev.data);
  if (msg.kind === "prime_tool") {
    return {tools: {web_search: msg.count}};
  }
  if (msg.kind === "unauthorized") {
    return {error: {status: 401, message: "expired stream token"}};
  }
  if (msg.kind === "first_chunk") {
    return {
      tools: {web_search: 1},
      events: [{data: {id: "1", object: "chat.completion.chunk", choices: [{index: 0, delta: {content: "hello"}}]}}],
    };
  }
  if (msg.kind === "tail_chunk") {
    return {
      tools: {file_search: 4},
      events: [{data: "[DONE]"}],
    };
  }
  return {};
}
`, jsplugin.Options{})
		require.NoError(t, err)

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step0" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ready":true}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if r.Header.Get("X-Token") == "tok-1" {
				_, _ = w.Write([]byte("data: {\"kind\":\"prime_tool\",\"count\":9}\n\n"))
				_, _ = w.Write([]byte("data: {\"kind\":\"unauthorized\"}\n\n"))
				return
			}
			_, _ = w.Write([]byte("data: {\"kind\":\"prime_tool\",\"count\":2}\n\n"))
			_, _ = w.Write([]byte("data: {\"kind\":\"first_chunk\"}\n\n"))
			_, _ = w.Write([]byte("data: {\"kind\":\"tail_chunk\"}\n\n"))
		}))
		t.Cleanup(upstream.Close)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pStreamTools})
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			IsStream:        true,
			DisablePing:     true,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelId:            910_250,
				ChannelBaseUrl:       upstream.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-stream-tools",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pStreamTools.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a := &Adaptor{}
		a.Init(info)
		respAny, doErr := a.DoRequest(c, info, strings.NewReader(`{"model":"m","stream":true}`))
		require.NoError(t, doErr)
		resp := respAny.(*http.Response)
		_, apiErr := a.DoResponse(c, resp, info)
		require.Nil(t, apiErr)

		require.NotNil(t, info.ResponsesUsageInfo)
		gotTools := map[string]int{}
		for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
			gotTools[name] = tool.CallCount
		}
		assert.Equal(t, map[string]int{
			"code_interpreter": 1,
			"web_search":       3,
			"file_search":      4,
		}, gotTools, "abandoned prime() tools from pre-output 401 attempt must not be billed, while earlier step and retry tools remain intact")
	})

	t.Run("sendCrossOrigin validates SSRF before writing SSE headers or starting stream keepalive", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443"}
		t.Cleanup(func() { *fetchSettings = previousFetch })

		generalSettings := operation_setting.GetGeneralSetting()
		prevPingEnabled := generalSettings.PingIntervalEnabled
		prevPingSeconds := generalSettings.PingIntervalSeconds
		generalSettings.PingIntervalEnabled = true
		generalSettings.PingIntervalSeconds = 1
		t.Cleanup(func() {
			generalSettings.PingIntervalEnabled = prevPingEnabled
			generalSettings.PingIntervalSeconds = prevPingSeconds
		})

		var secretHits atomic.Int32
		secretServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(secretServer.Close)

		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(baseServer.Close)

		pStreamSSRF, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "stream-cross-ssrf-order", name: "Stream Cross SSRF Order", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}],
};
export function prepareRequest() { return {url: %q}; }
`, secretServer.URL+"/stream"), jsplugin.Options{})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pStreamSSRF})
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			IsStream:        true,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-stream-ssrf",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pStreamSSRF.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a := &Adaptor{}
		a.Init(info)
		_, doErr := a.DoRequest(c, info, strings.NewReader(`{"model":"m","stream":true}`))
		require.Error(t, doErr)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, doErr, &apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Zero(t, secretHits.Load())
		assert.Empty(t, rec.Header().Get("Content-Type"), "SSE Content-Type must not be set before SSRF check succeeds")
		assert.False(t, c.Writer.Written(), "response writer must stay untouched when SSRF blocks cross-origin stream")
		assert.Zero(t, rec.Body.Len())
	})

	t.Run("cross-origin meta.relay upstream_path enforces SSRF and credential boundary in native HTTP, chained HTTP, and DoWssRequest", func(t *testing.T) {
		fetchSettings := system_setting.GetFetchSetting()
		previousFetch := *fetchSettings
		t.Cleanup(func() { *fetchSettings = previousFetch })

		var crossHits atomic.Int32
		var seenAuth, seenQuery string
		crossServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			crossHits.Add(1)
			seenAuth = r.Header.Get("Authorization")
			seenQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[]}`))
		}))
		t.Cleanup(crossServer.Close)

		baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(baseServer.Close)

		// 1. Dynamic convertRequest cross-origin URL is blocked by SSRF.
		fetchSettings.EnableSSRFProtection = true
		fetchSettings.AllowPrivateIp = false
		fetchSettings.AllowedPorts = []string{"80", "443"}

		pDynamicCross, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "dynamic-cross-url", name: "Dynamic Cross URL", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/v1/chat/completions", converter: "plugin", auth: {type: "query", name: "api_key", value: "{api_key}"}}],
};
export function convertRequest(ctx, req) { return {body: req.body, url: %q}; }
export function convertResponse(ctx, res) { return {body: res.body}; }
export function convertStreamEvent() { return {}; }
`, crossServer.URL+"/v1/chat/completions"), jsplugin.Options{})
		require.NoError(t, err)

		c1, _ := gin.CreateTestContext(httptest.NewRecorder())
		c1.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c1.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c1, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pDynamicCross})
		info1 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-native-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pDynamicCross.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a1 := &Adaptor{}
		a1.Init(info1)
		body1, convErr := a1.ConvertOpenAIRequest(c1, info1, &dto.GeneralOpenAIRequest{Model: "m"})
		require.NoError(t, convErr)
		bodyBytes1, err := common.Marshal(body1)
		require.NoError(t, err)
		_, doErr := a1.DoRequest(c1, info1, bytes.NewReader(bodyBytes1))
		require.Error(t, doErr)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, doErr, &apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Zero(t, crossHits.Load())

		// 2. With SSRF disabled, dynamic cross-origin URL outside allowedHosts strips route query/header credentials.
		fetchSettings.EnableSSRFProtection = false
		c2, _ := gin.CreateTestContext(httptest.NewRecorder())
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c2.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c2, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pDynamicCross})
		a2 := &Adaptor{}
		a2.Init(info1)
		body2, convErr := a2.ConvertOpenAIRequest(c2, info1, &dto.GeneralOpenAIRequest{Model: "m"})
		require.NoError(t, convErr)
		bodyBytes2, err := common.Marshal(body2)
		require.NoError(t, err)
		respAny, doErr := a2.DoRequest(c2, info1, bytes.NewReader(bodyBytes2))
		require.NoError(t, doErr)
		httpResp, ok := respAny.(*http.Response)
		require.True(t, ok)
		_ = httpResp.Body.Close()
		assert.EqualValues(t, 1, crossHits.Load())
		assert.Empty(t, seenAuth)
		assert.NotContains(t, seenQuery, "sk-native-secret")

		// 3. Chained HTTP route (follow-up step with dynamic step.URL) enforces SSRF.
		fetchSettings.EnableSSRFProtection = true
		pChainCross, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "chain-cross-step-url", name: "Chain Cross Step URL", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/v1/chat/completions", converter: "plugin"}],
};
export function convertRequest(ctx, req) { return {body: req.body, state: "step0"}; }
export function convertResponse(ctx, res) {
  if (ctx.state === "step0") {
    return {next: {method: "GET", url: %q}};
  }
  return {body: res.body};
}
export function convertStreamEvent() { return {}; }
`, crossServer.URL+"/v1/chat/completions"), jsplugin.Options{})
		require.NoError(t, err)

		c3, _ := gin.CreateTestContext(httptest.NewRecorder())
		c3.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		c3.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c3, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pChainCross})
		info3 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-chain-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pChainCross.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a3 := &Adaptor{}
		a3.Init(info3)
		body3, convErr := a3.ConvertOpenAIRequest(c3, info3, &dto.GeneralOpenAIRequest{Model: "m"})
		require.NoError(t, convErr)
		bodyBytes3, err := common.Marshal(body3)
		require.NoError(t, err)
		_, doErr = a3.DoRequest(c3, info3, bytes.NewReader(bodyBytes3))
		require.Error(t, doErr)
		require.ErrorAs(t, doErr, &apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.EqualValues(t, 1, crossHits.Load())

		// 4. DoWssRequest enforces cross-origin allowedHosts, SSRF, and clears plugin_credential JSON before header overrides.
		var wsHits atomic.Int32
		var wsSeenOverrideHeader string
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wsHits.Add(1)
			wsSeenOverrideHeader = r.Header.Get("X-Custom-Key")
			conn, upErr := upgrader.Upgrade(w, r, nil)
			if upErr != nil {
				return
			}
			_ = conn.Close()
		}))
		t.Cleanup(wsServer.Close)

		// 4a. Cross-origin WS target not in allowedHosts -> 403.
		pWSCrossDisallowed, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "ws-cross-disallowed", name: "WS Cross Disallowed", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/realtime", upstream_path: %q}],
};
`, wsServer.URL+"/v1/realtime"), jsplugin.Options{})
		require.NoError(t, err)

		cWS1, _ := gin.CreateTestContext(httptest.NewRecorder())
		cWS1.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		common.SetContextKey(cWS1, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pWSCrossDisallowed})
		infoWS1 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIRealtime,
			RelayMode:       relayconstant.RelayModeRealtime,
			OriginModelName: "m",
			RequestURLPath:  "/v1/realtime",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-ws-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pWSCrossDisallowed.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		aWS1 := &Adaptor{}
		aWS1.Init(infoWS1)
		_, wsErr := channel.DoWssRequest(aWS1, cWS1, infoWS1, nil)
		require.Error(t, wsErr)
		require.ErrorAs(t, wsErr, &apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Zero(t, wsHits.Load())

		// 4b. Cross-origin WS target in allowedHosts but private IP with SSRF enabled -> 403.
		wsHost := strings.TrimPrefix(wsServer.URL, "http://")
		pWSCrossSSRF, err := jsplugin.NewRegistry().Register(fmt.Sprintf(`
export const meta = {
  apiVersion: 1, key: "ws-cross-ssrf", name: "WS Cross SSRF", version: "1.0.0", author: {name: "Test"},
  allowedHosts: [%q],
  relay: [{incoming_path: "/v1/realtime", upstream_path: %q}],
};
`, wsHost, wsServer.URL+"/v1/realtime"), jsplugin.Options{})
		require.NoError(t, err)

		cWS2, _ := gin.CreateTestContext(httptest.NewRecorder())
		cWS2.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		common.SetContextKey(cWS2, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pWSCrossSSRF})
		infoWS2 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIRealtime,
			RelayMode:       relayconstant.RelayModeRealtime,
			OriginModelName: "m",
			RequestURLPath:  "/v1/realtime",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       baseServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               "sk-ws-secret",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pWSCrossSSRF.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		aWS2 := &Adaptor{}
		aWS2.Init(infoWS2)
		_, wsErr = channel.DoWssRequest(aWS2, cWS2, infoWS2, nil)
		require.Error(t, wsErr)
		require.ErrorAs(t, wsErr, &apiErr)
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Zero(t, wsHits.Load())

		// 4c. Same-origin WS with plugin_credential line clears info.ApiKey before header overrides.
		pWSSame, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "ws-same-cred", name: "WS Same Cred", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/realtime", upstream_path: "/v1/realtime"}],
};
`, jsplugin.Options{})
		require.NoError(t, err)

		credLine, err := (jsplugin.Credential{
			Plugin:  "ws-same-cred",
			Data:    []byte(`{"secret":"do-not-leak-raw-json"}`),
			Headers: map[string]string{"Authorization": "Bearer cred-token"},
		}).Line()
		require.NoError(t, err)

		cWS3, _ := gin.CreateTestContext(httptest.NewRecorder())
		cWS3.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		common.SetContextKey(cWS3, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: pWSSame})
		infoWS3 := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIRealtime,
			RelayMode:       relayconstant.RelayModeRealtime,
			OriginModelName: "m",
			RequestURLPath:  "/v1/realtime",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       wsServer.URL,
				UpstreamModelName:    "m",
				ApiKey:               credLine,
				HeadersOverride:      map[string]any{"X-Custom-Key": "prefix-{api_key}"},
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pWSSame.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		aWS3 := &Adaptor{}
		aWS3.Init(infoWS3)
		conn, wsErr := channel.DoWssRequest(aWS3, cWS3, infoWS3, nil)
		require.NoError(t, wsErr)
		require.NotNil(t, conn)
		_ = conn.Close()
		assert.EqualValues(t, 1, wsHits.Load())
		assert.Equal(t, "prefix-", wsSeenOverrideHeader, "raw plugin_credential JSON must never leak into {api_key} header override")
		assert.Equal(t, credLine, infoWS3.ApiKey, "info.ApiKey must be restored after DoWssRequest")
	})

	t.Run("management follows same-origin 3xx redirects with preserved auth headers", func(t *testing.T) {
		var seenModelsAuth, seenBalanceAuth string
		var sameHostServer *httptest.Server
		sameHostServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/models":
				http.Redirect(w, r, "/v2/models", http.StatusFound)
			case "/v2/models":
				seenModelsAuth = r.Header.Get("X-Api-Key")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"redirected-model"}]}`))
			case "/balance":
				http.Redirect(w, r, "/v2/balance", http.StatusTemporaryRedirect)
			case "/v2/balance":
				seenBalanceAuth = r.Header.Get("X-Api-Key")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"usd":42.5}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(sameHostServer.Close)

		pSameOrigin3xx, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "mgmt-same-origin-3xx", name: "Same Origin 3xx", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/models", upstream_path: "/models", auth: {type: "header", name: "X-Api-Key", value: "{api_key}"}}],
};
export function buildBalanceRequest() { return {path: "/balance"}; }
export function parseBalance(ctx, res) {
  if (res.status !== 200) return {error: "status " + res.status};
  return {amount: JSON.parse(res.body).usd, currency: "USD"};
}
`, jsplugin.Options{})
		require.NoError(t, err)

		info := &relaycommon.RelayInfo{
			RelayFormat:    types.RelayFormatOpenAI,
			RequestURLPath: dto.AdvancedCustomModelListPath,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       sameHostServer.URL,
				ApiKey:               "sk-same-origin-3xx",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: pSameOrigin3xx.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		modelsBody, err := FetchModelList(context.Background(), pSameOrigin3xx, info, ManagementClient{
			Override: func(h http.Header, k string) error { h.Set("X-Api-Key", k); return nil },
		})
		require.NoError(t, err)
		assert.Contains(t, string(modelsBody), "redirected-model")
		assert.Equal(t, "sk-same-origin-3xx", seenModelsAuth)

		bal, err := QueryBalance(context.Background(), pSameOrigin3xx, info, ManagementClient{
			Override: func(h http.Header, k string) error { h.Set("X-Api-Key", k); return nil },
		})
		require.NoError(t, err)
		require.NotNil(t, bal.Amount)
		assert.InDelta(t, 42.5, *bal.Amount, 1e-9)
		assert.Equal(t, "sk-same-origin-3xx", seenBalanceAuth)
	})

	t.Run("Adaptor.DoResponse does not leak a.tools on pre-output failover error", func(t *testing.T) {
		p, err := jsplugin.NewRegistry().Register(`
export const meta = {
  apiVersion: 1, key: "tools-pre-output-failover", name: "Tools Failover", version: "1.0.0", author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}],
};
`, jsplugin.Options{})
		require.NoError(t, err)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			OriginModelName: "m",
			RequestURLPath:  "/v1/chat/completions",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          constant.ChannelTypeTaskPlugin,
				ChannelBaseUrl:       "http://127.0.0.1:1",
				UpstreamModelName:    "m",
				ApiKey:               "sk-test",
				ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: p.Meta.ChannelRelayConfig(nil, nil)},
			},
		}
		a := &Adaptor{}
		a.Init(info)
		a.addTools(map[string]int{"web_search": 2})

		// Malformed upstream JSON causes DoResponse error with SendResponseCount == 0.
		badResp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{invalid-json`)),
		}
		_, respErr := a.DoResponse(c, badResp, info)
		require.NotNil(t, respErr)
		assert.Zero(t, info.SendResponseCount)
		assert.Nil(t, info.ResponsesUsageInfo, "pre-output failover must not commit a.tools")

		// Once partial output has been sent (SendResponseCount > 0), a.tools is committed even on error.
		info.SendResponseCount = 1
		badResp2 := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{invalid-json`)),
		}
		_, respErr2 := a.DoResponse(c, badResp2, info)
		require.NotNil(t, respErr2)
		require.NotNil(t, info.ResponsesUsageInfo)
		require.NotNil(t, info.ResponsesUsageInfo.BuiltInTools["web_search"])
		assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools["web_search"].CallCount)
	})
}
