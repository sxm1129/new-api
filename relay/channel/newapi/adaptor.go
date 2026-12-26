package newapi

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relay/channel/gemini"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

type Adaptor struct {
	openaiAdaptor openai.Adaptor
	claudeAdaptor claude.Adaptor
	geminiAdaptor gemini.Adaptor
}

func (a *Adaptor) Init(info *relaycommon.RelayInfo) {
	a.openaiAdaptor.Init(info)
	a.claudeAdaptor.Init(info)
	a.geminiAdaptor.Init(info)
}

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	if info.RelayMode == relayconstant.RelayModeAlphaSearch {
		return relaycommon.GetFullRequestURL(info.ChannelBaseUrl, "/v1/alpha/search", info.ChannelType), nil
	}
	requestURLPath := info.RequestURLPath
	if parsedURL, err := url.Parse(requestURLPath); err == nil {
		if stripped, removed := stripKeyQueryParams(parsedURL.RawQuery); removed {
			parsedURL.RawQuery = stripped
		}
		query, _ := url.ParseQuery(parsedURL.RawQuery)
		if query == nil {
			query = url.Values{}
		}
		queryChanged := false
		if info.HasChannelMeta() && info.UpstreamModelName != "" {
			if replaced, ok := replaceModelPathSegment(
				parsedURL.Path,
				info.RelayFormat == types.RelayFormatGemini,
				info.OriginModelName,
				info.UpstreamModelName,
			); ok {
				parsedURL.Path = replaced
				parsedURL.RawPath = ""
			}
			if info.RelayMode == relayconstant.RelayModeRealtime && query.Has("model") {
				query.Set("model", info.UpstreamModelName)
				queryChanged = true
			}
		}
		if info.RelayFormat == types.RelayFormatGemini && info.IsStream &&
			strings.Contains(parsedURL.Path, ":streamGenerateContent") && query.Get("alt") == "" {
			query.Set("alt", "sse")
			queryChanged = true
		}
		if info.RelayFormat == types.RelayFormatClaude &&
			(info.IsClaudeBetaQuery || (info.HasChannelMeta() && info.ChannelOtherSettings.ClaudeBetaQuery)) &&
			query.Get("beta") == "" {
			query.Set("beta", "true")
			queryChanged = true
		}
		if queryChanged {
			parsedURL.RawQuery = query.Encode()
		}
		requestURLPath = parsedURL.String()
	} else if base, rest, hasQuery := strings.Cut(requestURLPath, "?"); hasQuery {
		rawQuery, fragment, hasFragment := strings.Cut(rest, "#")
		if stripped, removed := stripKeyQueryParams(rawQuery); removed {
			var rebuilt strings.Builder
			rebuilt.WriteString(base)
			if stripped != "" {
				rebuilt.WriteByte('?')
				rebuilt.WriteString(stripped)
			}
			if hasFragment {
				rebuilt.WriteByte('#')
				rebuilt.WriteString(fragment)
			}
			requestURLPath = rebuilt.String()
		}
	}
	return relaycommon.GetFullRequestURL(info.ChannelBaseUrl, requestURLPath, info.ChannelType), nil
}

func stripKeyQueryParams(rawQuery string) (string, bool) {
	if rawQuery == "" {
		return "", false
	}
	removed := false
	kept := make([]string, 0)
	for part := range strings.SplitSeq(rawQuery, "&") {
		rawName, _, _ := strings.Cut(part, "=")
		name, err := url.QueryUnescape(rawName)
		if (err == nil && (strings.EqualFold(name, "key") || strings.EqualFold(name, "api_key"))) ||
			strings.EqualFold(rawName, "key") || strings.EqualFold(rawName, "api_key") {
			removed = true
			continue
		}
		kept = append(kept, part)
	}
	if !removed {
		return rawQuery, false
	}
	return strings.Join(kept, "&"), true
}

func replaceModelPathSegment(path string, allowModelsAnchor bool, originModel, upstreamModel string) (string, bool) {
	if allowModelsAnchor {
		const modelsAnchor = "/models/"
		if idx := strings.LastIndex(path, modelsAnchor); idx >= 0 {
			segStart := idx + len(modelsAnchor)
			if after := path[segStart:]; after != "" {
				if originModel != "" && after == originModel {
					return path[:segStart] + upstreamModel, true
				}
				if colonIdx := strings.LastIndexByte(after, ':'); colonIdx >= 0 {
					return path[:segStart] + upstreamModel + after[colonIdx:], true
				}
				return path[:segStart] + upstreamModel, true
			}
		}
	}
	const enginesAnchor = "/engines/"
	if idx := strings.Index(path, enginesAnchor); idx >= 0 {
		segStart := idx + len(enginesAnchor)
		rest := path[segStart:]
		if originModel != "" && strings.HasPrefix(rest, originModel+"/") {
			return path[:segStart] + upstreamModel + rest[len(originModel):], true
		}
		if slashIdx := strings.LastIndexByte(rest, '/'); slashIdx > 0 {
			return path[:segStart] + upstreamModel + rest[slashIdx:], true
		}
	}
	return path, false
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) error {
	if c != nil && c.Request != nil {
		channel.SetupApiRequestHeader(info, c, req)
	}
	headerOverride := relaycommon.GetEffectiveHeaderOverride(info)
	_, hasAuthOverride := headerOverride["authorization"]
	_, hasAPIKeyOverride := headerOverride["x-api-key"]
	_, hasGoogKeyOverride := headerOverride["x-goog-api-key"]

	switch info.RelayFormat {
	case types.RelayFormatClaude:
		if !hasAuthOverride && !hasAPIKeyOverride {
			req.Set("Authorization", "Bearer "+info.ApiKey)
			req.Set("x-api-key", info.ApiKey)
		}
		savedVersion := req.Get("anthropic-version")
		if savedVersion == "" && c != nil && c.Request != nil {
			savedVersion = c.Request.Header.Get("anthropic-version")
		}
		if c != nil && c.Request != nil {
			passThrough := model_setting.GetGlobalSettings().PassThroughRequestEnabled ||
				(info.HasChannelMeta() && info.ChannelSetting.PassThroughBodyEnabled)
			if passThrough {
				if anthropicBeta := strings.Join(c.Request.Header.Values("anthropic-beta"), ","); anthropicBeta != "" {
					req.Set("anthropic-beta", anthropicBeta)
				}
			} else {
				claude.CommonClaudeHeadersOperation(c, req, info)
			}
		}
		if savedVersion != "" {
			req.Set("anthropic-version", savedVersion)
		} else if req.Get("anthropic-version") == "" {
			req.Set("anthropic-version", "2023-06-01")
		}
	case types.RelayFormatGemini:
		if !hasAuthOverride && !hasGoogKeyOverride {
			req.Set("Authorization", "Bearer "+info.ApiKey)
			req.Set("x-goog-api-key", info.ApiKey)
		}
	default:
		if !hasAuthOverride {
			req.Set("Authorization", "Bearer "+info.ApiKey)
		}
	}
	return nil
}

func (a *Adaptor) ConvertOpenAIRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if info != nil {
		if effort := strings.TrimSpace(request.ReasoningEffort); effort != "" {
			info.SetReasoningEffort(effort)
		} else if len(request.Reasoning) > 0 {
			if value := ojson.GetBytes(request.Reasoning, "effort"); value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
				info.SetReasoningEffort(value.String())
			}
		}
	}
	return request, nil
}

func (a *Adaptor) ConvertOpenAIResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.OpenAIResponsesRequest) (any, error) {
	if info != nil && request.Reasoning != nil && strings.TrimSpace(request.Reasoning.Effort) != "" {
		info.SetReasoningEffort(request.Reasoning.Effort)
	}
	return request, nil
}

func (a *Adaptor) ConvertEmbeddingRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.EmbeddingRequest) (any, error) {
	return request, nil
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	return a.claudeAdaptor.ConvertClaudeRequest(c, info, request)
}

func (a *Adaptor) ConvertGeminiRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeminiChatRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	return a.geminiAdaptor.ConvertGeminiRequest(c, info, request)
}

func (a *Adaptor) ConvertImageRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (any, error) {
	return a.openaiAdaptor.ConvertImageRequest(c, info, request)
}

func (a *Adaptor) ConvertRerankRequest(c *gin.Context, relayMode int, request dto.RerankRequest) (any, error) {
	return nil, errors.New("endpoint not supported")
}

func (a *Adaptor) ConvertAudioRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.AudioRequest) (io.Reader, error) {
	return nil, errors.New("endpoint not supported")
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	if info.RelayMode == relayconstant.RelayModeRealtime {
		return channel.DoWssRequest(a, c, info, requestBody)
	}
	return channel.DoApiRequest(a, c, info, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (usage any, err *types.NewAPIError) {
	switch info.RelayFormat {
	case types.RelayFormatClaude:
		return a.claudeAdaptor.DoResponse(c, resp, info)
	case types.RelayFormatGemini:
		return a.geminiAdaptor.DoResponse(c, resp, info)
	default:
		return a.openaiAdaptor.DoResponse(c, resp, info)
	}
}

func (a *Adaptor) GetModelList() []string {
	return ModelList
}

func (a *Adaptor) GetChannelName() string {
	return ChannelName
}
