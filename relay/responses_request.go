package relay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func shouldValidateOutboundVolcAssets(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if info != nil && info.HasChannelMeta() && (info.ChannelType == constant.ChannelTypeVolcEngine || info.ChannelType == constant.ChannelTypeDoubaoVideo) {
		return true
	}
	return service.GetChannelConstraints(c).HasPinSource(taskdto.PinSourceVolcAsset)
}

func canHaveVolcAssetCredential(info *relaycommon.RelayInfo) bool {
	return info != nil && info.HasChannelMeta() && info.ChannelId > 0 && model.DB != nil
}

func validateRelayOutboundVolcAssets(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (io.Reader, *types.NewAPIError) {
	if body == nil {
		return body, nil
	}
	alwaysValidate := shouldValidateOutboundVolcAssets(c, info)
	if !alwaysValidate && !canHaveVolcAssetCredential(info) {
		return body, nil
	}
	var validateErr error
	switch rb := body.(type) {
	case *bytes.Buffer:
		validateErr = middleware.ValidateOutboundVolcAssetsReader(c, bytes.NewReader(rb.Bytes()))
	case common.ReplayableBody:
		reader, readErr := rb.NewReader()
		if readErr != nil {
			return body, types.NewErrorWithStatusCode(readErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		validateErr = middleware.ValidateOutboundVolcAssetsReader(c, reader)
		_ = reader.Close()
	case io.ReadSeeker:
		pos, seekErr := rb.Seek(0, io.SeekCurrent)
		if seekErr != nil {
			return body, types.NewErrorWithStatusCode(seekErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		validateErr = middleware.ValidateOutboundVolcAssetsReader(c, rb)
		if _, resetErr := rb.Seek(pos, io.SeekStart); resetErr != nil {
			return body, types.NewErrorWithStatusCode(resetErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
	default:
		raw, readErr := io.ReadAll(body)
		if readErr != nil {
			return body, types.NewErrorWithStatusCode(readErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		body = bytes.NewReader(raw)
		validateErr = middleware.ValidateOutboundVolcAssets(c, raw)
	}
	if validateErr != nil {
		if !alwaysValidate {
			cred, credErr := model.GetVolcAssetCredentialByChannelId(info.ChannelId)
			if errors.Is(credErr, gorm.ErrRecordNotFound) {
				return body, nil
			}
			if credErr != nil {
				validateErr = fmt.Errorf("failed to verify channel volc asset credential: %w", credErr)
			} else if cred == nil {
				return body, nil
			}
		}
		return body, types.NewErrorWithStatusCode(
			validateErr,
			types.ErrorCode("volc_asset_unverified"),
			http.StatusForbidden,
			types.ErrOptionWithSkipRetry(),
		)
	}
	return body, nil
}

func validateRelayOutboundVolcAssetsForRequest(c *gin.Context, info *relaycommon.RelayInfo, request any) *types.NewAPIError {
	if !shouldValidateOutboundVolcAssets(c, info) && !canHaveVolcAssetCredential(info) {
		return nil
	}
	if storage, bodyErr := common.GetBodyStorage(c); bodyErr == nil && storage != nil && storage.Size() > 0 {
		_, apiErr := validateRelayOutboundVolcAssets(c, info, common.NewReplayableBodyReader(storage))
		return apiErr
	}
	if request == nil {
		return nil
	}
	raw, marshalErr := common.Marshal(request)
	if marshalErr != nil {
		return types.NewErrorWithStatusCode(marshalErr, types.ErrorCodeConvertRequestFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	_, apiErr := validateRelayOutboundVolcAssets(c, info, bytes.NewReader(raw))
	return apiErr
}

// PrepareResponsesRequest applies the same model, conversion and channel rules
// for HTTP and WebSocket requests. The caller closes closer after the attempt;
// passthrough bodies remain owned by the incoming request's BodyStorage.
// The returned adaptor retains route/conversion state for DoRequest/DoResponse.
func PrepareResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, req *dto.OpenAIResponsesRequest) (relaychannel.Adaptor, common.ReplayableBody, io.Closer, *types.NewAPIError) {
	info.InitChannelMeta(c)
	if info.RelayMode == relayconstant.RelayModeResponsesCompact &&
		!common.SupportsResponsesCompact(info.ChannelType, info.ApiType) {
		return nil, nil, nil, types.NewErrorWithStatusCode(
			fmt.Errorf("unsupported endpoint %q for api type %d", "/v1/responses/compact", info.ApiType),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	request, err := common.DeepCopy(req)
	if err != nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("failed to copy responses request: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ModelMappedHelper(c, info, request); err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	passThroughEnabled := (model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled) &&
		!service.HasMaaSAdmittedOperation(c)
	if passThroughEnabled {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		if apiErr := requestplugin.PassThrough(c, info, storage); apiErr != nil {
			return nil, nil, nil, apiErr
		}
		body := common.NewReplayableBodyReader(storage)
		if _, apiErr := validateRelayOutboundVolcAssets(c, info, body); apiErr != nil {
			return nil, nil, nil, apiErr
		}
		return adaptor, body, io.NopCloser(body), nil
	}

	convertedRequest, err := adaptor.ConvertOpenAIResponsesRequest(c, info, *request)
	if err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, err = relaycommon.RemoveDisabledFieldsWithPassThrough(jsonData, info.ChannelOtherSettings, passThroughEnabled)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, apiErr := requestplugin.Outbound(c, info, jsonData)
	if apiErr != nil {
		return nil, nil, nil, apiErr
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return nil, nil, nil, newAPIErrorFromParamOverride(err)
		}
	}
	if finalizer, ok := adaptor.(relaychannel.ResponsesRequestFinalizer); ok {
		jsonData, err = finalizer.FinalizeResponsesRequest(info, jsonData)
		if err != nil {
			return nil, nil, nil, newConvertRequestFailedError(c, info, err)
		}
	}
	// egress reads the body as it is sent, after the channel finalized it.
	if apiErr = requestplugin.Egress(c, info, jsonData); apiErr != nil {
		return nil, nil, nil, apiErr
	}
	if _, apiErr = validateRelayOutboundVolcAssets(c, info, bytes.NewReader(jsonData)); apiErr != nil {
		return nil, nil, nil, apiErr
	}

	logger.LogDebug(c, "requestBody: %s", jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	return adaptor, body, closer, nil
}
