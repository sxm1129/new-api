package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// ReadPluginResource terminates the native route before task distribution.
// Only the public request and the authorized result reach native hooks.
func ReadPluginResource(c *gin.Context) {
	pinned, ok := common.GetContextKeyType[jsplugin.PinnedRoute](c, jsplugin.ContextKeyPinnedRoute)
	if !ok || pinned.Plugin == nil || pinned.Route.Type != jsplugin.RouteTypeRead || c.Request.Method != http.MethodGet {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	hasBody := c.Request.ContentLength > 0
	if c.Request.ContentLength < 0 && c.Request.Body != nil && c.Request.Body != http.NoBody {
		// A chunked GET can stall before the first byte or the final chunk.
		// A context deadline alone cannot interrupt a socket read.
		rc := http.NewResponseController(c.Writer)
		deadline := time.Now().Add(5 * time.Second)
		if end, ok := c.Request.Context().Deadline(); ok && end.Before(deadline) {
			deadline = end
		}
		if err := rc.SetReadDeadline(deadline); err != nil {
			hasBody = true // Cannot safely probe an unknown-length body.
		} else {
			_, err := io.CopyN(io.Discard, c.Request.Body, 1)
			if err == io.EOF {
				_ = rc.SetReadDeadline(time.Time{})
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				c.AbortWithStatusJSON(http.StatusRequestTimeout, gin.H{"code": "request_timeout"})
				return
			}
			hasBody = err != io.EOF
		}
	}
	if hasBody {
		// net/http can drain an unread body even after the handler returns.
		if c.Request.ProtoMajor == 1 {
			c.Header("Connection", "close")
			_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now())
		}
		c.AbortWithStatusJSON(http.StatusUnsupportedMediaType, gin.H{"code": "invalid_request", "message": "This route requires a bodyless GET"})
		return
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
		return
	}
	route, plugin := pinned.Route, pinned.Plugin
	params := jsplugin.RouteParams(c.Params, route)
	request := map[string]any{
		"method": http.MethodGet, "path": c.Request.URL.Path, "params": params, "query": query,
		"body": map[string]any{"kind": "none"},
	}
	groups, err := getModelListGroups(c)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "server_error"})
		return
	}
	upstream := route.Source == "upstream"
	// A vendor resource is opaque. Model restrictions can be enforced on
	// gateway model lists, but not on arbitrary upstream JSON.
	if upstream && common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		logger.LogWarn(c, common.LogText("plugin read denied: plugin=%s reason=model_limit", plugin.Meta.Key))
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"code": "permission_denied"})
		return
	}
	pin, pinnedChannel, _ := service.GetChannelConstraints(c).ResolvedPin()
	if pinnedChannel && pin.ChannelId <= 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"code": "invalid_channel"})
		return
	}
	channels, abilities, err := model.PluginReadChannels(c.Request.Context(), groups.ownerGroups, pin.ChannelId)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "server_error"})
		return
	}
	var policy modelListPolicy
	if !upstream {
		policy = requestModelListPolicy(c)
	}
	candidates, models := pluginReadScope(pinned, params, groups.ownerGroups, channels, abilities, policy)
	if len(candidates) == 0 {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"code": "resource_not_found"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	var input any
	if upstream {
		path, err := plugin.CallBuildReadPath(ctx, route.Build, request)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
			return
		}
		input, err = readPluginUpstream(ctx, c, plugin, path, groups.ownerGroups, candidates)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"code": "upstream_error"})
			return
		}
	} else {
		list := make([]any, 0, len(models))
		for _, name := range slices.Sorted(maps.Keys(models)) {
			list = append(list, map[string]any{"id": name, "supportsChat": models[name]})
		}
		input = list
	}
	reply, err := plugin.Engine.CallPath(ctx, "native", []string{route.Render}, request, input)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "render_failed"})
		return
	}
	// A client may send its api-key header on a redirect. Do not let the
	// renderer issue Location headers on these routes.
	wrapper, _ := reply.(map[string]any)
	_, hasStatus := wrapper["__status"]
	_, hasHeaders := wrapper["__headers"]
	if hasStatus && hasHeaders {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "render_failed"})
		return
	}
	if err := middleware.WriteNativeReply(c, http.StatusOK, reply); err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "render_failed"})
	}
}

// pluginReadScope matches the plugin and project before combining public
// model names. A multi-group channel participates in its first group only.
func pluginReadScope(pinned jsplugin.PinnedRoute, params map[string]string, groups []string, channels []model.Channel, abilities map[int][]model.Ability, policy modelListPolicy) (map[string][]*model.Channel, map[string]bool) {
	plugin, route := pinned.Plugin, pinned.Route
	models := make(map[string]bool)
	candidates := make(map[string][]*model.Channel)
	for i := range channels {
		channel := &channels[i]
		var setting dto.ChannelSettings
		var other dto.ChannelOtherSettings
		if channel.Setting == nil || common.UnmarshalJsonStr(*channel.Setting, &setting) != nil || setting.TaskPluginKey != plugin.Meta.Key {
			continue
		}
		if channel.OtherSettings != "" && common.UnmarshalJsonStr(channel.OtherSettings, &other) != nil {
			continue
		}
		if name := route.MatchParam; name != "" {
			var config map[string]any
			if params[name] == "" || common.Unmarshal(plugin.ChannelConfigFor(other.PluginConfig), &config) != nil || config[name] != params[name] {
				continue
			}
		}
		// Recheck membership against the channel snapshot too, in case a
		// channel changed between the ability and channel reads.
		channelGroups := channel.GetGroups()
		channelModels := make(map[string]bool)
		for name := range strings.SplitSeq(channel.Models, ",") {
			channelModels[name] = true
		}
		eligible := make(map[string]bool)
		relay := dto.AdvancedCustomConfig{Routes: plugin.Meta.ChannelRelayRoutes(other.PluginRoutes)}
		for _, ability := range abilities[channel.Id] {
			if !slices.Contains(channelGroups, ability.Group) || !channelModels[ability.Model] {
				continue
			}
			eligible[ability.Group] = true
			if route.Source != "models" || !policy.allows(ability.Model) {
				continue
			}
			_, chat := relay.MatchPathForModel("/v1/chat/completions", ability.Model)
			models[ability.Model] = models[ability.Model] || chat
		}
		for _, group := range groups {
			if eligible[group] {
				candidates[group] = append(candidates[group], channel)
				break
			}
		}
	}
	return candidates, models
}

// readPluginUpstream tries each eligible channel at most once, in Auto
// group order, highest priority first and by weight within a priority.
func readPluginUpstream(ctx context.Context, c *gin.Context, plugin *jsplugin.LoadedPlugin, path string, groups []string, candidates map[string][]*model.Channel) (any, error) {
	attempts := 0
	for _, group := range groups {
		remaining := candidates[group]
		slices.SortFunc(remaining, func(a, b *model.Channel) int {
			return cmp.Compare(b.GetPriority(), a.GetPriority())
		})
		for len(remaining) > 0 && attempts <= common.RetryTimes && ctx.Err() == nil {
			n := 1
			for n < len(remaining) && remaining[n].GetPriority() == remaining[0].GetPriority() {
				n++
			}
			channel, err := model.PickWeightedChannel(remaining[:n])
			if err != nil {
				return nil, err
			}
			index := slices.Index(remaining, channel)
			remaining = slices.Delete(remaining, index, index+1)
			attempts++
			status, raw, err := fetchPluginResource(ctx, plugin, channel, path)
			if err == nil {
				var body any
				if err := common.Unmarshal(raw, &body); err != nil {
					return nil, err
				}
				return map[string]any{"status": status, "body": body}, nil
			}
			logger.LogWarn(c, common.LogText("plugin read failed: plugin=%s channel_id=%d status=%d", plugin.Meta.Key, channel.Id, status))
			if status != 0 && !operation_setting.ShouldRetryByStatusCode(status) {
				return nil, err
			}
		}
		if attempts > 0 && !common.GetContextKeyBool(c, constant.ContextKeyTokenCrossGroupRetry) {
			break
		}
	}
	return nil, errors.New("no plugin channel could serve the read")
}

func fetchPluginResource(ctx context.Context, plugin *jsplugin.LoadedPlugin, candidate *model.Channel, path string) (int, []byte, error) {
	const maxReadResponseBytes = 1 << 20
	channel, err := candidate.PluginReadSnapshot(ctx)
	if err != nil {
		return 0, nil, err
	}
	baseURL := channel.GetBaseURL()
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.Fragment != "" || base.RawQuery != "" {
		return 0, nil, errors.New("read route requires an HTTPS channel base URL")
	}
	parsedPath, err := url.Parse(path)
	if err != nil || parsedPath.Scheme != "" || parsedPath.Host != "" || parsedPath.User != nil || parsedPath.Fragment != "" {
		return 0, nil, errors.New("read route path must be relative")
	}
	// Join escaped paths so encoded slashes stay inside their segments.
	base.RawPath = strings.TrimRight(base.EscapedPath(), "/") + parsedPath.EscapedPath()
	base.Path, err = url.PathUnescape(base.RawPath)
	if err != nil {
		return 0, nil, err
	}
	base.RawQuery = parsedPath.RawQuery
	if err := jsplugin.ValidateRequestURL(base.String(), baseURL, plugin.Meta.AllowedHosts); err != nil {
		return 0, nil, err
	}
	if !jsplugin.SameHTTPOrigin(base.String(), baseURL) || !strings.EqualFold(base.Scheme, "https") || base.User != nil {
		return 0, nil, errors.New("read route must stay on the HTTPS channel origin")
	}

	if common.TLSInsecureSkipVerify {
		return 0, nil, errors.New("plugin read blocked: verified TLS required")
	}
	line, index, err := service.PluginManagementKey(channel, plugin)
	if err != nil {
		return 0, nil, err
	}
	key, err := service.FreshPluginCredentialLine(ctx, plugin, channel.Id, index, line)
	if err != nil {
		return 0, nil, err
	}
	credential, hasCredential := jsplugin.ParseCredential(key)
	if hasCredential && credential.Plugin != plugin.Meta.Key {
		return 0, nil, fmt.Errorf("channel credential belongs to plugin %s", credential.Plugin)
	}
	settings := channel.GetSetting()
	settings.TLSInsecureSkipVerify = false
	config := plugin.ChannelConfigFor(channel.GetOtherSettings().PluginConfig)
	var token []byte
	hasExchange := plugin.HasProviderHook("exchangeKey")
	hasRefresh := plugin.HasProviderHook("refresh")
	hasSign := plugin.HasProviderHook("signRequest")
	if !hasCredential && hasExchange {
		token, err = service.PluginKeyToken(ctx, plugin, channel.Id, key, config, baseURL, settings.Proxy)
		if err != nil {
			return 0, nil, err
		}
	}
	// Execute the read directly so neither cross-origin nor same-origin 3xx
	// redirects are followed and the channel binding is rechecked before every send.
	// providerplugin.ReadResource follows same-origin 3xx and skips these strict read invariants.
	client, err := service.GetHttpClientWithProxySettings(settings.Proxy, settings)
	if err != nil {
		return 0, nil, err
	}
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	emptySum := sha256.Sum256(nil)
	emptyBodySHA256 := hex.EncodeToString(emptySum[:])
	canRenew := (hasCredential && hasRefresh) || (!hasCredential && hasExchange)
	renewed := false
	for {
		if hasRefresh || hasExchange {
			current, err := channel.PluginReadSnapshot(ctx)
			if err != nil {
				return 0, nil, err
			}
			stored, slot, err := service.PluginManagementKey(current, plugin)
			if err != nil || slot != index || stored != key ||
				lo.FromPtr(current.HeaderOverride) != lo.FromPtr(channel.HeaderOverride) {
				return 0, nil, model.ErrChannelKeyChanged
			}
		}
		target := *base
		header := http.Header{}
		if !hasCredential && key != "" && !hasSign && !hasExchange {
			header.Set("Authorization", "Bearer "+key)
		}
		apiKey := key
		if hasCredential {
			apiKey = ""
			for name, value := range credential.Headers {
				header.Set(name, value)
			}
		}
		if err := applyFetchModelsHeaderOverrides(channel, apiKey, header); err != nil {
			return 0, nil, err
		}
		if hasCredential && len(credential.Query) > 0 {
			query := target.Query()
			for name, value := range credential.Query {
				query.Set(name, value)
			}
			target.RawQuery = query.Encode()
		}
		if hasSign {
			flatHeaders := make(map[string]string, len(header))
			for name := range header {
				flatHeaders[name] = header.Get(name)
			}
			hookCtx := jsplugin.CredentialContext{BaseURL: baseURL, APIKey: key, Config: config, Token: token}
			if hasCredential {
				hookCtx = jsplugin.CredentialContext{BaseURL: baseURL, Credential: credential.Data, Config: config}
			}
			signed, err := plugin.CallSignRequest(ctx, hookCtx, http.MethodGet, target.String(), flatHeaders, emptyBodySHA256)
			if err != nil {
				return 0, nil, err
			}
			for name, value := range signed.Headers {
				header.Set(name, value)
			}
			if len(signed.Query) > 0 {
				query := target.Query()
				for name, value := range signed.Query {
					query.Set(name, value)
				}
				target.RawQuery = query.Encode()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return 0, nil, errors.New("build plugin read request failed")
		}
		for name, values := range header {
			for _, value := range values {
				req.Header.Add(name, value)
			}
			if strings.EqualFold(name, "Host") {
				req.Host = header.Get(name)
			}
		}
		resp, err := noRedirects.Do(req)
		if err != nil {
			var urlErr *url.Error
			if errors.As(err, &urlErr) && urlErr != nil {
				sanitized := *urlErr
				if parsed, parseErr := url.Parse(strings.TrimSpace(urlErr.URL)); parseErr == nil && parsed.Scheme != "" && parsed.Host != "" {
					sanitized.URL = strings.ToLower(parsed.Scheme) + "://" + parsed.Host
				} else {
					sanitized.URL = "[invalid-url]"
				}
				return 0, nil, &sanitized
			}
			return 0, nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxReadResponseBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				return resp.StatusCode, nil, readErr
			}
			if int64(len(raw)) > maxReadResponseBytes {
				return resp.StatusCode, nil, fmt.Errorf("upstream response exceeds %d bytes", maxReadResponseBytes)
			}
			return resp.StatusCode, raw, nil
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !canRenew {
			return resp.StatusCode, nil, errors.New("upstream read failed")
		}
		if renewed || ctx.Err() != nil {
			if !hasCredential {
				service.InvalidatePluginKeyToken(plugin, channel.Id, key, config, baseURL, token)
			}
			return resp.StatusCode, nil, errors.New("upstream read unauthorized")
		}
		renewed = true
		if !hasCredential {
			service.InvalidatePluginKeyToken(plugin, channel.Id, key, config, baseURL, token)
			token, err = service.PluginKeyToken(ctx, plugin, channel.Id, key, config, baseURL, settings.Proxy)
			if err != nil {
				return resp.StatusCode, nil, err
			}
			continue
		}
		refreshed, err := service.RefreshPluginCredential(ctx, channel.Id, index, key)
		if err != nil {
			return resp.StatusCode, nil, err
		}
		nextCred, ok := jsplugin.ParseCredential(refreshed)
		if !ok {
			return resp.StatusCode, nil, errors.New("refreshed key is not a plugin credential")
		}
		if nextCred.Plugin != plugin.Meta.Key {
			return resp.StatusCode, nil, fmt.Errorf("channel credential belongs to plugin %s", nextCred.Plugin)
		}
		credential, key = nextCred, refreshed
	}
}
