package common_test

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
)

func TestWanEndpointsDistinguishImagesFromVideos(t *testing.T) {
	for _, name := range []string{
		"wan2.7-image-pro", "wan2.7-image", "wan2.6-image", "wan2.6-t2i",
		"wan2.5-t2i-preview", "wan2.2-t2i-flash", "wan2.2-t2i-plus",
		"wanx2.1-t2i-turbo", "wanx2.1-t2i-plus", "wanx2.0-t2i-turbo",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, common.GetEndpointTypesByChannelType(constant.ChannelTypeAli, name), constant.EndpointTypeImageGeneration)
		})
	}
	for _, name := range []string{
		"wanx2.1-t2v-plus", "wanx2.1-t2v-turbo", "wanx2.1-i2v-plus", "wanx2.1-i2v-turbo",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotContains(t, common.GetEndpointTypesByChannelType(constant.ChannelTypeAli, name), constant.EndpointTypeImageGeneration)
		})
	}
}

// /v1/models reports the DeepSeek Search and Fetch routing names with their
// own endpoint on the channels that relay them; chat models report every
// protocol DeepSeek serves.
func TestDeepSeekToolRoutingNamesReportTheirEndpoint(t *testing.T) {
	for _, channelType := range []int{constant.ChannelTypeDeepSeek, constant.ChannelTypeNewAPI} {
		assert.Equal(t, []constant.EndpointType{constant.EndpointTypeDeepSeekToolsSearch}, common.GetEndpointTypesByChannelType(channelType, constant.DeepSeekSearchModel))
		assert.Equal(t, []constant.EndpointType{constant.EndpointTypeDeepSeekToolsFetch}, common.GetEndpointTypesByChannelType(channelType, constant.DeepSeekFetchModel))
	}
	assert.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
		constant.EndpointTypeAnthropic,
	}, common.GetEndpointTypesByChannelType(constant.ChannelTypeDeepSeek, "deepseek-flash"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeDeepSeekToolsSearch}, common.GetEndpointTypesByChannelType(constant.ChannelTypeDeepSeek, "DeepSeek-Search"))
}

func TestNonChatChannelModelsReportTheirEndpoint(t *testing.T) {
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeEmbeddings}, common.GetEndpointTypesByChannelType(constant.ChannelTypeJina, "jina-embeddings-v5-text-small"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeEmbeddings}, common.GetEndpointTypesByChannelType(constant.ChannelTypeJina, "jina-clip-v1"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeJinaRerank}, common.GetEndpointTypesByChannelType(constant.ChannelTypeJina, "jina-reranker-v3.5"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeEmbeddings}, common.GetEndpointTypesByChannelType(constant.ChannelTypeMokaAI, "m3e-base"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeImageGeneration}, common.GetEndpointTypesByChannelType(constant.ChannelTypeJimeng, "jimeng_high_aes_general_v21_L"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeEmbeddings}, common.GetEndpointTypesByChannelType(constant.ChannelTypeOpenAI, "text-embedding-3-small"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeEmbeddings}, common.GetEndpointTypesByChannelType(constant.ChannelTypeGemini, "gemini-embedding-001"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeEmbeddings}, common.GetEndpointTypesByChannelType(constant.ChannelCloudflare, "@cf/baai/bge-m3"))
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeJinaRerank}, common.GetEndpointTypesByChannelType(constant.ChannelTypeAli, "gte-rerank-v2"))
	assert.Contains(t, common.GetEndpointTypesByChannelType(constant.ChannelTypeOpenAI, "gpt-4o"), constant.EndpointTypeOpenAI)
}

func TestIsImageGenerationModelCoversNewModels(t *testing.T) {
	for _, name := range []string{
		"gemini-nano-banana-3",
		"gemini-3.1-flash-image",
		"gemini-3.1-flash-image-preview",
		"gemini-3-pro-image",
		"gemini-3-pro-image-preview",
		"gemini-2.5-flash-image",
		"minimax-h3-image",
		"minimax-h3-image-highspeed",
		"doubao-seedream-5.5",
		"flux3-pro",
	} {
		assert.True(t, common.IsImageGenerationModel(name), name)
	}
}
