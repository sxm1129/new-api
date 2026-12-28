package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	VolcAssetService    = "ark"
	VolcAssetRegion     = "cn-beijing"
	VolcAssetAPIVersion = "2024-01-01"

	DefaultVolcAssetHost = "ark.cn-beijing.volcengineapi.com"

	volcAssetMaxNameRunes          = 64
	volcAssetMaxAssetTypeRunes     = 32
	volcAssetMaxErrorMessageRunes  = 512
	volcAssetMaxErrorCodeLen       = 64
	volcAssetMaxPageNumber         = 1_000_000
	volcAssetMaxResponseBodyBytes  = 4 << 20
	volcAssetHTTPTimeout           = 30 * time.Second
	volcAssetRollbackTimeout       = 5 * time.Second
	volcAssetGenericUpstreamErrMsg = "upstream asset service request failed"
)

var (
	ErrVolcAssetNotConfigured         = errors.New("volc asset credential is not configured")
	ErrVolcAssetInvalidBaseURL        = errors.New("volc asset base_url is invalid")
	ErrVolcAssetAccessKeyRequired     = errors.New("volc asset access_key_id is required")
	ErrVolcAssetInvalidProviderFlavor = errors.New("volc asset provider_flavor is invalid")
	ErrVolcAssetInvalidParameters     = errors.New("volc asset parameters are invalid")

	volcAssetActionPattern = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	volcAssetRawActionRe   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	volcAssetErrorCodeRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	volcAssetVendorLeakRe  = regexp.MustCompile(`(?i)(?:火山引擎|火山方舟|山海星辰|山海|volcengine(?:api)?|volcanoplus|volces|bytedance|kunlun|tokenhub(?:-bytedance)?|zhiyuntokenhub|covect|sophnet|telecomjs|nova[-_]?shanhaix|shanhaix|shanhai|https?://|wss?://|\b(?:AKLT|AKTP)[a-z0-9_-]{4,}|\b(?:ep|bot|sk|ak|pk|rk|vk)-[a-z0-9_-]{3,})`)

	volcAssetAllowedActions = map[string]string{
		"createassetgroup":            "CreateAssetGroup",
		"listassetgroups":             "ListAssetGroups",
		"getassetgroup":               "GetAssetGroup",
		"updateassetgroup":            "UpdateAssetGroup",
		"deleteassetgroup":            "DeleteAssetGroup",
		"createasset":                 "CreateAsset",
		"listassets":                  "ListAssets",
		"getasset":                    "GetAsset",
		"updateasset":                 "UpdateAsset",
		"deleteasset":                 "DeleteAsset",
		"createvisualvalidatesession": "CreateVisualValidateSession",
		"getvisualvalidateresult":     "GetVisualValidateResult",
	}

	volcAssetStrictClientOnce sync.Once
	volcAssetStrictClient     *http.Client

	// volcAssetTestHTTPClient and volcAssetSkipBaseURLSSRFForTest are test-only
	// hooks within package service so unit tests can exercise full HTTP flows
	// against httptest.NewServer on loopback without weakening production SSRF.
	volcAssetTestHTTPClient         *http.Client
	volcAssetSkipBaseURLSSRFForTest bool
)

// VolcAssetError is a structured, sanitized HTTP error returned by the
// VolcAsset proxy service.
type VolcAssetError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *VolcAssetError) Error() string {
	return e.Message
}

func newVolcAssetError(statusCode int, code, message string) *VolcAssetError {
	return &VolcAssetError{
		StatusCode: statusCode,
		Code:       code,
		Message:    message,
	}
}

// VolcAssetSignParams describes inputs for Volcengine Ark V4 HMAC-SHA256 signing.
type VolcAssetSignParams struct {
	AccessKeyID string
	SecretKey   string
	BaseURL     string
	Host        string
	Path        string
	Action      string
	Version     string
	Body        any
	BodyBytes   []byte
	Now         time.Time
}

// VolcAssetSignedRequest is the signed HTTP request metadata produced by SignVolcAssetRequest.
type VolcAssetSignedRequest struct {
	URL         string
	Host        string
	Path        string
	QueryString string
	BodyBytes   []byte
	Headers     map[string]string
}

// VolcAssetProxyRequest represents a validated client request to POST /v1/video/assets/ark.
type VolcAssetProxyRequest struct {
	Action  string
	Version string
	Model   string
	Body    map[string]any
}

// VolcAssetCredentialTestOverride carries optional unsaved form fields for
// POST /api/channel/:id/volc-asset/test.
type VolcAssetCredentialTestOverride struct {
	BaseURL        string
	AccessKeyID    string
	SecretKey      string
	ProjectName    string
	DefaultGroup   string
	ProviderFlavor string
}

// VolcAssetCredentialTestResult reports connectivity test outcome for admin UI.
type VolcAssetCredentialTestResult struct {
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
	Message   string `json:"message"`
}

type volcAssetResponseEnvelope struct {
	httpStatus       int
	ResponseMetadata struct {
		RequestId string `json:"RequestId"`
		Action    string `json:"Action"`
		Version   string `json:"Version"`
		Service   string `json:"Service"`
		Region    string `json:"Region"`
		Error     *struct {
			Code    string `json:"Code"`
			CodeN   int    `json:"CodeN"`
			Message string `json:"Message"`
		} `json:"Error"`
	} `json:"ResponseMetadata"`
	Result map[string]any `json:"Result"`
	Id     string         `json:"Id"`
	Status string         `json:"Status"`
}

// NormalizeVolcAssetAction normalizes and validates an Ark Action against the
// strict 12-action whitelist.
func NormalizeVolcAssetAction(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !volcAssetRawActionRe.MatchString(trimmed) {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := range len(trimmed) {
		ch := trimmed[i]
		if ch == '_' || ch == '-' {
			continue
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		b.WriteByte(ch)
	}
	canonical, ok := volcAssetAllowedActions[b.String()]
	return canonical, ok
}

func newStrictVolcAssetBaseURLSSRFProtection() *common.SSRFProtection {
	return &common.SSRFProtection{
		AllowPrivateIp:         false,
		DomainFilterMode:       false,
		IpFilterMode:           false,
		AllowedPorts:           []int{443, 8443},
		ApplyIPFilterForDomain: true,
	}
}

func newStrictVolcAssetMediaURLSSRFProtection() *common.SSRFProtection {
	return &common.SSRFProtection{
		AllowPrivateIp:         false,
		DomainFilterMode:       false,
		IpFilterMode:           false,
		AllowedPorts:           []int{80, 443},
		ApplyIPFilterForDomain: true,
	}
}

// ValidateVolcAssetBaseURL enforces strict https-only, no userinfo/query/fragment,
// and strict SSRF protection (independent of the global fetch SSRF toggle).
func ValidateVolcAssetBaseURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("base_url is required")
	}
	if strings.ContainsAny(trimmed, "?#") {
		return errors.New("base_url must not contain query or fragment")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid base_url: %w", err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return errors.New("base_url must use https scheme")
	}
	if parsed.User != nil {
		return errors.New("base_url must not contain userinfo")
	}
	if parsed.Hostname() == "" {
		return errors.New("base_url host is required")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("base_url must not contain query or fragment")
	}
	if err := newStrictVolcAssetBaseURLSSRFProtection().ValidateURL(trimmed); err != nil {
		return fmt.Errorf("base_url rejected by SSRF policy: %w", err)
	}
	return nil
}

// ValidateVolcAssetMediaURL enforces http/https, no userinfo, and strict SSRF
// checks (independent of the global fetch SSRF toggle) on CreateAsset.URL.
func ValidateVolcAssetMediaURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("URL is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return errors.New("URL must use http or https scheme")
	}
	if parsed.User != nil {
		return errors.New("URL must not contain userinfo")
	}
	if parsed.Hostname() == "" {
		return errors.New("URL host is required")
	}
	if err := newStrictVolcAssetMediaURLSSRFProtection().ValidateURL(trimmed); err != nil {
		return fmt.Errorf("URL rejected by SSRF policy: %w", err)
	}
	return nil
}

func normalizeVolcAssetSignHost(scheme, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, port, err := net.SplitHostPort(host); err == nil {
		if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
			if strings.Contains(h, ":") {
				return "[" + h + "]"
			}
			return h
		}
	}
	return host
}

// parseVolcAssetEndpoint extracts scheme, host (hostname[:port]), and canonical
// path from a control-plane base URL. Non-root paths such as /api/v3/ark are
// normalized to end with a trailing slash (/api/v3/ark/) as required by Ark/Nova.
func parseVolcAssetEndpoint(baseURL string) (scheme, host, canonicalPath string, err error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "https", DefaultVolcAssetHost, "/", nil
	}
	withScheme := raw
	if !strings.Contains(raw, "://") {
		withScheme = "https://" + raw
	}
	parsed, parseErr := url.Parse(withScheme)
	if parseErr != nil {
		return "", "", "", fmt.Errorf("invalid volc asset endpoint: %w", parseErr)
	}
	if parsed.Host == "" {
		return "", "", "", errors.New("volc asset endpoint host is empty")
	}
	p := parsed.Path
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if p != "/" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	normalizedScheme := strings.ToLower(parsed.Scheme)
	return normalizedScheme, normalizeVolcAssetSignHost(normalizedScheme, parsed.Host), p, nil
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256Bytes(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(message))
	return mac.Sum(nil)
}

// SignVolcAssetRequest signs a Volcengine Ark asset control-plane POST request
// using V4 HMAC-SHA256. SecretKey is used as raw UTF-8 bytes without base64 decoding.
func SignVolcAssetRequest(params VolcAssetSignParams) (*VolcAssetSignedRequest, error) {
	action := strings.TrimSpace(params.Action)
	if action == "" || !volcAssetActionPattern.MatchString(action) {
		return nil, fmt.Errorf("invalid volc asset action: %q", params.Action)
	}
	version := strings.TrimSpace(params.Version)
	if version == "" {
		version = VolcAssetAPIVersion
	}

	scheme := "https"
	host := strings.TrimSpace(params.Host)
	canonicalPath := strings.TrimSpace(params.Path)

	if strings.TrimSpace(params.BaseURL) != "" {
		parsedScheme, parsedHost, parsedPath, err := parseVolcAssetEndpoint(params.BaseURL)
		if err != nil {
			return nil, err
		}
		scheme = parsedScheme
		host = parsedHost
		if canonicalPath == "" {
			canonicalPath = parsedPath
		}
	} else if strings.Contains(host, "://") || strings.Contains(host, "/") {
		parsedScheme, parsedHost, parsedPath, err := parseVolcAssetEndpoint(host)
		if err != nil {
			return nil, err
		}
		scheme = parsedScheme
		host = parsedHost
		if canonicalPath == "" {
			canonicalPath = parsedPath
		}
	}

	if host == "" {
		host = DefaultVolcAssetHost
	}
	host = normalizeVolcAssetSignHost(scheme, host)
	if canonicalPath == "" {
		canonicalPath = "/"
	}
	if !strings.HasPrefix(canonicalPath, "/") {
		canonicalPath = "/" + canonicalPath
	}

	var bodyBytes []byte
	if len(params.BodyBytes) > 0 {
		bodyBytes = params.BodyBytes
	} else {
		payload := params.Body
		if payload == nil {
			payload = map[string]any{}
		}
		var err error
		bodyBytes, err = common.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal volc asset body: %w", err)
		}
	}

	nowUTC := params.Now.UTC()
	if params.Now.IsZero() {
		nowUTC = time.Now().UTC()
	}
	xDate := nowUTC.Format("20060102T150405Z")
	dateShort := nowUTC.Format("20060102")

	payloadHash := sha256HexBytes(bodyBytes)
	queryString := "Action=" + url.QueryEscape(action) + "&Version=" + url.QueryEscape(version)
	signedHeaders := "content-type;host;x-content-sha256;x-date"

	canonicalRequest := strings.Join([]string{
		http.MethodPost,
		canonicalPath,
		queryString,
		"content-type:application/json",
		"host:" + host,
		"x-content-sha256:" + payloadHash,
		"x-date:" + xDate,
		"",
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := dateShort + "/" + VolcAssetRegion + "/" + VolcAssetService + "/request"
	stringToSign := strings.Join([]string{
		"HMAC-SHA256",
		xDate,
		credentialScope,
		sha256HexBytes([]byte(canonicalRequest)),
	}, "\n")

	// Volcengine Ark V4 derives kDate from SecretKey's literal UTF-8 bytes (no base64 decode).
	kDate := hmacSHA256Bytes([]byte(params.SecretKey), dateShort)
	kRegion := hmacSHA256Bytes(kDate, VolcAssetRegion)
	kService := hmacSHA256Bytes(kRegion, VolcAssetService)
	kSigning := hmacSHA256Bytes(kService, "request")
	signature := hex.EncodeToString(hmacSHA256Bytes(kSigning, stringToSign))

	authorization := fmt.Sprintf(
		"HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		params.AccessKeyID,
		credentialScope,
		signedHeaders,
		signature,
	)

	return &VolcAssetSignedRequest{
		URL:         fmt.Sprintf("%s://%s%s?%s", scheme, host, canonicalPath, queryString),
		Host:        host,
		Path:        canonicalPath,
		QueryString: queryString,
		BodyBytes:   bodyBytes,
		Headers: map[string]string{
			"Content-Type":     "application/json",
			"Host":             host,
			"X-Date":           xDate,
			"X-Content-Sha256": payloadHash,
			"Authorization":    authorization,
		},
	}, nil
}

func getVolcAssetHTTPClient() *http.Client {
	if volcAssetTestHTTPClient != nil {
		return volcAssetTestHTTPClient
	}
	volcAssetStrictClientOnce.Do(func() {
		netDialer := &net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		strictProtection := newStrictVolcAssetBaseURLSSRFProtection()
		protectedDialer := &protectedFetchDialer{
			resolver:    net.DefaultResolver,
			dialContext: netDialer.DialContext,
			getProtection: func() (*common.SSRFProtection, bool, error) {
				return strictProtection, true, nil
			},
		}
		transport := &http.Transport{
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			ForceAttemptHTTP2:     true,
			DialContext:           protectedDialer.DialContext,
		}
		volcAssetStrictClient = &http.Client{
			Transport: transport,
			Timeout:   volcAssetHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects are not allowed for volc asset control-plane requests")
			},
		}
	})
	return volcAssetStrictClient
}

func truncateVolcAssetName(name string, maxRunes int) string {
	if maxRunes <= 0 || name == "" {
		return name
	}
	runes := []rune(name)
	if len(runes) <= maxRunes {
		return name
	}
	return string(runes[:maxRunes])
}

// SanitizeVolcAssetErrorMessage strips upstream hostnames, AK/SK values, and
// internal vendor names before surfacing errors to clients.
func SanitizeVolcAssetErrorMessage(rawMessage, baseURL, accessKeyID, secretKey string) string {
	msg := strings.TrimSpace(rawMessage)
	if msg == "" {
		return volcAssetGenericUpstreamErrMsg
	}
	if secretKey != "" && strings.Contains(msg, secretKey) {
		return volcAssetGenericUpstreamErrMsg
	}
	if accessKeyID != "" && strings.Contains(msg, accessKeyID) {
		return volcAssetGenericUpstreamErrMsg
	}
	if baseURL != "" {
		if strings.Contains(strings.ToLower(msg), strings.ToLower(strings.TrimSpace(baseURL))) {
			return volcAssetGenericUpstreamErrMsg
		}
		if _, host, _, err := parseVolcAssetEndpoint(baseURL); err == nil && host != "" {
			hostOnly := host
			if h, _, splitErr := net.SplitHostPort(host); splitErr == nil && h != "" {
				hostOnly = h
			}
			if strings.Contains(strings.ToLower(msg), strings.ToLower(hostOnly)) {
				return volcAssetGenericUpstreamErrMsg
			}
		}
	}
	if volcAssetVendorLeakRe.MatchString(msg) {
		return volcAssetGenericUpstreamErrMsg
	}
	return msg
}

func foldVolcAssetKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := range len(trimmed) {
		ch := trimmed[i]
		if ch == '_' || ch == '-' {
			continue
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		b.WriteByte(ch)
	}
	return b.String()
}

var (
	volcAssetAllowedInputFields = map[string]map[string]struct{}{
		"CreateAssetGroup": {
			"Name":        {},
			"Description": {},
			"GroupType":   {},
		},
		"ListAssetGroups": {
			"PageNumber": {},
			"PageSize":   {},
			"MaxResults": {},
			"Cursor":     {},
			"NextToken":  {},
			"Filter":     {},
			"SortBy":     {},
			"SortOrder":  {},
		},
		"GetAssetGroup": {
			"Id": {},
		},
		"UpdateAssetGroup": {
			"Id":          {},
			"Name":        {},
			"Description": {},
		},
		"DeleteAssetGroup": {
			"Id": {},
		},
		"CreateAsset": {
			"GroupId":     {},
			"URL":         {},
			"Name":        {},
			"AssetType":   {},
			"Description": {},
		},
		"ListAssets": {
			"PageNumber": {},
			"PageSize":   {},
			"MaxResults": {},
			"Cursor":     {},
			"NextToken":  {},
			"GroupId":    {},
			"Filter":     {},
			"SortBy":     {},
			"SortOrder":  {},
		},
		"GetAsset": {
			"Id": {},
		},
		"UpdateAsset": {
			"Id":          {},
			"Name":        {},
			"GroupId":     {},
			"Description": {},
		},
		"DeleteAsset": {
			"Id": {},
		},
		"CreateVisualValidateSession": {
			"AssetId":     {},
			"CallbackURL": {},
		},
		"GetVisualValidateResult": {
			"BytedToken": {},
		},
	}

	volcAssetUpstreamAllowedFields = map[string]map[string]struct{}{
		"CreateAssetGroup": {
			"Name":        {},
			"Description": {},
			"GroupType":   {},
		},
		"ListAssetGroups": {
			"PageNumber": {},
			"PageSize":   {},
			"MaxResults": {},
			"Cursor":     {},
			"NextToken":  {},
			"Filter":     {},
			"SortBy":     {},
			"SortOrder":  {},
		},
		"GetAssetGroup": {
			"Id": {},
		},
		"UpdateAssetGroup": {
			"Id":          {},
			"Name":        {},
			"Description": {},
		},
		"DeleteAssetGroup": {
			"Id": {},
		},
		"CreateAsset": {
			"GroupId":     {},
			"URL":         {},
			"Name":        {},
			"AssetType":   {},
			"Description": {},
		},
		"GetAsset": {
			"Id": {},
		},
		"UpdateAsset": {
			"Id":          {},
			"Name":        {},
			"GroupId":     {},
			"Description": {},
		},
		"DeleteAsset": {
			"Id": {},
		},
		"CreateVisualValidateSession": {
			"AssetId": {},
		},
		"GetVisualValidateResult": {
			"BytedToken": {},
		},
	}

	volcAssetAllowedFilterFields = map[string]string{
		"groupid":      "GroupId",
		"groupids":     "GroupIds",
		"grouptype":    "GroupType",
		"grouptypes":   "GroupTypes",
		"name":         "Name",
		"namecontains": "NameContains",
		"status":       "Status",
		"statuses":     "Statuses",
		"assettype":    "AssetType",
		"ids":          "Ids",
		"assetids":     "AssetIds",
	}

	volcAssetStringFields = map[string]struct{}{
		"Id":          {},
		"GroupId":     {},
		"AssetId":     {},
		"BytedToken":  {},
		"URL":         {},
		"CallbackURL": {},
		"Name":        {},
		"Description": {},
		"AssetType":   {},
		"GroupType":   {},
		"SortBy":      {},
		"SortOrder":   {},
		"Cursor":      {},
		"NextToken":   {},
	}

	volcAssetIntFields = map[string]struct{}{
		"PageNumber": {},
		"PageSize":   {},
		"MaxResults": {},
	}

	volcAssetFilterStringFields = map[string]struct{}{
		"GroupId":      {},
		"GroupType":    {},
		"Name":         {},
		"NameContains": {},
		"Status":       {},
		"AssetType":    {},
	}

	volcAssetFilterStringSliceFields = map[string]struct{}{
		"GroupIds":   {},
		"GroupTypes": {},
		"Statuses":   {},
		"Ids":        {},
		"AssetIds":   {},
	}
)

func canonicalVolcAssetKey(action, folded string) (canonical string, isEnvelope bool) {
	switch folded {
	case "action":
		return "Action", true
	case "version":
		return "Version", true
	case "model":
		return "Model", true
	case "projectname":
		return "ProjectName", true
	case "url", "imageurl":
		return "URL", false
	case "name":
		return "Name", false
	case "description":
		return "Description", false
	case "groupid":
		return "GroupId", false
	case "grouptype":
		return "GroupType", false
	case "assettype":
		return "AssetType", false
	case "id":
		return "Id", false
	case "assetid":
		if action == "CreateVisualValidateSession" {
			return "AssetId", false
		}
		return "Id", false
	case "bytedtoken":
		return "BytedToken", false
	case "callbackurl":
		return "CallbackURL", false
	case "pagenumber":
		return "PageNumber", false
	case "pagesize":
		return "PageSize", false
	case "maxresults":
		return "MaxResults", false
	case "cursor":
		return "Cursor", false
	case "nexttoken":
		return "NextToken", false
	case "filter":
		return "Filter", false
	case "sortby":
		return "SortBy", false
	case "sortorder":
		return "SortOrder", false
	default:
		return "", false
	}
}

// ValidateVolcAssetBodyKeyUniqueness rejects JSON objects containing duplicate
// case-folded keys before envelope or action fields are read.
func ValidateVolcAssetBodyKeyUniqueness(raw map[string]any) *VolcAssetError {
	seen := make(map[string]struct{}, len(raw))
	for k := range raw {
		folded := foldVolcAssetKey(k)
		if folded == "" {
			return newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "request body contains an empty parameter name")
		}
		if _, dup := seen[folded]; dup {
			return newVolcAssetError(http.StatusBadRequest, "duplicate_parameter", "request body contains duplicate case-insensitive parameter keys")
		}
		seen[folded] = struct{}{}
	}
	return nil
}

func normalizeVolcAssetFilterMap(raw map[string]any) (map[string]any, *VolcAssetError) {
	out := make(map[string]any, len(raw))
	seenFolded := make(map[string]struct{}, len(raw))
	for k, val := range raw {
		folded := foldVolcAssetKey(k)
		if folded == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "Filter contains an empty parameter name")
		}
		if _, dup := seenFolded[folded]; dup {
			return nil, newVolcAssetError(http.StatusBadRequest, "duplicate_parameter", "Filter contains duplicate case-insensitive parameter keys")
		}
		seenFolded[folded] = struct{}{}
		canonical, ok := volcAssetAllowedFilterFields[folded]
		if !ok {
			return nil, newVolcAssetError(http.StatusBadRequest, "unsupported_parameter", "Filter contains an unsupported parameter")
		}
		if val != nil {
			if _, isStr := volcAssetFilterStringFields[canonical]; isStr {
				if _, ok := val.(string); !ok {
					return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("Filter.%s must be a string", canonical))
				}
			} else if _, isSlice := volcAssetFilterStringSliceFields[canonical]; isSlice {
				switch typed := val.(type) {
				case []string:
					copied := make([]any, len(typed))
					for i, item := range typed {
						copied[i] = item
					}
					val = copied
				case []any:
					for _, item := range typed {
						if _, ok := item.(string); !ok {
							return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("Filter.%s must be an array of strings", canonical))
						}
					}
				default:
					return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("Filter.%s must be an array of strings", canonical))
				}
			}
		}
		out[canonical] = val
	}
	return out, nil
}

func normalizeVolcAssetBodyKeys(action string, raw map[string]any) (map[string]any, *VolcAssetError) {
	allowedFields := volcAssetAllowedInputFields[action]
	out := make(map[string]any, len(raw))
	seenFolded := make(map[string]struct{}, len(raw))
	seenCanonical := make(map[string]struct{}, len(raw))

	for k, val := range raw {
		folded := foldVolcAssetKey(k)
		if folded == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "request body contains an empty parameter name")
		}
		if _, dup := seenFolded[folded]; dup {
			return nil, newVolcAssetError(http.StatusBadRequest, "duplicate_parameter", "request body contains duplicate case-insensitive parameter keys")
		}
		seenFolded[folded] = struct{}{}

		canonical, isEnvelope := canonicalVolcAssetKey(action, folded)
		if canonical == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "unsupported_parameter", "request body contains an unsupported parameter for this action")
		}
		if _, dup := seenCanonical[canonical]; dup {
			return nil, newVolcAssetError(http.StatusBadRequest, "duplicate_parameter", "request body contains conflicting parameter aliases")
		}
		seenCanonical[canonical] = struct{}{}

		// Strip proxy-only routing/envelope keys and channel-managed ProjectName.
		if isEnvelope {
			continue
		}
		if _, permitted := allowedFields[canonical]; !permitted {
			return nil, newVolcAssetError(http.StatusBadRequest, "unsupported_parameter", "request body contains an unsupported parameter for this action")
		}
		if canonical == "Filter" && val != nil {
			filterMap, ok := val.(map[string]any)
			if !ok {
				return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "Filter must be a JSON object")
			}
			normFilter, fErr := normalizeVolcAssetFilterMap(filterMap)
			if fErr != nil {
				return nil, fErr
			}
			out[canonical] = normFilter
			continue
		}
		if _, mustBeString := volcAssetStringFields[canonical]; mustBeString && val != nil {
			if _, ok := val.(string); !ok {
				return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("%s must be a string", canonical))
			}
		}
		if _, mustBeInt := volcAssetIntFields[canonical]; mustBeInt && val != nil {
			parsedInt, intErr := parseStrictVolcAssetPositiveInt(val, canonical, volcAssetMaxPageNumber)
			if intErr != nil {
				return nil, intErr
			}
			out[canonical] = parsedInt
			continue
		}
		out[canonical] = val
	}
	return out, nil
}

func parseStrictVolcAssetPositiveInt(raw any, field string, maxAllowed int) (int, *VolcAssetError) {
	var parsed int64
	switch v := raw.(type) {
	case int:
		parsed = int64(v)
	case int64:
		parsed = v
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 1 || v > float64(maxAllowed) {
			return 0, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("%s must be a positive integer within range", field))
		}
		parsed = int64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("%s must be an integer", field))
		}
		parsed = n
	default:
		return 0, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("%s must be an integer", field))
	}
	if parsed < 1 || parsed > int64(maxAllowed) {
		return 0, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("%s must be between 1 and %d", field, maxAllowed))
	}
	return int(parsed), nil
}

func stringFromBody(body map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := body[k]; ok && raw != nil {
			if s, ok := raw.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func intFromBody(body map[string]any, key string, fallback int) int {
	raw, ok := body[key]
	if !ok || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return parsed
		}
	}
	return fallback
}

func stringSliceFromMap(m map[string]any, key string) []string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	slice, ok := raw.([]any)
	if !ok || len(slice) == 0 {
		return nil
	}
	out := make([]string, 0, len(slice))
	for _, elem := range slice {
		if s, ok := elem.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func resolveVolcAssetListPagination(body map[string]any) (pageNumber int, pageSize int, err *VolcAssetError) {
	if rawSize, exists := body["PageSize"]; exists && rawSize != nil {
		parsedSize, sizeErr := parseStrictVolcAssetPositiveInt(rawSize, "PageSize", volcAssetMaxPageNumber)
		if sizeErr != nil {
			return 0, 0, sizeErr
		}
		pageSize = parsedSize
	} else if rawMax, exists := body["MaxResults"]; exists && rawMax != nil {
		parsedMax, maxErr := parseStrictVolcAssetPositiveInt(rawMax, "MaxResults", volcAssetMaxPageNumber)
		if maxErr != nil {
			return 0, 0, maxErr
		}
		pageSize = parsedMax
	} else {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}

	if rawPage, exists := body["PageNumber"]; exists && rawPage != nil {
		parsedPage, pageErr := parseStrictVolcAssetPositiveInt(rawPage, "PageNumber", volcAssetMaxPageNumber)
		if pageErr != nil {
			return 0, 0, pageErr
		}
		pageNumber = parsedPage
	} else if token := stringFromBody(body, "NextToken", "Cursor"); token != "" {
		parsed, convErr := strconv.Atoi(token)
		if convErr != nil || parsed < 1 || parsed > volcAssetMaxPageNumber {
			return 0, 0, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "NextToken is invalid or out of range")
		}
		pageNumber = parsed
	} else {
		pageNumber = 1
	}
	return pageNumber, pageSize, nil
}

func buildVolcAssetDefaultGroupCondition(allowedChannelIDs []int, colName string, errCode, errMsg string) (*gorm.DB, *VolcAssetError) {
	creds, err := model.ListVolcAssetCredentialsByChannelIds(allowedChannelIDs)
	if err != nil {
		return nil, newVolcAssetError(http.StatusInternalServerError, errCode, errMsg)
	}
	defaultByChannel := make(map[int]string, len(allowedChannelIDs))
	for _, chID := range allowedChannelIDs {
		defaultByChannel[chID] = "default"
	}
	for _, cred := range creds {
		if cred == nil {
			continue
		}
		if dg := strings.TrimSpace(cred.DefaultGroup); dg != "" {
			defaultByChannel[cred.ChannelId] = dg
		}
	}
	const maxFilterInBatch = 200
	groupOrder := make([]string, 0, 4)
	channelsByGroup := make(map[string][]int)
	for _, chID := range allowedChannelIDs {
		dg := defaultByChannel[chID]
		if _, exists := channelsByGroup[dg]; !exists {
			groupOrder = append(groupOrder, dg)
		}
		channelsByGroup[dg] = append(channelsByGroup[dg], chID)
	}
	var cond *gorm.DB
	for _, dg := range groupOrder {
		chIDs := channelsByGroup[dg]
		for start := 0; start < len(chIDs); start += maxFilterInBatch {
			end := min(start+maxFilterInBatch, len(chIDs))
			clause := model.DB.Where("channel_id IN ? AND "+colName+" = ?", chIDs[start:end], dg)
			if cond == nil {
				cond = clause
			} else {
				cond = cond.Or(clause)
			}
		}
	}
	return cond, nil
}

func listAuthorizedVolcAssetBindings(
	c *gin.Context,
	userId int,
	resourceType string,
	modelName string,
	body map[string]any,
	errCode string,
	errMsg string,
) ([]*model.VolcAssetBinding, int64, int, int, *VolcAssetError) {
	pageNumber, pageSize, pageErr := resolveVolcAssetListPagination(body)
	if pageErr != nil {
		return nil, 0, 0, 0, pageErr
	}

	tokenLimit, limitEnabled, limitValid := getVolcAssetTokenModelLimit(c)
	if limitEnabled {
		if !limitValid {
			return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no model access")
		}
		if modelName != "" && !volcAssetTokenModelLimitAllows(tokenLimit, modelName) {
			return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no access to the requested model")
		}
	}

	var allowedChannelIDs []int
	if pin, found, _ := GetChannelConstraints(c).ResolvedPin(); found && pin.Source == taskdto.PinSourceToken {
		ch, chErr := model.ChannelForRelay(pin.ChannelId)
		if chErr != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
			return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "pinned asset channel is unavailable")
		}
		if !isChannelAllowedForUserGroups(c, ch, modelName) {
			if limitEnabled {
				return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no model access on the pinned asset channel")
			}
			return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "pinned asset channel is not allowed for the requested group or model")
		}
		allowedChannelIDs = []int{pin.ChannelId}
	} else {
		var candidateChannelIDs []int
		if err := model.DB.Model(&model.VolcAssetBinding{}).
			Where("user_id = ? AND resource_type = ? AND status <> ?", userId, resourceType, model.VolcAssetBindingStatusDeleted).
			Distinct("channel_id").
			Pluck("channel_id", &candidateChannelIDs).Error; err != nil {
			return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusInternalServerError, errCode, errMsg)
		}
		allowedChannelIDs = make([]int, 0, len(candidateChannelIDs))
		for _, chID := range candidateChannelIDs {
			ch, chErr := model.ChannelForRelay(chID)
			if chErr == nil && ch != nil && isChannelAllowedForUserGroups(c, ch, modelName) {
				allowedChannelIDs = append(allowedChannelIDs, chID)
			}
		}
		if len(allowedChannelIDs) == 0 {
			return []*model.VolcAssetBinding{}, 0, pageNumber, pageSize, nil
		}
	}

	query := model.DB.Model(&model.VolcAssetBinding{}).
		Where("user_id = ? AND resource_type = ? AND status <> ?", userId, resourceType, model.VolcAssetBindingStatusDeleted)
	const maxFilterInBatch = 200
	if len(allowedChannelIDs) <= maxFilterInBatch {
		query = query.Where("channel_id IN ?", allowedChannelIDs)
	} else {
		chCond := model.DB.Where("channel_id IN ?", allowedChannelIDs[:maxFilterInBatch])
		for start := maxFilterInBatch; start < len(allowedChannelIDs); start += maxFilterInBatch {
			end := min(start+maxFilterInBatch, len(allowedChannelIDs))
			chCond = chCond.Or("channel_id IN ?", allowedChannelIDs[start:end])
		}
		query = query.Where(chCond)
	}

	groupCol := "resource_id"
	if resourceType == model.VolcAssetResourceTypeAsset {
		groupCol = "parent_group_id"
	}
	var defaultGroupCond *gorm.DB
	getDefaultGroupCond := func() (*gorm.DB, *VolcAssetError) {
		if defaultGroupCond != nil {
			return defaultGroupCond, nil
		}
		var defErr *VolcAssetError
		defaultGroupCond, defErr = buildVolcAssetDefaultGroupCondition(allowedChannelIDs, groupCol, errCode, errMsg)
		return defaultGroupCond, defErr
	}

	if resourceType == model.VolcAssetResourceTypeAsset {
		if topGroupID := stringFromBody(body, "GroupId"); topGroupID != "" {
			if strings.EqualFold(topGroupID, "default") {
				defCond, defErr := getDefaultGroupCond()
				if defErr != nil {
					return nil, 0, pageNumber, pageSize, defErr
				}
				query = query.Where(defCond)
			} else {
				query = query.Where("parent_group_id = ?", topGroupID)
			}
		}
	}

	if filterMap, ok := body["Filter"].(map[string]any); ok {
		if gid := stringFromBody(filterMap, "GroupId"); gid != "" {
			if strings.EqualFold(gid, "default") {
				defCond, defErr := getDefaultGroupCond()
				if defErr != nil {
					return nil, 0, pageNumber, pageSize, defErr
				}
				query = query.Where(defCond)
			} else {
				query = query.Where(groupCol+" = ?", gid)
			}
		}
		if rawGroupIDs := stringSliceFromMap(filterMap, "GroupIds"); len(rawGroupIDs) > 0 {
			if len(rawGroupIDs) > maxFilterInBatch {
				return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "Filter.GroupIds exceeds maximum length")
			}
			hasDefault := false
			gids := make([]string, 0, len(rawGroupIDs))
			for _, g := range rawGroupIDs {
				if strings.EqualFold(g, "default") {
					hasDefault = true
				} else {
					gids = append(gids, g)
				}
			}
			if hasDefault {
				defCond, defErr := getDefaultGroupCond()
				if defErr != nil {
					return nil, 0, pageNumber, pageSize, defErr
				}
				if len(gids) > 0 {
					query = query.Where(model.DB.Where(defCond).Or(groupCol+" IN ?", gids))
				} else {
					query = query.Where(defCond)
				}
			} else if len(gids) > 0 {
				query = query.Where(groupCol+" IN ?", gids)
			}
		}
		if ids := stringSliceFromMap(filterMap, "Ids"); len(ids) > 0 {
			if len(ids) > maxFilterInBatch {
				return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "Filter.Ids exceeds maximum length")
			}
			query = query.Where("resource_id IN ?", ids)
		}
		if assetIDs := stringSliceFromMap(filterMap, "AssetIds"); len(assetIDs) > 0 {
			if len(assetIDs) > maxFilterInBatch {
				return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "Filter.AssetIds exceeds maximum length")
			}
			query = query.Where("resource_id IN ?", assetIDs)
		}
		if name := stringFromBody(filterMap, "Name"); name != "" {
			query = query.Where("name = ?", name)
		}
		if nameContains := stringFromBody(filterMap, "NameContains"); nameContains != "" {
			escaped := strings.NewReplacer(
				`!`, `!!`,
				`%`, `!%`,
				`_`, `!_`,
			).Replace(strings.ToLower(nameContains))
			query = query.Where(`LOWER(name) LIKE ? ESCAPE '!'`, "%"+escaped+"%")
		}
		if status := stringFromBody(filterMap, "Status"); status != "" {
			query = query.Where("status = ?", status)
		}
		if statuses := stringSliceFromMap(filterMap, "Statuses"); len(statuses) > 0 {
			if len(statuses) > maxFilterInBatch {
				return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "Filter.Statuses exceeds maximum length")
			}
			query = query.Where("status IN ?", statuses)
		}
		if resourceType == model.VolcAssetResourceTypeAsset {
			if assetType := stringFromBody(filterMap, "AssetType"); assetType != "" {
				query = query.Where("asset_type = ?", assetType)
			}
		}
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusInternalServerError, errCode, errMsg)
	}
	if total == 0 {
		return []*model.VolcAssetBinding{}, 0, pageNumber, pageSize, nil
	}

	var rows []*model.VolcAssetBinding
	offset := (pageNumber - 1) * pageSize
	if err := query.Order("id DESC").Offset(offset).Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, 0, pageNumber, pageSize, newVolcAssetError(http.StatusInternalServerError, errCode, errMsg)
	}
	return rows, total, pageNumber, pageSize, nil
}

func resolveVolcAssetCandidateGroups(c *gin.Context) []string {
	usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if usingGroup == "auto" {
		return GetRequestAutoGroups(c, userGroup)
	}
	if usingGroup != "" {
		return []string{usingGroup}
	}
	if userGroup != "" {
		return []string{userGroup}
	}
	return []string{"default"}
}

func sanitizeVolcAssetErrorCode(rawCode, baseURL, accessKeyID, secretKey string) string {
	code := strings.TrimSpace(rawCode)
	if code == "" || len(code) > volcAssetMaxErrorCodeLen || !volcAssetErrorCodeRe.MatchString(code) {
		return "upstream_asset_error"
	}
	if SanitizeVolcAssetErrorMessage(code, baseURL, accessKeyID, secretKey) != code {
		return "upstream_asset_error"
	}
	return code
}

func volcAssetTokenModelLimitAllows(limit map[string]bool, modelName string) bool {
	if volcAssetTokenModelLimitHas(limit, modelName) {
		return true
	}
	if formatted := ratio_setting.FormatMatchingModelName(modelName); volcAssetTokenModelLimitHas(limit, formatted) {
		return true
	}
	return volcAssetTokenModelLimitHas(limit, ratio_setting.RoutingMatchModelName(modelName))
}

func volcAssetTokenModelLimitHas(limit map[string]bool, name string) bool {
	if name == "" {
		return false
	}
	if limit[name] {
		return true
	}
	folded := jsplugin.ASCIIFold(name)
	for key, allowed := range limit {
		if allowed && jsplugin.ASCIIFold(key) == folded {
			return true
		}
	}
	return false
}

func getVolcAssetTokenModelLimit(c *gin.Context) (map[string]bool, bool, bool) {
	if c == nil || !common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		return nil, false, true
	}
	rawLimits, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
	if !ok {
		return nil, true, false
	}
	limit, ok := rawLimits.(map[string]bool)
	if !ok || len(limit) == 0 {
		return nil, true, false
	}
	hasAllowed := false
	for _, permitted := range limit {
		if permitted {
			hasAllowed = true
			break
		}
	}
	if !hasAllowed {
		return nil, true, false
	}
	return limit, true, true
}

func channelHasAllowedVolcAssetModel(group string, ch *model.Channel, limit map[string]bool) bool {
	if ch == nil || len(limit) == 0 {
		return false
	}
	for _, rawModel := range ch.GetModels() {
		m := strings.TrimSpace(rawModel)
		if m == "" {
			continue
		}
		if volcAssetTokenModelLimitAllows(limit, m) && model.IsChannelEnabledForGroupModel(group, m, ch.Id) {
			return true
		}
	}
	for allowedModel, permitted := range limit {
		if !permitted {
			continue
		}
		if model.IsChannelEnabledForGroupModel(group, allowedModel, ch.Id) {
			return true
		}
	}
	return false
}

func channelMatchesVolcAssetGroupAndModel(group, modelName string, ch *model.Channel) bool {
	if ch == nil || ch.Status != common.ChannelStatusEnabled {
		return false
	}
	if !slices.Contains(ch.GetGroups(), group) {
		return false
	}
	if modelName != "" {
		return model.IsChannelEnabledForGroupModel(group, modelName, ch.Id)
	}
	return true
}

func selectVolcAssetChannel(c *gin.Context, modelName string, requiredDefaultGroup string, preferDefaultGroup bool) (*model.Channel, *model.VolcAssetCredential, *VolcAssetError) {
	tokenLimit, limitEnabled, limitValid := getVolcAssetTokenModelLimit(c)
	if limitEnabled {
		if !limitValid {
			return nil, nil, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no model access")
		}
		if modelName != "" && !volcAssetTokenModelLimitAllows(tokenLimit, modelName) {
			return nil, nil, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no access to the requested model")
		}
	}

	groups := resolveVolcAssetCandidateGroups(c)
	if len(groups) == 0 {
		return nil, nil, newVolcAssetError(http.StatusServiceUnavailable, "no_available_volc_asset_channel", "no available asset channel for the current group")
	}

	if pin, found, _ := GetChannelConstraints(c).ResolvedPin(); found && pin.Source == taskdto.PinSourceToken {
		ch, cred, chErr := resolveBoundVolcAssetChannel(pin.ChannelId)
		if chErr != nil {
			return nil, nil, chErr
		}
		if requiredDefaultGroup != "" && strings.TrimSpace(cred.DefaultGroup) != requiredDefaultGroup {
			return nil, nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "pinned channel does not match the requested default asset group")
		}
		if !isChannelAllowedForUserGroups(c, ch, modelName) {
			if limitEnabled {
				return nil, nil, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no model access on the pinned asset channel")
			}
			return nil, nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "pinned asset channel is not allowed for the requested group or model")
		}
		return ch, cred, nil
	}

	creds, err := model.ListAllVolcAssetCredentials()
	if err != nil {
		return nil, nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to load asset channel configuration")
	}
	if len(creds) == 0 {
		return nil, nil, newVolcAssetError(http.StatusServiceUnavailable, "no_available_volc_asset_channel", "no asset channel is configured")
	}

	type candidate struct {
		channel *model.Channel
		cred    *model.VolcAssetCredential
	}
	loaded := make([]candidate, 0, len(creds))
	for _, cred := range creds {
		if cred == nil || cred.ChannelId <= 0 || cred.BaseURL == "" || cred.AccessKeyID == "" || cred.SecretKey == "" {
			continue
		}
		if requiredDefaultGroup != "" && strings.TrimSpace(cred.DefaultGroup) != requiredDefaultGroup {
			continue
		}
		ch, chErr := model.ChannelForRelay(cred.ChannelId)
		if chErr != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
			continue
		}
		loaded = append(loaded, candidate{channel: ch, cred: cred})
	}

	matchedGroupModel := false
	var bestFallback *candidate
	for _, group := range groups {
		var best *candidate
		var bestDefault *candidate
		for i := range loaded {
			cand := &loaded[i]
			if !channelMatchesVolcAssetGroupAndModel(group, modelName, cand.channel) {
				continue
			}
			matchedGroupModel = true
			if limitEnabled && modelName == "" && !channelHasAllowedVolcAssetModel(group, cand.channel, tokenLimit) {
				continue
			}
			if best == nil ||
				cand.channel.GetPriority() > best.channel.GetPriority() ||
				(cand.channel.GetPriority() == best.channel.GetPriority() && cand.channel.Id < best.channel.Id) {
				best = cand
			}
			if preferDefaultGroup && strings.TrimSpace(cand.cred.DefaultGroup) != "" {
				if bestDefault == nil ||
					cand.channel.GetPriority() > bestDefault.channel.GetPriority() ||
					(cand.channel.GetPriority() == bestDefault.channel.GetPriority() && cand.channel.Id < bestDefault.channel.Id) {
					bestDefault = cand
				}
			}
		}
		if preferDefaultGroup {
			if bestDefault != nil {
				return bestDefault.channel, bestDefault.cred, nil
			}
			if bestFallback == nil && best != nil {
				bestFallback = best
			}
		} else if best != nil {
			return best.channel, best.cred, nil
		}
	}
	if bestFallback != nil {
		return bestFallback.channel, bestFallback.cred, nil
	}

	if limitEnabled && matchedGroupModel {
		return nil, nil, newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no model access to any eligible asset channel")
	}
	return nil, nil, newVolcAssetError(http.StatusServiceUnavailable, "no_available_volc_asset_channel", "no eligible asset channel is available for the requested group or model")
}

func resolveBoundVolcAssetChannel(channelId int) (*model.Channel, *model.VolcAssetCredential, *VolcAssetError) {
	ch, err := model.ChannelForRelay(channelId)
	if err != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
		return nil, nil, newVolcAssetError(http.StatusBadRequest, "asset_channel_unavailable", "asset channel is unavailable")
	}
	cred, err := model.GetVolcAssetCredentialByChannelId(channelId)
	if err != nil || cred == nil || cred.BaseURL == "" || cred.AccessKeyID == "" || cred.SecretKey == "" {
		return nil, nil, newVolcAssetError(http.StatusBadRequest, "asset_channel_unavailable", "asset channel credential is unavailable")
	}
	return ch, cred, nil
}

func isChannelAllowedForUserGroups(c *gin.Context, channel *model.Channel, modelName string) bool {
	if channel == nil {
		return false
	}
	if pin, found, _ := GetChannelConstraints(c).ResolvedPin(); found && pin.Source == taskdto.PinSourceToken && pin.ChannelId != channel.Id {
		return false
	}
	tokenLimit, limitEnabled, limitValid := getVolcAssetTokenModelLimit(c)
	if limitEnabled {
		if !limitValid {
			return false
		}
		if modelName != "" && !volcAssetTokenModelLimitAllows(tokenLimit, modelName) {
			return false
		}
	}
	for _, group := range resolveVolcAssetCandidateGroups(c) {
		if !channelMatchesVolcAssetGroupAndModel(group, modelName, channel) {
			continue
		}
		if limitEnabled && modelName == "" && !channelHasAllowedVolcAssetModel(group, channel, tokenLimit) {
			continue
		}
		return true
	}
	return false
}

func cleanupVolcAsset(c *gin.Context, binding *model.VolcAssetBinding, unavailable *VolcAssetError) *VolcAssetError {
	err := model.DeleteOwnedVolcAsset(binding, unavailable != nil)
	if errors.Is(err, model.ErrVolcAssetChannelPresent) {
		return unavailable
	}
	if err != nil {
		return newVolcAssetError(http.StatusServiceUnavailable, "asset_cleanup_failed", i18n.T(c, i18n.MsgAssetCleanupFailed))
	}
	return nil
}

func checkOrphanVolcAssetDeleteAllowed(c *gin.Context, binding *model.VolcAssetBinding, tokenId int) *VolcAssetError {
	if binding == nil {
		return newVolcAssetError(http.StatusForbidden, "asset_forbidden", "asset binding not found")
	}
	if pin, found, _ := GetChannelConstraints(c).ResolvedPin(); found && pin.Source == taskdto.PinSourceToken && pin.ChannelId != binding.ChannelId {
		return newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "token channel pin does not match the bound asset channel")
	}
	_, limitEnabled, limitValid := getVolcAssetTokenModelLimit(c)
	if limitEnabled {
		if !limitValid {
			return newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token has no model access")
		}
		if tokenId > 0 && binding.TokenId == tokenId {
			return nil
		}
		return newVolcAssetError(http.StatusForbidden, "token_model_forbidden", "token model restrictions prevent deleting orphaned asset bindings")
	}
	return nil
}

// A gateway error, an unmatched API route or a successful HTTP response
// containing a login page says nothing about whether the asset still exists.
func (r *volcAssetResponseEnvelope) confirmsDeletion(action, id string) bool {
	if r == nil {
		return false
	}
	meta := r.ResponseMetadata
	if (meta.Action != "" && meta.Action != action) || (meta.Version != "" && meta.Version != VolcAssetAPIVersion) || (r.Id != "" && r.Id != id) {
		return false
	}
	if resultID, ok := r.Result["Id"]; ok && resultID != id {
		return false
	}
	if meta.Error != nil {
		switch r.httpStatus {
		case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
		default:
			return false
		}
		switch strings.ToLower(strings.TrimSpace(meta.Error.Code)) {
		case "resourcenotfound", "resource_not_found":
			return true
		case "assetnotfound", "asset_not_found", "resourcenotfound.asset":
			return action == "DeleteAsset"
		case "assetgroupnotfound", "asset_group_not_found", "resourcenotfound.assetgroup":
			return action == "DeleteAssetGroup"
		}
		return false
	}
	if r.httpStatus != http.StatusOK || strings.TrimSpace(meta.RequestId) == "" || r.Result == nil {
		return false
	}
	// Ark returns an empty result. Compatible proxies can instead confirm
	// the deletion explicitly, including when they omit Action.
	if len(r.Result) == 0 {
		return meta.Action == action
	}
	return r.Result["Deleted"] == true
}

func deleteBoundVolcAsset(c *gin.Context, cred *model.VolcAssetCredential, action string, binding *model.VolcAssetBinding) ([]byte, *VolcAssetError) {
	// Sign exactly the ID authorized locally. A not-found response need not echo it.
	body := map[string]any{"Id": binding.ResourceId}
	data, envelope, upErr := callVolcAssetUpstream(c.Request.Context(), cred, action, VolcAssetAPIVersion, body)
	if !envelope.confirmsDeletion(action, binding.ResourceId) {
		if upErr != nil {
			return nil, upErr
		}
		return nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_invalid_response", "upstream did not confirm asset deletion")
	}
	if err := cleanupVolcAsset(c, binding, nil); err != nil {
		return nil, err
	}
	if upErr != nil {
		return nil, upErr
	}
	return data, nil
}

func callVolcAssetUpstream(
	ctx context.Context,
	cred *model.VolcAssetCredential,
	action string,
	version string,
	body map[string]any,
) ([]byte, *volcAssetResponseEnvelope, *VolcAssetError) {
	if cred == nil {
		return nil, nil, newVolcAssetError(http.StatusBadRequest, "asset_channel_unavailable", "asset channel credential is unavailable")
	}
	if !volcAssetSkipBaseURLSSRFForTest {
		if err := ValidateVolcAssetBaseURL(cred.BaseURL); err != nil {
			return nil, nil, newVolcAssetError(http.StatusBadGateway, "invalid_asset_endpoint", "upstream asset endpoint configuration is invalid")
		}
	}

	allowedUpstream := volcAssetUpstreamAllowedFields[action]
	payload := make(map[string]any, len(body)+1)
	for k, v := range body {
		if _, ok := allowedUpstream[k]; ok {
			payload[k] = v
		}
	}
	if projectName := strings.TrimSpace(cred.ProjectName); projectName != "" {
		payload["ProjectName"] = projectName
	}

	signed, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: cred.AccessKeyID,
		SecretKey:   cred.SecretKey,
		BaseURL:     cred.BaseURL,
		Action:      action,
		Version:     version,
		Body:        payload,
	})
	if err != nil {
		return nil, nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_sign_failed", "failed to sign asset request")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, signed.URL, bytes.NewReader(signed.BodyBytes))
	if err != nil {
		return nil, nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_request_failed", "failed to build upstream asset request")
	}
	req.Host = signed.Host
	for k, v := range signed.Headers {
		if strings.EqualFold(k, "Host") {
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := getVolcAssetHTTPClient().Do(req)
	if err != nil {
		sanitizedDetail := truncateVolcAssetName(
			SanitizeVolcAssetErrorMessage(err.Error(), cred.BaseURL, cred.AccessKeyID, cred.SecretKey),
			volcAssetMaxErrorMessageRunes,
		)
		common.SysError(common.LogText("volc_asset upstream connection failed action=%s channel=%d: %s", action, cred.ChannelId, sanitizedDetail))
		return nil, nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_request_failed", "upstream connection failed")
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, volcAssetMaxResponseBodyBytes+1))
	if err != nil {
		return nil, nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_read_failed", "failed to read upstream asset response")
	}
	if len(respBytes) > volcAssetMaxResponseBodyBytes {
		return nil, nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_response_too_large", "upstream asset response exceeded size limit")
	}

	var envelope volcAssetResponseEnvelope
	if err := common.Unmarshal(respBytes, &envelope); err == nil {
		envelope.httpStatus = resp.StatusCode
	} else if action == "DeleteAsset" || action == "DeleteAssetGroup" {
		return nil, nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_invalid_response", "invalid upstream asset deletion response")
	}

	if envelope.ResponseMetadata.Error != nil {
		upErr := envelope.ResponseMetadata.Error
		rawCode := strings.TrimSpace(upErr.Code)
		code := sanitizeVolcAssetErrorCode(rawCode, cred.BaseURL, cred.AccessKeyID, cred.SecretKey)
		status := mapVolcAssetUpstreamErrorStatus(resp.StatusCode, rawCode)
		msg := truncateVolcAssetName(
			SanitizeVolcAssetErrorMessage(upErr.Message, cred.BaseURL, cred.AccessKeyID, cred.SecretKey),
			volcAssetMaxErrorMessageRunes,
		)
		return respBytes, &envelope, newVolcAssetError(status, code, msg)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		status := mapVolcAssetUpstreamErrorStatus(resp.StatusCode, "")
		rawPreview := truncateVolcAssetName(strings.TrimSpace(string(respBytes)), volcAssetMaxErrorMessageRunes)
		msg := truncateVolcAssetName(
			SanitizeVolcAssetErrorMessage(rawPreview, cred.BaseURL, cred.AccessKeyID, cred.SecretKey),
			volcAssetMaxErrorMessageRunes,
		)
		return respBytes, &envelope, newVolcAssetError(status, "upstream_asset_error", msg)
	}

	return respBytes, &envelope, nil
}

func mapVolcAssetUpstreamErrorStatus(httpStatus int, upstreamCode string) int {
	lowerCode := strings.ToLower(upstreamCode)
	if strings.Contains(lowerCode, "notfound") || strings.Contains(lowerCode, "not_found") || httpStatus == http.StatusNotFound {
		return http.StatusNotFound
	}
	if strings.Contains(lowerCode, "invalidparameter") || strings.Contains(lowerCode, "missingparameter") || httpStatus == http.StatusBadRequest {
		return http.StatusBadRequest
	}
	if httpStatus == http.StatusTooManyRequests {
		return http.StatusTooManyRequests
	}
	return http.StatusBadGateway
}

func extractResultStringField(envelope *volcAssetResponseEnvelope, keys ...string) string {
	if envelope == nil {
		return ""
	}
	if envelope.Result != nil {
		for _, k := range keys {
			if raw, ok := envelope.Result[k]; ok {
				if s, ok := raw.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						return trimmed
					}
				}
			}
		}
	}
	for _, k := range keys {
		switch k {
		case "Id":
			if trimmed := strings.TrimSpace(envelope.Id); trimmed != "" {
				return trimmed
			}
		case "Status":
			if trimmed := strings.TrimSpace(envelope.Status); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func rollbackVolcAssetUpstream(cred *model.VolcAssetCredential, deleteAction, resourceId string) {
	if cred == nil || resourceId == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), volcAssetRollbackTimeout)
	defer cancel()
	_, _, err := callVolcAssetUpstream(ctx, cred, deleteAction, VolcAssetAPIVersion, map[string]any{"Id": resourceId})
	if err != nil {
		common.SysError(common.LogText("volc_asset rollback %s failed for resource=%s channel=%d: %s", deleteAction, resourceId, cred.ChannelId, err.Message))
	}
}

func buildLocalDeleteResponse(c *gin.Context, action, version, targetId string) ([]byte, *VolcAssetError) {
	requestId := ""
	if c != nil {
		requestId = c.GetString(common.RequestIdKey)
	}
	if requestId == "" {
		requestId = fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	resp := map[string]any{
		"ResponseMetadata": map[string]any{
			"RequestId": requestId,
			"Action":    action,
			"Version":   version,
			"Service":   VolcAssetService,
			"Region":    VolcAssetRegion,
		},
		"Result": map[string]any{
			"Id":      targetId,
			"Deleted": true,
		},
	}
	data, err := common.Marshal(resp)
	if err != nil {
		return nil, newVolcAssetError(http.StatusInternalServerError, "marshal_response_failed", "failed to encode asset delete response")
	}
	return data, nil
}

func buildLocalListResponse(c *gin.Context, action, version string, pageNumber, pageSize int, total int64, items []map[string]any, altKey string) ([]byte, *VolcAssetError) {
	requestId := ""
	if c != nil {
		requestId = c.GetString(common.RequestIdKey)
	}
	if requestId == "" {
		requestId = fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	result := map[string]any{
		"TotalCount": total,
		"PageNumber": pageNumber,
		"PageSize":   pageSize,
		"Items":      items,
	}
	if altKey != "" {
		result[altKey] = items
	}
	if int64(pageNumber)*int64(pageSize) < total {
		result["NextToken"] = strconv.Itoa(pageNumber + 1)
	}
	resp := map[string]any{
		"ResponseMetadata": map[string]any{
			"RequestId": requestId,
			"Action":    action,
			"Version":   version,
			"Service":   VolcAssetService,
			"Region":    VolcAssetRegion,
		},
		"Result": result,
	}
	data, err := common.Marshal(resp)
	if err != nil {
		return nil, newVolcAssetError(http.StatusInternalServerError, "marshal_response_failed", "failed to encode asset list response")
	}
	return data, nil
}

// ProxyVolcAssetArkAction executes one of the 12 controlled Ark asset actions
// with tenant isolation, SSRF defense, Shanhai quirks, and main-DB ownership bindings.
func ProxyVolcAssetArkAction(c *gin.Context, req VolcAssetProxyRequest) ([]byte, *VolcAssetError) {
	action, ok := NormalizeVolcAssetAction(req.Action)
	if !ok {
		return nil, newVolcAssetError(http.StatusBadRequest, "unsupported_action", "unsupported Action parameter")
	}
	version := strings.TrimSpace(req.Version)
	if version != VolcAssetAPIVersion {
		return nil, newVolcAssetError(http.StatusBadRequest, "invalid_version", "Version must be 2024-01-01")
	}

	userId := c.GetInt("id")
	if userId <= 0 {
		return nil, newVolcAssetError(http.StatusUnauthorized, "unauthorized", "user authentication required")
	}
	tokenId := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	body, normErr := normalizeVolcAssetBodyKeys(action, req.Body)
	if normErr != nil {
		return nil, normErr
	}
	ctx := c.Request.Context()

	switch action {
	case "ListAssets":
		rows, total, pageNumber, pageSize, listErr := listAuthorizedVolcAssetBindings(
			c, userId, model.VolcAssetResourceTypeAsset, req.Model, body, "list_assets_failed", "failed to list assets",
		)
		if listErr != nil {
			return nil, listErr
		}
		items := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			status := row.Status
			if status == "" {
				status = "Pending"
			}
			assetType := row.AssetType
			if assetType == "" {
				assetType = "Image"
			}
			items = append(items, map[string]any{
				"Id":         row.ResourceId,
				"Name":       row.Name,
				"GroupId":    row.ParentGroupId,
				"AssetType":  assetType,
				"Status":     status,
				"CreateTime": time.Unix(row.CreatedTime, 0).UTC().Format(time.RFC3339),
				"UpdateTime": time.Unix(row.UpdatedTime, 0).UTC().Format(time.RFC3339),
			})
		}
		return buildLocalListResponse(c, action, version, pageNumber, pageSize, total, items, "Assets")

	case "ListAssetGroups":
		rows, total, pageNumber, pageSize, listErr := listAuthorizedVolcAssetBindings(
			c, userId, model.VolcAssetResourceTypeGroup, req.Model, body, "list_asset_groups_failed", "failed to list asset groups",
		)
		if listErr != nil {
			return nil, listErr
		}
		items := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			items = append(items, map[string]any{
				"Id":         row.ResourceId,
				"Name":       row.Name,
				"Status":     row.Status,
				"CreateTime": time.Unix(row.CreatedTime, 0).UTC().Format(time.RFC3339),
				"UpdateTime": time.Unix(row.UpdatedTime, 0).UTC().Format(time.RFC3339),
			})
		}
		return buildLocalListResponse(c, action, version, pageNumber, pageSize, total, items, "AssetGroups")

	case "CreateAssetGroup":
		if name := stringFromBody(body, "Name"); name != "" {
			body["Name"] = truncateVolcAssetName(name, volcAssetMaxNameRunes)
		}
		ch, cred, selErr := selectVolcAssetChannel(c, req.Model, "", false)
		if selErr != nil {
			return nil, selErr
		}
		respBytes, env, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
		if upErr != nil {
			return nil, upErr
		}
		createdId := extractResultStringField(env, "Id", "GroupId")
		if createdId == "" {
			return nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_invalid_response", "upstream did not return asset group Id")
		}
		binding := &model.VolcAssetBinding{
			ResourceType: model.VolcAssetResourceTypeGroup,
			ResourceId:   createdId,
			ChannelId:    ch.Id,
			UserId:       userId,
			TokenId:      tokenId,
			Name:         stringFromBody(body, "Name"),
			Status:       "Active",
		}
		if _, err := model.CreateVolcAssetBinding(binding); err != nil {
			if errors.Is(err, model.ErrVolcAssetOwnershipConflict) {
				return nil, newVolcAssetError(http.StatusConflict, "asset_group_conflict", "asset group already belongs to another user")
			}
			logger.LogError(c, common.LogText("volc_asset failed to persist group binding id=%s channel=%d: %v", createdId, ch.Id, err))
			rollbackVolcAssetUpstream(cred, "DeleteAssetGroup", createdId)
			return nil, newVolcAssetError(http.StatusInternalServerError, "persist_asset_group_failed", "failed to save asset group ownership")
		}
		return respBytes, nil

	case "GetAssetGroup":
		targetId := stringFromBody(body, "Id")
		if targetId == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "missing_parameter", "Id is required")
		}
		var cred *model.VolcAssetCredential
		if strings.EqualFold(targetId, "default") {
			_, resolvedCred, selErr := selectVolcAssetChannel(c, req.Model, "", true)
			if selErr != nil {
				return nil, selErr
			}
			if strings.TrimSpace(resolvedCred.DefaultGroup) == "" {
				return nil, newVolcAssetError(http.StatusNotFound, "asset_group_not_found", "default asset group is not configured")
			}
			body["Id"] = resolvedCred.DefaultGroup
			cred = resolvedCred
		} else {
			isDefault, defErr := model.IsVolcAssetDefaultGroup(targetId)
			if defErr != nil {
				return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to verify asset group")
			}
			if isDefault {
				_, resolvedCred, selErr := selectVolcAssetChannel(c, req.Model, targetId, false)
				if selErr != nil {
					if selErr.StatusCode == http.StatusForbidden {
						return nil, selErr
					}
					return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "asset group not found or access denied")
				}
				cred = resolvedCred
			} else {
				binding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, targetId)
				if err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "asset group not found or access denied")
					}
					return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to query asset group")
				}
				if binding.UserId != userId || binding.Status == model.VolcAssetBindingStatusDeleted {
					return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "access to asset group denied")
				}
				ch, resolvedCred, chErr := resolveBoundVolcAssetChannel(binding.ChannelId)
				if chErr != nil {
					return nil, chErr
				}
				if !isChannelAllowedForUserGroups(c, ch, req.Model) {
					return nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "asset group channel is not allowed for the requested group or model")
				}
				cred = resolvedCred
			}
		}
		respBytes, _, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
		if upErr != nil {
			return nil, upErr
		}
		return respBytes, nil

	case "UpdateAssetGroup", "DeleteAssetGroup":
		targetId := stringFromBody(body, "Id")
		if targetId == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "missing_parameter", "Id is required")
		}
		if strings.EqualFold(targetId, "default") {
			return nil, newVolcAssetError(http.StatusForbidden, "default_group_protected", "cannot modify or delete the default shared asset group")
		}
		isDefault, err := model.IsVolcAssetDefaultGroup(targetId)
		if err != nil {
			return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to verify asset group")
		}
		if isDefault {
			return nil, newVolcAssetError(http.StatusForbidden, "default_group_protected", "cannot modify or delete the default shared asset group")
		}

		binding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, targetId)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "asset group not found or access denied")
			}
			return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to query asset group")
		}
		if binding.UserId != userId || binding.Status == model.VolcAssetBindingStatusDeleted {
			return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "access to asset group denied")
		}
		ch, cred, chErr := resolveBoundVolcAssetChannel(binding.ChannelId)
		if chErr != nil {
			if action == "DeleteAssetGroup" {
				if orphanErr := checkOrphanVolcAssetDeleteAllowed(c, binding, tokenId); orphanErr != nil {
					return nil, orphanErr
				}
				if cleanupErr := cleanupVolcAsset(c, binding, chErr); cleanupErr != nil {
					return nil, cleanupErr
				}
				return buildLocalDeleteResponse(c, action, version, targetId)
			}
			return nil, chErr
		}
		if !isChannelAllowedForUserGroups(c, ch, req.Model) {
			return nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "asset group channel is not allowed for the requested group or model")
		}

		if action == "UpdateAssetGroup" {
			if name := stringFromBody(body, "Name"); name != "" {
				body["Name"] = truncateVolcAssetName(name, volcAssetMaxNameRunes)
			}
			respBytes, _, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
			if upErr != nil {
				return nil, upErr
			}
			if name := stringFromBody(body, "Name"); name != "" {
				_ = model.UpdateVolcAssetBindingMetadata(model.VolcAssetResourceTypeGroup, targetId, userId, map[string]any{"name": name})
			}
			return respBytes, nil
		}

		return deleteBoundVolcAsset(c, cred, action, binding)

	case "CreateAsset":
		mediaURL := stringFromBody(body, "URL")
		if err := ValidateVolcAssetMediaURL(mediaURL); err != nil {
			return nil, newVolcAssetError(http.StatusBadRequest, "invalid_media_url", "URL is not allowed by SSRF policy")
		}
		body["URL"] = mediaURL
		if name := stringFromBody(body, "Name"); name != "" {
			body["Name"] = truncateVolcAssetName(name, volcAssetMaxNameRunes)
		}
		assetType := stringFromBody(body, "AssetType")
		if assetType == "" {
			assetType = "Image"
		}
		if utf8.RuneCountInString(assetType) > volcAssetMaxAssetTypeRunes || len(assetType) > volcAssetMaxAssetTypeRunes {
			return nil, newVolcAssetError(http.StatusBadRequest, "invalid_parameter", "AssetType exceeds maximum length")
		}

		var ch *model.Channel
		var cred *model.VolcAssetCredential
		groupId := stringFromBody(body, "GroupId")
		if groupId == "" || strings.EqualFold(groupId, "default") {
			var selErr *VolcAssetError
			ch, cred, selErr = selectVolcAssetChannel(c, req.Model, "", true)
			if selErr != nil {
				return nil, selErr
			}
			if strings.TrimSpace(cred.DefaultGroup) == "" {
				return nil, newVolcAssetError(http.StatusBadRequest, "default_group_not_configured", "channel default asset group is not configured")
			}
			groupId = strings.TrimSpace(cred.DefaultGroup)
			body["GroupId"] = groupId
		} else {
			body["GroupId"] = groupId
			isDefault, err := model.IsVolcAssetDefaultGroup(groupId)
			if err != nil {
				return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to verify asset group")
			}
			if isDefault {
				var selErr *VolcAssetError
				ch, cred, selErr = selectVolcAssetChannel(c, req.Model, groupId, false)
				if selErr != nil {
					return nil, selErr
				}
			} else {
				groupBinding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, groupId)
				if err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "asset group not found or access denied")
					}
					return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to query asset group")
				}
				if groupBinding.UserId != userId || groupBinding.Status == model.VolcAssetBindingStatusDeleted {
					return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "access to asset group denied")
				}
				var chErr *VolcAssetError
				ch, cred, chErr = resolveBoundVolcAssetChannel(groupBinding.ChannelId)
				if chErr != nil {
					return nil, chErr
				}
				if !isChannelAllowedForUserGroups(c, ch, req.Model) {
					return nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "asset group channel is not allowed for the requested group or model")
				}
			}
		}

		respBytes, env, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
		if upErr != nil {
			return nil, upErr
		}
		createdId := extractResultStringField(env, "Id", "AssetId")
		if createdId == "" {
			return nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_invalid_response", "upstream did not return asset Id")
		}
		status := extractResultStringField(env, "Status")
		if status == "" {
			status = "Processing"
		}
		binding := &model.VolcAssetBinding{
			ResourceType:  model.VolcAssetResourceTypeAsset,
			ResourceId:    createdId,
			ChannelId:     ch.Id,
			UserId:        userId,
			TokenId:       tokenId,
			ParentGroupId: groupId,
			Name:          stringFromBody(body, "Name"),
			AssetType:     assetType,
			Status:        status,
		}
		if _, err := model.CreateVolcAssetBinding(binding); err != nil {
			if errors.Is(err, model.ErrVolcAssetOwnershipConflict) {
				return nil, newVolcAssetError(http.StatusConflict, "asset_conflict", "asset already belongs to another user")
			}
			logger.LogError(c, common.LogText("volc_asset failed to persist asset binding id=%s channel=%d: %v", createdId, ch.Id, err))
			rollbackVolcAssetUpstream(cred, "DeleteAsset", createdId)
			return nil, newVolcAssetError(http.StatusInternalServerError, "persist_asset_failed", "failed to save asset ownership")
		}
		return respBytes, nil

	case "GetAsset", "UpdateAsset", "DeleteAsset":
		targetId := stringFromBody(body, "Id")
		if targetId == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "missing_parameter", "Id is required")
		}
		binding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, targetId)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, newVolcAssetError(http.StatusForbidden, "asset_forbidden", "asset not found or access denied")
			}
			return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to query asset")
		}
		if binding.UserId != userId || binding.Status == model.VolcAssetBindingStatusDeleted {
			return nil, newVolcAssetError(http.StatusForbidden, "asset_forbidden", "access to asset denied")
		}
		ch, cred, chErr := resolveBoundVolcAssetChannel(binding.ChannelId)
		if chErr != nil {
			if action == "DeleteAsset" {
				if orphanErr := checkOrphanVolcAssetDeleteAllowed(c, binding, tokenId); orphanErr != nil {
					return nil, orphanErr
				}
				if cleanupErr := cleanupVolcAsset(c, binding, chErr); cleanupErr != nil {
					return nil, cleanupErr
				}
				return buildLocalDeleteResponse(c, action, version, targetId)
			}
			return nil, chErr
		}
		if !isChannelAllowedForUserGroups(c, ch, req.Model) {
			return nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "asset channel is not allowed for the requested group or model")
		}

		if action == "UpdateAsset" {
			if name := stringFromBody(body, "Name"); name != "" {
				body["Name"] = truncateVolcAssetName(name, volcAssetMaxNameRunes)
			}
			if newGroupId := stringFromBody(body, "GroupId"); newGroupId != "" {
				body["GroupId"] = newGroupId
				if strings.EqualFold(newGroupId, "default") {
					defaultGroup := strings.TrimSpace(cred.DefaultGroup)
					if defaultGroup == "" {
						return nil, newVolcAssetError(http.StatusBadRequest, "default_group_not_configured", "channel default asset group is not configured")
					}
					newGroupId = defaultGroup
					body["GroupId"] = defaultGroup
				}
				if newGroupId != binding.ParentGroupId && newGroupId != strings.TrimSpace(cred.DefaultGroup) {
					gb, gErr := model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, newGroupId)
					if gErr != nil || gb.UserId != userId || gb.ChannelId != binding.ChannelId || gb.Status == model.VolcAssetBindingStatusDeleted {
						return nil, newVolcAssetError(http.StatusForbidden, "asset_group_forbidden", "target asset group is not owned on the same channel")
					}
				}
			} else {
				delete(body, "GroupId")
			}
			respBytes, _, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
			if upErr != nil {
				return nil, upErr
			}
			updates := map[string]any{}
			if name := stringFromBody(body, "Name"); name != "" {
				updates["name"] = name
			}
			if newGroupId := stringFromBody(body, "GroupId"); newGroupId != "" {
				updates["parent_group_id"] = newGroupId
			}
			if len(updates) > 0 {
				_ = model.UpdateVolcAssetBindingMetadata(model.VolcAssetResourceTypeAsset, targetId, userId, updates)
			}
			return respBytes, nil
		}

		if action == "DeleteAsset" {
			return deleteBoundVolcAsset(c, cred, action, binding)
		}

		// GetAsset
		respBytes, env, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
		if upErr != nil {
			return nil, upErr
		}
		if status := extractResultStringField(env, "Status"); status != "" {
			_ = model.UpdateVolcAssetBindingStatus(model.VolcAssetResourceTypeAsset, targetId, userId, status)
		}
		return respBytes, nil

	case "CreateVisualValidateSession":
		if cb := stringFromBody(body, "CallbackURL"); cb != "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "callback_url_not_allowed", "external CallbackURL is not allowed")
		}
		delete(body, "CallbackURL")

		var ch *model.Channel
		var cred *model.VolcAssetCredential
		assetId := stringFromBody(body, "AssetId")
		if assetId != "" {
			assetBinding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, assetId)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, newVolcAssetError(http.StatusForbidden, "asset_forbidden", "asset not found or access denied")
				}
				return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to query asset")
			}
			if assetBinding.UserId != userId || assetBinding.Status == model.VolcAssetBindingStatusDeleted {
				return nil, newVolcAssetError(http.StatusForbidden, "asset_forbidden", "access to asset denied")
			}
			var chErr *VolcAssetError
			ch, cred, chErr = resolveBoundVolcAssetChannel(assetBinding.ChannelId)
			if chErr != nil {
				return nil, chErr
			}
			if !isChannelAllowedForUserGroups(c, ch, req.Model) {
				return nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "asset channel is not allowed for the requested group or model")
			}
		} else {
			var selErr *VolcAssetError
			ch, cred, selErr = selectVolcAssetChannel(c, req.Model, "", false)
			if selErr != nil {
				return nil, selErr
			}
		}

		if strings.EqualFold(strings.TrimSpace(cred.ProviderFlavor), model.VolcAssetProviderFlavorShanhai) {
			delete(body, "AssetId")
		}

		respBytes, env, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
		if upErr != nil {
			return nil, upErr
		}
		bytedToken := extractResultStringField(env, "BytedToken")
		if bytedToken == "" {
			return nil, newVolcAssetError(http.StatusBadGateway, "upstream_asset_invalid_response", "upstream did not return BytedToken")
		}
		sessionKey := sha256HexBytes([]byte(bytedToken))
		sessionBinding := &model.VolcAssetBinding{
			ResourceType:  model.VolcAssetResourceTypeSession,
			ResourceId:    sessionKey,
			ChannelId:     ch.Id,
			UserId:        userId,
			TokenId:       tokenId,
			ParentGroupId: assetId,
			Status:        "Pending",
		}
		if _, err := model.CreateVolcAssetBinding(sessionBinding); err != nil {
			if errors.Is(err, model.ErrVolcAssetOwnershipConflict) {
				return nil, newVolcAssetError(http.StatusConflict, "session_conflict", "validation session already belongs to another user")
			}
			logger.LogError(c, common.LogText("volc_asset failed to persist validate session channel=%d: %v", ch.Id, err))
			return nil, newVolcAssetError(http.StatusInternalServerError, "persist_session_failed", "failed to save validation session ownership")
		}
		return respBytes, nil

	case "GetVisualValidateResult":
		bytedToken := stringFromBody(body, "BytedToken")
		if bytedToken == "" {
			return nil, newVolcAssetError(http.StatusBadRequest, "missing_parameter", "BytedToken is required")
		}
		sessionKey := sha256HexBytes([]byte(bytedToken))
		sessionBinding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeSession, sessionKey)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, newVolcAssetError(http.StatusForbidden, "session_forbidden", "validation session not found or access denied")
			}
			return nil, newVolcAssetError(http.StatusInternalServerError, "volc_asset_lookup_failed", "failed to query validation session")
		}
		if sessionBinding.UserId != userId || sessionBinding.Status == model.VolcAssetBindingStatusDeleted {
			return nil, newVolcAssetError(http.StatusForbidden, "session_forbidden", "access to validation session denied")
		}
		ch, cred, chErr := resolveBoundVolcAssetChannel(sessionBinding.ChannelId)
		if chErr != nil {
			return nil, chErr
		}
		if !isChannelAllowedForUserGroups(c, ch, req.Model) {
			return nil, newVolcAssetError(http.StatusForbidden, "asset_channel_forbidden", "validation session channel is not allowed for the requested group or model")
		}

		respBytes, env, upErr := callVolcAssetUpstream(ctx, cred, action, version, body)
		if upErr != nil {
			return nil, upErr
		}
		if status := extractResultStringField(env, "Status"); status != "" {
			_ = model.UpdateVolcAssetBindingStatus(model.VolcAssetResourceTypeSession, sessionKey, userId, status)
		}
		// If liveness verification minted a dedicated GroupId, bind it to the
		// caller on the exact same channel so subsequent CreateAsset calls succeed.
		// Never bind a shared DefaultGroup to an individual user.
		if resultGroupId := extractResultStringField(env, "GroupId"); resultGroupId != "" && resultGroupId != strings.TrimSpace(cred.DefaultGroup) {
			isDefault, defErr := model.IsVolcAssetDefaultGroup(resultGroupId)
			if defErr != nil {
				logger.LogError(c, common.LogText("volc_asset failed to verify liveness group id=%s channel=%d: %v", resultGroupId, sessionBinding.ChannelId, defErr))
				return nil, newVolcAssetError(http.StatusInternalServerError, "persist_asset_group_failed", "failed to save asset group ownership")
			}
			if !isDefault {
				if _, bindErr := model.CreateVolcAssetBinding(&model.VolcAssetBinding{
					ResourceType: model.VolcAssetResourceTypeGroup,
					ResourceId:   resultGroupId,
					ChannelId:    sessionBinding.ChannelId,
					UserId:       userId,
					TokenId:      tokenId,
					Name:         "LivenessFace",
					Status:       "Active",
				}); bindErr != nil {
					if errors.Is(bindErr, model.ErrVolcAssetOwnershipConflict) {
						return nil, newVolcAssetError(http.StatusConflict, "asset_group_conflict", "asset group already belongs to another user")
					}
					logger.LogError(c, common.LogText("volc_asset failed to persist liveness group binding id=%s channel=%d: %v", resultGroupId, sessionBinding.ChannelId, bindErr))
					return nil, newVolcAssetError(http.StatusInternalServerError, "persist_asset_group_failed", "failed to save asset group ownership")
				}
			}
		}
		return respBytes, nil
	}

	return nil, newVolcAssetError(http.StatusBadRequest, "unsupported_action", "unsupported Action parameter")
}

// TestVolcAssetCredential verifies connectivity and V4 signature against the
// configured (or temporary unsaved form) VolcAsset endpoint using a read-only
// ListAssetGroups(PageSize=1) call.
func TestVolcAssetCredential(
	ctx context.Context,
	channelId int,
	override *VolcAssetCredentialTestOverride,
) (*VolcAssetCredentialTestResult, error) {
	saved, savedErr := model.GetVolcAssetCredentialByChannelId(channelId)
	if savedErr != nil && !errors.Is(savedErr, gorm.ErrRecordNotFound) {
		return nil, savedErr
	}

	var cred model.VolcAssetCredential
	if override != nil && (strings.TrimSpace(override.BaseURL) != "" || strings.TrimSpace(override.AccessKeyID) != "" || strings.TrimSpace(override.SecretKey) != "") {
		cred = model.VolcAssetCredential{
			ChannelId:      channelId,
			BaseURL:        strings.TrimSpace(override.BaseURL),
			AccessKeyID:    strings.TrimSpace(override.AccessKeyID),
			SecretKey:      strings.TrimSpace(override.SecretKey),
			ProjectName:    strings.TrimSpace(override.ProjectName),
			DefaultGroup:   strings.TrimSpace(override.DefaultGroup),
			ProviderFlavor: strings.ToLower(strings.TrimSpace(override.ProviderFlavor)),
		}
		if len(cred.BaseURL) > 255 {
			return nil, ErrVolcAssetInvalidBaseURL
		}
		if !volcAssetSkipBaseURLSSRFForTest {
			if err := ValidateVolcAssetBaseURL(cred.BaseURL); err != nil {
				return nil, ErrVolcAssetInvalidBaseURL
			}
		} else if cred.BaseURL == "" {
			return nil, ErrVolcAssetInvalidBaseURL
		}
		if cred.AccessKeyID == "" {
			return nil, ErrVolcAssetAccessKeyRequired
		}
		if len(cred.AccessKeyID) > 255 ||
			utf8.RuneCountInString(cred.ProjectName) > 128 ||
			utf8.RuneCountInString(cred.DefaultGroup) > 128 {
			return nil, ErrVolcAssetInvalidParameters
		}
		switch cred.ProviderFlavor {
		case "", model.VolcAssetProviderFlavorVolcengine, model.VolcAssetProviderFlavorShanhai:
		default:
			return nil, ErrVolcAssetInvalidProviderFlavor
		}
		if cred.SecretKey == "" && saved != nil {
			if model.NormalizeVolcAssetBaseURLForCompare(cred.BaseURL) != model.NormalizeVolcAssetBaseURLForCompare(saved.BaseURL) ||
				cred.AccessKeyID != strings.TrimSpace(saved.AccessKeyID) {
				return nil, model.ErrVolcAssetSecretRequiredOnChange
			}
			cred.SecretKey = saved.SecretKey
		}
	} else {
		if saved == nil {
			return nil, ErrVolcAssetNotConfigured
		}
		cred = *saved
		if override != nil {
			if projectName := strings.TrimSpace(override.ProjectName); projectName != "" {
				if utf8.RuneCountInString(projectName) > 128 {
					return nil, ErrVolcAssetInvalidParameters
				}
				cred.ProjectName = projectName
			}
			if defaultGroup := strings.TrimSpace(override.DefaultGroup); defaultGroup != "" {
				if utf8.RuneCountInString(defaultGroup) > 128 {
					return nil, ErrVolcAssetInvalidParameters
				}
				cred.DefaultGroup = defaultGroup
			}
			if flavor := strings.ToLower(strings.TrimSpace(override.ProviderFlavor)); flavor != "" {
				switch flavor {
				case model.VolcAssetProviderFlavorVolcengine, model.VolcAssetProviderFlavorShanhai:
					cred.ProviderFlavor = flavor
				default:
					return nil, ErrVolcAssetInvalidProviderFlavor
				}
			}
		}
		if !volcAssetSkipBaseURLSSRFForTest {
			if err := ValidateVolcAssetBaseURL(cred.BaseURL); err != nil {
				return nil, ErrVolcAssetInvalidBaseURL
			}
		}
	}

	if cred.AccessKeyID == "" {
		return nil, ErrVolcAssetAccessKeyRequired
	}
	if cred.SecretKey == "" {
		return nil, model.ErrVolcAssetSecretKeyMissing
	}

	start := time.Now()
	_, _, upErr := callVolcAssetUpstream(ctx, &cred, "ListAssetGroups", VolcAssetAPIVersion, map[string]any{
		"Filter": map[string]any{
			"GroupType": "AIGC",
		},
		"PageNumber": 1,
		"PageSize":   1,
	})
	latencyMS := time.Since(start).Milliseconds()
	if upErr != nil {
		return &VolcAssetCredentialTestResult{
			OK:        false,
			LatencyMS: latencyMS,
			Message:   upErr.Message,
		}, nil
	}
	return &VolcAssetCredentialTestResult{
		OK:        true,
		LatencyMS: latencyMS,
		Message:   "VolcAsset connectivity verified",
	}, nil
}
