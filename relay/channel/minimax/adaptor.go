package minimax

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type Adaptor struct {
	multipartContentType string
}

func (a *Adaptor) ConvertGeminiRequest(*gin.Context, *relaycommon.RelayInfo, *dto.GeminiChatRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, info *relaycommon.RelayInfo, req *dto.ClaudeRequest) (any, error) {
	adaptor := claude.Adaptor{}
	return adaptor.ConvertClaudeRequest(c, info, req)
}

func (a *Adaptor) ConvertAudioRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.AudioRequest) (io.Reader, error) {
	if info.RelayMode != constant.RelayModeAudioSpeech {
		return nil, errors.New("unsupported audio relay mode")
	}

	voiceID := request.Voice
	speed := lo.FromPtrOr(request.Speed, 0.0)
	outputFormat := request.ResponseFormat

	modelName := ""
	if info != nil && info.HasChannelMeta() && info.UpstreamModelName != "" {
		modelName = info.UpstreamModelName
	} else if request.Model != "" {
		modelName = request.Model
	} else if info != nil {
		modelName = info.OriginModelName
	}

	minimaxRequest := MiniMaxTTSRequest{
		Model: modelName,
		Text:  request.Input,
		VoiceSetting: VoiceSetting{
			VoiceID: voiceID,
			Speed:   speed,
		},
		AudioSetting: &AudioSetting{
			Format: outputFormat,
		},
		OutputFormat: outputFormat,
	}

	protectedModel := minimaxRequest.Model
	protectedText := minimaxRequest.Text

	// 同步扩展字段的厂商自定义metadata（禁止覆盖受保护的计费/路由字段 text 与 model）
	if trimmedMeta := bytes.TrimSpace(request.Metadata); len(trimmedMeta) > 0 && !bytes.Equal(trimmedMeta, []byte("null")) {
		var metaMap map[string]common.RawMessage
		if err := common.Unmarshal(trimmedMeta, &metaMap); err != nil {
			return nil, fmt.Errorf("error unmarshalling metadata to minimax request: %w", err)
		}
		for k := range metaMap {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "text", "model":
				return nil, fmt.Errorf("metadata must not specify protected field %q", k)
			}
		}
		if err := common.Unmarshal(trimmedMeta, &minimaxRequest); err != nil {
			return nil, fmt.Errorf("error unmarshalling metadata to minimax request: %w", err)
		}
		if minimaxRequest.Model != protectedModel || minimaxRequest.Text != protectedText {
			minimaxRequest.Model = protectedModel
			minimaxRequest.Text = protectedText
			return nil, errors.New("metadata must not overwrite protected minimax fields")
		}
	}

	jsonData, err := common.Marshal(minimaxRequest)
	if err != nil {
		return nil, fmt.Errorf("error marshalling minimax request: %w", err)
	}
	if outputFormat != "hex" {
		outputFormat = "url"
	}

	c.Set("response_format", outputFormat)

	// Debug: log the request structure
	// fmt.Printf("MiniMax TTS Request: %s\n", string(jsonData))

	return bytes.NewReader(jsonData), nil
}

func (a *Adaptor) ConvertImageRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (any, error) {
	a.multipartContentType = ""
	if (request.Stream != nil && *request.Stream) || (info != nil && info.IsStream) {
		return nil, types.NewErrorWithStatusCode(
			errors.New("streaming is not supported for MiniMax image generation"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	modelName := resolveMiniMaxModelName(info)
	if modelName == "" {
		modelName = request.Model
	}
	if isMiniMaxH3ImageModel(modelName) {
		if info.RelayMode != constant.RelayModeImagesGenerations && info.RelayMode != constant.RelayModeImagesEdits {
			return nil, fmt.Errorf("unsupported image relay mode: %d", info.RelayMode)
		}
		converted, contentType, err := convertMiniMaxH3ImageRequest(c, info, request, modelName)
		if err != nil {
			return nil, err
		}
		a.multipartContentType = contentType
		return converted, nil
	}
	if info.RelayMode != constant.RelayModeImagesGenerations {
		return nil, fmt.Errorf("unsupported image relay mode: %d", info.RelayMode)
	}
	if request.N != nil && *request.N > dto.MaxImageN {
		return nil, types.NewErrorWithStatusCode(
			fmt.Errorf("n must be an integer between 1 and %d", dto.MaxImageN),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	return oaiImage2MiniMaxImageRequest(request), nil
}

func (a *Adaptor) Init(info *relaycommon.RelayInfo) {
	a.multipartContentType = ""
}

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	return GetRequestURL(info)
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) error {
	if c != nil && c.Request != nil {
		channel.SetupApiRequestHeader(info, c, req)
	}
	if info.RelayMode == constant.RelayModeAudioSpeech {
		req.Set("Content-Type", "application/json")
	} else if a.multipartContentType != "" {
		req.Set("Content-Type", a.multipartContentType)
	}
	req.Set("Authorization", "Bearer "+info.ApiKey)
	if info.RelayFormat == types.RelayFormatClaude {
		savedVersion := req.Get("anthropic-version")
		if savedVersion == "" && c != nil && c.Request != nil {
			savedVersion = c.Request.Header.Get("anthropic-version")
		}
		if c != nil && c.Request != nil {
			claude.CommonClaudeHeadersOperation(c, req, info)
		}
		if savedVersion != "" {
			req.Set("anthropic-version", savedVersion)
		} else if req.Get("anthropic-version") == "" {
			req.Set("anthropic-version", "2023-06-01")
		}
	}
	return nil
}

func (a *Adaptor) ConvertOpenAIRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	return request, nil
}

func (a *Adaptor) ConvertRerankRequest(c *gin.Context, relayMode int, request dto.RerankRequest) (any, error) {
	return nil, nil
}

func (a *Adaptor) ConvertEmbeddingRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.EmbeddingRequest) (any, error) {
	return request, nil
}

func (a *Adaptor) ConvertOpenAIResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.OpenAIResponsesRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	if info.RelayMode == constant.RelayModeImagesEdits && c != nil && c.Request != nil &&
		!strings.Contains(strings.ToLower(c.GetHeader("Content-Type")), "application/json") {
		return channel.DoFormRequest(a, c, info, requestBody)
	}
	return channel.DoApiRequest(a, c, info, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (usage any, err *types.NewAPIError) {
	if info.RelayMode == constant.RelayModeAudioSpeech {
		return handleTTSResponse(c, resp, info)
	}
	if info.RelayMode == constant.RelayModeImagesGenerations || info.RelayMode == constant.RelayModeImagesEdits {
		if isMiniMaxH3ImageModel(resolveMiniMaxModelName(info)) {
			return miniMaxH3ImageHandler(c, resp, info)
		}
		return miniMaxImageHandler(c, resp, info)
	}

	switch info.RelayFormat {
	case types.RelayFormatClaude:
		adaptor := claude.Adaptor{}
		return adaptor.DoResponse(c, resp, info)
	default:
		if apiErr := miniMaxChatBaseRespError(resp); apiErr != nil {
			return nil, apiErr
		}
		adaptor := openai.Adaptor{}
		return adaptor.DoResponse(c, resp, info)
	}
}

const maxMiniMaxErrorProbeBytes = 1 << 20

type bodyReadCloser struct {
	io.Reader
	io.Closer
}

// miniMaxChatBaseRespError rejects a MiniMax business failure before the
// OpenAI handler can treat the HTTP 200 body as a completed chat. SSE streams
// and oversized responses pass through without buffering or truncation while
// preserving the original body closer. Status 0 and bodies without base_resp
// stay on the normal path.
func miniMaxChatBaseRespError(resp *http.Response) *types.NewAPIError {
	if resp == nil || resp.Body == nil || resp.StatusCode >= http.StatusBadRequest {
		return nil
	}
	mediaType, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), ";")
	mediaType = strings.TrimSpace(mediaType)
	if mediaType == "text/event-stream" {
		return nil
	}
	origBody := resp.Body
	var src io.Reader = origBody
	if mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json") {
		br := bufio.NewReader(origBody)
		first, err := br.Peek(1)
		if err != nil {
			service.CloseResponseBodyGracefully(resp)
			resp.Body = io.NopCloser(bytes.NewReader(nil))
			if errors.Is(err, io.EOF) {
				return nil
			}
			return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
		}
		if len(first) == 0 || first[0] != '{' {
			resp.Body = &bodyReadCloser{Reader: br, Closer: origBody}
			return nil
		}
		src = br
	}
	body, err := io.ReadAll(io.LimitReader(src, maxMiniMaxErrorProbeBytes+1))
	if err != nil {
		service.CloseResponseBodyGracefully(resp)
		resp.Body = io.NopCloser(bytes.NewReader(nil))
		return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	if len(body) > maxMiniMaxErrorProbeBytes {
		resp.Body = &bodyReadCloser{Reader: io.MultiReader(bytes.NewReader(body), src), Closer: origBody}
		return nil
	}
	service.CloseResponseBodyGracefully(resp)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var payload struct {
		BaseResp *MiniMaxBaseResp `json:"base_resp"`
	}
	if err := common.Unmarshal(body, &payload); err != nil || payload.BaseResp == nil || payload.BaseResp.StatusCode == 0 {
		return nil
	}
	message := strings.TrimSpace(payload.BaseResp.StatusMsg)
	if message == "" {
		message = fmt.Sprintf("MiniMax request failed (%d)", payload.BaseResp.StatusCode)
	}
	return types.NewOpenAIError(fmt.Errorf("%s", message), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
}

func (a *Adaptor) GetModelList() []string {
	return ModelList
}

func (a *Adaptor) GetChannelName() string {
	return ChannelName
}
