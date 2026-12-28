package tencent

import (
	"strings"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

const tokenHubBaseURL = "https://tokenhub.tencentmaas.com"

// DispatchAdaptor 按密钥格式分流:三段式 ak/sk 走原生 TC3,单段 TokenHub key 走 OpenAI 兼容。
type DispatchAdaptor struct {
	channel.Adaptor
}

func IsLegacyTC3Key(apiKey string) bool {
	return strings.Contains(apiKey, "|")
}

func ResolveRelayBaseURL(apiKey, baseURL string) string {
	if IsLegacyTC3Key(apiKey) {
		return baseURL
	}
	if baseURL == "" || baseURL == constant.GetChannelBaseURL(constant.ChannelTypeTencent) {
		return tokenHubBaseURL
	}
	return baseURL
}

func (a *DispatchAdaptor) Init(info *relaycommon.RelayInfo) {
	if IsLegacyTC3Key(info.ApiKey) {
		a.Adaptor = &Adaptor{}
	} else {
		a.Adaptor = &openai.Adaptor{}
		info.ChannelBaseUrl = ResolveRelayBaseURL(info.ApiKey, info.ChannelBaseUrl)
	}
	a.Adaptor.Init(info)
}

func (a *DispatchAdaptor) GetModelList() []string {
	return ModelList
}

func (a *DispatchAdaptor) GetChannelName() string {
	return ChannelName
}
