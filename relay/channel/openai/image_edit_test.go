package openai

import (
	"bytes"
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
