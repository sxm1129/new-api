package middleware

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	contextKeyVolcAssetWhitelist = "volc_asset_whitelist"

	volcAssetPrefix                 = "asset://"
	volcAssetMaxStringCaptureBytes  = 4096
	volcAssetMaxKeyCaptureBytes     = 128
	volcAssetMaxMetadataStringBytes = 256 << 10
	volcAssetMaxMultipartFieldBytes = 1 << 20
	volcAssetMaxJSONScanDepth       = 128
	maxVolcAssetIDsPerRequest       = 128
)

var (
	errVolcAssetJSONDepthExceeded = errors.New("JSON nesting depth exceeded")
	errVolcAssetMetadataTooLarge  = errors.New("metadata JSON string exceeds maximum allowed size")
	errVolcAssetURITooLong        = errors.New("asset:// URI exceeds maximum allowed length")
	errVolcAssetTooManyIDs        = errors.New("too many distinct asset:// references in one request")
)

// ResolveVolcAssetAffinity inspects incoming request media fields for decoded
// asset:// references without buffering large payloads in memory, enforces
// main-DB ownership and single-channel consistency, pins the request to the
// owning channel, and stores the verified asset whitelist on gin.Context for
// outbound defense-in-depth validation.
func ResolveVolcAssetAffinity() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil || c.Request.Body == nil {
			c.Next()
			return
		}
		switch c.Request.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
		default:
			c.Next()
			return
		}

		if failure := CheckVolcAssetAffinity(c); failure != nil {
			abortWithOpenAiMessage(c, failure.StatusCode, failure.Message, types.ErrorCode(failure.Code))
			return
		}
		c.Next()
	}
}

// CheckVolcAssetAffinity validates the effective request body before selection.
// WebSocket calls use this after ingress, without invoking the HTTP handler chain.
func CheckVolcAssetAffinity(c *gin.Context) *taskdto.TaskError {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return &taskdto.TaskError{StatusCode: invalidRequestStatus(err), Message: err.Error(), Code: ""}
	}
	if storage == nil || storage.Size() == 0 {
		c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
		return nil
	}

	assetIDs, scanErr := extractVolcAssetIDsFromBodyStorage(c, storage)
	// Always reset storage cursor so downstream middleware/handlers see the full body.
	if _, seekErr := storage.Seek(0, io.SeekStart); seekErr != nil {
		return &taskdto.TaskError{StatusCode: http.StatusBadRequest, Message: "invalid request body", Code: "invalid_volc_asset_request"}
	}
	c.Request.Body = io.NopCloser(storage)
	if scanErr != nil {
		if errors.Is(scanErr, errVolcAssetJSONDepthExceeded) ||
			errors.Is(scanErr, errVolcAssetMetadataTooLarge) ||
			errors.Is(scanErr, errVolcAssetURITooLong) ||
			errors.Is(scanErr, errVolcAssetTooManyIDs) ||
			len(assetIDs) > 0 {
			return &taskdto.TaskError{StatusCode: http.StatusBadRequest, Message: scanErr.Error(), Code: "invalid_volc_asset_request"}
		}
		// Let downstream request validators produce their standard malformed-body
		// response, while keeping an empty verified whitelist so outbound guard fails closed.
		c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
		return nil
	}

	if len(assetIDs) == 0 {
		c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
		return nil
	}
	if len(assetIDs) > maxVolcAssetIDsPerRequest {
		return &taskdto.TaskError{StatusCode: http.StatusBadRequest, Message: errVolcAssetTooManyIDs.Error(), Code: "invalid_volc_asset_request"}
	}

	userId := c.GetInt("id")
	if userId <= 0 {
		return &taskdto.TaskError{StatusCode: http.StatusForbidden, Message: "referenced asset requires an authenticated user", Code: "asset_access_denied"}
	}

	bindings, dbErr := model.GetVolcAssetBindingsByResourceIds(model.VolcAssetResourceTypeAsset, assetIDs)
	if dbErr != nil {
		return &taskdto.TaskError{StatusCode: http.StatusInternalServerError, Message: "failed to verify referenced assets", Code: "volc_asset_lookup_failed"}
	}

	byID := make(map[string]*model.VolcAssetBinding, len(bindings))
	for _, b := range bindings {
		if b != nil {
			byID[b.ResourceId] = b
		}
	}

	lockedChannelID := 0
	whitelist := make(map[string]struct{}, len(assetIDs))
	for _, assetID := range assetIDs {
		binding, ok := byID[assetID]
		if !ok || binding.UserId != userId || binding.Status == model.VolcAssetBindingStatusDeleted {
			return &taskdto.TaskError{StatusCode: http.StatusForbidden, Message: "referenced asset is not found or not owned by current user", Code: "asset_access_denied"}
		}
		if lockedChannelID == 0 {
			lockedChannelID = binding.ChannelId
		} else if binding.ChannelId != lockedChannelID {
			return &taskdto.TaskError{StatusCode: http.StatusBadRequest, Message: "assets from different channels cannot be mixed in one request", Code: "asset_cross_channel_conflict"}
		}
		whitelist[assetID] = struct{}{}
	}

	ch, chErr := model.CacheGetChannel(lockedChannelID)
	if chErr != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
		return &taskdto.TaskError{StatusCode: http.StatusBadRequest, Message: "referenced asset channel is unavailable", Code: "asset_channel_unavailable"}
	}

	retryMode := taskdto.PinRetrySingleAttempt
	if ch.ChannelInfo.IsMultiKey {
		retryMode = taskdto.PinRetrySameChannel
	}
	service.GetChannelConstraints(c).AddPin(taskdto.ChannelPin{
		ChannelId: lockedChannelID,
		Source:    taskdto.PinSourceVolcAsset,
		Rank:      taskdto.PinRankVolcAsset,
		RetryMode: retryMode,
	})
	c.Set(contextKeyVolcAssetWhitelist, whitelist)
	return nil
}

// ValidateOutboundVolcAssets performs a final outbound assertion before sending
// a JSON body upstream. Any asset:// reference outside pure prompt/text fields
// must appear in the verified whitelist recorded by ResolveVolcAssetAffinity.
func ValidateOutboundVolcAssets(c *gin.Context, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	return ValidateOutboundVolcAssetsReader(c, bytes.NewReader(body))
}

// ValidateOutboundVolcAssetsReader streams an outbound body without copying it
// into memory and asserts that every JSON or multipart asset:// reference
// outside pure prompt/text fields appears in the verified whitelist recorded by
// ResolveVolcAssetAffinity. Fails closed on any scanner error (including depth
// limits, malformed JSON/multipart, oversized asset:// URIs, or excessive IDs).
// Callers reusing r must pass an independent reader or seek back to start afterwards.
func ValidateOutboundVolcAssetsReader(c *gin.Context, r io.Reader) error {
	if r == nil {
		return nil
	}
	br := bufio.NewReaderSize(r, 8192)
	s := &jsonStreamScanner{r: br}
	b, err := s.peekByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("failed to inspect outbound body for asset references: %w", err)
	}

	collector := assetIDCollector{maxCount: maxVolcAssetIDsPerRequest}
	if b == '{' || b == '[' {
		if err := walkOutboundValue(s, "", &collector); err != nil {
			return fmt.Errorf("failed to scan outbound JSON for asset references: %w", err)
		}
		if collector.overflow {
			return errVolcAssetTooManyIDs
		}
	} else {
		boundary, stream := detectOutboundMultipartStream(c, br)
		var fallback volcAssetStreamTextScanner
		fallback.collector.maxCount = maxVolcAssetIDsPerRequest
		if boundary != "" {
			normStream := newMultipartBoundaryLWSPReader(stream, boundary)
			teedStream := io.TeeReader(normStream, &fallback)
			partsRead, mpErr := scanOutboundMultipart(teedStream, boundary, &collector)
			if mpErr != nil || partsRead == 0 {
				if mpErr != nil && isVolcAssetHardLimitError(mpErr) {
					return fmt.Errorf("failed to scan outbound multipart body for asset references: %w", mpErr)
				}
				if _, drainErr := io.Copy(io.Discard, teedStream); drainErr != nil {
					return fmt.Errorf("failed to inspect outbound body for asset references: %w", drainErr)
				}
				if fbErr := fallback.finish(); fbErr != nil {
					return fmt.Errorf("failed to scan outbound body for asset references: %w", fbErr)
				}
				for _, id := range fallback.collector.ids {
					collector.add(id)
					if collector.overflow {
						return errVolcAssetTooManyIDs
					}
				}
			}
		} else {
			if _, copyErr := io.Copy(&fallback, stream); copyErr != nil {
				return fmt.Errorf("failed to inspect outbound body for asset references: %w", copyErr)
			}
			if fbErr := fallback.finish(); fbErr != nil {
				return fmt.Errorf("failed to scan outbound body for asset references: %w", fbErr)
			}
			for _, id := range fallback.collector.ids {
				collector.add(id)
				if collector.overflow {
					return errVolcAssetTooManyIDs
				}
			}
		}
		if collector.overflow {
			return errVolcAssetTooManyIDs
		}
	}

	if len(collector.ids) == 0 {
		return nil
	}

	var whitelist map[string]struct{}
	if c != nil {
		if raw, exists := c.Get(contextKeyVolcAssetWhitelist); exists {
			whitelist, _ = raw.(map[string]struct{})
		}
	}
	for _, assetID := range collector.ids {
		if _, ok := whitelist[assetID]; !ok {
			return fmt.Errorf("unverified asset reference %q blocked before upstream dispatch", assetID)
		}
	}
	return nil
}

func isValidMultipartBoundaryToken(boundary string) bool {
	if boundary == "" || len(boundary) > 200 {
		return false
	}
	for i := range len(boundary) {
		ch := boundary[i]
		if ch <= 0x20 || ch >= 0x7f || ch == '"' {
			return false
		}
	}
	return true
}

func fallbackMultipartBoundary(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	ct := c.Request.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(ct), "multipart/") {
		return ""
	}
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
		return ""
	}
	boundary := strings.TrimSpace(params["boundary"])
	if !isValidMultipartBoundaryToken(boundary) {
		return ""
	}
	return boundary
}

func readFirstMultipartCandidateLine(br *bufio.Reader) (rawToken string, hasNewline bool, replayed []byte, ok bool) {
	const maxTokenLineBytes = 256
	var tokenBuf [maxTokenLineBytes]byte
	tokenLen := 0
	sawLWSP := false
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if tokenLen == 0 {
					return "", false, nil, false
				}
				replayed = append(replayed, tokenBuf[:tokenLen]...)
				if sawLWSP {
					replayed = append(replayed, ' ')
				}
				tok, hasDash := strings.CutPrefix(string(tokenBuf[:tokenLen]), "--")
				return tok, false, replayed, hasDash
			}
			replayed = append(replayed, tokenBuf[:tokenLen]...)
			return "", false, replayed, false
		}
		if b == '\n' {
			hasCR := false
			if tokenLen > 0 && tokenBuf[tokenLen-1] == '\r' {
				tokenLen--
				hasCR = true
			}
			replayed = append(replayed, tokenBuf[:tokenLen]...)
			if sawLWSP {
				replayed = append(replayed, ' ')
			}
			if hasCR {
				replayed = append(replayed, '\r')
			}
			replayed = append(replayed, '\n')
			tok, hasDash := strings.CutPrefix(string(tokenBuf[:tokenLen]), "--")
			return tok, true, replayed, hasDash
		}
		if b == '\r' {
			peek, pErr := br.Peek(1)
			if pErr == nil && len(peek) == 1 && peek[0] == '\n' {
				_, _ = br.ReadByte()
				replayed = append(replayed, tokenBuf[:tokenLen]...)
				if sawLWSP {
					replayed = append(replayed, ' ')
				}
				replayed = append(replayed, '\r', '\n')
				tok, hasDash := strings.CutPrefix(string(tokenBuf[:tokenLen]), "--")
				return tok, true, replayed, hasDash
			}
		}
		if b == ' ' || b == '\t' {
			sawLWSP = true
			continue
		}
		if sawLWSP || tokenLen >= maxTokenLineBytes {
			// Non-LWSP byte after LWSP or overly long token: not a valid boundary line.
			replayed = append(replayed, tokenBuf[:tokenLen]...)
			if sawLWSP {
				replayed = append(replayed, ' ')
			}
			replayed = append(replayed, b)
			return "", false, replayed, false
		}
		tokenBuf[tokenLen] = b
		tokenLen++
	}
}

func detectOutboundMultipartStream(c *gin.Context, br *bufio.Reader) (string, io.Reader) {
	hdrBoundary := fallbackMultipartBoundary(c)
	peek2, err := br.Peek(2)
	if err != nil || len(peek2) < 2 || peek2[0] != '-' || peek2[1] != '-' {
		return hdrBoundary, br
	}
	rawToken, hasNewline, replayed, ok := readFirstMultipartCandidateLine(br)
	stream := io.MultiReader(bytes.NewReader(replayed), br)
	if !ok {
		return hdrBoundary, stream
	}

	var peekNext []byte
	hasMoreNonWS := false
	if hasNewline {
		var peekErr error
		peekNext, peekErr = br.Peek(512)
		hasMoreNonWS = len(bytes.TrimSpace(peekNext)) > 0 || (peekErr == nil && len(peekNext) > 0)
	}

	// 1. Prefer the request's declared multipart boundary when the outbound
	// stream begins with "--<hdrBoundary>" followed by CRLF/LF or closing "--".
	if hdrBoundary != "" {
		if (rawToken == hdrBoundary && hasNewline) || (rawToken == hdrBoundary+"--" && !hasMoreNonWS) {
			return hdrBoundary, stream
		}
	}

	// 2. Otherwise sniff an adaptor-rewritten boundary. Only strip a trailing
	// "--" when no non-whitespace bytes follow line 1 (genuine empty closing
	// line "--<boundary>--"), never on an opening boundary that ends in "--".
	if !hasNewline || !hasMoreNonWS {
		if boundary, closed := strings.CutSuffix(rawToken, "--"); closed && isValidMultipartBoundaryToken(boundary) {
			return boundary, stream
		}
		return hdrBoundary, stream
	}

	if !isValidMultipartBoundaryToken(rawToken) {
		return hdrBoundary, stream
	}
	if looksLikeMultipartPartStart(peekNext, rawToken) {
		return rawToken, stream
	}
	return hdrBoundary, stream
}

func looksLikeMultipartPartStart(peekNext []byte, boundary string) bool {
	if len(peekNext) == 0 {
		return false
	}
	// RFC 2046 allows a multipart part with an empty header section
	// ("--<boundary>\r\n\r\n<body>" or "--<boundary>\n\n<body>").
	if peekNext[0] == '\n' || (len(peekNext) >= 2 && peekNext[0] == '\r' && peekNext[1] == '\n') {
		return true
	}
	if bytes.HasPrefix(peekNext, []byte("--"+boundary)) {
		rest := peekNext[len(boundary)+2:]
		for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
			rest = rest[1:]
		}
		if len(rest) == 0 || rest[0] == '\r' || rest[0] == '\n' ||
			(len(rest) >= 2 && rest[0] == '-' && rest[1] == '-') {
			return true
		}
	}
	firstLine := peekNext
	if lineEnd := bytes.IndexAny(peekNext, "\r\n"); lineEnd >= 0 {
		firstLine = peekNext[:lineEnd]
	}
	colon := bytes.IndexByte(firstLine, ':')
	if colon <= 0 || colon > 128 {
		return false
	}
	name := firstLine[:colon]
	first := name[0]
	if !((first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z')) {
		return false
	}
	for i := 1; i < len(name); i++ {
		ch := name[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// multipartBoundaryLWSPReader strips arbitrary RFC-2046 linear whitespace
// (' ' / '\t') trailing "--<boundary>" or "--<boundary>--" lines before CRLF/LF/EOF
// so Go's mime/multipart reader (4096-byte internal line buffer) never fails on
// long whitespace-padded boundary lines, while passing part headers and binary
// payloads through untouched.
type multipartBoundaryLWSPReader struct {
	br          *bufio.Reader
	prefix      []byte
	out         bytes.Buffer
	atLineStart bool
	eof         bool
}

func newMultipartBoundaryLWSPReader(r io.Reader, boundary string) io.Reader {
	return &multipartBoundaryLWSPReader{
		br:          bufio.NewReaderSize(r, 8192),
		prefix:      []byte("--" + boundary),
		atLineStart: true,
	}
}

func (m *multipartBoundaryLWSPReader) Read(p []byte) (int, error) {
	for m.out.Len() == 0 {
		if m.eof {
			return 0, io.EOF
		}
		if err := m.fillNext(); err != nil {
			if errors.Is(err, io.EOF) {
				m.eof = true
				if m.out.Len() > 0 {
					break
				}
				return 0, io.EOF
			}
			return 0, err
		}
	}
	return m.out.Read(p)
}

func (m *multipartBoundaryLWSPReader) fillNext() error {
	if m.atLineStart {
		peek, err := m.br.Peek(len(m.prefix))
		if len(peek) == len(m.prefix) && bytes.Equal(peek, m.prefix) {
			_, _ = m.br.Discard(len(m.prefix))
			hasClosing := false
			if closePeek, cErr := m.br.Peek(2); len(closePeek) == 2 && closePeek[0] == '-' && closePeek[1] == '-' {
				_ = cErr
				_, _ = m.br.Discard(2)
				hasClosing = true
			}
			const maxPreservedLWSP = 256
			var lwspSample [maxPreservedLWSP]byte
			lwspLen := 0
			for {
				b, bErr := m.br.ReadByte()
				if bErr != nil {
					if errors.Is(bErr, io.EOF) {
						m.out.Write(m.prefix)
						if hasClosing {
							m.out.WriteString("--")
						}
						m.eof = true
						return nil
					}
					return bErr
				}
				if b == ' ' || b == '\t' {
					if lwspLen < maxPreservedLWSP {
						lwspSample[lwspLen] = b
						lwspLen++
					}
					continue
				}
				if b == '\n' {
					m.out.Write(m.prefix)
					if hasClosing {
						m.out.WriteString("--")
					}
					m.out.WriteByte('\n')
					m.atLineStart = true
					return nil
				}
				if b == '\r' {
					nextPeek, nErr := m.br.Peek(1)
					if nErr == nil && len(nextPeek) == 1 && nextPeek[0] == '\n' {
						_, _ = m.br.ReadByte()
						m.out.Write(m.prefix)
						if hasClosing {
							m.out.WriteString("--")
						}
						m.out.WriteString("\r\n")
						m.atLineStart = true
						return nil
					}
				}
				// Not actually a boundary line; emit prefix + sampled LWSP + byte.
				m.out.Write(m.prefix)
				if hasClosing {
					m.out.WriteString("--")
				}
				m.out.Write(lwspSample[:lwspLen])
				m.out.WriteByte(b)
				m.atLineStart = b == '\n'
				return nil
			}
		} else if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}

	slice, err := m.br.ReadSlice('\n')
	if len(slice) > 0 {
		m.out.Write(slice)
	}
	if err == nil {
		m.atLineStart = true
		return nil
	}
	if errors.Is(err, bufio.ErrBufferFull) {
		m.atLineStart = false
		return nil
	}
	if errors.Is(err, io.EOF) {
		m.eof = true
		if len(slice) > 0 {
			return nil
		}
	}
	return err
}

func isVolcAssetHardLimitError(err error) bool {
	return errors.Is(err, errVolcAssetJSONDepthExceeded) ||
		errors.Is(err, errVolcAssetMetadataTooLarge) ||
		errors.Is(err, errVolcAssetURITooLong) ||
		errors.Is(err, errVolcAssetTooManyIDs)
}

func parseHex4Bytes(s string) (rune, bool) {
	if len(s) < 4 {
		return 0, false
	}
	var val rune
	for i := range 4 {
		b := s[i]
		val <<= 4
		switch {
		case b >= '0' && b <= '9':
			val |= rune(b - '0')
		case b >= 'a' && b <= 'f':
			val |= rune(b - 'a' + 10)
		case b >= 'A' && b <= 'F':
			val |= rune(b - 'A' + 10)
		default:
			return 0, false
		}
	}
	return val, true
}

func isUTF16HighSurrogate(r rune) bool {
	return 0xD800 <= r && r <= 0xDBFF
}

func isUTF16LowSurrogate(r rune) bool {
	return 0xDC00 <= r && r <= 0xDFFF
}

func unescapeJSONTextOnce(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '\\' && i+1 < len(raw) {
			switch raw[i+1] {
			case '/':
				b.WriteByte('/')
				i += 2
				continue
			case '\\':
				b.WriteByte('\\')
				i += 2
				continue
			case 'u':
				if r1, ok := parseHex4Bytes(raw[i+2:]); ok {
					decoded := r1
					step := 6
					if isUTF16HighSurrogate(r1) {
						decoded = utf8.RuneError
						if i+12 <= len(raw) && raw[i+6] == '\\' && raw[i+7] == 'u' {
							if r2, ok2 := parseHex4Bytes(raw[i+8:]); ok2 && isUTF16LowSurrogate(r2) {
								decoded = utf16.DecodeRune(r1, r2)
								step = 12
							}
						}
					} else if isUTF16LowSurrogate(r1) {
						decoded = utf8.RuneError
					}
					b.WriteRune(decoded)
					i += step
					continue
				}
			}
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String()
}

func indexASCIIFold(s, needle string) int {
	n := len(needle)
	if n == 0 || len(s) < n {
		return -1
	}
	for i := 0; i <= len(s)-n; i++ {
		matched := true
		for j := range n {
			a, b := s[i+j], needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func scanTextFallbackForVolcAssets(raw string, collector *assetIDCollector) error {
	decoded := unescapeJSONTextOnce(raw)
	if decoded != raw {
		decoded = unescapeJSONTextOnce(decoded)
	}
	offset := 0
	for offset < len(decoded) {
		rel := indexASCIIFold(decoded[offset:], volcAssetPrefix)
		if rel < 0 {
			break
		}
		start := offset + rel + len(volcAssetPrefix)
		for start < len(decoded) && (decoded[start] == ' ' || decoded[start] == '\t') {
			start++
		}
		end := start
		for end < len(decoded) {
			ch := decoded[end]
			if ch <= 0x20 || ch == '"' || ch == '\'' || ch == ',' || ch == '}' || ch == ']' || ch == '\\' || ch == ')' || ch == '>' {
				break
			}
			end++
		}
		id := strings.TrimSpace(decoded[start:end])
		if id == "" {
			return errors.New("malformed asset:// reference in text field")
		}
		if len(id) > volcAssetMaxStringCaptureBytes {
			return errVolcAssetURITooLong
		}
		collector.add(id)
		if collector.overflow {
			return errVolcAssetTooManyIDs
		}
		offset = max(end, offset+rel+len(volcAssetPrefix))
	}
	return nil
}

// volcAssetStreamTextScanner scans an arbitrarily large byte stream in O(1)
// memory using a rolling overlap window so asset:// references (including
// JSON-escaped \uXXXX / \/ variants) split across chunk boundaries are caught.
type volcAssetStreamTextScanner struct {
	buf       []byte
	collector assetIDCollector
	err       error
}

func (w *volcAssetStreamTextScanner) Write(p []byte) (int, error) {
	if w.err != nil || len(p) == 0 {
		return len(p), nil
	}
	if w.collector.maxCount == 0 {
		w.collector.maxCount = maxVolcAssetIDsPerRequest
	}
	w.buf = append(w.buf, p...)
	const flushThreshold = 32 << 10
	for len(w.buf) >= flushThreshold {
		// Avoid cutting right inside a trailing \uXXXX\uXXXX escape sequence.
		safeCut := len(w.buf)
		limit := max(0, len(w.buf)-16)
		for idx := len(w.buf) - 1; idx >= limit; idx-- {
			if w.buf[idx] == '\\' {
				safeCut = idx
				break
			}
		}
		if safeCut == 0 {
			safeCut = len(w.buf)
		}
		keepFrom, scanErr := scanTextWindowForVolcAssets(string(w.buf[:safeCut]), false, &w.collector)
		if scanErr != nil {
			w.err = scanErr
			w.buf = w.buf[:0]
			return len(p), nil
		}
		if keepFrom <= 0 {
			break
		}
		copy(w.buf, w.buf[keepFrom:])
		w.buf = w.buf[:len(w.buf)-keepFrom]
	}
	return len(p), nil
}

func (w *volcAssetStreamTextScanner) finish() error {
	if w.err != nil {
		return w.err
	}
	if len(w.buf) > 0 {
		if _, err := scanTextWindowForVolcAssets(string(w.buf), true, &w.collector); err != nil {
			w.err = err
		}
		w.buf = nil
	}
	if w.err == nil && w.collector.overflow {
		w.err = errVolcAssetTooManyIDs
	}
	return w.err
}

func scanTextWindowForVolcAssets(raw string, final bool, collector *assetIDCollector) (int, error) {
	decoded := unescapeJSONTextOnce(raw)
	if decoded != raw {
		decoded = unescapeJSONTextOnce(decoded)
	}
	offset := 0
	for offset < len(decoded) {
		rel := indexASCIIFold(decoded[offset:], volcAssetPrefix)
		if rel < 0 {
			break
		}
		start := offset + rel + len(volcAssetPrefix)
		for start < len(decoded) && (decoded[start] == ' ' || decoded[start] == '\t') {
			start++
		}
		end := start
		for end < len(decoded) {
			ch := decoded[end]
			if ch <= 0x20 || ch == '"' || ch == '\'' || ch == ',' || ch == '}' || ch == ']' || ch == '\\' || ch == ')' || ch == '>' {
				break
			}
			end++
		}
		if !final && end == len(decoded) {
			if end-start > volcAssetMaxStringCaptureBytes {
				return 0, errVolcAssetURITooLong
			}
			// An asset:// token extends to the window boundary; retain the tail
			// wide enough to cover even escaped representations in the next window.
			const maxInFlightTailBytes = 28 << 10
			return max(0, len(raw)-maxInFlightTailBytes), nil
		}
		id := strings.TrimSpace(decoded[start:end])
		if id == "" {
			return 0, errors.New("malformed asset:// reference in text field")
		}
		if len(id) > volcAssetMaxStringCaptureBytes {
			return 0, errVolcAssetURITooLong
		}
		collector.add(id)
		if collector.overflow {
			return 0, errVolcAssetTooManyIDs
		}
		offset = max(end, offset+rel+len(volcAssetPrefix))
	}
	if final {
		return len(raw), nil
	}
	const prefixOverlapBytes = 128
	return max(0, len(raw)-prefixOverlapBytes), nil
}

func scanOversizedMultipartField(initialData []byte, restPart io.Reader, collector *assetIDCollector) error {
	var scanner volcAssetStreamTextScanner
	scanner.collector.maxCount = maxVolcAssetIDsPerRequest

	trimmedInitial := bytes.TrimLeft(initialData, " \t\r\n")
	var nonWSPrefix []byte
	if len(trimmedInitial) > 0 {
		take := min(len(trimmedInitial), volcAssetMaxStringCaptureBytes+16)
		nonWSPrefix = append(nonWSPrefix, trimmedInitial[:take]...)
	}
	_, _ = scanner.Write(initialData)
	if scanner.err != nil {
		return scanner.err
	}

	var chunk [8192]byte
	for {
		n, err := restPart.Read(chunk[:])
		if n > 0 {
			slice := chunk[:n]
			if len(nonWSPrefix) == 0 {
				trimmedChunk := bytes.TrimLeft(slice, " \t\r\n")
				if len(trimmedChunk) > 0 {
					take := min(len(trimmedChunk), volcAssetMaxStringCaptureBytes+16)
					nonWSPrefix = append(nonWSPrefix, trimmedChunk[:take]...)
				}
			} else if len(nonWSPrefix) < volcAssetMaxStringCaptureBytes+16 {
				need := (volcAssetMaxStringCaptureBytes + 16) - len(nonWSPrefix)
				take := min(len(slice), need)
				nonWSPrefix = append(nonWSPrefix, slice[:take]...)
			}
			if len(nonWSPrefix) >= len(volcAssetPrefix) {
				prefixStr := string(nonWSPrefix)
				if hasVolcAssetPrefix(prefixStr) {
					return errVolcAssetURITooLong
				}
				if strings.HasPrefix(prefixStr, "{") || strings.HasPrefix(prefixStr, "[") {
					return errVolcAssetMetadataTooLarge
				}
			}
			_, _ = scanner.Write(slice)
			if scanner.err != nil {
				return scanner.err
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}

	if len(nonWSPrefix) > 0 {
		prefixStr := string(nonWSPrefix)
		if hasVolcAssetPrefix(prefixStr) {
			return errVolcAssetURITooLong
		}
		if strings.HasPrefix(prefixStr, "{") || strings.HasPrefix(prefixStr, "[") {
			return errVolcAssetMetadataTooLarge
		}
	}

	if err := scanner.finish(); err != nil {
		return err
	}
	for _, id := range scanner.collector.ids {
		collector.add(id)
		if collector.overflow {
			return errVolcAssetTooManyIDs
		}
	}
	return nil
}

func scanOversizedMultipartJSONField(initialData []byte, restPart io.Reader, collector *assetIDCollector, scanJSON func(io.Reader) ([]string, error)) error {
	var fallback volcAssetStreamTextScanner
	fallback.collector.maxCount = maxVolcAssetIDsPerRequest
	combined := io.MultiReader(bytes.NewReader(initialData), restPart)
	nested, parseErr := scanJSON(io.TeeReader(combined, &fallback))
	for _, id := range nested {
		collector.add(id)
		if collector.overflow {
			return errVolcAssetTooManyIDs
		}
	}
	if parseErr != nil {
		if isVolcAssetHardLimitError(parseErr) {
			return parseErr
		}
		if _, drainErr := io.Copy(&fallback, combined); drainErr != nil {
			return drainErr
		}
		if fbErr := fallback.finish(); fbErr != nil {
			return fbErr
		}
		for _, id := range fallback.collector.ids {
			collector.add(id)
			if collector.overflow {
				return errVolcAssetTooManyIDs
			}
		}
	}
	return nil
}

func scanOutboundMultipart(r io.Reader, boundary string, collector *assetIDCollector) (int, error) {
	mr := multipart.NewReader(r, boundary)
	partsRead := 0
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return partsRead, nil
		}
		if err != nil {
			return partsRead, err
		}
		partsRead++
		// Skip binary file uploads without buffering them into memory.
		if part.FileName() != "" {
			_ = part.Close()
			continue
		}
		fieldName := strings.TrimSpace(part.FormName())
		if fieldName == "text" || fieldName == "prompt" || fieldName == "negative_prompt" {
			_ = part.Close()
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(part, volcAssetMaxMultipartFieldBytes+1))
		if readErr != nil {
			_ = part.Close()
			return partsRead, readErr
		}
		if len(data) > volcAssetMaxMultipartFieldBytes {
			trimmedInitial := bytes.TrimLeft(data, " \t\r\n")
			var overErr error
			if len(trimmedInitial) > 0 && (trimmedInitial[0] == '{' || trimmedInitial[0] == '[') {
				overErr = scanOversizedMultipartJSONField(data, part, collector, func(r io.Reader) ([]string, error) {
					return extractOutboundVolcAssetIDsFromJSONWithDepth(r, 0)
				})
			} else {
				overErr = scanOversizedMultipartField(data, part, collector)
			}
			_ = part.Close()
			if overErr != nil {
				return partsRead, overErr
			}
			continue
		}
		_ = part.Close()
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			nested, parseErr := extractOutboundVolcAssetIDsFromJSONWithDepth(strings.NewReader(trimmed), 0)
			if parseErr != nil {
				if isVolcAssetHardLimitError(parseErr) {
					return partsRead, parseErr
				}
				for _, id := range nested {
					collector.add(id)
					if collector.overflow {
						return partsRead, errVolcAssetTooManyIDs
					}
				}
				if fallbackErr := scanTextFallbackForVolcAssets(trimmed, collector); fallbackErr != nil {
					return partsRead, fallbackErr
				}
				continue
			}
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return partsRead, errVolcAssetTooManyIDs
				}
			}
			continue
		}
		if len(trimmed) > volcAssetMaxStringCaptureBytes && hasVolcAssetPrefix(trimmed) {
			return partsRead, errVolcAssetURITooLong
		}
		collector.addURI(trimmed)
		if collector.overflow {
			return partsRead, errVolcAssetTooManyIDs
		}
	}
}

func extractVolcAssetIDsFromBodyStorage(c *gin.Context, storage common.BodyStorage) ([]string, error) {
	reader, err := storage.NewReader()
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	contentType := c.Request.Header.Get("Content-Type")
	lowerCT := strings.ToLower(contentType)
	if strings.Contains(lowerCT, "multipart/form-data") {
		return extractVolcAssetIDsFromMultipart(reader, contentType)
	}
	if strings.Contains(lowerCT, "application/x-www-form-urlencoded") {
		return nil, nil
	}
	return extractVolcAssetIDsFromJSON(reader)
}

func extractVolcAssetIDsFromMultipart(reader io.Reader, contentType string) ([]string, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, errors.New("multipart boundary missing")
	}

	mr := multipart.NewReader(reader, boundary)
	collector := assetIDCollector{maxCount: maxVolcAssetIDsPerRequest}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return collector.ids, err
		}
		// Skip binary file uploads without buffering them into memory.
		if part.FileName() != "" {
			_ = part.Close()
			continue
		}
		fieldName := strings.TrimSpace(part.FormName())
		if !isMultipartAssetTextField(fieldName) {
			_ = part.Close()
			continue
		}
		if fieldName == "content" || fieldName == "input" {
			var fallback volcAssetStreamTextScanner
			fallback.collector.maxCount = maxVolcAssetIDsPerRequest
			s := newJSONStreamScanner(io.TeeReader(part, &fallback))
			var scanErr error
			if fieldName == "content" {
				scanErr = scanContentValue(s, &collector)
			} else {
				scanErr = scanInputValue(s, &collector)
			}
			if scanErr != nil {
				if isVolcAssetHardLimitError(scanErr) {
					_ = part.Close()
					return collector.ids, scanErr
				}
				_, drainErr := io.Copy(&fallback, part)
				_ = part.Close()
				if drainErr != nil {
					return collector.ids, drainErr
				}
				if fbErr := fallback.finish(); fbErr != nil {
					return collector.ids, fbErr
				}
				for _, id := range fallback.collector.ids {
					collector.add(id)
					if collector.overflow {
						return collector.ids, errVolcAssetTooManyIDs
					}
				}
				continue
			}
			_ = part.Close()
			if collector.overflow {
				return collector.ids, errVolcAssetTooManyIDs
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(part, volcAssetMaxMultipartFieldBytes+1))
		if readErr != nil {
			_ = part.Close()
			return collector.ids, readErr
		}
		if len(data) > volcAssetMaxMultipartFieldBytes {
			trimmedInitial := bytes.TrimLeft(data, " \t\r\n")
			var overErr error
			if len(trimmedInitial) > 0 && trimmedInitial[0] == '{' {
				if fieldName == "metadata" || fieldName == "extra_body" {
					overErr = scanOversizedMultipartJSONField(data, part, &collector, extractVolcAssetIDsFromJSON)
				} else {
					overErr = scanOversizedMultipartJSONField(data, part, &collector, func(r io.Reader) ([]string, error) {
						c := assetIDCollector{maxCount: maxVolcAssetIDsPerRequest}
						s := newJSONStreamScanner(r)
						err := scanMediaFieldValue(s, &c)
						if err == nil && c.overflow {
							err = errVolcAssetTooManyIDs
						}
						return c.ids, err
					})
				}
			} else if len(trimmedInitial) > 0 && trimmedInitial[0] == '[' {
				if fieldName == "metadata" || fieldName == "extra_body" {
					overErr = scanOversizedMultipartJSONField(data, part, &collector, func(r io.Reader) ([]string, error) {
						return extractOutboundVolcAssetIDsFromJSONWithDepth(r, 0)
					})
				} else {
					overErr = scanOversizedMultipartJSONField(data, part, &collector, func(r io.Reader) ([]string, error) {
						c := assetIDCollector{maxCount: maxVolcAssetIDsPerRequest}
						s := newJSONStreamScanner(r)
						err := scanMediaFieldValue(s, &c)
						if err == nil && c.overflow {
							err = errVolcAssetTooManyIDs
						}
						return c.ids, err
					})
				}
			} else {
				overErr = scanOversizedMultipartField(data, part, &collector)
			}
			_ = part.Close()
			if overErr != nil {
				return collector.ids, overErr
			}
			continue
		}
		_ = part.Close()
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			var nested []string
			var parseErr error
			if fieldName == "metadata" || fieldName == "extra_body" {
				nested, parseErr = extractVolcAssetIDsFromJSON(strings.NewReader(trimmed))
			} else {
				parseErr = scanMediaFieldValue(newJSONStreamScanner(strings.NewReader(trimmed)), &collector)
				if collector.overflow {
					return collector.ids, errVolcAssetTooManyIDs
				}
			}
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return collector.ids, errVolcAssetTooManyIDs
				}
			}
			if parseErr != nil {
				if isVolcAssetHardLimitError(parseErr) {
					return collector.ids, parseErr
				}
				if fbErr := scanTextFallbackForVolcAssets(trimmed, &collector); fbErr != nil {
					return collector.ids, fbErr
				}
			}
		} else if strings.HasPrefix(trimmed, "[") {
			if fieldName == "metadata" || fieldName == "extra_body" {
				nested, parseErr := extractOutboundVolcAssetIDsFromJSONWithDepth(strings.NewReader(trimmed), 0)
				for _, id := range nested {
					collector.add(id)
					if collector.overflow {
						return collector.ids, errVolcAssetTooManyIDs
					}
				}
				if parseErr != nil {
					if isVolcAssetHardLimitError(parseErr) {
						return collector.ids, parseErr
					}
					if fbErr := scanTextFallbackForVolcAssets(trimmed, &collector); fbErr != nil {
						return collector.ids, fbErr
					}
				}
			} else {
				s := newJSONStreamScanner(strings.NewReader(trimmed))
				if scanErr := scanMediaFieldValue(s, &collector); scanErr != nil {
					if isVolcAssetHardLimitError(scanErr) {
						return collector.ids, scanErr
					}
					if fbErr := scanTextFallbackForVolcAssets(trimmed, &collector); fbErr != nil {
						return collector.ids, fbErr
					}
				}
				if collector.overflow {
					return collector.ids, errVolcAssetTooManyIDs
				}
			}
		} else {
			if len(trimmed) > volcAssetMaxStringCaptureBytes && hasVolcAssetPrefix(trimmed) {
				return collector.ids, errVolcAssetURITooLong
			}
			collector.addURI(trimmed)
			if collector.overflow {
				return collector.ids, errVolcAssetTooManyIDs
			}
			if fieldName == "metadata" || fieldName == "extra_body" {
				if fbErr := scanTextFallbackForVolcAssets(trimmed, &collector); fbErr != nil {
					return collector.ids, fbErr
				}
			}
		}
	}
	return collector.ids, nil
}

func isMultipartAssetTextField(name string) bool {
	switch name {
	case "metadata", "extra_body", "content", "input":
		return true
	}
	return isAssetMediaField(strings.TrimSuffix(name, "[]"))
}

// Keep the JSON, input object and multipart spellings in sync. This only
// authorizes references. Each plugin still enforces its own supported schemes.
func isAssetMediaField(name string) bool {
	switch name {
	case "image", "images", "mask", "video", "audio", "media", "img_url", "input_reference", "input_image", "input_video",
		"reference_images", "reference_videos", "reference_audios", "reference_audio", "reference_video",
		"refImages", "refVideos", "refAudios", "ref_images", "ref_videos", "ref_audios", "ref_video",
		"firstFrame", "first_frame", "first_frame_url", "first_frame_image",
		"lastFrame", "last_frame", "last_frame_url", "last_frame_image", "last_frame_image_url", "end_frame", "end_frame_image",
		"image_url", "image_urls", "video_url", "video_urls", "audio_url":
		return true
	}
	return false
}

type assetIDCollector struct {
	ids      []string
	seen     map[string]struct{}
	maxCount int
	overflow bool
}

func (c *assetIDCollector) add(id string) {
	id = strings.TrimSpace(id)
	if id == "" || c.overflow {
		return
	}
	if c.seen == nil {
		c.seen = make(map[string]struct{})
	}
	if _, exists := c.seen[id]; exists {
		return
	}
	if c.maxCount > 0 && len(c.ids) >= c.maxCount {
		c.overflow = true
		return
	}
	c.seen[id] = struct{}{}
	c.ids = append(c.ids, id)
}

func (c *assetIDCollector) addURI(raw string) {
	if id, ok := parseVolcAssetURI(raw); ok {
		c.add(id)
	}
}

func hasVolcAssetPrefix(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return len(trimmed) >= len(volcAssetPrefix) &&
		strings.EqualFold(trimmed[:len(volcAssetPrefix)], volcAssetPrefix)
}

func parseVolcAssetURI(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= len(volcAssetPrefix) {
		return "", false
	}
	if !strings.EqualFold(trimmed[:len(volcAssetPrefix)], volcAssetPrefix) {
		return "", false
	}
	id := strings.TrimSpace(trimmed[len(volcAssetPrefix):])
	if id == "" {
		return "", false
	}
	return id, true
}

// jsonStreamScanner is an RFC-8259 streaming JSON reader that decodes string
// escapes (\uXXXX surrogates, \/, etc.) while skipping oversized strings such
// as Base64 data URIs in O(1) memory.
type jsonStreamScanner struct {
	r     *bufio.Reader
	depth int
}

func newJSONStreamScanner(r io.Reader) *jsonStreamScanner {
	return &jsonStreamScanner{
		r: bufio.NewReaderSize(r, 8192),
	}
}

func (s *jsonStreamScanner) skipWhitespace() error {
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			return err
		}
		if b != ' ' && b != '\t' && b != '\n' && b != '\r' {
			return s.r.UnreadByte()
		}
	}
}

func (s *jsonStreamScanner) peekByte() (byte, error) {
	if err := s.skipWhitespace(); err != nil {
		return 0, err
	}
	peeked, err := s.r.Peek(1)
	if err != nil {
		return 0, err
	}
	return peeked[0], nil
}

func (s *jsonStreamScanner) expectByte(expected byte) error {
	if err := s.skipWhitespace(); err != nil {
		return err
	}
	b, err := s.r.ReadByte()
	if err != nil {
		return err
	}
	if b != expected {
		return fmt.Errorf("unexpected JSON byte %q, expected %q", b, expected)
	}
	return nil
}

func (s *jsonStreamScanner) readHex4() (rune, error) {
	var val rune
	for range 4 {
		b, err := s.r.ReadByte()
		if err != nil {
			return 0, err
		}
		val <<= 4
		switch {
		case b >= '0' && b <= '9':
			val |= rune(b - '0')
		case b >= 'a' && b <= 'f':
			val |= rune(b - 'a' + 10)
		case b >= 'A' && b <= 'F':
			val |= rune(b - 'A' + 10)
		default:
			return 0, fmt.Errorf("invalid hex digit %q in unicode escape", b)
		}
	}
	return val, nil
}

// readString reads a JSON string starting with '"'. Up to maxCapture decoded
// bytes are kept; once exceeded, the remainder of the string is scanned in O(1)
// memory without allocating. When skipLeadingWS is true, leading whitespace
// does not consume maxCapture so space-padded URIs cannot evade capture.
func (s *jsonStreamScanner) readString(maxCapture int, skipLeadingWS bool) (string, bool, error) {
	if err := s.expectByte('"'); err != nil {
		return "", false, err
	}
	var buf strings.Builder
	truncated := maxCapture <= 0
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			return "", truncated, err
		}
		if b == '"' {
			return buf.String(), truncated, nil
		}
		if b == '\\' {
			esc, err := s.r.ReadByte()
			if err != nil {
				return "", truncated, err
			}
			if truncated {
				continue
			}
			var decoded rune
			switch esc {
			case '"', '\\', '/':
				decoded = rune(esc)
			case 'b':
				decoded = '\b'
			case 'f':
				decoded = '\f'
			case 'n':
				decoded = '\n'
			case 'r':
				decoded = '\r'
			case 't':
				decoded = '\t'
			case 'u':
				r1, err := s.readHex4()
				if err != nil {
					return "", truncated, err
				}
				decoded = r1
				if isUTF16HighSurrogate(r1) {
					decoded = utf8.RuneError
					if peek, pErr := s.r.Peek(6); (pErr == nil || len(peek) == 6) && len(peek) == 6 && peek[0] == '\\' && peek[1] == 'u' {
						if r2, ok2 := parseHex4Bytes(string(peek[2:6])); ok2 && isUTF16LowSurrogate(r2) {
							_, _ = s.r.Discard(6)
							decoded = utf16.DecodeRune(r1, r2)
						}
					}
				} else if isUTF16LowSurrogate(r1) {
					decoded = utf8.RuneError
				}
			default:
				return "", truncated, fmt.Errorf("invalid JSON escape \\%c", esc)
			}
			if skipLeadingWS && buf.Len() == 0 && unicode.IsSpace(decoded) {
				continue
			}
			runeLen := utf8.RuneLen(decoded)
			if runeLen < 0 {
				runeLen = utf8.RuneLen(utf8.RuneError)
			}
			if buf.Len()+runeLen <= maxCapture {
				buf.WriteRune(decoded)
			} else {
				truncated = true
			}
			continue
		}
		if b < 0x20 {
			return "", truncated, fmt.Errorf("invalid control byte 0x%02x in JSON string", b)
		}
		if truncated {
			continue
		}
		if skipLeadingWS && buf.Len() == 0 && (b == ' ' || b == '\t' || b == '\n' || b == '\r') {
			continue
		}
		if buf.Len() < maxCapture {
			buf.WriteByte(b)
		} else {
			truncated = true
		}
	}
}

func (s *jsonStreamScanner) skipPrimitive() error {
	consumed := 0
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && consumed > 0 {
				return nil
			}
			return err
		}
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == ',' || b == '}' || b == ']' {
			_ = s.r.UnreadByte()
			if consumed == 0 {
				return fmt.Errorf("unexpected token %q", b)
			}
			return nil
		}
		consumed++
	}
}

func (s *jsonStreamScanner) skipValue() error {
	if s.depth >= volcAssetMaxJSONScanDepth {
		return errVolcAssetJSONDepthExceeded
	}
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch b {
	case '"':
		_, _, err = s.readString(0, false)
		return err
	case '{':
		return s.walkObject(func(string) error {
			return s.skipValue()
		})
	case '[':
		return s.walkArray(func() error {
			return s.skipValue()
		})
	default:
		return s.skipPrimitive()
	}
}

func (s *jsonStreamScanner) walkObject(onField func(key string) error) error {
	if s.depth >= volcAssetMaxJSONScanDepth {
		return errVolcAssetJSONDepthExceeded
	}
	if err := s.expectByte('{'); err != nil {
		return err
	}
	s.depth++
	defer func() { s.depth-- }()

	next, err := s.peekByte()
	if err != nil {
		return err
	}
	if next == '}' {
		_, _ = s.r.ReadByte()
		return nil
	}
	for {
		key, _, err := s.readString(volcAssetMaxKeyCaptureBytes, false)
		if err != nil {
			return err
		}
		if err := s.expectByte(':'); err != nil {
			return err
		}
		if err := onField(key); err != nil {
			return err
		}
		sep, err := s.peekByte()
		if err != nil {
			return err
		}
		if sep == ',' {
			_, _ = s.r.ReadByte()
			continue
		}
		if sep == '}' {
			_, _ = s.r.ReadByte()
			return nil
		}
		return fmt.Errorf("expected ',' or '}' in JSON object, got %q", sep)
	}
}

func (s *jsonStreamScanner) walkArray(onElement func() error) error {
	if s.depth >= volcAssetMaxJSONScanDepth {
		return errVolcAssetJSONDepthExceeded
	}
	if err := s.expectByte('['); err != nil {
		return err
	}
	s.depth++
	defer func() { s.depth-- }()

	next, err := s.peekByte()
	if err != nil {
		return err
	}
	if next == ']' {
		_, _ = s.r.ReadByte()
		return nil
	}
	for {
		if err := onElement(); err != nil {
			return err
		}
		sep, err := s.peekByte()
		if err != nil {
			return err
		}
		if sep == ',' {
			_, _ = s.r.ReadByte()
			continue
		}
		if sep == ']' {
			_, _ = s.r.ReadByte()
			return nil
		}
		return fmt.Errorf("expected ',' or ']' in JSON array, got %q", sep)
	}
}

func extractVolcAssetIDsFromJSON(r io.Reader) ([]string, error) {
	return extractVolcAssetIDsFromJSONWithDepth(r, 0)
}

func extractVolcAssetIDsFromJSONWithDepth(r io.Reader, initialDepth int) ([]string, error) {
	s := newJSONStreamScanner(r)
	s.depth = initialDepth
	collector := assetIDCollector{maxCount: maxVolcAssetIDsPerRequest}
	b, err := s.peekByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	if b != '{' {
		return nil, nil
	}
	err = scanTopLevelObject(s, &collector)
	if err == nil && collector.overflow {
		err = errVolcAssetTooManyIDs
	}
	return collector.ids, err
}

func scanTopLevelObject(s *jsonStreamScanner, collector *assetIDCollector) error {
	return s.walkObject(func(key string) error {
		switch key {
		case "content", "parts":
			return scanContentValue(s, collector)
		case "input", "messages", "contents":
			return scanInputValue(s, collector)
		case "metadata", "extra_body":
			return scanMetadataValue(s, collector)
		default:
			if isAssetMediaField(key) {
				return scanMediaFieldValue(s, collector)
			}
			return s.skipValue()
		}
	})
}

func scanMetadataValue(s *jsonStreamScanner, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch b {
	case '{':
		return scanTopLevelObject(s, collector)
	case '"':
		raw, truncated, err := s.readString(volcAssetMaxMetadataStringBytes, true)
		if err != nil {
			return err
		}
		if truncated {
			return errVolcAssetMetadataTooLarge
		}
		if hasVolcAssetPrefix(raw) {
			if len(raw) > volcAssetMaxStringCaptureBytes {
				return errVolcAssetURITooLong
			}
			collector.addURI(raw)
			return nil
		}
		raw = strings.TrimSpace(raw)
		if strings.HasPrefix(raw, "{") {
			nested, parseErr := extractVolcAssetIDsFromJSONWithDepth(strings.NewReader(raw), s.depth)
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return errVolcAssetTooManyIDs
				}
			}
			if parseErr != nil {
				if isVolcAssetHardLimitError(parseErr) {
					return parseErr
				}
				return scanTextFallbackForVolcAssets(raw, collector)
			}
			return nil
		}
		if strings.HasPrefix(raw, "[") {
			nested, parseErr := extractOutboundVolcAssetIDsFromJSONWithDepth(strings.NewReader(raw), s.depth)
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return errVolcAssetTooManyIDs
				}
			}
			if parseErr != nil {
				if isVolcAssetHardLimitError(parseErr) {
					return parseErr
				}
				return scanTextFallbackForVolcAssets(raw, collector)
			}
			return nil
		}
		return scanTextFallbackForVolcAssets(raw, collector)
	default:
		return s.skipValue()
	}
}

func scanMediaFieldValue(s *jsonStreamScanner, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch b {
	case '"':
		val, truncated, err := s.readString(volcAssetMaxStringCaptureBytes, true)
		if err != nil {
			return err
		}
		if truncated {
			if hasVolcAssetPrefix(val) {
				return errVolcAssetURITooLong
			}
			return nil
		}
		collector.addURI(val)
		return nil
	case '[':
		return s.walkArray(func() error {
			return scanMediaFieldValue(s, collector)
		})
	case '{':
		return s.walkObject(func(key string) error {
			switch key {
			case "url", "uri", "file_uri", "fileUri", "image_url", "video_url", "audio_url":
				return scanMediaFieldValue(s, collector)
			default:
				return s.skipValue()
			}
		})
	default:
		return s.skipValue()
	}
}

func scanContentValue(s *jsonStreamScanner, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch b {
	case '[':
		return s.walkArray(func() error {
			return scanContentItem(s, collector)
		})
	case '{':
		return scanContentItem(s, collector)
	default:
		return s.skipValue()
	}
}

func scanContentItem(s *jsonStreamScanner, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	if b != '{' {
		return s.skipValue()
	}
	return s.walkObject(func(key string) error {
		switch key {
		case "source", "file_data", "fileData":
			return scanMediaFieldValue(s, collector)
		default:
			if key == "url" || isAssetMediaField(key) {
				return scanMediaFieldValue(s, collector)
			}
			return s.skipValue()
		}
	})
}

func scanInputValue(s *jsonStreamScanner, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch b {
	case '[':
		return s.walkArray(func() error {
			return scanInputItem(s, collector)
		})
	case '{':
		return scanInputItem(s, collector)
	default:
		return s.skipValue()
	}
}

func scanInputItem(s *jsonStreamScanner, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	if b != '{' {
		return s.skipValue()
	}
	return s.walkObject(func(key string) error {
		switch key {
		case "content", "parts":
			return scanContentValue(s, collector)
		case "metadata", "extra_body":
			return scanMetadataValue(s, collector)
		default:
			if key == "url" || isAssetMediaField(key) {
				return scanMediaFieldValue(s, collector)
			}
			return s.skipValue()
		}
	})
}

func extractOutboundVolcAssetIDsFromJSONWithDepth(r io.Reader, initialDepth int) ([]string, error) {
	s := newJSONStreamScanner(r)
	s.depth = initialDepth
	b, err := s.peekByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	if b != '{' && b != '[' {
		return nil, nil
	}
	collector := assetIDCollector{maxCount: maxVolcAssetIDsPerRequest}
	err = walkOutboundValue(s, "", &collector)
	if err == nil && collector.overflow {
		err = errVolcAssetTooManyIDs
	}
	return collector.ids, err
}

func walkOutboundValue(s *jsonStreamScanner, parentKey string, collector *assetIDCollector) error {
	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch b {
	case '"':
		switch parentKey {
		case "content", "input", "instructions", "system", "query", "documents", "text", "prompt", "negative_prompt":
			_, _, err = s.readString(0, false)
			return err
		}
		if parentKey == "metadata" || parentKey == "extra_body" {
			val, truncated, err := s.readString(volcAssetMaxMetadataStringBytes, true)
			if err != nil {
				return err
			}
			if truncated {
				return errVolcAssetMetadataTooLarge
			}
			if hasVolcAssetPrefix(val) {
				if len(val) > volcAssetMaxStringCaptureBytes {
					return errVolcAssetURITooLong
				}
				collector.addURI(val)
				return nil
			}
			if strings.HasPrefix(val, "{") || strings.HasPrefix(val, "[") {
				nested, parseErr := extractOutboundVolcAssetIDsFromJSONWithDepth(strings.NewReader(val), s.depth)
				if parseErr != nil {
					if isVolcAssetHardLimitError(parseErr) {
						return parseErr
					}
					for _, id := range nested {
						collector.add(id)
						if collector.overflow {
							return errVolcAssetTooManyIDs
						}
					}
					return scanTextFallbackForVolcAssets(val, collector)
				}
				for _, id := range nested {
					collector.add(id)
					if collector.overflow {
						return errVolcAssetTooManyIDs
					}
				}
			}
			return nil
		}
		val, truncated, err := s.readString(volcAssetMaxStringCaptureBytes, true)
		if err != nil {
			return err
		}
		if truncated {
			if hasVolcAssetPrefix(val) {
				return errVolcAssetURITooLong
			}
			return nil
		}
		collector.addURI(val)
		return nil
	case '{':
		return s.walkObject(func(key string) error {
			return walkOutboundValue(s, key, collector)
		})
	case '[':
		elemParentKey := ""
		if parentKey == "input" || parentKey == "documents" {
			elemParentKey = parentKey
		}
		return s.walkArray(func() error {
			return walkOutboundValue(s, elemParentKey, collector)
		})
	default:
		return s.skipPrimitive()
	}
}
