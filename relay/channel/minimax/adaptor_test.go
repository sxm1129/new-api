package minimax

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMiniMaxChatRejectsBusinessFailureBeforeSettlement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}
	for _, tc := range []struct {
		name       string
		body       string
		statusCode int
		wantErr    bool
	}{
		{name: "unknown video model", body: `{"base_resp":{"status_code":2013,"status_msg":"unknown model 'minimax-h3-highspeed'"}}`, statusCode: http.StatusOK, wantErr: true},
		{name: "explicit success stays available", body: `{"choices":[{"message":{"content":"ok"}}],"base_resp":{"status_code":0}}`, statusCode: http.StatusOK},
		{name: "ordinary chat without base_resp stays available", body: `{"choices":[{"message":{"content":"ok"}}]}`, statusCode: http.StatusOK},
		{name: "transport failure is unchanged", body: `{"base_resp":{"status_code":2013,"status_msg":"unknown model"}}`, statusCode: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "MiniMax-M2"}}
			resp := &http.Response{StatusCode: tc.statusCode, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}
			_, apiErr := adaptor.DoResponse(ctx, resp, info)
			if tc.wantErr {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
				assert.Contains(t, apiErr.Err.Error(), "unknown model")
				assert.False(t, ctx.Writer.Written())
				return
			}
			if tc.statusCode == http.StatusOK {
				require.Nil(t, apiErr)
			} else if apiErr != nil {
				assert.NotContains(t, apiErr.Err.Error(), "unknown model")
			}
		})
	}
}

type trackingReadCloser struct {
	reader io.Reader
	closed atomic.Bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	if closer, ok := r.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

type errReader struct {
	err error
}

func (r errReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestMiniMaxChatBaseRespErrorStreamingAndBodyLimits(t *testing.T) {
	t.Run("text/event-stream returns immediately without reading or closing body", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		body := &trackingReadCloser{reader: pr}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
			Body:       body,
		}
		done := make(chan *types.NewAPIError, 1)
		go func() {
			done <- miniMaxChatBaseRespError(resp)
		}()
		select {
		case apiErr := <-done:
			require.Nil(t, apiErr)
		case <-time.After(2 * time.Second):
			t.Fatal("miniMaxChatBaseRespError blocked on text/event-stream body")
		}
		assert.False(t, body.closed.Load())
		assert.Same(t, body, resp.Body)
		require.NoError(t, resp.Body.Close())
		assert.True(t, body.closed.Load())
	})

	t.Run("empty content-type SSE passes through without waiting for EOF", func(t *testing.T) {
		pr, pw := io.Pipe()
		body := &trackingReadCloser{reader: pr}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       body,
		}
		const firstChunk = "data: {\"choices\":[]}\n\n"
		const secondChunk = "data: [DONE]\n\n"
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			_, _ = io.WriteString(pw, firstChunk)
		}()
		done := make(chan *types.NewAPIError, 1)
		go func() {
			done <- miniMaxChatBaseRespError(resp)
		}()
		select {
		case apiErr := <-done:
			require.Nil(t, apiErr)
		case <-time.After(2 * time.Second):
			t.Fatal("miniMaxChatBaseRespError blocked waiting for EOF on SSE stream without Content-Type")
		}
		<-writerDone
		assert.False(t, body.closed.Load())
		go func() {
			_, _ = io.WriteString(pw, secondChunk)
			_ = pw.Close()
		}()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, firstChunk+secondChunk, string(got))
		require.NoError(t, resp.Body.Close())
		assert.True(t, body.closed.Load())
	})

	t.Run("streaming request with application/json base_resp error rejects and closes original body", func(t *testing.T) {
		body := &trackingReadCloser{reader: strings.NewReader(`{"base_resp":{"status_code":2013,"status_msg":"unknown model"}}`)}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
			Body:       body,
		}
		apiErr := miniMaxChatBaseRespError(resp)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		assert.Contains(t, apiErr.Err.Error(), "unknown model")
		assert.True(t, body.closed.Load())
	})

	t.Run("oversized body passes through untruncated and closes only with downstream close", func(t *testing.T) {
		payload := `{"choices":[{"message":{"content":"` + strings.Repeat("a", maxMiniMaxErrorProbeBytes+128) + `"}}]}`
		body := &trackingReadCloser{reader: strings.NewReader(payload)}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		}
		apiErr := miniMaxChatBaseRespError(resp)
		require.Nil(t, apiErr)
		assert.False(t, body.closed.Load())
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, string(got))
		require.NoError(t, resp.Body.Close())
		assert.True(t, body.closed.Load())
	})

	t.Run("read error closes original body", func(t *testing.T) {
		body := &trackingReadCloser{reader: errReader{err: errors.New("boom")}}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		}
		apiErr := miniMaxChatBaseRespError(resp)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodeReadResponseBodyFailed, apiErr.GetErrorCode())
		assert.True(t, body.closed.Load())
	})

	t.Run("normal JSON closes original body and remains readable", func(t *testing.T) {
		payload := `{"choices":[{"message":{"content":"ok"}}],"base_resp":{"status_code":0}}`
		body := &trackingReadCloser{reader: strings.NewReader(payload)}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		}
		apiErr := miniMaxChatBaseRespError(resp)
		require.Nil(t, apiErr)
		assert.True(t, body.closed.Load())
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, string(got))
	})
}

func TestGetRequestURLForImageGeneration(t *testing.T) {
	t.Parallel()

	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl: "https://api.minimax.chat",
		},
	}

	got, err := GetRequestURL(info)
	if err != nil {
		t.Fatalf("GetRequestURL returned error: %v", err)
	}

	want := "https://api.minimax.chat/v1/image_generation"
	if got != want {
		t.Fatalf("GetRequestURL() = %q, want %q", got, want)
	}
}

func TestConvertImageRequest(t *testing.T) {
	t.Parallel()

	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeImagesGenerations,
		OriginModelName: "image-01",
	}
	request := dto.ImageRequest{
		Model:          "image-01",
		Prompt:         "a red fox in snowfall",
		Size:           "1536x1024",
		ResponseFormat: "url",
		N:              uintPtr(2),
	}

	got, err := adaptor.ConvertImageRequest(gin.CreateTestContextOnly(httptest.NewRecorder(), gin.New()), info, request)
	if err != nil {
		t.Fatalf("ConvertImageRequest returned error: %v", err)
	}

	body, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("json.Unmarshal returned error: %v", err)
	}

	if payload["model"] != "image-01" {
		t.Fatalf("model = %#v, want %q", payload["model"], "image-01")
	}
	if payload["prompt"] != request.Prompt {
		t.Fatalf("prompt = %#v, want %q", payload["prompt"], request.Prompt)
	}
	if payload["n"] != float64(2) {
		t.Fatalf("n = %#v, want 2", payload["n"])
	}
	if payload["aspect_ratio"] != "3:2" {
		t.Fatalf("aspect_ratio = %#v, want %q", payload["aspect_ratio"], "3:2")
	}
	if payload["response_format"] != "url" {
		t.Fatalf("response_format = %#v, want %q", payload["response_format"], "url")
	}
}

func TestDoResponseForImageGeneration(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		StartTime: time.Unix(1700000000, 0),
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       httptest.NewRecorder().Result().Body,
	}
	resp.Body = ioNopCloser(`{"data":{"image_urls":["https://example.com/minimax.png"]}}`)

	adaptor := &Adaptor{}
	usage, err := adaptor.DoResponse(c, resp, info)
	if err != nil {
		t.Fatalf("DoResponse returned error: %v", err)
	}
	if usage == nil {
		t.Fatalf("DoResponse returned nil usage")
	}

	body := recorder.Body.String()
	if !strings.Contains(body, `"url":"https://example.com/minimax.png"`) {
		t.Fatalf("response body = %s, want OpenAI image response with image URL", body)
	}
	if strings.Contains(body, `"image_urls"`) {
		t.Fatalf("response body = %s, should not expose raw MiniMax image_urls payload", body)
	}
}

type nopReadCloser struct {
	*strings.Reader
}

func (n nopReadCloser) Close() error {
	return nil
}

func ioNopCloser(body string) nopReadCloser {
	return nopReadCloser{Reader: strings.NewReader(body)}
}

func uintPtr(v uint) *uint {
	return &v
}

func TestConvertAudioRequestProtectsTextAndModelFromMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeAudioSpeech,
		OriginModelName: "speech-01-turbo",
	}

	t.Run("allows benign metadata fields while keeping protected model and text", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		reader, err := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{
			Model:          "speech-01-turbo",
			Input:          "hello",
			Voice:          "male-qn-qingse",
			ResponseFormat: "mp3",
			Metadata:       json.RawMessage(`{"language_boost":"English","subtitle_enable":true}`),
		})
		require.NoError(t, err)
		raw, err := io.ReadAll(reader)
		require.NoError(t, err)
		var out MiniMaxTTSRequest
		require.NoError(t, common.Unmarshal(raw, &out))
		assert.Equal(t, "speech-01-turbo", out.Model)
		assert.Equal(t, "hello", out.Text)
		assert.Equal(t, "English", out.LanguageBoost)
		require.NotNil(t, out.SubtitleEnable)
		assert.True(t, *out.SubtitleEnable)
		assert.Nil(t, out.VoiceSetting.Speed)

		zeroReader, zeroErr := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{
			Model:          "speech-01-turbo",
			Input:          "hello",
			Voice:          "male-qn-qingse",
			ResponseFormat: "mp3",
			Speed:          common.GetPointer(0.0),
			Metadata:       json.RawMessage(`{"subtitle_enable":false}`),
		})
		require.NoError(t, zeroErr)
		zeroRaw, zeroErr := io.ReadAll(zeroReader)
		require.NoError(t, zeroErr)
		assert.Contains(t, string(zeroRaw), `"subtitle_enable":false`)
		assert.Contains(t, string(zeroRaw), `"speed":0`)
	})

	for _, tc := range []struct {
		name     string
		metadata string
	}{
		{name: "text overwrite", metadata: `{"text":"spoofed 500k payload"}`},
		{name: "TEXT case-folded overwrite", metadata: `{"TEXT":"spoofed"}`},
		{name: "model overwrite", metadata: `{"model":"speech-02-hd"}`},
		{name: "Model case-folded overwrite", metadata: `{"Model":"speech-02-hd"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			_, err := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{
				Model:    "speech-01-turbo",
				Input:    "a",
				Metadata: json.RawMessage(tc.metadata),
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "protected")
		})
	}
}

func TestMiniMaxGetRequestURLRouting(t *testing.T) {
	tests := []struct {
		name string
		info *relaycommon.RelayInfo
		want string
	}{
		{
			name: "claude falls back to default MiniMax base URL",
			info: &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatClaude,
				ChannelMeta: &relaycommon.ChannelMeta{},
			},
			want: "https://api.minimax.chat/anthropic/v1/messages",
		},
		{
			name: "H3-Image generations routes to OpenAI-compatible path",
			info: &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeImagesGenerations,
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelBaseUrl:    "https://api.minimaxi.com",
					UpstreamModelName: "MiniMax-H3-Image-Highspeed",
				},
			},
			want: "https://api.minimaxi.com/v1/images/generations",
		},
		{
			name: "H3-Image edits routes to OpenAI-compatible edits path",
			info: &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeImagesEdits,
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelBaseUrl:    "https://api.minimaxi.com",
					UpstreamModelName: "minimax-h3-image",
				},
			},
			want: "https://api.minimaxi.com/v1/images/edits",
		},
		{
			name: "legacy image-01 stays on /v1/image_generation",
			info: &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeImagesGenerations,
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelBaseUrl:    "https://api.minimaxi.com",
					UpstreamModelName: "image-01",
				},
			},
			want: "https://api.minimaxi.com/v1/image_generation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetRequestURL(tt.info)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMiniMaxH3ImageConvertAndValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	t.Run("preserves whitelisted Extra including explicit false and zero seed", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{
				UpstreamModelName: "minimax-h3-image",
			},
		}
		req := dto.ImageRequest{
			Model:  "minimax-h3-image",
			Prompt: "a cat",
			N:      uintPtr(2),
			Extra: map[string]json.RawMessage{
				"aspect_ratio":     json.RawMessage(`"16:9"`),
				"prompt_optimizer": json.RawMessage(`false`),
				"aigc_watermark":   json.RawMessage(`false`),
				"seed":             json.RawMessage(`0`),
				"area":             json.RawMessage(`{"x":1}`),
				"unknown_field":    json.RawMessage(`"drop-me"`),
			},
		}

		converted, err := adaptor.ConvertImageRequest(c, info, req)
		require.NoError(t, err)
		raw, err := common.Marshal(converted)
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, common.Unmarshal(raw, &out))
		assert.Equal(t, "minimax-h3-image", out["model"])
		assert.Equal(t, float64(2), out["n"])
		assert.Equal(t, "16:9", out["aspect_ratio"])
		assert.Equal(t, false, out["prompt_optimizer"])
		assert.Equal(t, false, out["aigc_watermark"])
		assert.Equal(t, float64(0), out["seed"])
		assert.Contains(t, out, "area")
		assert.NotContains(t, out, "unknown_field")
	})

	t.Run("rejects n exceeding MaxImageN and ref images exceeding 16", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "minimax-h3-image"},
		}

		_, err := adaptor.ConvertImageRequest(c, info, dto.ImageRequest{
			Model:  "minimax-h3-image",
			Prompt: "a cat",
			N:      uintPtr(dto.MaxImageN + 1),
		})
		require.Error(t, err)

		refs := make([]string, 17)
		for i := range refs {
			refs[i] = fmt.Sprintf("https://example.com/%d.png", i)
		}
		refsJSON, err := common.Marshal(refs)
		require.NoError(t, err)
		_, err = adaptor.ConvertImageRequest(c, info, dto.ImageRequest{
			Model:  "minimax-h3-image",
			Prompt: "a cat",
			Images: json.RawMessage(refsJSON),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "16")
	})

	t.Run("rejects stream=true on both H3 and legacy image models", func(t *testing.T) {
		streamTrue := true
		for _, modelName := range []string{"minimax-h3-image", "image-01"} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
			c.Request.Header.Set("Content-Type", "application/json")
			info := &relaycommon.RelayInfo{
				RelayMode:   relayconstant.RelayModeImagesGenerations,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: modelName},
			}
			_, err := adaptor.ConvertImageRequest(c, info, dto.ImageRequest{
				Model:  modelName,
				Prompt: "a cat",
				Stream: &streamTrue,
			})
			require.Error(t, err)
			var apiErr *types.NewAPIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			assert.True(t, types.IsSkipRetryError(apiErr))
		}
	})

	t.Run("multipart edits parses and validates n and image count without mutating client Content-Type and escapes disposition", func(t *testing.T) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("model", "client-alias"))
		require.NoError(t, writer.WriteField("prompt", "edit sky"))
		require.NoError(t, writer.WriteField("n", "2"))
		part, err := writer.CreateFormFile("image", "src\"bad\r\nX-Inject: 1.png")
		require.NoError(t, err)
		_, err = part.Write([]byte("png-bytes"))
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		origContentType := writer.FormDataContentType()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body.Bytes()))
		c.Request.Header.Set("Content-Type", origContentType)
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesEdits,
			ChannelMeta: &relaycommon.ChannelMeta{
				UpstreamModelName: "minimax-h3-image",
				ApiKey:            "sk-mm",
			},
		}

		converted, err := adaptor.ConvertImageRequest(c, info, dto.ImageRequest{Model: "minimax-h3-image", Prompt: "edit sky"})
		require.NoError(t, err)
		buf, ok := converted.(*bytes.Buffer)
		require.True(t, ok)
		assert.Contains(t, buf.String(), "minimax-h3-image")
		assert.NotContains(t, buf.String(), "\r\nX-Inject: 1")
		assert.Equal(t, origContentType, c.Request.Header.Get("Content-Type"), "must not corrupt client request Content-Type across retries")

		outboundHeader := http.Header{}
		require.NoError(t, adaptor.SetupRequestHeader(c, &outboundHeader, info))
		assert.Contains(t, outboundHeader.Get("Content-Type"), "multipart/form-data")
		assert.NotEqual(t, origContentType, outboundHeader.Get("Content-Type"))
	})
}

func TestMiniMaxImageDoResponseAndBillingCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	t.Run("H3-Image base_resp error returns error without writing 200", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "minimax-h3-image"},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(`{"base_resp":{"status_code":1004,"status_msg":"invalid prompt"}}`),
		}

		usage, apiErr := adaptor.DoResponse(c, resp, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.False(t, c.Writer.Written())
	})

	t.Run("H3-Image empty data returns error to avoid zero-delivery charge", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesEdits,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "minimax-h3-image"},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(`{"data":[{"revised_prompt":"no payload"}]}`),
		}

		usage, apiErr := adaptor.DoResponse(c, resp, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.False(t, c.Writer.Written())
	})

	t.Run("H3-Image updates delivered image count", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "minimax-h3-image"},
		}
		info.PriceData.UsePrice = true
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       ioNopCloser(`{"data":[{"url":"https://example.com/1.png"},{"url":"https://example.com/2.png"}]}`),
		}

		usage, apiErr := adaptor.DoResponse(c, resp, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 2.0, info.PriceData.OtherRatios()["n"])
	})

	t.Run("H3-Image error object without type still surfaces upstream error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "minimax-h3-image"},
		}
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     make(http.Header),
			Body:       ioNopCloser(`{"error":{"message":"invalid aspect ratio","code":"invalid_param"}}`),
		}

		usage, apiErr := adaptor.DoResponse(c, resp, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.Contains(t, apiErr.Error(), "invalid aspect ratio")
	})

	t.Run("legacy image-01 rejects empty data and counts dual url+b64 as max(urls, b64s)", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesGenerations,
			StartTime: time.Unix(1700000000, 0),
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(`{"data":{"image_urls":[]}}`),
		}
		_, apiErr := adaptor.DoResponse(c, resp, info)
		require.NotNil(t, apiErr)
		assert.False(t, c.Writer.Written())

		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		info2 := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesGenerations,
			StartTime: time.Unix(1700000000, 0),
		}
		info2.PriceData.UsePrice = true
		resp2 := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(`{"data":{"image_urls":["https://example.com/1.png"],"image_base64":["aGVsbG8="]}}`),
		}
		_, apiErr2 := adaptor.DoResponse(c2, resp2, info2)
		require.Nil(t, apiErr2)
		assert.Equal(t, 1.0, info2.PriceData.OtherRatios()["n"])
	})
}

func TestMiniMaxClaudeHeadersAndTTSResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adaptor := &Adaptor{}

	t.Run("Claude SetupRequestHeader sets anthropic-version and forwards anthropic-beta", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Request.Header.Set("anthropic-beta", "prompt-caching-2024-07-31")
		header := http.Header{}
		info := &relaycommon.RelayInfo{
			RelayFormat: types.RelayFormatClaude,
			ChannelMeta: &relaycommon.ChannelMeta{ApiKey: "sk-mm"},
		}

		require.NoError(t, adaptor.SetupRequestHeader(c, &header, info))
		assert.Equal(t, "Bearer sk-mm", header.Get("Authorization"))
		assert.Equal(t, "2023-06-01", header.Get("anthropic-version"))
		assert.Equal(t, "prompt-caching-2024-07-31", header.Get("anthropic-beta"))
	})

	t.Run("TTS prefers UpstreamModelName when ChannelMeta is present", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{
			RelayMode:       relayconstant.RelayModeAudioSpeech,
			OriginModelName: "speech-alias",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "speech-02-hd"},
		}
		reader, err := adaptor.ConvertAudioRequest(c, info, dto.AudioRequest{
			Model: "speech-alias",
			Input: "hello",
		})
		require.NoError(t, err)
		raw, err := io.ReadAll(reader)
		require.NoError(t, err)
		var out MiniMaxTTSRequest
		require.NoError(t, common.Unmarshal(raw, &out))
		assert.Equal(t, "speech-02-hd", out.Model)
	})

	t.Run("TTS response uses requested format content type and saturates usage_characters", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeAudioSpeech,
			Request:   &dto.AudioRequest{ResponseFormat: "wav"},
		}
		audioHex := hex.EncodeToString([]byte("RIFFfakewav"))
		body := fmt.Sprintf(`{"data":{"audio":"%s","status":2},"extra_info":{"usage_characters":999999999999},"base_resp":{"status_code":0}}`, audioHex)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(body),
		}

		usageAny, apiErr := handleTTSResponse(c, resp, info)
		require.Nil(t, apiErr)
		usage, ok := usageAny.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, "audio/wav", recorder.Header().Get("Content-Type"))
		assert.Equal(t, common.MaxQuota, usage.PromptTokens)
		assert.Equal(t, common.MaxQuota, usage.TotalTokens)
		require.NotNil(t, info.QuotaClamp)
		assert.Equal(t, common.QuotaClampOverflow, info.QuotaClamp.Kind)
	})

	t.Run("TTS response populates PromptTokens from UsageCharacters or falls back on CountToken=false", func(t *testing.T) {
		audioHex := hex.EncodeToString([]byte("mp3bytes"))

		// 1. UsageCharacters > 0 populates both PromptTokens and TotalTokens
		rec1 := httptest.NewRecorder()
		c1, _ := gin.CreateTestContext(rec1)
		info1 := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeAudioSpeech,
			Request:   &dto.AudioRequest{Model: "speech-01-turbo", Input: "hi"},
		}
		info1.SetEstimatePromptTokens(2)
		resp1 := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(fmt.Sprintf(`{"data":{"audio":"%s","status":2},"extra_info":{"usage_characters":42},"base_resp":{"status_code":0}}`, audioHex)),
		}
		usageAny1, apiErr1 := handleTTSResponse(c1, resp1, info1)
		require.Nil(t, apiErr1)
		usage1, ok := usageAny1.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 42, usage1.PromptTokens)
		assert.Equal(t, 42, usage1.TotalTokens)

		// 2. UsageCharacters == 0 and EstimatePromptTokens == 0 falls back to CountRequestToken
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info2 := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeAudioSpeech,
			RelayFormat: types.RelayFormatOpenAIAudio,
			Request:     &dto.AudioRequest{Model: "speech-01-turbo", Input: "hello world"},
		}
		info2.SetEstimatePromptTokens(0)
		resp2 := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       ioNopCloser(fmt.Sprintf(`{"data":{"audio":"%s","status":2},"extra_info":{"usage_characters":0},"base_resp":{"status_code":0}}`, audioHex)),
		}
		usageAny2, apiErr2 := handleTTSResponse(c2, resp2, info2)
		require.Nil(t, apiErr2)
		usage2, ok := usageAny2.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 11, usage2.PromptTokens)
		assert.Equal(t, 11, usage2.TotalTokens)
	})

	t.Run("TTS SetupRequestHeader forces application/json for multipart /v1/audio/speech", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		c.Request.Header.Set("Content-Type", "multipart/form-data; boundary=client-boundary")
		header := http.Header{}
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeAudioSpeech,
			ChannelMeta: &relaycommon.ChannelMeta{ApiKey: "sk-mm"},
		}
		require.NoError(t, adaptor.SetupRequestHeader(c, &header, info))
		assert.Equal(t, "application/json", header.Get("Content-Type"))
	})
}
