package openai

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/ext/maas"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConvertImageEditRequestMultipart verifies that ConvertImageRequest
// re-serializes multipart image edit requests with all fields (including
// stream) and the file intact, both when the form was already parsed and when
// it must be re-parsed from the reusable body.
func TestConvertImageEditRequestMultipart(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newMultipartContext := func(t *testing.T, prompt string) *gin.Context {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("model", "gpt-image-1"))
		require.NoError(t, writer.WriteField("prompt", prompt))
		require.NoError(t, writer.WriteField("stream", "true"))
		require.NoError(t, writer.WriteField("partial_images", "3"))
		part, err := writer.CreateFormFile("image", "input.png")
		require.NoError(t, err)
		_, err = part.Write([]byte("fake image"))
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("complexity", "low"))
		for _, name := range []string{"mask", "markup"} {
			part, err := writer.CreateFormFile(name, name+".png")
			require.NoError(t, err)
			_, err = part.Write([]byte("fake " + name))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
		c.Request.Header.Set("Content-Type", writer.FormDataContentType())
		return c
	}

	convertAndReplay := func(t *testing.T, c *gin.Context, prompt string) {
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesEdits,
		}
		request := dto.ImageRequest{
			Model:  "gpt-image-1",
			Prompt: prompt,
			Stream: common.GetPointer(true),
		}

		converted, err := (&Adaptor{}).ConvertImageRequest(c, info, request)
		require.NoError(t, err)
		convertedBody, ok := converted.(*bytes.Buffer)
		require.True(t, ok)

		replayedRequest := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(convertedBody.Bytes()))
		replayedRequest.Header.Set("Content-Type", c.Request.Header.Get("Content-Type"))
		require.NoError(t, replayedRequest.ParseMultipartForm(32<<20))

		require.Equal(t, "gpt-image-1", replayedRequest.PostForm.Get("model"))
		require.Equal(t, prompt, replayedRequest.PostForm.Get("prompt"))
		require.Equal(t, "true", replayedRequest.PostForm.Get("stream"))
		require.Equal(t, "3", replayedRequest.PostForm.Get("partial_images"))
		require.Len(t, replayedRequest.MultipartForm.File["image"], 1)
		require.Equal(t, "low", replayedRequest.PostForm.Get("complexity"))
		require.Len(t, replayedRequest.MultipartForm.File["mask"], 1)
		require.Len(t, replayedRequest.MultipartForm.File["markup"], 1)

		file, err := replayedRequest.MultipartForm.File["image"][0].Open()
		require.NoError(t, err)
		defer file.Close()
		fileBytes, err := io.ReadAll(file)
		require.NoError(t, err)
		require.Equal(t, []byte("fake image"), fileBytes)
	}

	t.Run("with pre-parsed form", func(t *testing.T) {
		prompt := "edit this image"
		c := newMultipartContext(t, prompt)
		require.NoError(t, c.Request.ParseMultipartForm(32<<20))

		convertAndReplay(t, c, prompt)
	})

	t.Run("re-parses reusable body when form is missing", func(t *testing.T) {
		prompt := "edit without pre-parsed form"
		c := newMultipartContext(t, prompt)

		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		c.Request.Body = io.NopCloser(storage)
		c.Request.MultipartForm = nil
		c.Request.PostForm = nil

		convertAndReplay(t, c, prompt)
	})

	t.Run("rejects duplicate scalar multipart fields while allowing array image files", func(t *testing.T) {
		for _, dupKey := range []string{"model", "n", "parameters", "quality", "size", "response_format", "stream", "background", "output_format", "moderation", "input_fidelity"} {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			require.NoError(t, writer.WriteField("model", "gpt-image-1"))
			require.NoError(t, writer.WriteField("prompt", "edit"))
			if dupKey == "model" {
				require.NoError(t, writer.WriteField("model", "gpt-image-2"))
			} else {
				require.NoError(t, writer.WriteField(dupKey, "1"))
				require.NoError(t, writer.WriteField(dupKey, "4"))
			}
			part, err := writer.CreateFormFile("image[]", "a.png")
			require.NoError(t, err)
			_, err = part.Write([]byte("img-a"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
			c.Request.Header.Set("Content-Type", writer.FormDataContentType())

			info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesEdits}
			_, err = (&Adaptor{}).ConvertImageRequest(c, info, dto.ImageRequest{Model: "gpt-image-1"})
			require.Error(t, err, dupKey)
			var apiErr *types.NewAPIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			assert.Contains(t, err.Error(), dupKey)
		}

		var okBody bytes.Buffer
		okWriter := multipart.NewWriter(&okBody)
		require.NoError(t, okWriter.WriteField("model", "gpt-image-1"))
		require.NoError(t, okWriter.WriteField("n", "1"))
		for _, fname := range []string{"a.png", "b.png"} {
			part, err := okWriter.CreateFormFile("image[]", fname)
			require.NoError(t, err)
			_, err = part.Write([]byte("img-" + fname))
			require.NoError(t, err)
		}
		require.NoError(t, okWriter.Close())

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &okBody)
		c.Request.Header.Set("Content-Type", okWriter.FormDataContentType())
		converted, err := (&Adaptor{}).ConvertImageRequest(c, &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesEdits}, dto.ImageRequest{Model: "gpt-image-1"})
		require.NoError(t, err)
		require.NotNil(t, converted)
	})
}

type failingReadCloser struct{}

func (failingReadCloser) Read([]byte) (int, error) { return 0, errors.New("mid-stream read failure") }
func (failingReadCloser) Close() error             { return nil }

func TestConvertOpenAIRequestKeepsExplicitIncludeUsageForOpenRouterAndXinference(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, channelType := range []int{constant.ChannelTypeOpenRouter, constant.ChannelTypeXinference} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		includeUsage := true
		req := &dto.GeneralOpenAIRequest{
			Model:         "m",
			Messages:      []dto.Message{{Role: "user", Content: "hi"}},
			StreamOptions: &dto.StreamOptions{IncludeUsage: &includeUsage},
		}
		info := &relaycommon.RelayInfo{
			OriginModelName: "m",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:       channelType,
				UpstreamModelName: "m",
			},
		}
		converted, err := (&Adaptor{}).ConvertOpenAIRequest(c, info, req)
		require.NoError(t, err)
		chat, ok := converted.(*dto.GeneralOpenAIRequest)
		require.True(t, ok)
		require.NotNil(t, chat.StreamOptions, "channel type %d", channelType)
		require.NotNil(t, chat.StreamOptions.IncludeUsage, "channel type %d", channelType)
		assert.True(t, *chat.StreamOptions.IncludeUsage)
	}
}

func TestOpenaiAdaptorMaaSMaxTokensAndAudioHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("maas ConvertOpenAIRequest does not promote max_tokens when max_completion_tokens is zero", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set("maas_admitted_operation", &maas.AdmittedLanguageOperation{Operation: maas.Operation{ID: 1}})

		zero := uint(0)
		big := uint(64000)
		req := &dto.GeneralOpenAIRequest{
			Model:               "gpt-5",
			MaxCompletionTokens: &zero,
			MaxTokens:           &big,
			Messages:            []dto.Message{{Role: "user", Content: "hi"}},
		}
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-5",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:       constant.ChannelTypeOpenAI,
				UpstreamModelName: "gpt-5",
			},
		}
		_, err := (&Adaptor{}).ConvertOpenAIRequest(c, info, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max_completion_tokens must be greater than 0")
	})

	t.Run("OpenaiTTSHandler returns error instead of billing full chars on body read failure", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioSpeech}
		info.SetEstimatePromptTokens(5000)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/mpeg"}},
			Body:       failingReadCloser{},
		}

		usage, apiErr := OpenaiTTSHandler(c, resp, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.False(t, c.Writer.Written(), "must not commit 200 OK header before body read succeeds")
	})

	t.Run("OpenaiSTTHandler extracts upstream duration from verbose_json and usage.seconds", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			want float64
		}{
			{
				name: "verbose_json duration",
				body: `{"task":"transcribe","duration":42.3,"text":"hello"}`,
				want: 42.3,
			},
			{
				name: "usage duration seconds",
				body: `{"text":"hello","usage":{"type":"duration","seconds":18.75}}`,
				want: 18.75,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
				info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioTranscription}
				info.SetEstimatePromptTokens(10)
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}

				apiErr, usage := OpenaiSTTHandler(c, resp, info, "verbose_json")
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				got, exists := c.Get(service.MaaSUpstreamAudioDurationContextKey)
				require.True(t, exists)
				assert.InDelta(t, tc.want, got.(float64), 1e-6)
			})
		}
	})
}

func TestApplyUsagePostProcessingOpenAIAndNewAPICachedTokens(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		usage       dto.Usage
		body        string
		wantCached  int
	}{
		{
			name:        "newapi extracts prompt_cache_hit_tokens from struct",
			channelType: constant.ChannelTypeNewAPI,
			usage:       dto.Usage{PromptCacheHitTokens: 120},
			wantCached:  120,
		},
		{
			name:        "newapi extracts input_tokens_details cached_tokens",
			channelType: constant.ChannelTypeNewAPI,
			usage:       dto.Usage{InputTokensDetails: &dto.InputTokenDetails{CachedTokens: 256}},
			wantCached:  256,
		},
		{
			name:        "openai extracts flat usage.cached_tokens from body",
			channelType: constant.ChannelTypeOpenAI,
			body:        `{"usage":{"prompt_tokens":500,"cached_tokens":300}}`,
			wantCached:  300,
		},
		{
			name:        "openai preserves llama.cpp timings.cache_n fallback",
			channelType: constant.ChannelTypeOpenAI,
			body:        `{"usage":{"prompt_tokens":500},"timings":{"cache_n":42}}`,
			wantCached:  42,
		},
		{
			name:        "existing prompt_tokens_details.cached_tokens is never overwritten",
			channelType: constant.ChannelTypeNewAPI,
			usage: dto.Usage{
				PromptTokensDetails:  dto.InputTokenDetails{CachedTokens: 99},
				PromptCacheHitTokens: 500,
			},
			wantCached: 99,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: tt.channelType},
			}
			u := tt.usage
			applyUsagePostProcessing(info, &u, []byte(tt.body))
			assert.Equal(t, tt.wantCached, u.PromptTokensDetails.CachedTokens)
		})
	}
}

func TestOpenaiAudioDurationAndFormatInference(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("TTS infers pcm format from Content-Type when ResponseFormat is empty", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeAudioSpeech,
			Request:   &dto.AudioRequest{Model: "tts-1", Input: "hello"},
		}
		info.SetEstimatePromptTokens(5)
		// 48000 bytes of 24kHz 16-bit mono PCM = 1 second -> ceil(1)/60*1000 = 17 tokens
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/pcm; rate=24000"}},
			Body:       io.NopCloser(bytes.NewReader(make([]byte, 48000))),
		}

		usage, apiErr := OpenaiTTSHandler(c, resp, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 17, usage.CompletionTokens)
		assert.Equal(t, 22, usage.TotalTokens)
	})

	t.Run("TTS falls back to counting AudioRequest input when CountToken=false", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeAudioSpeech,
			RelayFormat: types.RelayFormatOpenAIAudio,
			Request:     &dto.AudioRequest{Model: "indextts-2.5", Input: "hello voice clone"},
		}
		info.SetEstimatePromptTokens(0)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/pcm; rate=24000"}},
			Body:       io.NopCloser(bytes.NewReader(make([]byte, 48000))),
		}

		usage, apiErr := OpenaiTTSHandler(c, resp, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 17, usage.PromptTokens)
		assert.Equal(t, 17, usage.CompletionTokens)
		assert.Equal(t, 34, usage.TotalTokens)
	})

	t.Run("STT converts usage.type=duration seconds to tokens when CountToken=false", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioTranscription}
		info.SetEstimatePromptTokens(0)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"text":"hello","usage":{"type":"duration","seconds":18.75}}`)),
		}

		apiErr, usage := OpenaiSTTHandler(c, resp, info, "json")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 317, usage.PromptTokens)
		assert.Equal(t, 317, usage.TotalTokens)
	})

	t.Run("STT saturates oversized usage.seconds without overflow or non-finite audit JSON", func(t *testing.T) {
		for _, rawSecs := range []string{"1e18", "1e308"} {
			t.Run(rawSecs, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
				info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioTranscription}
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"text":"hello","usage":{"type":"duration","seconds":` + rawSecs + `}}`)),
				}

				apiErr, usage := OpenaiSTTHandler(c, resp, info, "json")
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, common.MaxQuota, usage.PromptTokens)
				require.NotNil(t, info.QuotaClamp)
				assert.Equal(t, common.QuotaClampOverflow, info.QuotaClamp.Kind)
				encoded, err := common.Marshal(info.QuotaClamp.AuditMap())
				require.NoError(t, err)
				assert.NotEmpty(t, encoded)
			})
		}

		// Oversized in-process PluginSTTDurationSeconds (> 86400s) is ignored.
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:                relayconstant.RelayModeAudioTranscription,
			PluginSTTDurationSeconds: 86401,
			ChannelMeta:              &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeTaskPlugin},
		}
		info.SetEstimatePromptTokens(42)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("hello")),
		}
		apiErr, usage := OpenaiSTTHandler(c, resp, info, "text")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 42, usage.PromptTokens)
		assert.Nil(t, info.QuotaClamp)
	})

	t.Run("STT bills PluginSTTDurationSeconds, verbose_json duration, and uploaded WAV fallback when CountToken=false", func(t *testing.T) {
		// 1. PluginSTTDurationSeconds on plain text/srt/vtt response (TaskPlugin only)
		for _, tc := range []struct {
			name        string
			channelType int
			nilMeta     bool
			wantPrompt  int
		}{
			{name: "task plugin uses PluginSTTDurationSeconds", channelType: constant.ChannelTypeTaskPlugin, wantPrompt: 217},
			{name: "non-plugin ignores PluginSTTDurationSeconds", channelType: constant.ChannelTypeOpenAI, wantPrompt: 0},
			{name: "nil ChannelMeta ignores PluginSTTDurationSeconds", nilMeta: true, wantPrompt: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
				info := &relaycommon.RelayInfo{
					RelayMode:                relayconstant.RelayModeAudioTranscription,
					PluginSTTDurationSeconds: 12.5,
				}
				if !tc.nilMeta {
					info.ChannelMeta = &relaycommon.ChannelMeta{ChannelType: tc.channelType}
				}
				info.SetEstimatePromptTokens(0)
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type":                   {"text/plain"},
						"X-New-API-STT-Duration-Seconds": {"999"},
					},
					Body: io.NopCloser(strings.NewReader("1\n00:00:00,000 --> 00:00:12,500\nhello\n")),
				}
				apiErr, usage := OpenaiSTTHandler(c, resp, info, "srt")
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, tc.wantPrompt, usage.PromptTokens)
				assert.Equal(t, tc.wantPrompt, usage.TotalTokens)
				assert.Empty(t, recorder.Header().Get("X-New-API-STT-Duration-Seconds"))
			})
		}

		// 2. verbose_json top-level duration billed when CountToken=false
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioTranscription}
		info.SetEstimatePromptTokens(0)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"task":"transcribe","duration":42.3,"text":"hello"}`)),
		}
		apiErr, usage := OpenaiSTTHandler(c, resp, info, "verbose_json")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		// ceil(42.3) / 60 * 1000 = 43 / 60 * 1000 = 716.666... -> 717
		assert.Equal(t, 717, usage.PromptTokens)
		assert.Equal(t, 717, usage.TotalTokens)

		// 3. Plain text response with CountToken=false falls back to uploaded WAV duration
		const pcmBytes = 16000 * 2 * 3 // 3 seconds of 16kHz 16-bit mono PCM
		var wavBuf bytes.Buffer
		wavBuf.WriteString("RIFF")
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint32(36+pcmBytes)))
		wavBuf.WriteString("WAVEfmt ")
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint32(16)))
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint16(1)))
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint16(1)))
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint32(16000)))
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint32(32000)))
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint16(2)))
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint16(16)))
		wavBuf.WriteString("data")
		require.NoError(t, binary.Write(&wavBuf, binary.LittleEndian, uint32(pcmBytes)))
		wavBuf.Write(make([]byte, pcmBytes))

		var formBuf bytes.Buffer
		mw := multipart.NewWriter(&formBuf)
		require.NoError(t, mw.WriteField("model", "whisper-1"))
		part, err := mw.CreateFormFile("file", "clip.wav")
		require.NoError(t, err)
		_, err = part.Write(wavBuf.Bytes())
		require.NoError(t, err)
		require.NoError(t, mw.Close())

		recFallback := httptest.NewRecorder()
		cFallback, _ := gin.CreateTestContext(recFallback)
		cFallback.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(formBuf.Bytes()))
		cFallback.Request.Header.Set("Content-Type", mw.FormDataContentType())
		t.Cleanup(func() { common.CleanupBodyStorage(cFallback) })
		infoFallback := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeAudioTranscription,
			RelayFormat: types.RelayFormatOpenAIAudio,
		}
		infoFallback.SetEstimatePromptTokens(0)
		respFallback := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("plain transcript")),
		}
		apiErr, usage = OpenaiSTTHandler(cFallback, respFallback, infoFallback, "text")
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		// ceil(3.0) / 60 * 1000 = 50
		assert.Equal(t, 50, usage.PromptTokens)
		assert.Equal(t, 50, usage.TotalTokens)

		// Negative completion_tokens in upstream JSON usage must be rejected (fall back to estimate).
		recNeg := httptest.NewRecorder()
		cNeg, _ := gin.CreateTestContext(recNeg)
		cNeg.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		infoNeg := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeAudioTranscription,
			RelayFormat: types.RelayFormatOpenAIAudio,
		}
		infoNeg.SetEstimatePromptTokens(77)
		respNeg := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"text":"hi","usage":{"prompt_tokens":1000,"completion_tokens":-990,"total_tokens":10}}`)),
		}
		apiErr, negUsage := OpenaiSTTHandler(cNeg, respNeg, infoNeg, "json")
		require.Nil(t, apiErr)
		require.NotNil(t, negUsage)
		assert.Equal(t, 77, negUsage.PromptTokens)
		assert.Equal(t, 0, negUsage.CompletionTokens)
		assert.Equal(t, 77, negUsage.TotalTokens)

		// Multi-file multipart upload must count only fileHeaders[0] (matching ConvertAudioRequest).
		var twoBuf bytes.Buffer
		mw2 := multipart.NewWriter(&twoBuf)
		for _, fname := range []string{"first.wav", "second.wav"} {
			part2, err := mw2.CreateFormFile("file", fname)
			require.NoError(t, err)
			_, err = part2.Write(wavBuf.Bytes())
			require.NoError(t, err)
		}
		require.NoError(t, mw2.Close())
		cTwo, _ := gin.CreateTestContext(httptest.NewRecorder())
		cTwo.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(twoBuf.Bytes()))
		cTwo.Request.Header.Set("Content-Type", mw2.FormDataContentType())
		t.Cleanup(func() { common.CleanupBodyStorage(cTwo) })
		tokensTwo, err := service.CountRequestToken(cTwo, &types.TokenCountMeta{}, infoFallback)
		require.NoError(t, err)
		assert.Equal(t, 50, tokensTwo)
	})

	t.Run("SetupRequestHeader forces application/json for multipart /v1/audio/speech", func(t *testing.T) {
		for _, channelType := range []int{constant.ChannelTypeOpenAI, constant.ChannelTypeAzure} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
			c.Request.Header.Set("Content-Type", "multipart/form-data; boundary=client-boundary")
			header := http.Header{}
			info := &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeAudioSpeech,
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType: channelType,
					ApiKey:      "sk-test",
				},
			}
			require.NoError(t, (&Adaptor{}).SetupRequestHeader(c, &header, info))
			assert.Equal(t, "application/json", header.Get("Content-Type"))
		}
	})

	t.Run("ChannelType360 keeps StreamOptions and extracts non-standard cache tokens on Tencent/360", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		includeUsage := true
		req := &dto.GeneralOpenAIRequest{
			Model:         "deepseek-v4-flash",
			Messages:      []dto.Message{{Role: "user", Content: "hi"}},
			StreamOptions: &dto.StreamOptions{IncludeUsage: &includeUsage},
		}
		info := &relaycommon.RelayInfo{
			OriginModelName: "deepseek-v4-flash",
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:       constant.ChannelType360,
				UpstreamModelName: "deepseek-v4-flash",
			},
		}
		converted, err := (&Adaptor{}).ConvertOpenAIRequest(c, info, req)
		require.NoError(t, err)
		chat, ok := converted.(*dto.GeneralOpenAIRequest)
		require.True(t, ok)
		require.NotNil(t, chat.StreamOptions)
		assert.True(t, *chat.StreamOptions.IncludeUsage)

		for _, chType := range []int{constant.ChannelTypeTencent, constant.ChannelType360} {
			u := &dto.Usage{PromptTokens: 1000, PromptCacheHitTokens: 900}
			applyUsagePostProcessing(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: chType}}, u, nil)
			assert.Equal(t, 900, u.PromptTokensDetails.CachedTokens, "channel type %d", chType)

			uBody := &dto.Usage{PromptTokens: 1000}
			applyUsagePostProcessing(
				&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: chType}},
				uBody,
				[]byte(`{"usage":{"cache_read_input_tokens":700,"cache_creation_input_tokens":150}}`),
			)
			assert.Equal(t, 700, uBody.PromptTokensDetails.CachedTokens, "channel type %d", chType)
			assert.Equal(t, 150, uBody.PromptTokensDetails.CacheCreationTokensTotal(), "channel type %d", chType)
		}
	})
}
