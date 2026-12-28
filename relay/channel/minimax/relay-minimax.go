package minimax

import (
	"cmp"
	"fmt"
	"strings"

	channelconstant "github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
)

func isMiniMaxH3ImageModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "minimax-h3-image")
}

func resolveMiniMaxModelName(info *relaycommon.RelayInfo) string {
	if info == nil {
		return ""
	}
	return cmp.Or(info.GetUpstreamModelName(), info.OriginModelName)
}

func GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	baseUrl := ""
	if info != nil && info.HasChannelMeta() {
		baseUrl = info.ChannelBaseUrl
	}
	if baseUrl == "" {
		baseUrl = channelconstant.GetChannelBaseURL(channelconstant.ChannelTypeMiniMax)
	}
	switch info.RelayFormat {
	case types.RelayFormatClaude:
		return fmt.Sprintf("%s/anthropic/v1/messages", baseUrl), nil
	default:
		switch info.RelayMode {
		case constant.RelayModeChatCompletions:
			return fmt.Sprintf("%s/v1/text/chatcompletion_v2", baseUrl), nil
		case constant.RelayModeImagesGenerations:
			if isMiniMaxH3ImageModel(resolveMiniMaxModelName(info)) {
				return fmt.Sprintf("%s/v1/images/generations", baseUrl), nil
			}
			return fmt.Sprintf("%s/v1/image_generation", baseUrl), nil
		case constant.RelayModeImagesEdits:
			if isMiniMaxH3ImageModel(resolveMiniMaxModelName(info)) {
				return fmt.Sprintf("%s/v1/images/edits", baseUrl), nil
			}
			return "", fmt.Errorf("unsupported relay mode for model %s: %d", resolveMiniMaxModelName(info), info.RelayMode)
		case constant.RelayModeAudioSpeech:
			return fmt.Sprintf("%s/v1/t2a_v2", baseUrl), nil
		default:
			return "", fmt.Errorf("unsupported relay mode: %d", info.RelayMode)
		}
	}
}
