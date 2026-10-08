package helper

import (
	"errors"
	"fmt"

	rootcommon "github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

// PrepareModelMappingAccounting resolves the selected channel's mapping before
// pre-consume, without changing the client request or initializing ChannelMeta
// (which the controller uses to distinguish the first attempt from a retry).
func PrepareModelMappingAccounting(c *gin.Context, info *relaycommon.RelayInfo) error {
	info.MappingAccountingEnabled = false
	info.MappingBillingModelName = ""
	info.StatisticsModelName = ""
	settings, ok := rootcommon.GetContextKeyType[dto.ChannelOtherSettings](c, constant.ContextKeyChannelOtherSetting)
	if !ok || len(settings.ModelMappingPolicies) == 0 {
		return nil
	}
	policy, ok := settings.ModelMappingPolicies[info.OriginModelName]
	if !ok {
		policy, ok = settings.ModelMappingPolicies[hostreasoning.BaseModelName(info.OriginModelName)]
	}
	if !ok || (policy.BillingSource == "" && policy.StatisticsSource == "") {
		return nil
	}
	mapped := &relaycommon.RelayInfo{
		OriginModelName: info.OriginModelName,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: info.OriginModelName},
	}
	if err := ModelMappedHelper(c, mapped, nil); err != nil {
		return err
	}
	if !mapped.IsModelMapped {
		return nil
	}
	info.MappingAccountingEnabled = true
	info.StatisticsModelName = info.OriginModelName
	if policy.StatisticsSource == dto.ModelMappingSourceUpstream {
		info.StatisticsModelName = mapped.UpstreamModelName
	}
	if policy.BillingSource == dto.ModelMappingSourceUpstream {
		info.MappingBillingModelName = mapped.UpstreamModelName
	}
	return nil
}

func ModelMappedHelper(c *gin.Context, info *relaycommon.RelayInfo, request dto.Request) error {
	if info.ChannelMeta == nil {
		info.ChannelMeta = &relaycommon.ChannelMeta{}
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
		currentModel := info.OriginModelName
		visitedModels := map[string]bool{
			currentModel: true,
		}
		for {
			mappedModel, exists := modelMap[currentModel]
			baseModel := hostreasoning.BaseModelName(currentModel)
			if (!exists || mappedModel == "") && baseModel != currentModel {
				mappedModel, exists = modelMap[baseModel]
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
