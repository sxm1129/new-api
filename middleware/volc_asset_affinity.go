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

		storage, err := common.GetBodyStorage(c)
		if err != nil {
			abortWithOpenAiMessage(c, invalidRequestStatus(err), err.Error())
			return
		}
		if storage == nil || storage.Size() == 0 {
			c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
			c.Next()
			return
		}

		assetIDs, scanErr := extractVolcAssetIDsFromBodyStorage(c, storage)
		// Always reset storage cursor so downstream middleware/handlers see the full body.
		if _, seekErr := storage.Seek(0, io.SeekStart); seekErr == nil {
			c.Request.Body = io.NopCloser(storage)
		}
		if scanErr != nil {
			if errors.Is(scanErr, errVolcAssetJSONDepthExceeded) ||
				errors.Is(scanErr, errVolcAssetMetadataTooLarge) ||
				errors.Is(scanErr, errVolcAssetURITooLong) ||
				errors.Is(scanErr, errVolcAssetTooManyIDs) ||
				len(assetIDs) > 0 {
				abortWithOpenAiMessage(c, http.StatusBadRequest, scanErr.Error(), "invalid_volc_asset_request")
				return
			}
			// Let downstream request validators produce their standard malformed-body
			// response, while keeping an empty verified whitelist so outbound guard fails closed.
			c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
			c.Next()
			return
		}

		if len(assetIDs) == 0 {
			c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
			c.Next()
			return
		}
		if len(assetIDs) > maxVolcAssetIDsPerRequest {
			abortWithOpenAiMessage(c, http.StatusBadRequest, errVolcAssetTooManyIDs.Error(), "invalid_volc_asset_request")
			return
		}

		userId := c.GetInt("id")
		if userId <= 0 {
			abortWithOpenAiMessage(c, http.StatusForbidden, "referenced asset requires an authenticated user", "asset_access_denied")
			return
		}

		bindings, dbErr := model.GetVolcAssetBindingsByResourceIds(model.VolcAssetResourceTypeAsset, assetIDs)
		if dbErr != nil {
			abortWithOpenAiMessage(c, http.StatusInternalServerError, "failed to verify referenced assets", "volc_asset_lookup_failed")
			return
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
				abortWithOpenAiMessage(c, http.StatusForbidden, "referenced asset is not found or not owned by current user", "asset_access_denied")
				return
			}
			if lockedChannelID == 0 {
				lockedChannelID = binding.ChannelId
			} else if binding.ChannelId != lockedChannelID {
				abortWithOpenAiMessage(c, http.StatusBadRequest, "assets from different channels cannot be mixed in one request", "asset_cross_channel_conflict")
				return
			}
			whitelist[assetID] = struct{}{}
		}

		ch, chErr := model.CacheGetChannel(lockedChannelID)
		if chErr != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
			abortWithOpenAiMessage(c, http.StatusBadRequest, "referenced asset channel is unavailable", "asset_channel_unavailable")
			return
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
		c.Next()
	}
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
		if boundary == "" {
			return nil
		}
		if err := scanOutboundMultipart(stream, boundary, &collector); err != nil {
			return fmt.Errorf("failed to scan outbound multipart body for asset references: %w", err)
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

func detectOutboundMultipartStream(c *gin.Context, br *bufio.Reader) (string, io.Reader) {
	if peek2, err := br.Peek(2); err == nil && len(peek2) == 2 && peek2[0] == '-' && peek2[1] == '-' {
		line, readErr := br.ReadSlice('\n')
		if readErr == nil && len(line) <= 256 {
			lineCopy := append([]byte(nil), line...)
			trimmed := strings.TrimRight(string(lineCopy), "\r\n")
			if boundary, ok := strings.CutPrefix(trimmed, "--"); ok {
				boundary = strings.TrimSpace(boundary)
				boundary = strings.TrimSuffix(boundary, "--")
				if isValidMultipartBoundaryToken(boundary) {
					return boundary, io.MultiReader(bytes.NewReader(lineCopy), br)
				}
			}
			return fallbackMultipartBoundary(c), io.MultiReader(bytes.NewReader(lineCopy), br)
		}
		if len(line) > 0 {
			lineCopy := append([]byte(nil), line...)
			return fallbackMultipartBoundary(c), io.MultiReader(bytes.NewReader(lineCopy), br)
		}
	}
	return fallbackMultipartBoundary(c), br
}

func scanOutboundMultipart(r io.Reader, boundary string, collector *assetIDCollector) error {
	mr := multipart.NewReader(r, boundary)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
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
		_ = part.Close()
		if readErr != nil {
			return readErr
		}
		if len(data) > volcAssetMaxMultipartFieldBytes {
			prefix := string(data[:min(len(data), volcAssetMaxStringCaptureBytes)])
			if hasVolcAssetPrefix(prefix) {
				return errVolcAssetURITooLong
			}
			trimmedPrefix := strings.TrimSpace(prefix)
			if strings.HasPrefix(trimmedPrefix, "{") || strings.HasPrefix(trimmedPrefix, "[") {
				return errVolcAssetMetadataTooLarge
			}
			continue
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			nested, parseErr := extractOutboundVolcAssetIDsFromJSONWithDepth(strings.NewReader(trimmed), 0)
			if parseErr != nil {
				return parseErr
			}
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return errVolcAssetTooManyIDs
				}
			}
			continue
		}
		if len(trimmed) > volcAssetMaxStringCaptureBytes && hasVolcAssetPrefix(trimmed) {
			return errVolcAssetURITooLong
		}
		collector.addURI(trimmed)
		if collector.overflow {
			return errVolcAssetTooManyIDs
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
		if fieldName == "metadata" {
			nested, parseErr := extractVolcAssetIDsFromJSON(part)
			_ = part.Close()
			if parseErr != nil {
				return collector.ids, parseErr
			}
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return collector.ids, errVolcAssetTooManyIDs
				}
			}
			continue
		}
		if fieldName == "content" {
			s := newJSONStreamScanner(part)
			scanErr := scanContentValue(s, &collector)
			_ = part.Close()
			if scanErr != nil {
				return collector.ids, scanErr
			}
			if collector.overflow {
				return collector.ids, errVolcAssetTooManyIDs
			}
			continue
		}
		if fieldName == "input" {
			s := newJSONStreamScanner(part)
			scanErr := scanInputValue(s, &collector)
			_ = part.Close()
			if scanErr != nil {
				return collector.ids, scanErr
			}
			if collector.overflow {
				return collector.ids, errVolcAssetTooManyIDs
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(part, volcAssetMaxMultipartFieldBytes+1))
		_ = part.Close()
		if readErr != nil {
			return collector.ids, readErr
		}
		if len(data) > volcAssetMaxMultipartFieldBytes {
			prefix := string(data[:min(len(data), volcAssetMaxStringCaptureBytes)])
			if hasVolcAssetPrefix(prefix) {
				return collector.ids, errVolcAssetURITooLong
			}
			trimmedPrefix := strings.TrimSpace(prefix)
			if strings.HasPrefix(trimmedPrefix, "{") || strings.HasPrefix(trimmedPrefix, "[") {
				return collector.ids, errVolcAssetMetadataTooLarge
			}
			continue
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			nested, parseErr := extractVolcAssetIDsFromJSON(strings.NewReader(trimmed))
			if parseErr != nil {
				return collector.ids, parseErr
			}
			for _, id := range nested {
				collector.add(id)
				if collector.overflow {
					return collector.ids, errVolcAssetTooManyIDs
				}
			}
		} else if strings.HasPrefix(trimmed, "[") {
			s := newJSONStreamScanner(strings.NewReader(trimmed))
			if scanErr := scanMediaFieldValue(s, &collector); scanErr != nil {
				return collector.ids, scanErr
			}
			if collector.overflow {
				return collector.ids, errVolcAssetTooManyIDs
			}
		} else {
			if len(trimmed) > volcAssetMaxStringCaptureBytes && hasVolcAssetPrefix(trimmed) {
				return collector.ids, errVolcAssetURITooLong
			}
			collector.addURI(trimmed)
			if collector.overflow {
				return collector.ids, errVolcAssetTooManyIDs
			}
		}
	}
	return collector.ids, nil
}

func isMultipartAssetTextField(name string) bool {
	switch name {
	case "image", "image[]", "images", "images[]", "mask",
		"video", "video[]", "audio", "audio[]",
		"input_reference", "reference_images", "reference_images[]",
		"reference_videos", "reference_audios",
		"first_frame_image", "last_frame_image",
		"image_url", "video_url", "audio_url",
		"metadata", "extra_body", "content", "input":
		return true
	default:
		return false
	}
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
				if utf16.IsSurrogate(r1) {
					if peek, pErr := s.r.Peek(2); pErr == nil && len(peek) == 2 && peek[0] == '\\' && peek[1] == 'u' {
						_, _ = s.r.Discard(2)
						r2, err2 := s.readHex4()
						if err2 != nil {
							return "", truncated, err2
						}
						decoded = utf16.DecodeRune(r1, r2)
					}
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
		case "content":
			return scanContentValue(s, collector)
		case "image", "images", "mask", "video", "audio",
			"input_reference", "reference_images", "reference_videos", "reference_audios",
			"first_frame_image", "last_frame_image",
			"image_url", "video_url", "audio_url":
			return scanMediaFieldValue(s, collector)
		case "input":
			return scanInputValue(s, collector)
		case "metadata", "extra_body":
			return scanMetadataValue(s, collector)
		default:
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
		if strings.HasPrefix(raw, "{") {
			nested, parseErr := extractVolcAssetIDsFromJSONWithDepth(strings.NewReader(raw), s.depth)
			if parseErr != nil {
				return parseErr
			}
			for _, id := range nested {
				collector.add(id)
			}
		}
		return nil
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
			case "url", "uri", "image_url", "video_url", "audio_url":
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
		case "image_url", "video_url", "audio_url", "image", "video", "audio", "url":
			return scanMediaFieldValue(s, collector)
		default:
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
		case "content":
			return scanContentValue(s, collector)
		case "image_url", "video_url", "audio_url", "image", "images", "url":
			return scanMediaFieldValue(s, collector)
		default:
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
		if parentKey == "text" || parentKey == "prompt" || parentKey == "negative_prompt" {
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
					return parseErr
				}
				for _, id := range nested {
					collector.add(id)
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
		return s.walkArray(func() error {
			return walkOutboundValue(s, "", collector)
		})
	default:
		return s.skipPrimitive()
	}
}
