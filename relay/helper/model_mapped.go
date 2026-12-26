package helper

import (
	"errors"
	"fmt"
	"strings"

	rootcommon "github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

func ModelMappedHelper(c *gin.Context, info *relaycommon.RelayInfo, request dto.Request) error {
	if info.ChannelMeta == nil {
		info.ChannelMeta = &relaycommon.ChannelMeta{}
	}

	if c != nil {
		if maasUpstreamModel := strings.TrimSpace(c.GetString("maas_upstream_model")); maasUpstreamModel != "" {
			info.UpstreamModelName = maasUpstreamModel
			info.IsModelMapped = info.OriginModelName != "" && info.OriginModelName != maasUpstreamModel
			if request != nil {
				request.SetModelName(info.UpstreamModelName)
			}
			return nil
		}
		if registered := registeredChannelModel(c.GetString("channel_models"), info.OriginModelName); registered != "" {
			info.UpstreamModelName = registered
		}
	}

	// map model name
	modelMapping := c.GetString("model_mapping")
	if modelMapping != "" && modelMapping != "{}" {
		modelMap := make(map[string]string)
		err := rootcommon.Unmarshal([]byte(modelMapping), &modelMap)
		if err != nil {
			return fmt.Errorf("unmarshal_model_mapping_failed")
		}

		// 支持链式模型重定向，最终使用链尾的模型
		currentModel := info.UpstreamModelName
		if currentModel == "" {
			currentModel = info.OriginModelName
		}
		visitedModels := map[string]bool{
			currentModel: true,
		}
		for {
			mappedModel, exists := model.LookupMappedModel(modelMap, currentModel)
			baseModel := hostreasoning.BaseModelName(currentModel)
			if (!exists || mappedModel == "") && baseModel != currentModel {
				mappedModel, exists = model.LookupMappedModel(modelMap, baseModel)
			}
			if exists && mappedModel != "" {
				// 模型重定向循环检测，避免无限循环
				if visitedModels[mappedModel] {
					if mappedModel == currentModel {
						if currentModel == info.OriginModelName {
							info.IsModelMapped = false
							return nil
						}

						info.IsModelMapped = true
						break
					}
					return errors.New("model_mapping_contains_cycle")
				}
				visitedModels[mappedModel] = true
				currentModel = mappedModel
				info.IsModelMapped = true
			} else {
				break
			}
		}
		if info.IsModelMapped {
			info.UpstreamModelName = currentModel
		}
	}

	if request != nil {
		request.SetModelName(info.UpstreamModelName)
	}
	return nil
}

func registeredChannelModel(channelModels, requestModel string) string {
	if channelModels == "" || requestModel == "" {
		return ""
	}
	folded := jsplugin.ASCIIFold(requestModel)
	matched := ""
	found := 0
	for _, part := range strings.Split(channelModels, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == requestModel {
			return part
		}
		if jsplugin.ASCIIFold(part) != folded {
			continue
		}
		matched = part
		found++
		if found > 1 {
			return ""
		}
	}
	return matched
}
