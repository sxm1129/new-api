package ratio_setting

import (
	"testing"

	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckGroupRatioRejectsCommaInGroupName(t *testing.T) {
	require.NoError(t, CheckGroupRatio(`{"default":1,"vip":1}`))
	err := CheckGroupRatio(`{"vip,svip":1}`)
	require.Error(t, err)
	assert.Equal(t, "group name cannot contain a comma", err.Error())
}

func TestGetModelRatioMatchesASCIICase(t *testing.T) {
	InitRatioSettings()
	ratio, ok, matched := GetModelRatio("GPT-4o")
	assert.True(t, ok)
	assert.Equal(t, "gpt-4o", matched)
	assert.Greater(t, ratio, 0.0)

	price, priced := GetModelPrice("GPT-4o", false)
	assert.False(t, priced)
	assert.Equal(t, -1.0, price)
}

func TestFormatMatchingModelNameDoesNotStripBase(t *testing.T) {
	assert.Equal(t, "qwen3-max@thinking:on", FormatMatchingModelName("qwen3-max@thinking:on"))
	assert.Equal(t, "claude-3-7-sonnet-thinking", FormatMatchingModelName("claude-3-7-sonnet-thinking"))
	assert.Equal(t, "gemini-2.5-flash-thinking-*", FormatMatchingModelName("gemini-2.5-flash-thinking-8192"))
	assert.Equal(t, "gemini-2.5-flash-thinking-*", FormatMatchingModelName("Gemini-2.5-flash-thinking-8192"))
	assert.Equal(t, "gpt-4-gizmo-*", FormatMatchingModelName("gpt-4-gizmo-abc"))
}

func TestAudioRatiosCoverDatedRealtimeAndAudioModels(t *testing.T) {
	InitRatioSettings()
	assert.True(t, ContainsAudioRatio("gpt-4o-realtime-preview-2024-10-01"))
	assert.Equal(t, 8.0, GetAudioRatio("gpt-4o-realtime-preview-2024-10-01"))
	assert.True(t, ContainsAudioRatio("gpt-4o-audio-preview-2024-10-01"))
	assert.Equal(t, 16.0, GetAudioRatio("gpt-4o-audio-preview-2024-10-01"))
	assert.Equal(t, 2.0, GetAudioCompletionRatio("gpt-4o-realtime-preview"))
	assert.True(t, ContainsAudioRatio("gpt-4o-mini-realtime-preview-2024-12-17"))
	assert.Equal(t, 16.67, GetAudioRatio("gpt-4o-mini-realtime-preview-2024-12-17"))

	savedAudio, savedCompletion := AudioRatio2JSONString(), AudioCompletionRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, UpdateAudioRatioByJSONString(savedAudio))
		require.NoError(t, UpdateAudioCompletionRatioByJSONString(savedCompletion))
	})
	require.NoError(t, UpdateAudioRatioByJSONString(`{"gpt-4o-realtime-preview":8,"gpt-4o-mini-realtime-preview":16.67,"gpt-4o-audio-preview":16}`))
	require.NoError(t, UpdateAudioCompletionRatioByJSONString(`{"gpt-4o-realtime":2,"gpt-4o-mini-realtime":2}`))
	assert.True(t, ContainsAudioRatio("gpt-4o-realtime-preview-2024-10-01"))
	assert.Equal(t, 8.0, GetAudioRatio("gpt-4o-realtime-preview-2024-10-01"))
	assert.Equal(t, 16.67, GetAudioRatio("gpt-4o-mini-realtime-preview-2024-12-17"))
	assert.Equal(t, 2.0, GetAudioCompletionRatio("gpt-4o-realtime-preview-2024-12-17"))
	assert.Equal(t, 16.67, GetAudioRatio("GPT-4o-mini-realtime-preview-2024-12-17"))
	assert.True(t, ContainsAudioRatio("GPT-4o-mini-realtime-preview-2024-12-17"))
	assert.Equal(t, 2.0, GetAudioCompletionRatio("GPT-4o-mini-realtime-preview-2024-12-17"))
}

func TestGetCompletionRatioMatchesASCIICase(t *testing.T) {
	InitRatioSettings()
	assert.Equal(t, GetCompletionRatio("gpt-4o"), GetCompletionRatio("GPT-4o"))
	assert.Equal(t, 4.0, GetCompletionRatio("GPT-4o"))
}

func TestGetCompletionRatioKeepsERNIEHardcodedPrefixAfterFold(t *testing.T) {
	InitRatioSettings()
	for _, name := range []string{"ERNIE-Speed-8K", "ernie-speed-8k", "ERNIE-Lite-8K-0922", "ERNIE-Character-8K", "ERNIE-Functions-8K"} {
		info := GetCompletionRatioInfo(name)
		assert.Equal(t, 2.0, info.Ratio, name)
		assert.True(t, info.Locked, name)
	}
}

func TestRoutingMatchModelNameStripsThenWildcards(t *testing.T) {
	assert.Equal(t, "qwen3-max", RoutingMatchModelName("qwen3-max@thinking:on@temperature:0.2"))
	assert.Equal(t, "claude-3-7-sonnet", RoutingMatchModelName("claude-3-7-sonnet-thinking"))
	assert.Equal(t, "gemini-2.5-flash-thinking-*", RoutingMatchModelName("gemini-2.5-flash-thinking-8192"))
	assert.Equal(t, "gpt-5.1-codex-max", RoutingMatchModelName("gpt-5.1-codex-max"))

	geminiSettings := model_setting.GetGeminiSettings()
	old := geminiSettings.ThinkingAdapterEnabled
	geminiSettings.ThinkingAdapterEnabled = true
	t.Cleanup(func() { geminiSettings.ThinkingAdapterEnabled = old })
	assert.Equal(t, "gemini-2.5-flash", RoutingMatchModelName("gemini-2.5-flash-thinking-8192"))
	assert.Equal(t, "gemini-2.5-flash", RoutingMatchModelName("Gemini-2.5-flash-thinking-8192"))
}

func TestRoutingMatchModelNamePreservesExemptAtName(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	original := append([]string(nil), settings.ThinkingModelBlacklist...)
	t.Cleanup(func() { settings.ThinkingModelBlacklist = original })
	settings.ThinkingModelBlacklist = append(original, "re:.*@sha256:.*")

	assert.Equal(t, "opaque@sha256:deadbeef", RoutingMatchModelName("opaque@sha256:deadbeef"))
	assert.Equal(t, "kimi-k2-thinking", RoutingMatchModelName("kimi-k2-thinking"))
}
