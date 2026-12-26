package common

import (
	"strings"

	"github.com/QuantumNous/new-api/relaykit/match"
)

var (
	// OpenAIResponseOnlyModels is a list of models that are only available for OpenAI responses.
	OpenAIResponseOnlyModels = []string{
		"o3-pro",
		"o3-deep-research",
		"o4-mini-deep-research",
	}
	ImageGenerationModels = []string{
		"dall-e-3",
		"dall-e-2",
		"prefix:dall-e", // Deprecated upstream models; retained for compatible routes.
		"gpt-image-",
		"qwen-image",
		"z-image",
		"wan2.7-image-pro",
		"wan2.7-image",
		"wan2.6-image",
		"wan2.6-t2i",
		"wan2.5-t2i-preview",
		"wan2.2-t2i-flash",
		"wan2.2-t2i-plus",
		"wanx2.1-t2i-turbo",
		"wanx2.1-t2i-plus",
		"wanx2.0-t2i-turbo",
		"prefix:imagen-",
		"gemini-nano-banana-3",
		"gemini-3.1-flash-image",
		"gemini-3-pro-image",
		"gemini-2.5-flash-image",
		"minimax-h3-image",
		"doubao-seedream",
		"flux-",
		"flux.1-",
		"flux3",
	}
)

func IsOpenAIResponseOnlyModel(modelName string) bool {
	return match.Contains.Any(modelName, OpenAIResponseOnlyModels)
}

func IsImageGenerationModel(modelName string) bool {
	modelName = strings.ToLower(modelName)
	for _, m := range ImageGenerationModels {
		if prefix, ok := strings.CutPrefix(m, "prefix:"); ok {
			if match.Prefix.Match(modelName, prefix) {
				return true
			}
			continue
		}
		if match.Contains.Match(modelName, m) {
			return true
		}
	}
	return false
}

func IsRerankModel(modelName string) bool {
	return strings.Contains(strings.ToLower(modelName), "rerank")
}

func IsEmbeddingModel(modelName string) bool {
	folded := strings.ToLower(modelName)
	if IsRerankModel(folded) {
		return false
	}
	return strings.Contains(folded, "embedding") ||
		strings.Contains(folded, "embed") ||
		strings.Contains(folded, "bge-") ||
		strings.HasPrefix(folded, "m3e") ||
		strings.Contains(folded, "clip")
}
