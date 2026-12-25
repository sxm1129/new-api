package providerplugin

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

// MaxBalanceResponseBytes bounds a reply parseBalance reads.
const MaxBalanceResponseBytes = 1 << 20

// ManagementClient configures the channel management requests of a plugin, the
// model list fetch and the balance query. Override applies the channel's
// header overrides with the value {api_key} stands for.
//
// Deprecated: Send is retained for caller compatibility only; management
// requests always use the redirect- and SSRF-enforcing transport built from
// info.ChannelSetting.
type ManagementClient struct {
	Override func(header http.Header, apiKey string) error
	Send     func(request *http.Request) (*http.Response, error)
}

// managementAdaptor is an adaptor for the management requests of the
// channel described by info, outside any relay request.
func managementAdaptor(ctx context.Context, plugin *jsplugin.LoadedPlugin, info *relaycommon.RelayInfo) (*Adaptor, error) {
	a := &Adaptor{}
	a.Init(info)
	a.plugin = plugin
	if a.credential != nil && a.credential.Plugin != plugin.Meta.Key {
		return nil, fmt.Errorf("channel credential belongs to plugin %s", a.credential.Plugin)
	}
	a.config = plugin.ChannelConfigFor(info.ChannelOtherSettings.PluginConfig)
	if a.credential == nil && plugin.HasProviderHook("exchangeKey") {
		token, err := service.PluginKeyToken(ctx, plugin, info.ChannelId, info.ApiKey, a.config, info.ChannelBaseUrl, info.ChannelSetting.Proxy)
		if err != nil {
			return nil, err
		}
		a.token = token
	}
	return a, nil
}

// renewManagement is renew outside a relay request.
func (a *Adaptor) renewManagement(ctx context.Context, info *relaycommon.RelayInfo) error {
	if a.credential == nil {
		service.InvalidatePluginKeyToken(a.plugin, info.ChannelId, info.ApiKey, a.config, info.ChannelBaseUrl, a.token)
		token, err := service.PluginKeyToken(ctx, a.plugin, info.ChannelId, info.ApiKey, a.config, info.ChannelBaseUrl, info.ChannelSetting.Proxy)
		if err != nil {
			return err
		}
		a.token = token
		return nil
	}
	line, err := service.RefreshPluginCredential(ctx, info.ChannelId, credentialIndex(info), info.ApiKey)
	if err != nil {
		return err
	}
	credential, ok := jsplugin.ParseCredential(line)
	if !ok {
		return errors.New("refreshed key is not a plugin credential")
	}
	a.credential, info.ApiKey = credential, line
	return nil
}

// FetchModelList fetches the model list of a channel through its plugin's
// /v1/models relay route, built as a relay request on that route is: a
// credential line's headers and query stand in for the route auth, the
// channel's header overrides and signRequest apply. A route with the plugin
// converter answers in the vendor's format; convertResponse turns the reply
// into an OpenAI model list or chains the next page. A 401, or the plugin's
// error with that status, refreshes the credential or exchanges the key
// again once and sends the request again.
func FetchModelList(ctx context.Context, plugin *jsplugin.LoadedPlugin, info *relaycommon.RelayInfo, client ManagementClient) ([]byte, error) {
	a, err := managementAdaptor(ctx, plugin, info)
	if err != nil {
		return nil, err
	}
	route, ok := plugin.Meta.ModelListRoute()
	if !ok {
		return nil, fmt.Errorf("plugin %s has no %s relay route", plugin.Meta.Key, dto.AdvancedCustomModelListPath)
	}
	converted := strings.TrimSpace(route.Converter) == jsplugin.ProviderConverter
	var step jsplugin.ConvertedRequest
	var state []byte
	renewed := false
	for followUps := 0; ; {
		a.useTarget(step.Path, step.URL)
		requestURL, header, err := a.Adaptor.BuildModelListRequest(info)
		if err != nil {
			return nil, sanitizeManagementError(err)
		}
		crossOrigin, allowCredentials, err := a.validateManagementTarget("model list", requestURL, info.ChannelBaseUrl)
		if err != nil {
			return nil, err
		}
		resp, err := a.sendManagement(ctx, info, requestURL, header, step, client, crossOrigin, allowCredentials)
		if err != nil {
			return nil, err
		}
		raw, err := readLimited(resp, maxBodyBytes())
		if err != nil {
			return nil, err
		}
		canRenew := a.canRenew() && !renewed
		if resp.StatusCode == http.StatusUnauthorized && canRenew {
			renewed = true
			if err = a.renewManagement(ctx, info); err != nil {
				return nil, err
			}
			continue
		}
		if !converted {
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("status code: %d", resp.StatusCode)
			}
			return raw, nil
		}
		hookCtx := jsplugin.HookContext{BaseURL: info.ChannelBaseUrl, Path: dto.AdvancedCustomModelListPath, Config: a.config, Token: a.token, State: state}
		result, upstreamErr, err := plugin.CallConvertResponse(ctx, hookCtx, resp.StatusCode, firstValues(resp.Header), raw)
		switch {
		case err == nil && upstreamErr != nil && upstreamErr.Status == http.StatusUnauthorized && canRenew:
			renewed = true
			if err = a.renewManagement(ctx, info); err != nil {
				return nil, err
			}
			continue
		case err == nil && upstreamErr != nil:
			return nil, upstreamErr
		case err == nil && result.Next != nil:
			if followUps++; followUps > MaxFollowUps {
				return nil, fmt.Errorf("plugin %s chained more than %d model list requests", plugin.Meta.Key, MaxFollowUps)
			}
			step, state = *result.Next, result.State
			if err = sleep(ctx, step.Delay); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			return nil, fmt.Errorf("status code: %d", resp.StatusCode)
		case err != nil:
			return nil, err
		}
		return result.Body, nil
	}
}

// ReadResource retries a rejected GET once with a renewed credential.
// Both attempts share the read deadline. Only a success reaches the renderer.
func ReadResource(ctx context.Context, plugin *jsplugin.LoadedPlugin, info *relaycommon.RelayInfo, path string, client ManagementClient) (int, []byte, error) {
	step := jsplugin.ConvertedRequest{Path: path, Method: http.MethodGet}
	requestURL, err := managementURL(info.ChannelBaseUrl, step)
	if err != nil {
		return 0, nil, err
	}
	a, err := managementAdaptor(ctx, plugin, info)
	if err != nil {
		return 0, nil, err
	}
	crossOrigin, allowCredentials, err := a.validateManagementTarget("read", requestURL, info.ChannelBaseUrl)
	if err != nil {
		return 0, nil, err
	}
	renewed := false
	for {
		header := http.Header{}
		if a.credential == nil && info.ApiKey != "" && !plugin.HasProviderHook("signRequest") && !plugin.HasProviderHook("exchangeKey") {
			header.Set("Authorization", "Bearer "+info.ApiKey)
		}
		resp, err := a.sendManagement(ctx, info, requestURL, header, step, client, crossOrigin, allowCredentials)
		if err != nil {
			return 0, nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			raw, err := readLimited(resp, 1<<20)
			return resp.StatusCode, raw, err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !a.canRenew() {
			return resp.StatusCode, nil, errors.New("upstream read failed")
		}
		if renewed || ctx.Err() != nil {
			// An exchanged token may have no expiry. Never cache one the
			// vendor rejected, even when this read has no more retries.
			if a.credential == nil {
				service.InvalidatePluginKeyToken(plugin, info.ChannelId, info.ApiKey, a.config, info.ChannelBaseUrl, a.token)
			}
			return resp.StatusCode, nil, errors.New("upstream read unauthorized")
		}
		renewed = true
		if err := a.renewManagement(ctx, info); err != nil {
			return resp.StatusCode, nil, err
		}
	}
}

// QueryBalance queries a channel's balance with the plugin's
// buildBalanceRequest and parseBalance, which may chain more requests. A
// request's path joins the channel base URL; its url must be on the base URL
// host or a host of meta.allowedHosts, as the credential goes with it. The
// credential's headers and query, the channel's header overrides and
// signRequest apply; a 401 refreshes the credential or exchanges the key
// again once and sends the request again.
func QueryBalance(ctx context.Context, plugin *jsplugin.LoadedPlugin, info *relaycommon.RelayInfo, client ManagementClient) (jsplugin.BalanceResult, error) {
	a, err := managementAdaptor(ctx, plugin, info)
	if err != nil {
		return jsplugin.BalanceResult{}, err
	}
	step, err := plugin.CallBuildBalanceRequest(ctx, a.credentialContext(info))
	if err != nil {
		return jsplugin.BalanceResult{}, err
	}
	state := step.State
	renewed := false
	for followUps := 0; ; {
		requestURL, err := managementURL(info.ChannelBaseUrl, step)
		if err != nil {
			return jsplugin.BalanceResult{}, sanitizeManagementError(err)
		}
		crossOrigin, allowCredentials, err := a.validateManagementTarget("balance", requestURL, info.ChannelBaseUrl)
		if err != nil {
			return jsplugin.BalanceResult{}, err
		}
		resp, err := a.sendManagement(ctx, info, requestURL, http.Header{}, step, client, crossOrigin, allowCredentials)
		if err != nil {
			return jsplugin.BalanceResult{}, err
		}
		raw, err := readLimited(resp, MaxBalanceResponseBytes)
		if err != nil {
			return jsplugin.BalanceResult{}, err
		}
		if resp.StatusCode == http.StatusUnauthorized && a.canRenew() && !renewed {
			renewed = true
			if err = a.renewManagement(ctx, info); err != nil {
				return jsplugin.BalanceResult{}, err
			}
			continue
		}
		parsed, err := plugin.CallParseBalance(ctx, a.credentialContext(info), state, jsplugin.UpstreamResponse{Status: resp.StatusCode, Headers: firstValues(resp.Header), Body: raw})
		if err != nil {
			return jsplugin.BalanceResult{}, err
		}
		if parsed.Balance != nil {
			return *parsed.Balance, nil
		}
		if followUps++; followUps > MaxFollowUps {
			return jsplugin.BalanceResult{}, fmt.Errorf("plugin %s chained more than %d balance requests", plugin.Meta.Key, MaxFollowUps)
		}
		step, state = *parsed.Next, parsed.State
		if err = sleep(ctx, step.Delay); err != nil {
			return jsplugin.BalanceResult{}, err
		}
	}
}

// managementURL resolves the address of a balance or native read request.
func managementURL(baseURL string, step jsplugin.ConvertedRequest) (string, error) {
	if step.URL != "" {
		return step.URL, nil
	}
	if step.Path == "" {
		return "", errors.New("balance request needs a path or url")
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Host == "" {
		return "", errors.New("channel base URL is required for a balance request path")
	}
	path, err := url.Parse(step.Path)
	if err != nil {
		return "", err
	}
	// Join escaped paths so that an encoded slash stays inside its segment,
	// including when the base URL itself ends in one.
	base.RawPath = strings.TrimRight(base.EscapedPath(), "/") + path.EscapedPath()
	base.Path, err = url.PathUnescape(base.RawPath)
	if err != nil {
		return "", err
	}
	base.RawQuery = path.RawQuery
	return base.String(), nil
}

func redactURLOrigin(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "[invalid-url]"
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host
}

func sanitizeManagementError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil {
		sanitized := *urlErr
		sanitized.URL = redactURLOrigin(urlErr.URL)
		return &sanitized
	}
	return err
}

func (a *Adaptor) validateManagementTarget(kind, requestURL, baseURL string) (crossOrigin bool, allowCredentials bool, err error) {
	if err := jsplugin.ValidateRequestURL(requestURL, baseURL, a.plugin.Meta.AllowedHosts); err != nil {
		return false, false, err
	}
	reqParsed, err := url.Parse(strings.TrimSpace(requestURL))
	if err != nil || reqParsed.Scheme == "" || reqParsed.Host == "" {
		return false, false, errors.New("plugin request URL must be absolute")
	}
	if !strings.EqualFold(reqParsed.Scheme, "http") && !strings.EqualFold(reqParsed.Scheme, "https") {
		return false, false, fmt.Errorf("plugin %s request scheme %q is not allowed", kind, reqParsed.Scheme)
	}
	if reqParsed.User != nil {
		return false, false, fmt.Errorf("plugin %s request URL must not contain userinfo", kind)
	}
	baseParsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || baseParsed.Scheme == "" || baseParsed.Host == "" {
		return false, false, errors.New("channel base URL is invalid")
	}
	if strings.EqualFold(baseParsed.Scheme, "https") &&
		strings.EqualFold(reqParsed.Scheme, "http") &&
		strings.EqualFold(reqParsed.Hostname(), baseParsed.Hostname()) {
		return false, false, fmt.Errorf("plugin %s request scheme downgrade from https to http for host %q is not allowed", kind, reqParsed.Host)
	}
	crossOrigin = !jsplugin.SameHTTPOrigin(requestURL, baseURL)
	allowCredentials = !crossOrigin || a.isCredentialTargetAllowed(requestURL, baseURL)
	if crossOrigin {
		if !allowCredentials {
			return false, false, fmt.Errorf("plugin %s request origin %q is not same-origin or in allowedHosts", kind, redactURLOrigin(requestURL))
		}
		if err := service.ValidateSSRFProtectedFetchURL(redactURLOrigin(requestURL)); err != nil {
			return false, false, fmt.Errorf("plugin %s cross-origin request blocked: %w", kind, err)
		}
	}
	return crossOrigin, allowCredentials, nil
}

// sendManagement sends one management request built on header: the step's
// method, headers and body, the credential's headers and query, the channel's
// header overrides and signRequest.
func (a *Adaptor) sendManagement(ctx context.Context, info *relaycommon.RelayInfo, requestURL string, header http.Header, step jsplugin.ConvertedRequest, client ManagementClient, crossOrigin bool, allowCredentials bool) (*http.Response, error) {
	if crossOrigin || step.URL != "" {
		if !strings.HasPrefix(strings.ToLower(requestURL), "https://") || info.ChannelSetting.TLSInsecureSkipVerify || common.TLSInsecureSkipVerify {
			return nil, errors.New("plugin management target blocked: verified TLS required")
		}
		if crossOrigin {
			if err := service.ValidatePluginCrossOriginURL(requestURL, info.ChannelSetting.Proxy); err != nil {
				return nil, err
			}
		}
	}
	body, contentType, err := nextRequestBody(step, nil)
	if err != nil {
		return nil, err
	}
	method := step.Method
	if method == "" {
		method = http.MethodGet
		if body != nil {
			method = http.MethodPost
		}
	}
	if !allowCredentials {
		header = http.Header{}
		if step.URL != "" {
			requestURL = step.URL
		}
	}
	if body != nil {
		header.Set("Content-Type", cmp.Or(contentType, "application/json"))
	}
	if err = a.applyStepHeaders(header, step.Headers); err != nil {
		return nil, err
	}
	target, err := url.Parse(requestURL)
	if err != nil {
		return nil, errors.New("plugin management request URL is invalid")
	}
	if allowCredentials {
		apiKey := info.ApiKey
		if a.credential != nil {
			apiKey = ""
			for name, value := range a.credential.Headers {
				header.Set(name, value)
			}
		}
		if client.Override != nil {
			if err = client.Override(header, apiKey); err != nil {
				return nil, err
			}
		}
		if a.credential != nil && len(a.credential.Query) > 0 {
			query := target.Query()
			for name, value := range a.credential.Query {
				query.Set(name, value)
			}
			target.RawQuery = query.Encode()
		}
		a.bodySHA256 = bodyHash(body)
		if err = a.sign(ctx, info, method, target, header); err != nil {
			return nil, err
		}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, errors.New("build plugin management request failed")
	}
	for name, values := range header {
		for _, value := range values {
			request.Header.Add(name, value)
		}
		if strings.EqualFold(name, "Host") {
			request.Host = header.Get(name)
		}
	}
	if client.Send != nil && !crossOrigin {
		resp, doErr := client.Send(request)
		return resp, sanitizeManagementError(doErr)
	}
	if crossOrigin {
		resp, doErr := a.doCrossOriginStepRequest(nil, request, info)
		return resp, sanitizeManagementError(doErr)
	}
	var managedClient http.Client
	if client.Send == nil {
		var setting dto.ChannelSettings
		if info != nil && info.ChannelMeta != nil {
			setting = info.ChannelSetting
		}
		httpClient, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
		if err != nil {
			return nil, err
		}
		managedClient = *httpClient
	}
	// Allow only same-origin non-downgrading redirects (blocking cross-origin
	// redirects so credentials never leak to another host or over plaintext HTTP).
	managedClient.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if next == nil || next.URL == nil || next.URL.User != nil {
			return http.ErrUseLastResponse
		}
		if len(via) > 0 && via[0].URL != nil &&
			strings.EqualFold(via[0].URL.Scheme, "https") &&
			strings.EqualFold(next.URL.Scheme, "http") {
			return http.ErrUseLastResponse
		}
		if !jsplugin.SameHTTPOrigin(next.URL.String(), info.ChannelBaseUrl) {
			return http.ErrUseLastResponse
		}
		if len(via) > 0 {
			for name, values := range via[0].Header {
				if strings.EqualFold(name, "Content-Length") || strings.EqualFold(name, "Transfer-Encoding") {
					continue
				}
				if (next.Method == http.MethodGet || next.Method == http.MethodHead) && strings.EqualFold(name, "Content-Type") {
					continue
				}
				if len(next.Header.Values(name)) == 0 {
					for _, value := range values {
						next.Header.Add(name, value)
					}
				}
			}
		}
		return nil
	}
	if client.Send != nil {
		// Delegate to caller-supplied Send (test doubles and custom transports);
		// when nil, managedClient enforces same-origin non-downgrading redirects.
		// Never pass http.DefaultClient.Do from production callers — leave Send nil.
		resp, doErr := client.Send(request)
		return resp, sanitizeManagementError(doErr)
	}
	resp, doErr := managedClient.Do(request)
	return resp, sanitizeManagementError(doErr)
}

func readLimited(resp *http.Response, limit int64) ([]byte, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("upstream response exceeds %d bytes", limit)
	}
	return raw, nil
}

func sleep(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
