package providerplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	common2 "github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// MaxFollowUps is how many requests a plugin may chain after the first one
// of a client request, a model list fetch or a balance query.
const (
	MaxFollowUps = 32

	internalTTSBillableCharsHeader   = "X-New-API-TTS-Billable-Chars"
	internalSTTDurationSecondsHeader = "X-New-API-STT-Duration-Seconds"
	maxPluginTTSBillableChars        = 10_000_000
	maxPluginSTTDurationSeconds      = 86400
)

func stripInternalBillingHeaders(header http.Header) {
	if header == nil {
		return
	}
	for key := range header {
		if strings.EqualFold(key, internalTTSBillableCharsHeader) ||
			strings.EqualFold(key, internalSTTDurationSecondsHeader) {
			delete(header, key)
		}
	}
}

func consumePluginBillingHeader(c *gin.Context, info *relaycommon.RelayInfo, name, value string) bool {
	trimmedName := strings.TrimSpace(name)
	trimmedValue := strings.TrimSpace(value)
	switch {
	case strings.EqualFold(trimmedName, internalTTSBillableCharsHeader):
		if chars, err := strconv.Atoi(trimmedValue); err == nil && chars >= 1 && chars <= maxPluginTTSBillableChars {
			if info != nil {
				info.PluginTTSBillableChars = chars
			}
		} else if c != nil {
			logger.LogWarn(c, common2.LogText("ignoring invalid %s header value %q", internalTTSBillableCharsHeader, value))
		}
		return true
	case strings.EqualFold(trimmedName, internalSTTDurationSecondsHeader):
		if secs, err := strconv.ParseFloat(trimmedValue, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs > 0 && secs <= maxPluginSTTDurationSeconds {
			if info != nil {
				info.PluginSTTDurationSeconds = secs
			}
		} else if c != nil {
			logger.LogWarn(c, common2.LogText("ignoring invalid %s header value %q", internalSTTDurationSecondsHeader, value))
		}
		return true
	default:
		return false
	}
}

func sameOrigin(targetURL, baseURL string) bool {
	target, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || target.Scheme == "" || target.Host == "" {
		return false
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return false
	}
	return strings.EqualFold(target.Scheme, base.Scheme) &&
		canonicalOriginHost(target) == canonicalOriginHost(base)
}

func canonicalOriginHost(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" || (port == "80" && strings.EqualFold(u.Scheme, "http")) || (port == "443" && strings.EqualFold(u.Scheme, "https")) {
		return host
	}
	return net.JoinHostPort(host, port)
}

func httpOriginCheckURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(strings.ToLower(trimmed), "wss://"):
		return "https://" + trimmed[len("wss://"):]
	case strings.HasPrefix(strings.ToLower(trimmed), "ws://"):
		return "http://" + trimmed[len("ws://"):]
	default:
		return trimmed
	}
}

func (a *Adaptor) isCredentialTargetAllowed(targetURL, baseURL string) bool {
	if sameOrigin(targetURL, baseURL) {
		return true
	}
	if a.plugin == nil || len(a.plugin.Meta.AllowedHosts) == 0 {
		return false
	}
	return jsplugin.ValidateServiceURL(targetURL, a.plugin.Meta.AllowedHosts) == nil
}

func ssrfProtectedDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		fetchSetting := system_setting.GetFetchSetting()
		if !fetchSetting.EnableSSRFProtection {
			return dialer.DialContext(ctx, network, addr)
		}
		protection, err := common2.NewSSRFProtectionFromFetchSetting(
			fetchSetting.AllowPrivateIp,
			fetchSetting.DomainFilterMode,
			fetchSetting.IpFilterMode,
			fetchSetting.DomainList,
			fetchSetting.IpList,
			fetchSetting.AllowedPorts,
			fetchSetting.ApplyIPFilterForDomain,
		)
		if err != nil {
			return nil, err
		}
		host, portText, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %s: %w", addr, err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			return nil, fmt.Errorf("invalid port: %s", portText)
		}
		if err := protection.ValidateNetworkTarget(host, port); err != nil {
			return nil, err
		}
		if ip := net.ParseIP(host); ip != nil {
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), portText))
		}
		if !protection.ApplyIPFilterForDomain {
			return dialer.DialContext(ctx, network, addr)
		}
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("DNS resolution failed for %s: %v", host, err)
		}
		var candidateIPs []net.IP
		for _, ipAddr := range resolved {
			ip := ipAddr.IP
			if ip == nil {
				continue
			}
			if (network == "tcp4" && ip.To4() == nil) || (network == "tcp6" && ip.To4() != nil) {
				continue
			}
			if err := protection.ValidateResolvedIP(host, ip); err != nil {
				return nil, err
			}
			candidateIPs = append(candidateIPs, ip)
		}
		var lastDialErr error
		for _, ip := range candidateIPs {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), portText))
			if dialErr == nil {
				return conn, nil
			}
			lastDialErr = dialErr
		}
		if lastDialErr != nil {
			return nil, lastDialErr
		}
		return nil, fmt.Errorf("DNS resolution for %s returned no usable IP addresses", host)
	}
}

func newCrossOriginSSRFClient(req *http.Request, tlsInsecureSkipVerify bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	var proxyFunc func(*http.Request) (*url.URL, error)
	dialContext := dialer.DialContext
	if envProxy, err := http.ProxyFromEnvironment(req); err == nil && envProxy != nil {
		proxyFunc = http.ProxyURL(envProxy)
	} else {
		dialContext = ssrfProtectedDialContext(dialer)
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		ForceAttemptHTTP2: true,
		Proxy:             proxyFunc,
		DialContext:       dialContext,
	}
	if tlsInsecureSkipVerify || common2.TLSInsecureSkipVerify {
		transport.TLSClientConfig = common2.InsecureTLSConfig.Clone()
	}
	client := &http.Client{
		Transport: transport,
	}
	if common2.RelayTimeout != 0 {
		client.Timeout = time.Duration(common2.RelayTimeout) * time.Second
	}
	return client
}

// stepOutcome is what the response to one request of a chain led to: the
// client response, or the next request with the state it carries.
type stepOutcome struct {
	response *http.Response
	next     *jsplugin.ConvertedRequest
	state    json.RawMessage
	tools    map[string]int
}

func (o stepOutcome) close() {
	if o.response != nil && o.response.Body != nil {
		_ = o.response.Body.Close()
	}
}

// runChain sends the first request of a plugin route and every request the
// plugin chains after it, and returns the client response. A rejected
// credential or token is renewed once per client request, and the request it
// rejected is sent again.
func (a *Adaptor) runChain(c *gin.Context, info *relaycommon.RelayInfo, first jsplugin.ConvertedRequest, body []byte, contentType string, files map[string]*multipart.FileHeader) (any, error) {
	step, state := first, first.State
	renewed := false
	for followUps := 0; ; {
		resp, err := a.sendStep(c, info, step, body, contentType, followUps == 0)
		if err != nil {
			return nil, err
		}
		canRenew := a.canRenew()
		rejected := canRenew && a.rejected(c, info, resp)
		outcome, err := a.readStep(c, info, resp, step, state, followUps == 0)
		if err != nil {
			return nil, err
		}
		// The plugin's error with status 401 rejects the credential too.
		rejected = rejected || (canRenew && outcome.response != nil && outcome.response.StatusCode == http.StatusUnauthorized)
		if rejected && !renewed {
			renewed = true
			if a.renew(c, info) == nil {
				if info != nil {
					info.PluginTTSBillableChars = 0
					info.PluginSTTDurationSeconds = 0
				}
				outcome.close()
				continue
			}
		}
		a.addTools(outcome.tools)
		if outcome.next == nil {
			return outcome.response, nil
		}
		if followUps++; followUps > MaxFollowUps {
			return nil, types.NewError(fmt.Errorf("plugin %s chained more than %d requests", a.plugin.Meta.Key, MaxFollowUps), types.ErrorCodeBadResponse)
		}
		step, state = *outcome.next, outcome.state
		if body, contentType, err = nextRequestBody(step, files); err != nil {
			return nil, types.NewError(fmt.Errorf("plugin %s next request: %w", a.plugin.Meta.Key, err), types.ErrorCodeBadResponse)
		}
		if err = sleep(c.Request.Context(), step.Delay); err != nil {
			return nil, err
		}
	}
}

// nextRequestBody is the body and content type of a chained request: its
// body with $file markers filled in, its form, its client file, or none.
func nextRequestBody(step jsplugin.ConvertedRequest, files map[string]*multipart.FileHeader) ([]byte, string, error) {
	if !step.HasBody() {
		return nil, "", nil
	}
	body, contentType, err := upstreamBody(step, files, false)
	if err != nil || step.Body == nil {
		return body, contentType, err
	}
	body, err = replaceFileMarkers(body, files)
	return body, contentType, err
}

// bodyHash is the hex SHA-256 of a request body, which signRequest gets.
func bodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// sendStep sends one request of a plugin route as DoApiRequest does, with
// the request's own method, address and headers: the route or credential
// auth, the channel's header overrides and signRequest apply to each one.
// prepareRequest's header effects apply to the first request only.
func (a *Adaptor) sendStep(c *gin.Context, info *relaycommon.RelayInfo, step jsplugin.ConvertedRequest, body []byte, contentType string, first bool) (*http.Response, error) {
	a.useTarget(step.Path, step.URL)
	a.contentType = contentType
	if !first {
		a.headerEffects = nil
	}
	method := step.Method
	switch {
	case method != "":
	case first:
		method = c.Request.Method
	case step.HasBody():
		method = http.MethodPost
	default:
		method = http.MethodGet
	}
	a.bodySHA256 = bodyHash(body)
	// A credential line is no API key, so {api_key} in header overrides is
	// empty while the request is built.
	if a.credential != nil {
		line := info.ApiKey
		info.ApiKey = ""
		defer func() { info.ApiKey = line }()
	}
	crossOrigin := step.URL != "" && !sameOrigin(step.URL, info.ChannelBaseUrl)
	allowCredentials := !crossOrigin || a.isCredentialTargetAllowed(step.URL, info.ChannelBaseUrl)
	var requestURL string
	var err error
	if allowCredentials {
		requestURL, err = a.GetRequestURL(info)
		if err != nil {
			return nil, fmt.Errorf("get request url failed: %w", err)
		}
	} else {
		// Cross-origin URL outside meta.allowedHosts (e.g. pre-signed third-party
		// object download): never attach route-template auth query or credential query.
		requestURL = step.URL
	}
	// The request sender closes the body, so a request without one gets an
	// empty body.
	var reader io.Reader = http.NoBody
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, requestURL, reader)
	if err != nil {
		return nil, fmt.Errorf("new request failed: %w", err)
	}
	if allowCredentials {
		headers := req.Header
		if err = a.SetupRequestHeader(c, &headers, info); err != nil {
			return nil, fmt.Errorf("setup request header failed: %w", err)
		}
		if body == nil {
			req.Header.Del("Content-Type")
		}
	} else if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if err = a.applyStepHeaders(req.Header, step.Headers); err != nil {
		return nil, err
	}
	if allowCredentials {
		if err = channel.ApplyHeaderOverride(info, c, req); err != nil {
			return nil, err
		}
		if err = a.sign(c.Request.Context(), info, req.Method, req.URL, req.Header); err != nil {
			return nil, fmt.Errorf("sign request failed: %w", err)
		}
	}
	var resp *http.Response
	if crossOrigin {
		resp, err = a.doCrossOriginStepRequest(c, req, info)
		if err != nil {
			return nil, err
		}
	} else {
		resp, err = channel.DoRequest(c, req, info)
		if err != nil {
			return nil, fmt.Errorf("do request failed: %w", err)
		}
	}
	stripInternalBillingHeaders(resp.Header)
	return resp, nil
}

func (a *Adaptor) doCrossOriginStepRequest(c *gin.Context, req *http.Request, info *relaycommon.RelayInfo) (*http.Response, error) {
	if err := service.ValidateSSRFProtectedFetchURL(req.URL.String()); err != nil {
		return nil, types.NewErrorWithStatusCode(
			fmt.Errorf("plugin cross-origin request blocked: %w", err),
			types.ErrorCodeDoRequestFailed,
			http.StatusForbidden,
			types.ErrOptionWithSkipRetry(),
		)
	}
	var relayClient http.Client
	if strings.TrimSpace(info.ChannelSetting.Proxy) != "" {
		proxiedClient, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
		if err != nil {
			return nil, types.NewError(fmt.Errorf("new proxy http client failed: %w", err), types.ErrorCodeDoRequestFailed)
		}
		relayClient = *proxiedClient
	} else {
		client := service.GetSSRFProtectedHTTPClient()
		if client != nil && !info.ChannelSetting.TLSInsecureSkipVerify {
			relayClient = *client
		} else {
			relayClient = *newCrossOriginSSRFClient(req, info.ChannelSetting.TLSInsecureSkipVerify)
		}
	}
	relayClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if c != nil && c.Request != nil {
		req = req.WithContext(c.Request.Context())
		common2.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, req.URL.Scheme+"://"+req.URL.Host)
	}
	resp, err := relayClient.Do(req)
	if err != nil {
		reason := err.Error()
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			reason = fmt.Sprintf("%s %s: %v", urlErr.Op, req.URL.Host, urlErr.Err)
		}
		if c != nil {
			logger.LogError(c, common2.LogText("do cross-origin plugin request failed: %s", reason))
		}
		return nil, types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithHideErrMsg("upstream error: do request failed"))
	}
	if resp == nil {
		return nil, errors.New("resp is nil")
	}
	if c != nil {
		if upID := resp.Header.Get(common2.RequestIdKey); upID != "" {
			c.Set(common2.UpstreamRequestIdKey, upID)
		}
	}
	return resp, nil
}

// useTarget sends the next request to path or target, or to the route's
// address when both are empty.
func (a *Adaptor) useTarget(path, target string) {
	a.overrideURL = target
	if target != "" {
		a.Adaptor.UseUpstreamURL(target)
		return
	}
	a.Adaptor.UseUpstreamPath(path)
}

// applyStepHeaders sets the headers a hook gave a request. They cannot touch
// the route auth header, the credential's headers or the content type, which
// is the contentType member; utils headers rules reject transport headers.
func (a *Adaptor) applyStepHeaders(header http.Header, stepHeaders map[string]string) error {
	for name, value := range stepHeaders {
		if strings.EqualFold(strings.TrimSpace(name), "Content-Type") || a.protectedHeader(name) {
			return types.NewError(fmt.Errorf("plugin %s request header %q is set by the host", a.plugin.Meta.Key, name), types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		header.Set(name, value)
	}
	return nil
}

// readStep turns the response to one request of a chain into its outcome. A
// success response to a nativeResponse request goes to the route's handler as
// it came. Any other success response is read as a stream when the request
// asked for one, when the first request of a streaming client leaves it open,
// or when its content type is an event stream; its conversion is the client
// response. Any other response goes to convertResponse.
func (a *Adaptor) readStep(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, step jsplugin.ConvertedRequest, state json.RawMessage, first bool) (stepOutcome, error) {
	stripInternalBillingHeaders(resp.Header)
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	if success && step.NativeResponse {
		return stepOutcome{response: resp}, nil
	}
	if success && streamedResponse(resp, step, info, first) {
		converter := a.newStreamConverter(c, info, state, resp.Body, nil)
		converter.source = converter.streamSource(resp)
		response, err := converter.respond(c, resp.Header)
		return stepOutcome{response: response, tools: converter.tools}, err
	}
	header := resp.Header.Clone()
	header.Del("Content-Length")
	header.Del("Content-Encoding")
	stripInternalBillingHeaders(header)
	limit := maxBodyBytes()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		_ = resp.Body.Close()
		return stepOutcome{}, err
	}
	if int64(len(raw)) > limit {
		if !success {
			resp.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(raw), resp.Body), Closer: resp.Body}
			return stepOutcome{response: resp}, nil
		}
		_ = resp.Body.Close()
		return stepOutcome{}, fmt.Errorf("upstream response exceeds %d bytes", limit)
	}
	_ = resp.Body.Close()
	hookCtx := a.hookContext(c, info)
	hookCtx.State = state
	converted, upstreamErr, err := a.plugin.CallConvertResponse(c.Request.Context(), hookCtx, resp.StatusCode, firstValues(resp.Header), raw)
	switch {
	case err == nil && upstreamErr != nil:
		return stepOutcome{response: upstreamErrorResponse(upstreamErr, resp.StatusCode)}, nil
	case err == nil && converted.Next != nil:
		// A chain goes on whatever the status: the plugin read the reply.
		return stepOutcome{next: converted.Next, state: converted.State, tools: converted.Tools}, nil
	case !success:
		// A failed hook, or a body made of an error response, leaves the
		// response to the host.
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return stepOutcome{response: resp}, nil
	case err != nil:
		return stepOutcome{}, err
	}
	for name, value := range converted.Headers {
		if consumePluginBillingHeader(c, info, name, value) {
			continue
		}
		header.Set(name, value)
	}
	header.Set("Content-Type", converted.ContentType)
	return stepOutcome{tools: converted.Tools, response: &http.Response{
		StatusCode:    http.StatusOK,
		Status:        http.StatusText(http.StatusOK),
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(converted.Body)),
		ContentLength: int64(len(converted.Body)),
	}}, nil
}

// streamedResponse reports whether a success response is read as a stream:
// the request's own stream choice, else the client's for the first request,
// else an event stream content type.
func streamedResponse(resp *http.Response, step jsplugin.ConvertedRequest, info *relaycommon.RelayInfo, first bool) bool {
	if step.Stream != nil {
		return *step.Stream
	}
	if first && info.IsStream {
		return true
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	return strings.HasPrefix(contentType, "text/event-stream") || strings.HasPrefix(contentType, eventStreamContentType)
}

// openWebSocket dials the upstream WebSocket session a convertRequest result
// asks for, sends its messages and converts the frames it receives. The
// handshake is a GET built like a request of the route: route or credential
// auth, header overrides and signRequest apply, through the channel proxy and
// TLS setting. A rejected handshake renews the credential or token once.
func (a *Adaptor) openWebSocket(c *gin.Context, info *relaycommon.RelayInfo, converted jsplugin.ConvertedRequest) (any, error) {
	request := converted.WebSocket
	session, err := a.dialWebSocket(c, info, request)
	var dialErr *types.NewAPIError
	if err != nil && errors.As(err, &dialErr) && dialErr.StatusCode == http.StatusUnauthorized && a.canRenew() && a.renew(c, info) == nil {
		session, err = a.dialWebSocket(c, info, request)
	}
	if err != nil {
		return nil, err
	}
	// The converter closes the session when the client leaves, the idle
	// timeout passes or the conversion ends.
	converter := a.newStreamConverter(c, info, converted.State, session, session)
	converter.source = &webSocketSource{session: session, touch: converter.touch, limit: streamLineLimit()}
	for _, message := range request.Messages {
		if err = writeWebSocketMessage(session, message); err != nil {
			_ = session.Close()
			return nil, types.NewError(fmt.Errorf("upstream WebSocket write failed: %w", err), types.ErrorCodeDoRequestFailed)
		}
	}
	response, err := converter.respond(c, http.Header{})
	if err == nil {
		a.addTools(converter.tools)
	}
	return response, err
}

// dialWebSocket opens the upstream session of request.
func (a *Adaptor) dialWebSocket(c *gin.Context, info *relaycommon.RelayInfo, request *jsplugin.WebSocketRequest) (*websocket.Conn, error) {
	a.useTarget(request.Path, request.URL)
	a.contentType = ""
	a.bodySHA256 = bodyHash(nil)
	if a.credential != nil {
		line := info.ApiKey
		info.ApiKey = ""
		defer func() { info.ApiKey = line }()
	}
	checkURL := httpOriginCheckURL(request.URL)
	crossOrigin := request.URL != "" && !sameOrigin(checkURL, info.ChannelBaseUrl)
	allowCredentials := !crossOrigin || a.isCredentialTargetAllowed(checkURL, info.ChannelBaseUrl)
	if crossOrigin {
		if err := service.ValidateSSRFProtectedFetchURL(checkURL); err != nil {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("plugin cross-origin WebSocket request blocked: %w", err),
				types.ErrorCodeDoRequestFailed,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
			)
		}
	}
	var requestURL string
	var err error
	if allowCredentials {
		requestURL, err = a.GetRequestURL(info)
		if err != nil {
			return nil, fmt.Errorf("get request url failed: %w", err)
		}
	} else {
		requestURL = request.URL
	}
	target, err := url.Parse(requestURL)
	if err != nil {
		return nil, fmt.Errorf("get request url failed: %w", err)
	}
	header := http.Header{}
	if allowCredentials {
		if err = a.SetupRequestHeader(c, &header, info); err != nil {
			return nil, fmt.Errorf("setup request header failed: %w", err)
		}
		header.Del("Content-Type")
	}
	if err = a.applyStepHeaders(header, request.Headers); err != nil {
		return nil, err
	}
	if allowCredentials {
		overrides, err := channel.ResolveHeaderOverride(info, c)
		if err != nil {
			return nil, err
		}
		for name, value := range overrides {
			header.Set(name, value)
		}
		if err = a.sign(c.Request.Context(), info, http.MethodGet, target, header); err != nil {
			return nil, fmt.Errorf("sign request failed: %w", err)
		}
	}
	if crossOrigin {
		if err := service.ValidateSSRFProtectedFetchURL(httpOriginCheckURL(target.String())); err != nil {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("plugin cross-origin WebSocket request blocked: %w", err),
				types.ErrorCodeDoRequestFailed,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
			)
		}
	}
	switch target.Scheme {
	case "https":
		target.Scheme = "wss"
	case "http":
		target.Scheme = "ws"
	}
	// The dialer writes these itself.
	for _, name := range []string{"Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol"} {
		header.Del(name)
	}
	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = request.Protocols
	dialer.HandshakeTimeout = 30 * time.Second
	if strings.TrimSpace(info.ChannelSetting.Proxy) != "" {
		proxyURL, _, proxyErr := common2.ParseProxyURLRuntime(info.ChannelSetting.Proxy)
		if proxyErr != nil {
			return nil, proxyErr
		}
		dialer.Proxy = http.ProxyURL(proxyURL)
	} else if crossOrigin {
		probeReq, _ := http.NewRequest(http.MethodGet, httpOriginCheckURL(target.String()), nil)
		envProxy, proxyErr := http.ProxyFromEnvironment(probeReq)
		if proxyErr != nil || envProxy == nil {
			dialer.NetDialContext = ssrfProtectedDialContext(&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			})
		}
	}
	if info.ChannelSetting.TLSInsecureSkipVerify || common2.TLSInsecureSkipVerify {
		dialer.TLSClientConfig = common2.InsecureTLSConfig.Clone()
	}
	session, resp, err := dialer.DialContext(c.Request.Context(), target.String(), header)
	if err != nil {
		statusCode := http.StatusBadGateway
		if resp != nil {
			statusCode = resp.StatusCode
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
		return nil, types.NewErrorWithStatusCode(fmt.Errorf("plugin %s upstream WebSocket dial to %s failed: %w", a.plugin.Meta.Key, target.Host, err), types.ErrorCodeDoRequestFailed, statusCode)
	}
	return session, nil
}
