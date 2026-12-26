package middleware

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	// MaaSPrincipalContextKey stores the authenticated *maas.MaaSPrincipal on the Gin context.
	MaaSPrincipalContextKey = "maas_principal"
	// MaaSAdmittedOperationKey stores the admitted *maas.AdmittedLanguageOperation on the Gin context.
	MaaSAdmittedOperationKey = "maas_admitted_operation"
	// MaaSOperationFinalizedKey marks whether a downstream handler has settled or released the admitted operation.
	MaaSOperationFinalizedKey = "maas_operation_finalized"
	// MaaSOperationStartedAtKey records when an admitted MaaS operation began downstream execution.
	MaaSOperationStartedAtKey = "maas_operation_started_at"
	// MaaSUpstreamModelContextKey stores the authoritative binding upstream model on the Gin context.
	MaaSUpstreamModelContextKey = "maas_upstream_model"
	// MaaSRequestHeadersContextKey stores sanitized request headers for settlement rule evaluation.
	MaaSRequestHeadersContextKey = "maas_request_headers"
	// MaaSRequestBodyContextKey stores the inspected request body for settlement rule evaluation.
	MaaSRequestBodyContextKey = "maas_request_body"
	// MaaSEstimatedPromptTokensKey stores the estimated prompt tokens (int64) on the Gin context.
	MaaSEstimatedPromptTokensKey = "maas_estimated_prompt_tokens"
	// MaaSReservedImageCountContextKey stores the reserved image count (int) on the Gin context.
	MaaSReservedImageCountContextKey = "maas_reserved_image_count"
	// MaaSReservedAudioCharsContextKey stores the reserved audio input character count (int64) on the Gin context.
	MaaSReservedAudioCharsContextKey = "maas_reserved_audio_chars"
	// MaaSReservedAudioDurationContextKey stores the fallback audio duration in seconds (int64) on the Gin context.
	MaaSReservedAudioDurationContextKey = "maas_reserved_audio_duration_seconds"
	// MaaSBoundedMaxTokensContextKey stores the per-choice output token cap (int64) when client omitted max_tokens.
	MaaSBoundedMaxTokensContextKey = service.MaaSBoundedMaxTokensContextKey
	// MaaSPerChoiceMaxTokensContextKey stores the per-choice output token ceiling (int64) reserved at admission.
	MaaSPerChoiceMaxTokensContextKey = service.MaaSPerChoiceMaxTokensContextKey

	maxMaaSAdmissionInspectBytes       = 64 * 1024
	maxMaaSAudioHeaderInspect          = 4096
	maxMaaSJSONScanDepth               = 512
	maxMaaSJSONKeyBytes                = 4096
	maxMaaSJSONCaptureFieldBytes       = 16 * 1024
	maxMaaSLanguageN             int64 = 16
	maxMaaSLanguageTokensLimit   int64 = math.MaxInt32 / 2
	defaultMaaSLanguageMaxOut    int64 = 4096

	maasASRConservativeBytesPerSec int64 = 2000  // 16 kbps floor for unprobed/compressed/forged audio
	maasASROpusMaxBytesPerSec      int64 = 8000  // ~64 kbps upper bound for Opus speech header plausibility
	maasASRM4AMaxBytesPerSec       int64 = 16000 // ~128 kbps upper bound for M4A/AAC header plausibility
	maasASRLossyMaxBytesPerSec     int64 = 40000 // ~320 kbps upper bound for frame-walked MP3 sanity floor
	maasASRLosslessMaxBytesPerSec  int64 = 96000 // ~768 kbps upper bound for speech FLAC sanity floor
)

var maasBillingDuplicateCheckKeys = map[string]struct{}{
	"model":                 {},
	"max_tokens":            {},
	"max_tokens_to_sample":  {},
	"max_completion_tokens": {},
	"max_output_tokens":     {},
	"input":                 {},
	"n":                     {},
	"parameters":            {},
	"quality":               {},
	"size":                  {},
	"response_format":       {},
	"stream":                {},
	"service_tier":          {},
	"metadata":              {},
	"voice":                 {},
	"speed":                 {},
	"background":            {},
	"output_format":         {},
	"moderation":            {},
	"input_fidelity":        {},
	"reasoning":             {},
	"reasoning_effort":      {},
	"thinking":              {},
	"seconds":               {},
	"duration_seconds":      {},
	"input_asset_ids":       {},
}

var maasLanguageCompactBodyKeys = map[string]struct{}{
	"model":                 {},
	"size":                  {},
	"quality":               {},
	"n":                     {},
	"response_format":       {},
	"background":            {},
	"output_format":         {},
	"moderation":            {},
	"input_fidelity":        {},
	"service_tier":          {},
	"reasoning":             {},
	"reasoning_effort":      {},
	"thinking":              {},
	"max_tokens":            {},
	"max_tokens_to_sample":  {},
	"max_completion_tokens": {},
	"max_output_tokens":     {},
	"stream":                {},
	"parameters":            {},
}

var maasAudioTTSCompactBodyKeys = map[string]struct{}{
	"model":           {},
	"voice":           {},
	"response_format": {},
	"speed":           {},
	"service_tier":    {},
}

var maasVideoCompactBodyKeys = map[string]struct{}{
	"model":            {},
	"seconds":          {},
	"duration_seconds": {},
	"input_asset_ids":  {},
	"size":             {},
	"quality":          {},
	"response_format":  {},
	"service_tier":     {},
	"parameters":       {},
}

var maasImageMultipartScalarKeys = []string{
	"model",
	"n",
	"parameters",
	"quality",
	"size",
	"response_format",
	"stream",
	"background",
	"output_format",
	"moderation",
	"input_fidelity",
}

var maasAudioTranscribeMultipartScalarKeys = []string{
	"model",
	"response_format",
}

var maasNestedDuplicateInspectKeys = map[string]struct{}{
	"parameters": {},
	"reasoning":  {},
	"thinking":   {},
}

var maasVideoMultipartScalarKeys = []string{
	"model",
	"duration_seconds",
	"seconds",
}

type maasJSONScanResult struct {
	Empty         bool
	Fields        map[string]json.RawMessage
	HasInput      bool
	InputRunes    int64
	InputOverflow bool
}

func scanMaaSJSONObject(r io.Reader, duplicateKeys map[string]struct{}, captureKeys map[string]struct{}, countInputRunes bool) (*maasJSONScanResult, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	res := &maasJSONScanResult{
		Fields: make(map[string]json.RawMessage, len(captureKeys)),
	}

	b, ok, err := jsonSkipWhitespace(br)
	if err != nil {
		return nil, err
	}
	if !ok {
		res.Empty = true
		return res, nil
	}
	if b != '{' {
		return nil, errors.New("JSON request body must be an object")
	}

	seen := make(map[string]struct{}, len(duplicateKeys))
	first := true
	for {
		b, ok, err = jsonSkipWhitespace(br)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if b == '}' {
			if !first {
				return nil, errors.New("trailing comma in JSON object")
			}
			break
		}
		if b != '"' {
			return nil, errors.New("expected JSON object key")
		}
		first = false

		key, oversizedKey, err := jsonReadKey(br)
		if err != nil {
			return nil, err
		}

		b, ok, err = jsonSkipWhitespace(br)
		if err != nil {
			return nil, err
		}
		if !ok || b != ':' {
			return nil, errors.New("expected ':' after JSON object key")
		}

		lowerKey := ""
		if !oversizedKey {
			lowerKey = foldMaaSJSONKey(key)
			if _, checkDup := duplicateKeys[lowerKey]; checkDup {
				if _, alreadySeen := seen[lowerKey]; alreadySeen {
					return nil, fmt.Errorf("duplicate JSON key %q", key)
				}
				seen[lowerKey] = struct{}{}
			}
		}

		_, capture := captureKeys[lowerKey]
		if countInputRunes && lowerKey == "input" {
			runes, overflow, err := jsonCountStringValueRunes(br, maas.MaxTTSInputCharacters)
			if err != nil {
				return nil, err
			}
			res.HasInput = true
			res.InputRunes = runes
			res.InputOverflow = overflow
		} else if !oversizedKey && capture {
			raw, err := jsonCaptureValue(br, maxMaaSJSONCaptureFieldBytes, 0)
			if err != nil {
				return nil, err
			}
			res.Fields[lowerKey] = raw
		} else {
			if err := jsonSkipValue(br, 0); err != nil {
				return nil, err
			}
		}

		b, ok, err = jsonSkipWhitespace(br)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if b == '}' {
			break
		}
		if b != ',' {
			return nil, errors.New("expected ',' or '}' in JSON object")
		}
		// Require another member after comma (reject trailing comma).
		if peek, peekErr := jsonPeekNonWhitespace(br); peekErr != nil {
			return nil, peekErr
		} else if peek == '}' {
			return nil, errors.New("trailing comma in JSON object")
		}
		first = true
	}

	if _, extra, err := jsonSkipWhitespace(br); err != nil {
		return nil, err
	} else if extra {
		return nil, errors.New("unexpected trailing data after JSON object")
	}

	if rawParams, hasParams := res.Fields["parameters"]; hasParams {
		trimmed := bytes.TrimSpace(rawParams)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			if _, dupErr := scanMaaSJSONObject(bytes.NewReader(trimmed), map[string]struct{}{"n": {}}, nil, false); dupErr != nil {
				return nil, dupErr
			}
		}
	}
	if rawReasoning, hasReasoning := res.Fields["reasoning"]; hasReasoning {
		trimmed := bytes.TrimSpace(rawReasoning)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			if _, dupErr := scanMaaSJSONObject(bytes.NewReader(trimmed), map[string]struct{}{"max_tokens": {}, "effort": {}, "enabled": {}}, nil, false); dupErr != nil {
				return nil, dupErr
			}
		}
	}
	if rawThinking, hasThinking := res.Fields["thinking"]; hasThinking {
		trimmed := bytes.TrimSpace(rawThinking)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			if _, dupErr := scanMaaSJSONObject(bytes.NewReader(trimmed), map[string]struct{}{"budget_tokens": {}, "type": {}}, nil, false); dupErr != nil {
				return nil, dupErr
			}
		}
	}

	return res, nil
}

func jsonSkipWhitespace(br *bufio.Reader) (byte, bool, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, false, nil
			}
			return 0, false, err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return b, true, nil
		}
	}
}

func jsonPeekNonWhitespace(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			if unreadErr := br.UnreadByte(); unreadErr != nil {
				return 0, unreadErr
			}
			return b, nil
		}
	}
}

func jsonReadKey(br *bufio.Reader) (string, bool, error) {
	var raw []byte
	raw = append(raw, '"')
	hasEscape := false
	oversized := false
	for {
		b, err := br.ReadByte()
		if err != nil {
			return "", false, io.ErrUnexpectedEOF
		}
		if b < 0x20 {
			return "", false, errors.New("invalid control character in JSON string")
		}
		if !oversized {
			if len(raw) < maxMaaSJSONKeyBytes {
				raw = append(raw, b)
			} else {
				oversized = true
			}
		}
		if b == '"' {
			break
		}
		if b == '\\' {
			hasEscape = true
			esc, err := br.ReadByte()
			if err != nil {
				return "", false, io.ErrUnexpectedEOF
			}
			if !oversized && len(raw) < maxMaaSJSONKeyBytes {
				raw = append(raw, esc)
			} else if len(raw) >= maxMaaSJSONKeyBytes {
				oversized = true
			}
			if esc == 'u' {
				for range 4 {
					hx, err := br.ReadByte()
					if err != nil {
						return "", false, io.ErrUnexpectedEOF
					}
					if !isJSONHexDigit(hx) {
						return "", false, errors.New("invalid unicode escape in JSON string")
					}
					if !oversized && len(raw) < maxMaaSJSONKeyBytes {
						raw = append(raw, hx)
					} else if len(raw) >= maxMaaSJSONKeyBytes {
						oversized = true
					}
				}
			} else if !isJSONSimpleEscape(esc) {
				return "", false, errors.New("invalid escape sequence in JSON string")
			}
		}
	}
	if oversized {
		return "", true, nil
	}
	if !hasEscape {
		return string(raw[1 : len(raw)-1]), false, nil
	}
	var decoded string
	if err := common.Unmarshal(raw, &decoded); err != nil {
		return "", false, err
	}
	return decoded, false, nil
}

func jsonCountStringValueRunes(br *bufio.Reader, limit int64) (int64, bool, error) {
	b, ok, err := jsonSkipWhitespace(br)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		return 0, false, io.ErrUnexpectedEOF
	}
	if b != '"' {
		return 0, false, errors.New("input must be a JSON string")
	}
	var count int64
	overflow := false
	for {
		r, _, err := br.ReadRune()
		if err != nil {
			return 0, false, io.ErrUnexpectedEOF
		}
		if r == '"' {
			return count, overflow, nil
		}
		if r >= 0 && r < 0x20 {
			return 0, false, errors.New("invalid control character in JSON string")
		}
		if r == '\\' {
			esc, err := br.ReadByte()
			if err != nil {
				return 0, false, io.ErrUnexpectedEOF
			}
			if esc == 'u' {
				r1, err := jsonReadHex4(br)
				if err != nil {
					return 0, false, err
				}
				if r1 >= 0xD800 && r1 <= 0xDBFF {
					if peek, err := br.Peek(2); err == nil && len(peek) == 2 && peek[0] == '\\' && peek[1] == 'u' {
						_, _ = br.Discard(2)
						r2, err := jsonReadHex4(br)
						if err != nil {
							return 0, false, err
						}
						if !utf16.IsSurrogate(r2) || r2 < 0xDC00 || r2 > 0xDFFF {
							// Invalid low surrogate pair still represents two code units.
							count++
						}
					}
				}
			} else if !isJSONSimpleEscape(esc) {
				return 0, false, errors.New("invalid escape sequence in JSON string")
			}
		}
		if count <= limit {
			count++
		} else {
			overflow = true
		}
	}
}

func jsonReadHex4(br *bufio.Reader) (rune, error) {
	var val rune
	for range 4 {
		b, err := br.ReadByte()
		if err != nil {
			return 0, io.ErrUnexpectedEOF
		}
		var d rune
		switch {
		case b >= '0' && b <= '9':
			d = rune(b - '0')
		case b >= 'a' && b <= 'f':
			d = rune(b-'a') + 10
		case b >= 'A' && b <= 'F':
			d = rune(b-'A') + 10
		default:
			return 0, errors.New("invalid unicode escape in JSON string")
		}
		val = (val << 4) | d
	}
	return val, nil
}

func isJSONHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isJSONSimpleEscape(b byte) bool {
	switch b {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return true
	default:
		return false
	}
}

func jsonCaptureValue(br *bufio.Reader, maxBytes int, depth int) (json.RawMessage, error) {
	var buf bytes.Buffer
	if err := jsonScanValue(br, &buf, maxBytes, depth); err != nil {
		return nil, err
	}
	return json.RawMessage(buf.Bytes()), nil
}

func jsonSkipValue(br *bufio.Reader, depth int) error {
	return jsonScanValue(br, nil, 0, depth)
}

func jsonScanValue(br *bufio.Reader, out *bytes.Buffer, maxBytes int, depth int) error {
	if depth > maxMaaSJSONScanDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	b, ok, err := jsonSkipWhitespace(br)
	if err != nil {
		return err
	}
	if !ok {
		return io.ErrUnexpectedEOF
	}
	writeByte := func(c byte) error {
		if out == nil {
			return nil
		}
		if out.Len() >= maxBytes {
			return errors.New("JSON field exceeds maximum allowed length")
		}
		out.WriteByte(c)
		return nil
	}

	switch b {
	case '"':
		if err := writeByte(b); err != nil {
			return err
		}
		return jsonScanStringBody(br, out, maxBytes)
	case '{':
		if err := writeByte(b); err != nil {
			return err
		}
		first := true
		for {
			nb, ok, err := jsonSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if nb == '}' {
				if !first {
					return errors.New("trailing comma in JSON object")
				}
				return writeByte(nb)
			}
			if nb != '"' {
				return errors.New("expected JSON object key")
			}
			first = false
			if err := writeByte(nb); err != nil {
				return err
			}
			if err := jsonScanStringBody(br, out, maxBytes); err != nil {
				return err
			}
			colon, ok, err := jsonSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok || colon != ':' {
				return errors.New("expected ':' in JSON object")
			}
			if err := writeByte(colon); err != nil {
				return err
			}
			if err := jsonScanValue(br, out, maxBytes, depth+1); err != nil {
				return err
			}
			sep, ok, err := jsonSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if sep == '}' {
				return writeByte(sep)
			}
			if sep != ',' {
				return errors.New("expected ',' or '}' in JSON object")
			}
			if err := writeByte(sep); err != nil {
				return err
			}
			if peek, peekErr := jsonPeekNonWhitespace(br); peekErr != nil {
				return peekErr
			} else if peek == '}' {
				return errors.New("trailing comma in JSON object")
			}
			first = true
		}
	case '[':
		if err := writeByte(b); err != nil {
			return err
		}
		first := true
		for {
			nb, ok, err := jsonSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if nb == ']' {
				if !first {
					return errors.New("trailing comma in JSON array")
				}
				return writeByte(nb)
			}
			if err := br.UnreadByte(); err != nil {
				return err
			}
			first = false
			if err := jsonScanValue(br, out, maxBytes, depth+1); err != nil {
				return err
			}
			sep, ok, err := jsonSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if sep == ']' {
				return writeByte(sep)
			}
			if sep != ',' {
				return errors.New("expected ',' or ']' in JSON array")
			}
			if err := writeByte(sep); err != nil {
				return err
			}
			if peek, peekErr := jsonPeekNonWhitespace(br); peekErr != nil {
				return peekErr
			} else if peek == ']' {
				return errors.New("trailing comma in JSON array")
			}
			first = true
		}
	default:
		return jsonScanLiteralOrNumber(br, b, writeByte)
	}
}

func foldMaaSJSONKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		if r < utf8.RuneSelf {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			b.WriteByte(byte(r))
			continue
		}
		best := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f >= 'a' && f <= 'z' {
				best = f
				break
			}
			if f >= 'A' && f <= 'Z' {
				best = f + ('a' - 'A')
				break
			}
			if f < best {
				best = f
			}
		}
		b.WriteRune(best)
	}
	return b.String()
}

func isJSONDelimiterByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == ',' || b == '}' || b == ']'
}

func jsonScanLiteralOrNumber(br *bufio.Reader, first byte, writeByte func(byte) error) error {
	var expected string
	switch first {
	case 't':
		expected = "true"
	case 'f':
		expected = "false"
	case 'n':
		expected = "null"
	}
	if expected != "" {
		if err := writeByte(first); err != nil {
			return err
		}
		for i := 1; i < len(expected); i++ {
			nb, err := br.ReadByte()
			if err != nil {
				return errors.New("invalid JSON literal")
			}
			if nb != expected[i] {
				return errors.New("invalid JSON literal")
			}
			if err := writeByte(nb); err != nil {
				return err
			}
		}
		nb, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if !isJSONDelimiterByte(nb) {
			return errors.New("invalid JSON literal")
		}
		return br.UnreadByte()
	}

	// RFC 8259 JSON number grammar: -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
	cur := first
	if cur == '-' {
		if err := writeByte(cur); err != nil {
			return err
		}
		nb, err := br.ReadByte()
		if err != nil {
			return errors.New("invalid JSON literal")
		}
		cur = nb
	}
	if cur == '0' {
		if err := writeByte(cur); err != nil {
			return err
		}
	} else if cur >= '1' && cur <= '9' {
		if err := writeByte(cur); err != nil {
			return err
		}
		for {
			nb, err := br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if nb >= '0' && nb <= '9' {
				if err := writeByte(nb); err != nil {
					return err
				}
				continue
			}
			if unreadErr := br.UnreadByte(); unreadErr != nil {
				return unreadErr
			}
			break
		}
	} else {
		return errors.New("invalid JSON literal")
	}

	// Optional fractional part
	nb, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if nb == '.' {
		if err := writeByte(nb); err != nil {
			return err
		}
		d, err := br.ReadByte()
		if err != nil || d < '0' || d > '9' {
			return errors.New("invalid JSON literal")
		}
		if err := writeByte(d); err != nil {
			return err
		}
		for {
			d, err = br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if d >= '0' && d <= '9' {
				if err := writeByte(d); err != nil {
					return err
				}
				continue
			}
			nb = d
			break
		}
	}

	// Optional exponent part
	if nb == 'e' || nb == 'E' {
		if err := writeByte(nb); err != nil {
			return err
		}
		e, err := br.ReadByte()
		if err != nil {
			return errors.New("invalid JSON literal")
		}
		if e == '+' || e == '-' {
			if err := writeByte(e); err != nil {
				return err
			}
			e, err = br.ReadByte()
			if err != nil {
				return errors.New("invalid JSON literal")
			}
		}
		if e < '0' || e > '9' {
			return errors.New("invalid JSON literal")
		}
		if err := writeByte(e); err != nil {
			return err
		}
		for {
			d, err := br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if d >= '0' && d <= '9' {
				if err := writeByte(d); err != nil {
					return err
				}
				continue
			}
			nb = d
			break
		}
	}

	if !isJSONDelimiterByte(nb) {
		return errors.New("invalid JSON literal")
	}
	return br.UnreadByte()
}

func jsonScanStringBody(br *bufio.Reader, out *bytes.Buffer, maxBytes int) error {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return io.ErrUnexpectedEOF
		}
		if b < 0x20 {
			return errors.New("invalid control character in JSON string")
		}
		if out != nil {
			if out.Len() >= maxBytes {
				return errors.New("JSON field exceeds maximum allowed length")
			}
			out.WriteByte(b)
		}
		if b == '"' {
			return nil
		}
		if b == '\\' {
			esc, err := br.ReadByte()
			if err != nil {
				return io.ErrUnexpectedEOF
			}
			if out != nil {
				if out.Len() >= maxBytes {
					return errors.New("JSON field exceeds maximum allowed length")
				}
				out.WriteByte(esc)
			}
			if esc == 'u' {
				for range 4 {
					hx, err := br.ReadByte()
					if err != nil {
						return io.ErrUnexpectedEOF
					}
					if !isJSONHexDigit(hx) {
						return errors.New("invalid unicode escape in JSON string")
					}
					if out != nil {
						if out.Len() >= maxBytes {
							return errors.New("JSON field exceeds maximum allowed length")
						}
						out.WriteByte(hx)
					}
				}
			} else if !isJSONSimpleEscape(esc) {
				return errors.New("invalid escape sequence in JSON string")
			}
		}
	}
}

func parseOptionalInt64Raw(raw json.RawMessage) (*int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var v int64
	if err := common.Unmarshal(trimmed, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func parseOptionalIntRaw(raw json.RawMessage) (*int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var v int
	if err := common.Unmarshal(trimmed, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func parseOptionalStringRaw(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var s string
	if err := common.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}

func marshalCompactMaaSJSON(fields map[string]json.RawMessage) []byte {
	if len(fields) == 0 {
		return nil
	}
	compact, err := common.Marshal(fields)
	if err != nil || len(compact) > maxMaaSAdmissionInspectBytes {
		return nil
	}
	return compact
}

func resolveMaaSLanguageMaxTokens(path, operationType string, payload maasLanguageAdmissionPayload) (*int64, error) {
	if payload.MaxTokens != nil && *payload.MaxTokens <= 0 {
		return nil, errors.New("max_tokens must be greater than 0")
	}
	if payload.MaxTokensToSample != nil && *payload.MaxTokensToSample <= 0 {
		return nil, errors.New("max_tokens_to_sample must be greater than 0")
	}
	if payload.MaxCompletionTokens != nil && *payload.MaxCompletionTokens <= 0 {
		return nil, errors.New("max_completion_tokens must be greater than 0")
	}
	if payload.MaxOutputTokens != nil && *payload.MaxOutputTokens <= 0 {
		return nil, errors.New("max_output_tokens must be greater than 0")
	}

	normPath := strings.TrimRight(strings.TrimSpace(path), "/")
	switch {
	case normPath == "/v1/messages":
		if payload.MaxCompletionTokens != nil {
			return nil, errors.New("max_completion_tokens is not supported on /v1/messages")
		}
		if payload.MaxOutputTokens != nil {
			return nil, errors.New("max_output_tokens is not supported on /v1/messages")
		}
		if payload.MaxTokens != nil && payload.MaxTokensToSample != nil {
			v := max(*payload.MaxTokens, *payload.MaxTokensToSample)
			return &v, nil
		}
		if payload.MaxTokens != nil {
			return payload.MaxTokens, nil
		}
		return payload.MaxTokensToSample, nil
	case normPath == "/v1/responses" || operationType == maas.OperationResponses:
		if payload.MaxTokens != nil {
			return nil, errors.New("max_tokens is not supported on /v1/responses")
		}
		if payload.MaxTokensToSample != nil {
			return nil, errors.New("max_tokens_to_sample is not supported on /v1/responses")
		}
		if payload.MaxCompletionTokens != nil {
			return nil, errors.New("max_completion_tokens is not supported on /v1/responses")
		}
		return payload.MaxOutputTokens, nil
	default:
		if payload.MaxOutputTokens != nil {
			return nil, errors.New("max_output_tokens is not supported on /v1/chat/completions")
		}
		if payload.MaxTokensToSample != nil {
			return nil, errors.New("max_tokens_to_sample is not supported on /v1/chat/completions")
		}
		if payload.MaxCompletionTokens != nil && payload.MaxTokens != nil {
			v := max(*payload.MaxCompletionTokens, *payload.MaxTokens)
			return &v, nil
		}
		if payload.MaxCompletionTokens != nil {
			return payload.MaxCompletionTokens, nil
		}
		return payload.MaxTokens, nil
	}
}

func resolveMaaSLanguageBudgetTokens(reasoningRaw, thinkingRaw json.RawMessage) (*int64, error) {
	var maxBudget *int64
	if trimmed := bytes.TrimSpace(reasoningRaw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] != '{' {
			return nil, errors.New("reasoning must be a JSON object")
		}
		var rObj struct {
			MaxTokens *int64 `json:"max_tokens"`
		}
		if err := common.Unmarshal(trimmed, &rObj); err != nil {
			return nil, errors.New("invalid reasoning.max_tokens field")
		}
		if rObj.MaxTokens != nil {
			if *rObj.MaxTokens <= 0 || *rObj.MaxTokens >= maxMaaSLanguageTokensLimit {
				return nil, fmt.Errorf("reasoning.max_tokens must be between 1 and %d", maxMaaSLanguageTokensLimit-1)
			}
			v := *rObj.MaxTokens
			maxBudget = &v
		}
	}
	if trimmed := bytes.TrimSpace(thinkingRaw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] != '{' {
			return nil, errors.New("thinking must be a JSON object")
		}
		var tObj struct {
			BudgetTokens *int64 `json:"budget_tokens"`
		}
		if err := common.Unmarshal(trimmed, &tObj); err != nil {
			return nil, errors.New("invalid thinking.budget_tokens field")
		}
		if tObj.BudgetTokens != nil {
			if *tObj.BudgetTokens <= 0 || *tObj.BudgetTokens >= maxMaaSLanguageTokensLimit {
				return nil, fmt.Errorf("thinking.budget_tokens must be between 1 and %d", maxMaaSLanguageTokensLimit-1)
			}
			if maxBudget == nil || *tObj.BudgetTokens > *maxBudget {
				v := *tObj.BudgetTokens
				maxBudget = &v
			}
		}
	}
	return maxBudget, nil
}

func checkDuplicateMultipartFields(values map[string][]string, scalarKeys []string) error {
	for _, key := range scalarKeys {
		if len(values[key]) > 1 {
			return fmt.Errorf("duplicate multipart form field %q", key)
		}
	}
	return nil
}

// MarkMaaSOperationFinalized marks the current request's admitted MaaS operation as
// settled or released so the post-handler cleanup guard will not release it again.
func MarkMaaSOperationFinalized(c *gin.Context) {
	if c != nil {
		c.Set(MaaSOperationFinalizedKey, true)
	}
}

func cleanupUnfinalizedMaaSOperation(c *gin.Context, admissionSvc *maas.AdmissionService, admitted *maas.AdmittedLanguageOperation, panicked any) {
	if c == nil || admitted == nil || c.GetBool(MaaSOperationFinalizedKey) {
		return
	}
	status := 0
	if c.Writer != nil {
		status = c.Writer.Status()
	}
	clientDisconnected := c.Request != nil && c.Request.Context().Err() != nil

	errCode := "unfinalized_operation"
	errMsg := "downstream handler returned without finalizing operation"
	switch {
	case panicked != nil:
		errCode = "handler_panic"
		errMsg = "downstream handler panicked before operation settlement"
		if status < http.StatusInternalServerError {
			status = http.StatusInternalServerError
		}
	case c.IsAborted() || status >= http.StatusBadRequest:
		errCode = "handler_aborted"
		errMsg = "downstream handler aborted or failed before operation settlement"
	case clientDisconnected:
		errCode = "client_disconnected"
		errMsg = "client disconnected before operation settlement"
		if status == 0 {
			status = 499
		}
	default:
		logger.LogWarn(c, common.LogText("maas operation %d returned with status %d without finalization; releasing reservation", admitted.Operation.ID, status))
	}

	cleanupBase := context.Background()
	if c.Request != nil {
		cleanupBase = context.WithoutCancel(c.Request.Context())
	}
	cleanupCtx, cancel := context.WithTimeout(cleanupBase, 5*time.Second)
	defer cancel()
	if err := admissionSvc.FailAndReleaseLanguageOperation(cleanupCtx, maas.FailLanguageInput{
		OrganizationID: admitted.Operation.OrganizationID,
		OperationID:    admitted.Operation.ID,
		AttemptID:      admitted.Attempt.ID,
		HTTPStatus:     status,
		ErrorCode:      errCode,
		ErrorMessage:   errMsg,
		ReleaseReason:  "middleware_cleanup_guard",
	}); err != nil {
		common.SysError(common.LogText("failed to release unfinalized MaaS operation %d in middleware cleanup guard: %v", admitted.Operation.ID, err))
		return
	}
	c.Set(MaaSOperationFinalizedKey, true)
}

// MaaSPrincipalFromContext returns the authenticated MaaS principal stored on the Gin context, if any.
func MaaSPrincipalFromContext(c *gin.Context) (*maas.MaaSPrincipal, bool) {
	if c == nil {
		return nil, false
	}
	val, exists := c.Get(MaaSPrincipalContextKey)
	if !exists || val == nil {
		return nil, false
	}
	switch p := val.(type) {
	case *maas.MaaSPrincipal:
		if p == nil {
			return nil, false
		}
		return p, true
	case maas.MaaSPrincipal:
		cp := p
		return &cp, true
	default:
		return nil, false
	}
}

// MaaSAdmittedOperationFromContext returns the admitted P2 language operation stored on the Gin context, if any.
func MaaSAdmittedOperationFromContext(c *gin.Context) (*maas.AdmittedLanguageOperation, bool) {
	if c == nil {
		return nil, false
	}
	val, exists := c.Get(MaaSAdmittedOperationKey)
	if !exists || val == nil {
		return nil, false
	}
	admitted, ok := val.(*maas.AdmittedLanguageOperation)
	if !ok || admitted == nil {
		return nil, false
	}
	return admitted, true
}

type maasLanguageAdmissionPayload struct {
	Model               string          `json:"model"`
	MaxCompletionTokens *int64          `json:"max_completion_tokens"`
	MaxOutputTokens     *int64          `json:"max_output_tokens"`
	MaxTokens           *int64          `json:"max_tokens"`
	MaxTokensToSample   *int64          `json:"max_tokens_to_sample"`
	N                   *int64          `json:"n"`
	Reasoning           json.RawMessage `json:"reasoning"`
	Thinking            json.RawMessage `json:"thinking"`
}

type maasImageAdmissionPayload struct {
	Model      string `json:"model"`
	N          *int   `json:"n"`
	Parameters *struct {
		N *int `json:"n"`
	} `json:"parameters"`
}

type maasAudioSynthesizePayload struct {
	Model          string `json:"model"`
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	ResponseFormat string `json:"response_format"`
}

// MaaSLanguageAdmissionByPath maps supported P2 language, P3 image, and P5 audio inference paths
// to their MaaS operation type and delegates to MaaSLanguageAdmission / MaaSImageAdmission / MaaSAudioAdmission.
// Non-MaaS requests bypass immediately with zero overhead.
func MaaSLanguageAdmissionByPath() gin.HandlerFunc {
	chatHandler := MaaSLanguageAdmission(maas.OperationChat)
	responsesHandler := MaaSLanguageAdmission(maas.OperationResponses)
	imageGenerateHandler := MaaSImageAdmission(maas.OperationImageGenerate)
	imageEditHandler := MaaSImageAdmission(maas.OperationImageEdit)
	audioSynthesizeHandler := MaaSAudioAdmission(maas.OperationAudioSynthesize)
	audioTranscribeHandler := MaaSAudioAdmission(maas.OperationAudioTranscribe)
	return func(c *gin.Context) {
		if _, ok := MaaSPrincipalFromContext(c); !ok {
			c.Next()
			return
		}
		path := ""
		if c.Request != nil && c.Request.URL != nil {
			path = c.Request.URL.Path
		}
		if path != "/" {
			path = strings.TrimRight(path, "/")
		}
		switch path {
		case "/v1/chat/completions", "/v1/messages":
			chatHandler(c)
		case "/v1/responses":
			responsesHandler(c)
		case "/v1/images/generations":
			imageGenerateHandler(c)
		case "/v1/images/edits":
			imageEditHandler(c)
		case "/v1/audio/speech":
			audioSynthesizeHandler(c)
		case "/v1/audio/transcriptions":
			audioTranscribeHandler(c)
		default:
			c.Next()
		}
	}
}

// MaaSLanguageAdmission returns a thin host admission middleware for P2 language operations
// (chat / responses, matching isLanguageOperation). Requests without a MaaSPrincipal in context
// bypass immediately with zero overhead so legacy API tokens remain completely unaffected.
func MaaSLanguageAdmission(operationType string) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := MaaSPrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		var body []byte
		var bodySize int64
		var payloadHash string
		var payload maasLanguageAdmissionPayload
		if c.Request != nil && c.Request.Body != nil {
			storage, err := common.GetBodyStorage(c)
			if err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			if _, err := storage.Seek(0, io.SeekStart); err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			hasher := sha256.New()
			if _, err := io.Copy(hasher, storage); err != nil {
				_, _ = storage.Seek(0, io.SeekStart)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			payloadHash = hex.EncodeToString(hasher.Sum(nil))
			if _, err := storage.Seek(0, io.SeekStart); err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			body, err = io.ReadAll(io.LimitReader(storage, maxMaaSAdmissionInspectBytes))
			_, _ = storage.Seek(0, io.SeekStart)
			if err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			bodySize = storage.Size()

			if bodySize <= maxMaaSAdmissionInspectBytes {
				if len(bytes.TrimSpace(body)) > 0 {
					if _, scanErr := scanMaaSJSONObject(bytes.NewReader(body), maasBillingDuplicateCheckKeys, maasNestedDuplicateInspectKeys, false); scanErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
						return
					}
					if err := common.Unmarshal(body, &payload); err != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
						return
					}
				}
			} else {
				scanned, scanErr := scanMaaSJSONObject(storage, maasBillingDuplicateCheckKeys, maasLanguageCompactBodyKeys, false)
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				if scanErr != nil {
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
					return
				}
				if rawModel, ok := scanned.Fields["model"]; ok {
					parsedModel, parseErr := parseOptionalStringRaw(rawModel)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid model field")
						return
					}
					payload.Model = parsedModel
				}
				if rawVal, ok := scanned.Fields["max_completion_tokens"]; ok {
					parsedVal, parseErr := parseOptionalInt64Raw(rawVal)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid max_completion_tokens field")
						return
					}
					payload.MaxCompletionTokens = parsedVal
				}
				if rawVal, ok := scanned.Fields["max_output_tokens"]; ok {
					parsedVal, parseErr := parseOptionalInt64Raw(rawVal)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid max_output_tokens field")
						return
					}
					payload.MaxOutputTokens = parsedVal
				}
				if rawVal, ok := scanned.Fields["max_tokens"]; ok {
					parsedVal, parseErr := parseOptionalInt64Raw(rawVal)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid max_tokens field")
						return
					}
					payload.MaxTokens = parsedVal
				}
				if rawVal, ok := scanned.Fields["max_tokens_to_sample"]; ok {
					parsedVal, parseErr := parseOptionalInt64Raw(rawVal)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid max_tokens_to_sample field")
						return
					}
					payload.MaxTokensToSample = parsedVal
				}
				if rawVal, ok := scanned.Fields["n"]; ok {
					parsedVal, parseErr := parseOptionalInt64Raw(rawVal)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("n must be an integer between 1 and %d", maxMaaSLanguageN))
						return
					}
					payload.N = parsedVal
				}
				if rawReasoning, ok := scanned.Fields["reasoning"]; ok {
					payload.Reasoning = rawReasoning
				}
				if rawThinking, ok := scanned.Fields["thinking"]; ok {
					payload.Thinking = rawThinking
				}
				body = marshalCompactMaaSJSON(scanned.Fields)
			}
		}

		modelID := strings.TrimSpace(payload.Model)
		if modelID == "" {
			modelID = strings.TrimSpace(c.GetString("original_model"))
		}
		if modelID == "" {
			modelID = strings.TrimSpace(c.Param("model"))
		}

		reqPath := ""
		if c.Request != nil && c.Request.URL != nil {
			reqPath = c.Request.URL.Path
		}
		resolvedMaxTokens, maxTokensErr := resolveMaaSLanguageMaxTokens(reqPath, operationType, payload)
		if maxTokensErr != nil {
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", maxTokensErr.Error())
			return
		}
		omittedMaxTokens := resolvedMaxTokens == nil

		choiceCount := int64(1)
		if payload.N != nil {
			if *payload.N <= 0 || *payload.N > maxMaaSLanguageN {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("n must be an integer between 1 and %d", maxMaaSLanguageN))
				return
			}
			choiceCount = *payload.N
		}

		budgetTokens, budgetErr := resolveMaaSLanguageBudgetTokens(payload.Reasoning, payload.Thinking)
		if budgetErr != nil {
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", budgetErr.Error())
			return
		}

		var maxTokens *int64
		if !omittedMaxTokens || budgetTokens != nil || choiceCount > 1 {
			perChoiceOut := defaultMaaSLanguageMaxOut
			if !omittedMaxTokens {
				perChoiceOut = *resolvedMaxTokens
			}
			if budgetTokens != nil {
				perChoiceOut = max(perChoiceOut, *budgetTokens+1)
			}
			if perChoiceOut > maxMaaSLanguageTokensLimit/choiceCount {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("effective max_tokens exceeds maximum limit %d", maxMaaSLanguageTokensLimit))
				return
			}
			totalOut := perChoiceOut * choiceCount
			maxTokens = &totalOut
		}

		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		if requestID == "" {
			requestID = strings.TrimSpace(c.GetString(common.RequestIdKey))
		}
		rootRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Root-Request-ID"))
		if rootRequestID == "" {
			rootRequestID = requestID
		}
		parentRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Parent-Request-ID"))
		idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
		scenario := strings.TrimSpace(c.GetHeader("X-MaaS-Scenario"))

		var headers map[string]string
		if c.Request != nil && len(c.Request.Header) > 0 {
			headers = make(map[string]string, len(c.Request.Header))
			for k, vals := range c.Request.Header {
				if len(vals) == 0 {
					continue
				}
				lower := strings.ToLower(k)
				if lower == "authorization" || lower == "cookie" || lower == "x-api-key" || lower == "x-goog-api-key" {
					continue
				}
				headers[k] = vals[0]
			}
		}

		effectiveSize := bodySize
		if effectiveSize <= 0 {
			effectiveSize = int64(len(body))
		}
		var estimatedPromptTokens int64
		if effectiveSize > 0 {
			estimatedPromptTokens = max(effectiveSize/4, int64(1))
		}

		if payloadHash == "" {
			payloadHash = maas.SHA256Hex("")
		}

		admissionSvc := maas.NewAdmissionService(model.DB, nil)
		admitted, err := admissionSvc.AdmitLanguageOperation(
			c.Request.Context(),
			maas.AdmitLanguageInput{
				Principal:             *principal,
				ModelID:               modelID,
				Operation:             operationType,
				Scenario:              scenario,
				RequestID:             requestID,
				RootRequestID:         rootRequestID,
				ParentRequestID:       parentRequestID,
				PayloadHash:           payloadHash,
				IdempotencyKey:        idempotencyKey,
				EstimatedPromptTokens: estimatedPromptTokens,
				MaxTokens:             maxTokens,
				Headers:               headers,
				Body:                  body,
			},
		)
		if err != nil {
			status := maas.HTTPStatus(err)
			code := maas.ErrorCode(err)
			msg := err.Error()
			if status == http.StatusServiceUnavailable {
				msg = "MaaS service is temporarily unavailable"
			} else if status >= http.StatusInternalServerError {
				msg = "internal server error"
			}
			abortMaaSJSON(c, status, code, msg)
			return
		}

		if admitted.Operation.PublicID != "" {
			c.Header("X-MaaS-Operation-ID", admitted.Operation.PublicID)
		}
		if admitted.Operation.RootRequestID != "" {
			c.Header("X-MaaS-Root-Request-ID", admitted.Operation.RootRequestID)
		}
		if admitted.Replayed {
			switch admitted.Operation.ExecutionState {
			case maas.ExecStateAdmitted, maas.ExecStateDispatching, maas.ExecStateQueued, maas.ExecStateRunning, maas.ExecStateCancelRequested, "executing":
				abortMaaSJSON(
					c,
					http.StatusConflict,
					"operation_in_progress",
					fmt.Sprintf("idempotent operation %s is still in progress (state: %s)", admitted.Operation.PublicID, admitted.Operation.ExecutionState),
				)
			default:
				abortMaaSJSON(
					c,
					http.StatusConflict,
					"idempotency_replay",
					fmt.Sprintf("idempotent operation %s has already reached state %s and will not be re-executed", admitted.Operation.PublicID, admitted.Operation.ExecutionState),
				)
			}
			return
		}

		service.GetChannelConstraints(c).AddPin(taskdto.ChannelPin{
			ChannelId: admitted.Binding.ChannelID,
			Source:    taskdto.PinSourceToken,
			Rank:      taskdto.PinRankToken,
			RetryMode: taskdto.PinRetrySingleAttempt,
		})
		if upstreamModel := strings.TrimSpace(admitted.Binding.UpstreamModel); upstreamModel != "" {
			c.Set(MaaSUpstreamModelContextKey, upstreamModel)
		}
		perChoiceMaxOut := max(admitted.Estimate.BoundedMaxOutTokens/choiceCount, int64(1))
		c.Set(MaaSPerChoiceMaxTokensContextKey, perChoiceMaxOut)
		if omittedMaxTokens {
			c.Set(MaaSBoundedMaxTokensContextKey, perChoiceMaxOut)
		}
		c.Set(MaaSRequestHeadersContextKey, headers)
		c.Set(MaaSRequestBodyContextKey, body)
		c.Set(MaaSEstimatedPromptTokensKey, estimatedPromptTokens)
		c.Set(MaaSOperationStartedAtKey, time.Now())
		c.Set(MaaSAdmittedOperationKey, admitted)

		defer func() {
			panicked := recover()
			cleanupUnfinalizedMaaSOperation(c, admissionSvc, admitted, panicked)
			if panicked != nil {
				panic(panicked)
			}
		}()

		c.Next()
	}
}

// MaaSImageAdmission returns a thin host admission middleware for P3 image operations
// (image.generate / image.edit). Supports both JSON and multipart/form-data bodies
// without destructively consuming BodyStorage. Non-MaaS requests bypass immediately.
func MaaSImageAdmission(operationType string) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := MaaSPrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		var (
			body        []byte
			payloadHash string
			modelID     string
			imageCount  = 1
		)
		if c.Request != nil && c.Request.Body != nil {
			storage, err := common.GetBodyStorage(c)
			if err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			if _, err := storage.Seek(0, io.SeekStart); err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			hasher := sha256.New()
			if _, err := io.Copy(hasher, storage); err != nil {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			payloadHash = hex.EncodeToString(hasher.Sum(nil))
			if _, err := storage.Seek(0, io.SeekStart); err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			c.Request.Body = io.NopCloser(storage)

			contentType := strings.ToLower(c.Request.Header.Get("Content-Type"))
			if strings.Contains(contentType, "multipart/form-data") {
				form, formErr := common.ParseMultipartFormReusable(c)
				if formErr != nil {
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid multipart form request body")
					return
				}
				defer form.RemoveAll()

				if dupErr := checkDuplicateMultipartFields(form.Value, maasImageMultipartScalarKeys); dupErr != nil {
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", dupErr.Error())
					return
				}

				if vals := form.Value["model"]; len(vals) > 0 {
					modelID = strings.TrimSpace(vals[0])
				}
				if vals := form.Value["n"]; len(vals) > 0 {
					if rawN := strings.TrimSpace(vals[0]); rawN != "" {
						n, parseErr := strconv.Atoi(rawN)
						if parseErr != nil || n < 1 || n > maas.MaxImageCount {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("n must be an integer between 1 and %d", maas.MaxImageCount))
							return
						}
						imageCount = max(imageCount, n)
					}
				}
				if vals := form.Value["parameters"]; len(vals) > 0 {
					if rawParams := strings.TrimSpace(vals[0]); rawParams != "" {
						if _, scanErr := scanMaaSJSONObject(strings.NewReader(rawParams), map[string]struct{}{"n": {}}, nil, false); scanErr != nil {
							_, _ = storage.Seek(0, io.SeekStart)
							c.Request.Body = io.NopCloser(storage)
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid parameters field in multipart form")
							return
						}
						var params struct {
							N *int `json:"n"`
						}
						if err := common.Unmarshal([]byte(rawParams), &params); err != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid parameters field in multipart form")
							return
						}
						if params.N != nil {
							if *params.N < 1 || *params.N > maas.MaxImageCount {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("parameters.n must be an integer between 1 and %d", maas.MaxImageCount))
								return
							}
							imageCount = max(imageCount, *params.N)
						}
					}
				}

				if len(form.Value) > 0 {
					formMap := make(map[string]any, len(form.Value))
					for k, vals := range form.Value {
						if len(vals) == 1 {
							formMap[k] = vals[0]
						} else if len(vals) > 1 {
							formMap[k] = vals
						}
					}
					if encoded, encErr := common.Marshal(formMap); encErr == nil && len(encoded) <= maxMaaSAdmissionInspectBytes {
						body = encoded
					}
				}
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
			} else {
				body, err = io.ReadAll(io.LimitReader(storage, maxMaaSAdmissionInspectBytes))
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				if err != nil {
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
					return
				}
				bodySize := storage.Size()
				if bodySize <= maxMaaSAdmissionInspectBytes {
					if len(bytes.TrimSpace(body)) > 0 {
						if _, scanErr := scanMaaSJSONObject(bytes.NewReader(body), maasBillingDuplicateCheckKeys, maasLanguageCompactBodyKeys, false); scanErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
							return
						}
						var payload maasImageAdmissionPayload
						if err := common.Unmarshal(body, &payload); err != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
							return
						}
						modelID = strings.TrimSpace(payload.Model)
						if payload.N != nil {
							if *payload.N < 1 || *payload.N > maas.MaxImageCount {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("n must be an integer between 1 and %d", maas.MaxImageCount))
								return
							}
							imageCount = max(imageCount, *payload.N)
						}
						if payload.Parameters != nil && payload.Parameters.N != nil {
							if *payload.Parameters.N < 1 || *payload.Parameters.N > maas.MaxImageCount {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("parameters.n must be an integer between 1 and %d", maas.MaxImageCount))
								return
							}
							imageCount = max(imageCount, *payload.Parameters.N)
						}
					}
				} else {
					scanned, scanErr := scanMaaSJSONObject(storage, maasBillingDuplicateCheckKeys, maasLanguageCompactBodyKeys, false)
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					if scanErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
						return
					}
					if rawModel, ok := scanned.Fields["model"]; ok {
						parsedModel, parseErr := parseOptionalStringRaw(rawModel)
						if parseErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid model field")
							return
						}
						modelID = strings.TrimSpace(parsedModel)
					}
					if rawN, ok := scanned.Fields["n"]; ok {
						parsedN, parseErr := parseOptionalIntRaw(rawN)
						if parseErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("n must be an integer between 1 and %d", maas.MaxImageCount))
							return
						}
						if parsedN != nil {
							if *parsedN < 1 || *parsedN > maas.MaxImageCount {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("n must be an integer between 1 and %d", maas.MaxImageCount))
								return
							}
							imageCount = max(imageCount, *parsedN)
						}
					}
					if rawParams, ok := scanned.Fields["parameters"]; ok {
						trimmedParams := bytes.TrimSpace(rawParams)
						if len(trimmedParams) > 0 && !bytes.Equal(trimmedParams, []byte("null")) {
							var params struct {
								N *int `json:"n"`
							}
							if err := common.Unmarshal(trimmedParams, &params); err != nil {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid parameters field")
								return
							}
							if params.N != nil {
								if *params.N < 1 || *params.N > maas.MaxImageCount {
									abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("parameters.n must be an integer between 1 and %d", maas.MaxImageCount))
									return
								}
								imageCount = max(imageCount, *params.N)
							}
						}
					}
					body = marshalCompactMaaSJSON(scanned.Fields)
				}
			}
		}

		if modelID == "" {
			modelID = strings.TrimSpace(c.GetString("original_model"))
		}
		if modelID == "" {
			modelID = strings.TrimSpace(c.Param("model"))
		}

		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		if requestID == "" {
			requestID = strings.TrimSpace(c.GetString(common.RequestIdKey))
		}
		rootRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Root-Request-ID"))
		if rootRequestID == "" {
			rootRequestID = requestID
		}
		parentRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Parent-Request-ID"))
		idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
		scenario := strings.TrimSpace(c.GetHeader("X-MaaS-Scenario"))

		var headers map[string]string
		if c.Request != nil && len(c.Request.Header) > 0 {
			headers = make(map[string]string, len(c.Request.Header))
			for k, vals := range c.Request.Header {
				if len(vals) == 0 {
					continue
				}
				lower := strings.ToLower(k)
				if lower == "authorization" || lower == "cookie" || lower == "x-api-key" || lower == "x-goog-api-key" {
					continue
				}
				headers[k] = vals[0]
			}
		}

		if payloadHash == "" {
			payloadHash = maas.SHA256Hex("")
		}

		jobSvc := maas.NewJobService(model.DB, nil)
		admitted, err := jobSvc.AdmitImageOperation(
			c.Request.Context(),
			maas.AdmitImageInput{
				Principal:       *principal,
				ModelID:         modelID,
				Operation:       operationType,
				Scenario:        scenario,
				RequestID:       requestID,
				RootRequestID:   rootRequestID,
				ParentRequestID: parentRequestID,
				PayloadHash:     payloadHash,
				IdempotencyKey:  idempotencyKey,
				ImageCount:      imageCount,
				Headers:         headers,
				Body:            body,
				Async:           false,
			},
		)
		if err != nil {
			status := maas.HTTPStatus(err)
			code := maas.ErrorCode(err)
			msg := err.Error()
			if status == http.StatusServiceUnavailable {
				msg = "MaaS service is temporarily unavailable"
			} else if status >= http.StatusInternalServerError {
				msg = "internal server error"
			}
			abortMaaSJSON(c, status, code, msg)
			return
		}

		if admitted.Operation.PublicID != "" {
			c.Header("X-MaaS-Operation-ID", admitted.Operation.PublicID)
		}
		if admitted.Operation.RootRequestID != "" {
			c.Header("X-MaaS-Root-Request-ID", admitted.Operation.RootRequestID)
		}
		if admitted.Replayed {
			switch admitted.Operation.ExecutionState {
			case maas.ExecStateAdmitted, maas.ExecStateDispatching, maas.ExecStateQueued, maas.ExecStateRunning, maas.ExecStateCancelRequested, "executing":
				abortMaaSJSON(
					c,
					http.StatusConflict,
					"operation_in_progress",
					fmt.Sprintf("idempotent operation %s is still in progress (state: %s)", admitted.Operation.PublicID, admitted.Operation.ExecutionState),
				)
			default:
				abortMaaSJSON(
					c,
					http.StatusConflict,
					"idempotency_replay",
					fmt.Sprintf("idempotent operation %s has already reached state %s and will not be re-executed", admitted.Operation.PublicID, admitted.Operation.ExecutionState),
				)
			}
			return
		}

		service.GetChannelConstraints(c).AddPin(taskdto.ChannelPin{
			ChannelId: admitted.Binding.ChannelID,
			Source:    taskdto.PinSourceToken,
			Rank:      taskdto.PinRankToken,
			RetryMode: taskdto.PinRetrySingleAttempt,
		})
		if upstreamModel := strings.TrimSpace(admitted.Binding.UpstreamModel); upstreamModel != "" {
			c.Set(MaaSUpstreamModelContextKey, upstreamModel)
		}
		c.Set(MaaSRequestHeadersContextKey, headers)
		c.Set(MaaSRequestBodyContextKey, body)
		c.Set(MaaSReservedImageCountContextKey, imageCount)
		c.Set(MaaSOperationStartedAtKey, time.Now())
		c.Set(MaaSAdmittedOperationKey, admitted)

		admissionSvc := maas.NewAdmissionService(model.DB, nil)
		defer func() {
			panicked := recover()
			cleanupUnfinalizedMaaSOperation(c, admissionSvc, admitted, panicked)
			if panicked != nil {
				panic(panicked)
			}
		}()

		c.Next()
	}
}

type maasVideoAdmissionPayload struct {
	Model           string          `json:"model"`
	Seconds         json.RawMessage `json:"seconds"`
	DurationSeconds json.RawMessage `json:"duration_seconds"`
	InputAssetIDs   []string        `json:"input_asset_ids"`
}

func parseVideoDurationRaw(raw json.RawMessage) (int, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false, nil
	}
	var intVal int
	if err := common.Unmarshal(trimmed, &intVal); err == nil {
		return intVal, true, nil
	}
	var strVal string
	if err := common.Unmarshal(trimmed, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			return 0, false, nil
		}
		v, err := strconv.Atoi(strVal)
		if err != nil {
			return 0, false, err
		}
		return v, true, nil
	}
	return 0, false, fmt.Errorf("invalid duration value")
}

func maasETagMatches(ifNoneMatch, etag string) bool {
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(etag, "W/")
	for candidate := range strings.SplitSeq(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == target {
			return true
		}
	}
	return false
}

// MaaSVideoAdmission handles POST /v1/videos for MaaS project keys via maas.JobService.CreateJob,
// returning standardized OpenAI-compatible video task JSON without touching legacy wallet or
// blocking on upstream providers. Non-MaaS requests bypass immediately with zero overhead.
func MaaSVideoAdmission() gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := MaaSPrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		var (
			body            []byte
			payloadHash     string
			modelID         string
			durationSeconds int
			inputAssetIDs   []string
		)
		if c.Request != nil && c.Request.Body != nil {
			storage, err := common.GetBodyStorage(c)
			if err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			if _, err := storage.Seek(0, io.SeekStart); err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			hasher := sha256.New()
			if _, err := io.Copy(hasher, storage); err != nil {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			payloadHash = hex.EncodeToString(hasher.Sum(nil))
			if _, err := storage.Seek(0, io.SeekStart); err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			c.Request.Body = io.NopCloser(storage)

			contentType := strings.ToLower(c.Request.Header.Get("Content-Type"))
			if strings.Contains(contentType, "multipart/form-data") {
				form, formErr := common.ParseMultipartFormReusable(c)
				if formErr != nil {
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid multipart form request body")
					return
				}
				defer form.RemoveAll()

				if len(form.File) > 0 {
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "multipart file uploads are not supported on /v1/videos; upload media via /maas/v1/assets and pass input_asset_ids")
					return
				}
				if dupErr := checkDuplicateMultipartFields(form.Value, maasVideoMultipartScalarKeys); dupErr != nil {
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", dupErr.Error())
					return
				}

				if vals := form.Value["model"]; len(vals) > 0 {
					modelID = strings.TrimSpace(vals[0])
				}
				hasDur := false
				if vals := form.Value["duration_seconds"]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
					v, parseErr := strconv.Atoi(strings.TrimSpace(vals[0]))
					if parseErr != nil || v < -1 || v == 0 || v > maas.MaxVideoDurationSeconds {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("duration_seconds must be -1 or an integer between 1 and %d", maas.MaxVideoDurationSeconds))
						return
					}
					durationSeconds = v
					hasDur = true
				}
				if vals := form.Value["seconds"]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
					v, parseErr := strconv.Atoi(strings.TrimSpace(vals[0]))
					if parseErr != nil || v < -1 || v == 0 || v > maas.MaxVideoDurationSeconds {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("seconds must be -1 or an integer between 1 and %d", maas.MaxVideoDurationSeconds))
						return
					}
					if !hasDur {
						durationSeconds = v
					}
				}
				if len(form.Value) > 0 {
					formMap := make(map[string]any, len(form.Value))
					for k, vals := range form.Value {
						if len(vals) == 1 {
							formMap[k] = vals[0]
						} else if len(vals) > 1 {
							formMap[k] = vals
						}
					}
					if encoded, encErr := common.Marshal(formMap); encErr == nil && len(encoded) <= maxMaaSAdmissionInspectBytes {
						body = encoded
					}
				}
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
			} else {
				body, err = io.ReadAll(io.LimitReader(storage, maxMaaSAdmissionInspectBytes))
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				if err != nil {
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
					return
				}
				bodySize := storage.Size()
				if bodySize <= maxMaaSAdmissionInspectBytes {
					if len(bytes.TrimSpace(body)) > 0 {
						if _, scanErr := scanMaaSJSONObject(bytes.NewReader(body), maasBillingDuplicateCheckKeys, nil, false); scanErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
							return
						}
						var payload maasVideoAdmissionPayload
						if err := common.Unmarshal(body, &payload); err != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
							return
						}
						modelID = strings.TrimSpace(payload.Model)
						inputAssetIDs = payload.InputAssetIDs
						durVal, hasDur, durErr := parseVideoDurationRaw(payload.DurationSeconds)
						if durErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid duration_seconds field")
							return
						}
						secVal, hasSec, secErr := parseVideoDurationRaw(payload.Seconds)
						if secErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid seconds field")
							return
						}
						if hasDur {
							if durVal < -1 || durVal == 0 || durVal > maas.MaxVideoDurationSeconds {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("duration_seconds must be -1 or an integer between 1 and %d", maas.MaxVideoDurationSeconds))
								return
							}
							durationSeconds = durVal
						}
						if hasSec {
							if secVal < -1 || secVal == 0 || secVal > maas.MaxVideoDurationSeconds {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("seconds must be -1 or an integer between 1 and %d", maas.MaxVideoDurationSeconds))
								return
							}
							if !hasDur {
								durationSeconds = secVal
							}
						}
					}
				} else {
					scanned, scanErr := scanMaaSJSONObject(storage, maasBillingDuplicateCheckKeys, maasVideoCompactBodyKeys, false)
					_, _ = storage.Seek(0, io.SeekStart)
					c.Request.Body = io.NopCloser(storage)
					if scanErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
						return
					}
					if rawModel, ok := scanned.Fields["model"]; ok {
						parsedModel, parseErr := parseOptionalStringRaw(rawModel)
						if parseErr != nil {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid model field")
							return
						}
						modelID = strings.TrimSpace(parsedModel)
					}
					if rawAssets, ok := scanned.Fields["input_asset_ids"]; ok {
						trimmedAssets := bytes.TrimSpace(rawAssets)
						if len(trimmedAssets) > 0 && !bytes.Equal(trimmedAssets, []byte("null")) {
							if err := common.Unmarshal(trimmedAssets, &inputAssetIDs); err != nil {
								abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid input_asset_ids field")
								return
							}
						}
					}
					durVal, hasDur, durErr := parseVideoDurationRaw(scanned.Fields["duration_seconds"])
					if durErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid duration_seconds field")
						return
					}
					secVal, hasSec, secErr := parseVideoDurationRaw(scanned.Fields["seconds"])
					if secErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid seconds field")
						return
					}
					if hasDur {
						if durVal < -1 || durVal == 0 || durVal > maas.MaxVideoDurationSeconds {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("duration_seconds must be -1 or an integer between 1 and %d", maas.MaxVideoDurationSeconds))
							return
						}
						durationSeconds = durVal
					}
					if hasSec {
						if secVal < -1 || secVal == 0 || secVal > maas.MaxVideoDurationSeconds {
							abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("seconds must be -1 or an integer between 1 and %d", maas.MaxVideoDurationSeconds))
							return
						}
						if !hasDur {
							durationSeconds = secVal
						}
					}
					body = marshalCompactMaaSJSON(scanned.Fields)
				}
			}
		}

		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		if requestID == "" {
			requestID = strings.TrimSpace(c.GetString(common.RequestIdKey))
		}
		rootRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Root-Request-ID"))
		if rootRequestID == "" {
			rootRequestID = requestID
		}
		parentRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Parent-Request-ID"))
		idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
		scenario := strings.TrimSpace(c.GetHeader("X-MaaS-Scenario"))

		var headers map[string]string
		if c.Request != nil && len(c.Request.Header) > 0 {
			headers = make(map[string]string, len(c.Request.Header))
			for k, vals := range c.Request.Header {
				if len(vals) == 0 {
					continue
				}
				lower := strings.ToLower(k)
				if lower == "authorization" || lower == "cookie" || lower == "x-api-key" || lower == "x-goog-api-key" {
					continue
				}
				headers[k] = vals[0]
			}
		}

		if payloadHash == "" {
			payloadHash = maas.SHA256Hex("")
		}

		job, err := maas.NewJobService(model.DB, nil).CreateJob(
			c.Request.Context(),
			maas.CreateJobInput{
				Principal:       *principal,
				ModelID:         modelID,
				Operation:       maas.OperationVideoGenerate,
				Scenario:        scenario,
				RequestID:       requestID,
				RootRequestID:   rootRequestID,
				ParentRequestID: parentRequestID,
				IdempotencyKey:  idempotencyKey,
				PayloadHash:     payloadHash,
				DurationSeconds: durationSeconds,
				InputAssetIDs:   inputAssetIDs,
				Headers:         headers,
				Body:            body,
			},
		)
		if err != nil {
			status := maas.HTTPStatus(err)
			code := maas.ErrorCode(err)
			msg := err.Error()
			if status == http.StatusServiceUnavailable {
				msg = "MaaS service is temporarily unavailable"
			} else if status >= http.StatusInternalServerError {
				msg = "internal server error"
			}
			abortMaaSJSON(c, status, code, msg)
			return
		}

		if job.ID != "" {
			c.Header("X-MaaS-Operation-ID", job.ID)
		}
		c.Header("X-MaaS-Poll-After", strconv.Itoa(job.PollAfterSeconds))
		statusCode := http.StatusCreated
		if job.Replayed {
			statusCode = http.StatusOK
		}
		c.AbortWithStatusJSON(statusCode, gin.H{
			"id":         job.ID,
			"object":     "video",
			"status":     job.ExecutionState,
			"model":      job.RequestedModel,
			"created_at": job.CreatedAt,
		})
	}
}

// MaaSVideoRetrieve handles GET /v1/videos/:task_id for MaaS project keys strictly via the
// short-TTL singleflight JobStatusCache with zero upstream provider calls. Non-MaaS requests
// bypass immediately with zero overhead.
func MaaSVideoRetrieve() gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := MaaSPrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		taskID := strings.TrimSpace(c.Param("task_id"))
		if taskID == "" {
			abortMaaSJSON(c, http.StatusNotFound, "not_found", "video job not found")
			return
		}

		job, err := maas.DefaultJobStatusCache().GetOrLoad(
			c.Request.Context(),
			principal.OrganizationID,
			principal.ProjectID,
			taskID,
			func(ctx context.Context) (*maas.JobView, error) {
				return maas.NewJobService(model.DB, nil).GetJob(ctx, principal.OrganizationID, principal.ProjectID, 0, taskID)
			},
		)
		if err != nil {
			status := maas.HTTPStatus(err)
			code := maas.ErrorCode(err)
			msg := err.Error()
			if status == http.StatusServiceUnavailable {
				msg = "MaaS service is temporarily unavailable"
			} else if status >= http.StatusInternalServerError {
				msg = "internal server error"
			}
			abortMaaSJSON(c, status, code, msg)
			return
		}
		if principal.IsProjectKey() && job.ProjectKeyID != principal.ProjectKeyID {
			abortMaaSJSON(c, http.StatusNotFound, "not_found", "video job not found")
			return
		}
		if job.OperationType != maas.OperationVideoGenerate {
			abortMaaSJSON(c, http.StatusNotFound, "not_found", "video job not found")
			return
		}

		etag := fmt.Sprintf(`W/"%s-v%d"`, job.ID, job.Version)
		c.Header("ETag", etag)
		c.Header("X-MaaS-Poll-After", strconv.Itoa(job.PollAfterSeconds))
		if maasETagMatches(c.GetHeader("If-None-Match"), etag) {
			c.AbortWithStatus(http.StatusNotModified)
			return
		}

		resp := gin.H{
			"id":             job.ID,
			"object":         "video",
			"status":         job.ExecutionState,
			"model":          job.RequestedModel,
			"created_at":     job.CreatedAt,
			"updated_at":     job.UpdatedAt,
			"delivery_state": job.DeliveryState,
		}
		if job.ErrorCode != "" {
			resp["error_code"] = job.ErrorCode
		}
		if len(job.Assets) > 0 {
			resp["assets"] = job.Assets
		}
		c.AbortWithStatusJSON(http.StatusOK, resp)
	}
}

// extractAudioDurationSeconds derives a bounded ASR audio duration (in seconds) from
// WAV/RIFF PCM format metadata (computing byte rate from SampleRate * Channels * BitsPerSample/8
// and guarding data chunk size against actual payload bytes) with a conservative 16kbps (2000 B/s)
// fallback for non-WAV or compressed audio, clamped strictly to 1..maas.MaxASRAudioDurationSeconds.
func extractAudioDurationSeconds(header []byte, fileSize int64) int64 {
	if len(header) >= 44 && bytes.Equal(header[0:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WAVE")) {
		var (
			effectiveByteRate uint64
			dataSize          uint64
			dataOffset        int64
			foundData         bool
		)
		offset := 12
		for offset+8 <= len(header) {
			chunkID := header[offset : offset+4]
			chunkSize := uint64(binary.LittleEndian.Uint32(header[offset+4 : offset+8]))
			dataStart := offset + 8
			if bytes.Equal(chunkID, []byte("fmt ")) && chunkSize >= 16 && dataStart+16 <= len(header) {
				audioFormat := binary.LittleEndian.Uint16(header[dataStart : dataStart+2])
				channels := uint64(binary.LittleEndian.Uint16(header[dataStart+2 : dataStart+4]))
				sampleRate := uint64(binary.LittleEndian.Uint32(header[dataStart+4 : dataStart+8]))
				hdrByteRate := uint64(binary.LittleEndian.Uint32(header[dataStart+8 : dataStart+12]))
				bitsPerSample := uint64(binary.LittleEndian.Uint16(header[dataStart+14 : dataStart+16]))
				if (audioFormat == 1 || audioFormat == 3 || audioFormat == 0xFFFE) &&
					channels >= 1 && channels <= 16 &&
					sampleRate >= 1000 && sampleRate <= 384000 &&
					bitsPerSample >= 8 && bitsPerSample <= 64 && bitsPerSample%8 == 0 {
					computedByteRate := sampleRate * channels * (bitsPerSample / 8)
					if hdrByteRate >= 1000 && hdrByteRate < computedByteRate {
						effectiveByteRate = hdrByteRate
					} else {
						effectiveByteRate = computedByteRate
					}
				}
			} else if bytes.Equal(chunkID, []byte("data")) {
				foundData = true
				dataSize = chunkSize
				dataOffset = int64(dataStart)
				if effectiveByteRate > 0 {
					break
				}
			}
			padded := chunkSize + (chunkSize & 1)
			if padded > uint64(len(header)-dataStart) {
				break
			}
			offset = dataStart + int(padded)
		}
		if effectiveByteRate > 0 {
			var actualPayloadBytes uint64
			if foundData && fileSize > dataOffset {
				actualPayloadBytes = uint64(fileSize - dataOffset)
			} else if !foundData && fileSize > 44 {
				actualPayloadBytes = uint64(fileSize - 44)
			}
			effectiveDataSize := max(dataSize, actualPayloadBytes)
			if effectiveDataSize > 0 {
				sec := effectiveDataSize / effectiveByteRate
				if effectiveDataSize%effectiveByteRate != 0 {
					sec++
				}
				if sec >= uint64(maas.MaxASRAudioDurationSeconds) {
					return maas.MaxASRAudioDurationSeconds
				}
				return max(int64(sec), int64(1))
			}
		}
	}
	if fileSize <= 0 {
		return 1
	}
	estimated := max((fileSize+maasASRConservativeBytesPerSec-1)/maasASRConservativeBytesPerSec, int64(1))
	return min(estimated, maas.MaxASRAudioDurationSeconds)
}

func probeAudioDurationSeconds(ctx context.Context, r io.ReadSeeker, header []byte, fileSize int64) int64 {
	if len(header) >= 12 && bytes.Equal(header[0:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WAVE")) {
		return extractAudioDurationSeconds(header, fileSize)
	}
	if r != nil && len(header) >= 4 {
		var (
			ext            string
			maxBytesPerSec int64
			headerTrusted  bool
		)
		switch {
		case bytes.Equal(header[0:4], []byte("fLaC")):
			ext = ".flac"
			maxBytesPerSec = maasASRLosslessMaxBytesPerSec
			headerTrusted = true
		case len(header) >= 8 && bytes.Equal(header[4:8], []byte("ftyp")):
			ext = ".m4a"
			maxBytesPerSec = maasASRM4AMaxBytesPerSec
			headerTrusted = true
		case bytes.Equal(header[0:4], []byte("OggS")) && bytes.Contains(header, []byte("OpusHead")):
			ext = ".opus"
			maxBytesPerSec = maasASROpusMaxBytesPerSec
			headerTrusted = true
		default:
			trimmed := bytes.TrimLeft(header, "\x00")
			if (len(trimmed) >= 3 && bytes.Equal(trimmed[0:3], []byte("ID3"))) ||
				(len(trimmed) >= 2 && trimmed[0] == 0xFF && (trimmed[1]&0xE0) == 0xE0 && (trimmed[1]&0x18) != 0x08 && (trimmed[1]&0x06) != 0x00) {
				ext = ".mp3"
				maxBytesPerSec = maasASRLossyMaxBytesPerSec
			}
		}
		if ext != "" && maxBytesPerSec > 0 {
			if _, seekErr := r.Seek(0, io.SeekStart); seekErr == nil {
				if dur, durErr := common.GetAudioDuration(ctx, r, ext); durErr == nil && !math.IsNaN(dur) && !math.IsInf(dur, 0) && dur > 0 {
					var probedSec int64
					if dur >= float64(maas.MaxASRAudioDurationSeconds) {
						probedSec = maas.MaxASRAudioDurationSeconds
					} else {
						probedSec = max(int64(math.Ceil(dur)), int64(1))
					}
					var minSec int64 = 1
					if fileSize > 0 {
						minSec = max((fileSize+maxBytesPerSec-1)/maxBytesPerSec, int64(1))
					}
					// For containers whose duration is parsed from single spoofable header fields
					// (M4A mvhd, FLAC STREAMINFO, Opus granulePos), an impossibly high implied bitrate
					// (probedSec < minSec) indicates a forged/corrupted header -> reject the header
					// completely and fall back to the conservative 16 kbps floor.
					if headerTrusted && fileSize > 0 && probedSec < minSec {
						return extractAudioDurationSeconds(header, fileSize)
					}
					return min(max(probedSec, minSec), maas.MaxASRAudioDurationSeconds)
				}
			}
		}
	}
	return extractAudioDurationSeconds(header, fileSize)
}

func isHeaderTrustedAudioContainer(header []byte) bool {
	if len(header) < 4 {
		return false
	}
	if bytes.Equal(header[0:4], []byte("fLaC")) {
		return true
	}
	if len(header) >= 8 && bytes.Equal(header[4:8], []byte("ftyp")) {
		return true
	}
	if bytes.Equal(header[0:4], []byte("OggS")) && bytes.Contains(header, []byte("OpusHead")) {
		return true
	}
	return false
}

// probeAudioDurationBounds returns both the worst-case reservation duration ceiling
// (protecting op.MaxChargeQuota from single-header spoofing in M4A/FLAC/Opus containers
// so upstream reported duration is never clamped down) and the probed duration estimate
// used as a settlement fallback when upstream omits duration.
func probeAudioDurationBounds(ctx context.Context, r io.ReadSeeker, header []byte, fileSize int64) (reserveSec int64, fallbackSec int64) {
	fallbackSec = probeAudioDurationSeconds(ctx, r, header, fileSize)
	reserveSec = fallbackSec
	if isHeaderTrustedAudioContainer(header) {
		conservativeSec := extractAudioDurationSeconds(header, fileSize)
		reserveSec = max(fallbackSec, conservativeSec)
	}
	return reserveSec, fallbackSec
}

// MaaSAudioAdmission returns a thin host admission middleware for P5 audio operations
// (audio.synthesize / audio.transcribe). Supports JSON (/v1/audio/speech) and
// multipart/form-data (/v1/audio/transcriptions) without destructively consuming
// BodyStorage. Non-MaaS requests bypass immediately with zero overhead.
func MaaSAudioAdmission(operationType string) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := MaaSPrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		if operationType != maas.OperationAudioSynthesize && operationType != maas.OperationAudioTranscribe {
			abortMaaSJSON(c, http.StatusServiceUnavailable, "invocation_not_ready", "unsupported audio operation")
			return
		}

		var (
			body                        []byte
			payloadHash                 string
			modelID                     string
			inputCharacters             int64
			audioDurationSeconds        int64
			fallbackAudioDurationSecond int64
			audioBytes                  int64
			voice                       string
			format                      string
		)

		if c.Request == nil || c.Request.Body == nil {
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "request body is required")
			return
		}

		storage, err := common.GetBodyStorage(c)
		if err != nil {
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
			return
		}
		if _, err := storage.Seek(0, io.SeekStart); err != nil {
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
			return
		}
		hasher := sha256.New()
		if _, err := io.Copy(hasher, storage); err != nil {
			_, _ = storage.Seek(0, io.SeekStart)
			c.Request.Body = io.NopCloser(storage)
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
			return
		}
		payloadHash = hex.EncodeToString(hasher.Sum(nil))
		if _, err := storage.Seek(0, io.SeekStart); err != nil {
			abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
			return
		}
		c.Request.Body = io.NopCloser(storage)

		switch operationType {
		case maas.OperationAudioSynthesize:
			body, err = io.ReadAll(io.LimitReader(storage, maxMaaSAdmissionInspectBytes))
			_, _ = storage.Seek(0, io.SeekStart)
			c.Request.Body = io.NopCloser(storage)
			if err != nil {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read request body")
				return
			}
			bodySize := storage.Size()
			if bodySize <= maxMaaSAdmissionInspectBytes {
				if len(bytes.TrimSpace(body)) == 0 {
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
					return
				}
				if _, scanErr := scanMaaSJSONObject(bytes.NewReader(body), maasBillingDuplicateCheckKeys, nil, false); scanErr != nil {
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", scanErr.Error())
					return
				}
				var payload maasAudioSynthesizePayload
				if err := common.Unmarshal(body, &payload); err != nil {
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
					return
				}
				modelID = strings.TrimSpace(payload.Model)
				voice = strings.TrimSpace(payload.Voice)
				format = strings.TrimSpace(payload.ResponseFormat)
				inputCharacters = int64(utf8.RuneCountInString(payload.Input))
			} else {
				scanned, scanErr := scanMaaSJSONObject(storage, maasBillingDuplicateCheckKeys, maasAudioTTSCompactBodyKeys, true)
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				if scanErr != nil || scanned.Empty {
					msg := "invalid JSON request body"
					if scanErr != nil {
						msg = scanErr.Error()
					}
					abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", msg)
					return
				}
				if rawModel, ok := scanned.Fields["model"]; ok {
					parsedModel, parseErr := parseOptionalStringRaw(rawModel)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid model field")
						return
					}
					modelID = strings.TrimSpace(parsedModel)
				}
				if rawVoice, ok := scanned.Fields["voice"]; ok {
					parsedVoice, parseErr := parseOptionalStringRaw(rawVoice)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid voice field")
						return
					}
					voice = strings.TrimSpace(parsedVoice)
				}
				if rawFormat, ok := scanned.Fields["response_format"]; ok {
					parsedFormat, parseErr := parseOptionalStringRaw(rawFormat)
					if parseErr != nil {
						abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid response_format field")
						return
					}
					format = strings.TrimSpace(parsedFormat)
				}
				if scanned.InputOverflow {
					inputCharacters = maas.MaxTTSInputCharacters + 1
				} else {
					inputCharacters = scanned.InputRunes
				}
				body = marshalCompactMaaSJSON(scanned.Fields)
			}
			if inputCharacters < 1 || inputCharacters > maas.MaxTTSInputCharacters {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("input must contain between 1 and %d characters", maas.MaxTTSInputCharacters))
				return
			}

		case maas.OperationAudioTranscribe:
			contentType := strings.ToLower(c.Request.Header.Get("Content-Type"))
			if !strings.Contains(contentType, "multipart/form-data") {
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "multipart/form-data request body is required")
				return
			}
			form, formErr := common.ParseMultipartFormReusable(c)
			if formErr != nil {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "invalid multipart form request body")
				return
			}
			defer form.RemoveAll()

			if dupErr := checkDuplicateMultipartFields(form.Value, maasAudioTranscribeMultipartScalarKeys); dupErr != nil {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", dupErr.Error())
				return
			}

			if vals := form.Value["model"]; len(vals) > 0 {
				modelID = strings.TrimSpace(vals[0])
			}
			if vals := form.Value["response_format"]; len(vals) > 0 {
				format = strings.TrimSpace(vals[0])
			}

			files := form.File["file"]
			if len(files) == 0 {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "audio file is required")
				return
			}
			fh := files[0]
			if fh.Size <= 0 || fh.Size > maas.MaxASRAudioBytes {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", fmt.Sprintf("audio file size must be between 1 and %d bytes", maas.MaxASRAudioBytes))
				return
			}
			f, openErr := fh.Open()
			if openErr != nil {
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to open uploaded audio file")
				return
			}
			var headerBuf [maxMaaSAudioHeaderInspect]byte
			n, readErr := io.ReadFull(f, headerBuf[:])
			if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
				_ = f.Close()
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", "failed to read uploaded audio file")
				return
			}
			mimeType := strings.TrimSpace(fh.Header.Get("Content-Type"))
			if sanityErr := maas.ValidateAudioHeaderSanity(mimeType, headerBuf[:min(n, 64)]); sanityErr != nil {
				_ = f.Close()
				_, _ = storage.Seek(0, io.SeekStart)
				c.Request.Body = io.NopCloser(storage)
				abortMaaSJSON(c, http.StatusBadRequest, "invalid_input", sanityErr.Error())
				return
			}
			audioBytes = fh.Size
			audioDurationSeconds, fallbackAudioDurationSecond = probeAudioDurationBounds(c.Request.Context(), f, headerBuf[:n], fh.Size)
			_ = f.Close()

			if len(form.Value) > 0 {
				formMap := make(map[string]any, len(form.Value))
				for k, vals := range form.Value {
					if len(vals) == 1 {
						formMap[k] = vals[0]
					} else if len(vals) > 1 {
						formMap[k] = vals
					}
				}
				if encoded, encErr := common.Marshal(formMap); encErr == nil && len(encoded) <= maxMaaSAdmissionInspectBytes {
					body = encoded
				}
			}
			_, _ = storage.Seek(0, io.SeekStart)
			c.Request.Body = io.NopCloser(storage)
		}

		if modelID == "" {
			modelID = strings.TrimSpace(c.GetString("original_model"))
		}
		if modelID == "" {
			modelID = strings.TrimSpace(c.Param("model"))
		}

		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		if requestID == "" {
			requestID = strings.TrimSpace(c.GetString(common.RequestIdKey))
		}
		rootRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Root-Request-ID"))
		if rootRequestID == "" {
			rootRequestID = requestID
		}
		parentRequestID := strings.TrimSpace(c.GetHeader("X-MaaS-Parent-Request-ID"))
		idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
		scenario := strings.TrimSpace(c.GetHeader("X-MaaS-Scenario"))

		var headers map[string]string
		if c.Request != nil && len(c.Request.Header) > 0 {
			headers = make(map[string]string, len(c.Request.Header))
			for k, vals := range c.Request.Header {
				if len(vals) == 0 {
					continue
				}
				lower := strings.ToLower(k)
				if lower == "authorization" || lower == "cookie" || lower == "x-api-key" || lower == "x-goog-api-key" {
					continue
				}
				headers[k] = vals[0]
			}
		}

		if payloadHash == "" {
			payloadHash = maas.SHA256Hex("")
		}

		jobSvc := maas.NewJobService(model.DB, nil)
		admitted, err := jobSvc.AdmitAudioOperation(
			c.Request.Context(),
			maas.AdmitAudioInput{
				Principal:            *principal,
				ModelID:              modelID,
				Operation:            operationType,
				Scenario:             scenario,
				RequestID:            requestID,
				RootRequestID:        rootRequestID,
				ParentRequestID:      parentRequestID,
				PayloadHash:          payloadHash,
				IdempotencyKey:       idempotencyKey,
				InputCharacters:      inputCharacters,
				AudioDurationSeconds: audioDurationSeconds,
				AudioBytes:           audioBytes,
				Voice:                voice,
				Format:               format,
				Headers:              headers,
				Body:                 body,
				Async:                false,
			},
		)
		if err != nil {
			status := maas.HTTPStatus(err)
			code := maas.ErrorCode(err)
			msg := err.Error()
			if status == http.StatusServiceUnavailable {
				msg = "MaaS service is temporarily unavailable"
			} else if status >= http.StatusInternalServerError {
				msg = "internal server error"
			}
			abortMaaSJSON(c, status, code, msg)
			return
		}

		if admitted.Operation.PublicID != "" {
			c.Header("X-MaaS-Operation-ID", admitted.Operation.PublicID)
		}
		if admitted.Operation.RootRequestID != "" {
			c.Header("X-MaaS-Root-Request-ID", admitted.Operation.RootRequestID)
		}
		if admitted.Replayed {
			switch admitted.Operation.ExecutionState {
			case maas.ExecStateAdmitted, maas.ExecStateDispatching, maas.ExecStateQueued, maas.ExecStateRunning, maas.ExecStateCancelRequested, "executing":
				abortMaaSJSON(
					c,
					http.StatusConflict,
					"operation_in_progress",
					fmt.Sprintf("idempotent operation %s is still in progress (state: %s)", admitted.Operation.PublicID, admitted.Operation.ExecutionState),
				)
			default:
				abortMaaSJSON(
					c,
					http.StatusConflict,
					"idempotency_replay",
					fmt.Sprintf("idempotent operation %s has already reached state %s and will not be re-executed", admitted.Operation.PublicID, admitted.Operation.ExecutionState),
				)
			}
			return
		}

		service.GetChannelConstraints(c).AddPin(taskdto.ChannelPin{
			ChannelId: admitted.Binding.ChannelID,
			Source:    taskdto.PinSourceToken,
			Rank:      taskdto.PinRankToken,
			RetryMode: taskdto.PinRetrySingleAttempt,
		})
		if upstreamModel := strings.TrimSpace(admitted.Binding.UpstreamModel); upstreamModel != "" {
			c.Set(MaaSUpstreamModelContextKey, upstreamModel)
		}
		c.Set(MaaSRequestHeadersContextKey, headers)
		c.Set(MaaSRequestBodyContextKey, body)
		c.Set(MaaSReservedAudioCharsContextKey, inputCharacters)
		if fallbackAudioDurationSecond > 0 {
			c.Set(MaaSReservedAudioDurationContextKey, fallbackAudioDurationSecond)
		} else {
			c.Set(MaaSReservedAudioDurationContextKey, audioDurationSeconds)
		}
		c.Set(MaaSOperationStartedAtKey, time.Now())
		c.Set(MaaSAdmittedOperationKey, admitted)

		admissionSvc := maas.NewAdmissionService(model.DB, nil)
		defer func() {
			panicked := recover()
			cleanupUnfinalizedMaaSOperation(c, admissionSvc, admitted, panicked)
			if panicked != nil {
				panic(panicked)
			}
		}()

		c.Next()
	}
}
