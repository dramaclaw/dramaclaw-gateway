package helper

import (
	rootcommon "github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

func ModelMappedHelper(c *gin.Context, info *common.RelayInfo, request dto.Request) error {
	if info.ChannelMeta == nil {
		info.ChannelMeta = &common.ChannelMeta{}
	}

	modelName, err := rootcommon.ResolveMappedModelName(c.GetString("model_mapping"), info.OriginModelName)
	if err != nil {
		return err
	}
	info.IsModelMapped = modelName != info.OriginModelName
	if info.IsModelMapped {
		info.UpstreamModelName = modelName
	}

	if request != nil {
		request.SetModelName(info.UpstreamModelName)
	}
	return nil
}
