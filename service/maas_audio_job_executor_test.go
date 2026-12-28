package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupMaaSExecutorTestChannel(t *testing.T, serverURL string) int {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}))

	prevDB := model.DB
	prevRedis := common.RedisEnabled
	model.DB = db
	common.RedisEnabled = false
	t.Cleanup(func() {
		model.DB = prevDB
		common.RedisEnabled = prevRedis
	})

	ch := model.Channel{
		Type:    1,
		Key:     "sk-test-upstream",
		Status:  common.ChannelStatusEnabled,
		Name:    "test-maas-upstream",
		BaseURL: &serverURL,
	}
	require.NoError(t, db.Create(&ch).Error)
	return ch.Id
}

func TestMaaSJobExecutorRegressions(t *testing.T) {
	t.Run("audio_tts_requires_input_strips_envelope_and_meters_sent_runes", func(t *testing.T) {
		t.Setenv("MAAS_ASSET_STORAGE_DIR", t.TempDir())

		var capturedBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, common.Unmarshal(raw, &capturedBody))
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("X-Request-Id", "req_tts_1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ID3mockmp3payload"))
		}))
		defer srv.Close()

		channelID := setupMaaSExecutorTestChannel(t, srv.URL)

		// Legacy "prompt" without "input" must be rejected before calling upstream.
		_, err := ExecuteMaaSAudioJob(context.Background(), maas.AudioJobExecutionRequest{
			OperationID:     1,
			AttemptID:       1,
			OrganizationID:  1,
			ProjectID:       1,
			ChannelID:       channelID,
			UpstreamModel:   "tts-1",
			Operation:       maas.OperationAudioSynthesize,
			InputCharacters: 50,
			RequestBody:     `{"prompt":"legacy prompt without input"}`,
		})
		require.ErrorIs(t, err, maas.ErrInvalidInput)

		// Canonical "input" with UTF-8 runes: must strip envelope keys and return exact rune count (NOT req.InputCharacters=1).
		text := "你好世界hello"
		res, err := ExecuteMaaSAudioJob(context.Background(), maas.AudioJobExecutionRequest{
			OperationID:     2,
			AttemptID:       2,
			OrganizationID:  1,
			ProjectID:       1,
			ChannelID:       channelID,
			UpstreamModel:   "tts-1",
			Operation:       maas.OperationAudioSynthesize,
			InputCharacters: 1,
			Voice:           "alloy",
			Format:          "mp3",
			RequestBody:     `{"model_id":"acme/tts","operation":"audio.synthesize","input_characters":1,"format":"mp3","prompt":"strip-me","input":"` + text + `"}`,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(utf8.RuneCountInString(text)), res.ActualCharacters)
		assert.Equal(t, "tts-1", capturedBody["model"])
		assert.Equal(t, text, capturedBody["input"])
		assert.Equal(t, "mp3", capturedBody["response_format"])
		assert.NotContains(t, capturedBody, "format")
		assert.NotContains(t, capturedBody, "prompt")
		assert.NotContains(t, capturedBody, "input_characters")
		assert.NotContains(t, capturedBody, "model_id")
		assert.Len(t, res.OutputAssets, 1)
	})

	t.Run("image_executor_strips_parameters_n_and_parses_usage_tokens", func(t *testing.T) {
		var capturedBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, common.Unmarshal(raw, &capturedBody))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req_img_1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"data": [{"url": "https://cdn.example.com/1.png"}],
				"usage": {
					"input_tokens": 120,
					"output_tokens": 2048,
					"input_tokens_details": {"text_tokens": 20, "image_tokens": 100},
					"output_tokens_details": {"image_tokens": 2048}
				}
			}`))
		}))
		defer srv.Close()

		channelID := setupMaaSExecutorTestChannel(t, srv.URL)

		res, err := ExecuteMaaSImageJob(context.Background(), maas.ImageJobExecutionRequest{
			OperationID:    10,
			AttemptID:      10,
			OrganizationID: 1,
			ProjectID:      1,
			ChannelID:      channelID,
			UpstreamModel:  "gpt-image-1",
			Operation:      maas.OperationImageGenerate,
			ImageCount:     1,
			RequestBody:    `{"prompt":"a lighthouse","n":1,"parameters":{"n":8,"N":9,"seed":42}}`,
		})
		require.NoError(t, err)
		assert.Equal(t, float64(1), capturedBody["n"])
		params, ok := capturedBody["parameters"].(map[string]any)
		require.True(t, ok, "non-n parameters like seed should remain")
		assert.Equal(t, float64(42), params["seed"])
		for k := range params {
			assert.False(t, strings.EqualFold(k, "n"), "parameters.n must be stripped before upstream dispatch")
		}
		assert.Equal(t, 1, res.ActualImageCount)
		assert.Equal(t, int64(120), res.PromptTokens)
		assert.Equal(t, int64(2048), res.CompletionTokens)
		assert.Equal(t, int64(100), res.ImageInputTokens)
		assert.Equal(t, int64(2048), res.ImageOutputTokens)
	})

	t.Run("video_payload_duration_ceiling_and_saturation", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want int
		}{
			{name: "integer_number", body: `{"id":"vid_1","status":"succeeded","seconds":5}`, want: 5},
			{name: "fractional_number_ceils", body: `{"id":"vid_2","status":"succeeded","seconds":5.2}`, want: 6},
			{name: "sub_second_number_ceils_to_one", body: `{"id":"vid_3","status":"succeeded","duration_seconds":0.4}`, want: 1},
			{name: "float_string_exact_integer", body: `{"id":"vid_4","status":"succeeded","seconds":"5.0"}`, want: 5},
			{name: "float_string_fractional_ceils", body: `{"id":"vid_5","status":"succeeded","duration":"5.5"}`, want: 6},
			{name: "negative_string_ignored", body: `{"id":"vid_6","status":"succeeded","seconds":"-3"}`, want: 0},
			{name: "huge_exponent_string_saturates", body: `{"id":"vid_7","status":"succeeded","seconds":"1e30"}`, want: maas.MaxVideoDurationSeconds},
			{name: "float64_overflow_exponent_string_saturates", body: `{"id":"vid_8","status":"succeeded","seconds":"1e400"}`, want: maas.MaxVideoDurationSeconds},
			{name: "nan_string_ignored", body: `{"id":"vid_9","status":"succeeded","seconds":"NaN"}`, want: 0},
			{name: "inf_string_ignored_falls_through_to_next_field", body: `{"id":"vid_10","status":"succeeded","seconds":"Inf","duration":4.1}`, want: 5},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				parsed := parseMaaSOpenAIVideoPayload([]byte(tc.body))
				assert.Equal(t, tc.want, parsed.durationSeconds)
			})
		}
	})
}
