package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var geminiActionRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

// ExtractTopLevelModel reads the string value of top-level "model" without
// decoding nested message arrays.
func ExtractTopLevelModel(body []byte) (string, bool) {
	start, end, ok := findTopLevelModelValueSpan(body)
	if !ok {
		return extractModelFallback(body)
	}
	var model string
	if err := json.Unmarshal(body[start:end], &model); err != nil {
		return extractModelFallback(body)
	}
	return model, true
}

func extractModelFallback(body []byte) (string, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return "", false
	}
	raw, exists := top["model"]
	if !exists {
		return "", false
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		return "", false
	}
	return model, true
}

// RewriteTopLevelModel replaces only the top-level JSON "model" string value in
// place so remaining bytes, field ordering, unknown fields, and cache_control
// markers remain byte-identical. Falls back to top-level RawMessage rewrite if
// the fast scanner cannot locate a clean string span.
func RewriteTopLevelModel(body []byte, newModel string) ([]byte, error) {
	encoded, err := json.Marshal(newModel)
	if err != nil {
		return nil, err
	}
	if start, end, ok := findTopLevelModelValueSpan(body); ok {
		out := make([]byte, 0, len(body)-(end-start)+len(encoded))
		out = append(out, body[:start]...)
		out = append(out, encoded...)
		out = append(out, body[end:]...)
		return out, nil
	}
	return rewriteModelFallback(body, encoded)
}

func rewriteModelFallback(body, encodedModel []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, err
	}
	raw, exists := top["model"]
	if !exists {
		return body, nil
	}
	var check string
	if err := json.Unmarshal(raw, &check); err != nil {
		return nil, errors.New("top-level model field is not a string")
	}
	top["model"] = json.RawMessage(encodedModel)
	return json.Marshal(top)
}

// findTopLevelModelValueSpan scans all depth-1 object members and returns the
// exact [start, end) byte span of the JSON string value for key "model" only
// when it appears exactly once as a string at top level.
func findTopLevelModelValueSpan(b []byte) (int, int, bool) {
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return 0, 0, false
	}
	return scanTopLevelMembers(b, skipWS(b, i+1))
}

func scanTopLevelMembers(b []byte, i int) (int, int, bool) {
	foundStart, foundEnd := -1, -1
	for i < len(b) && b[i] != '}' {
		member, next, more, ok := scanOneMember(b, i)
		if !ok {
			return 0, 0, false
		}
		var dupOrBad bool
		foundStart, foundEnd, dupOrBad = recordModelSpan(foundStart, foundEnd, member)
		if dupOrBad {
			return 0, 0, false
		}
		i = next
		if !more {
			break
		}
	}
	return finalizeModelSpan(b, i, foundStart, foundEnd)
}

func recordModelSpan(curStart, curEnd int, m scannedMember) (int, int, bool) {
	if !m.isModel {
		return curStart, curEnd, false
	}
	if curStart >= 0 || !m.isString {
		return -1, -1, true
	}
	return m.valStart, m.valEnd, false
}

func finalizeModelSpan(b []byte, i, foundStart, foundEnd int) (int, int, bool) {
	if i >= len(b) || b[i] != '}' || foundStart < 0 {
		return 0, 0, false
	}
	return foundStart, foundEnd, skipWS(b, i+1) == len(b)
}

type scannedMember struct {
	valStart int
	valEnd   int
	isModel  bool
	isString bool
}

func scanOneMember(b []byte, start int) (scannedMember, int, bool, bool) {
	keyEnd, ok := scanJSONString(b, start)
	if !ok {
		return scannedMember{}, 0, false, false
	}
	valStart, valEnd, ok := scanMemberValue(b, keyEnd)
	if !ok {
		return scannedMember{}, 0, false, false
	}
	next, more := advanceObjectMember(b, valEnd)
	m := scannedMember{
		valStart: valStart,
		valEnd:   valEnd,
		isModel:  isModelKey(b[start:keyEnd]),
		isString: valStart < valEnd && b[valStart] == '"',
	}
	return m, next, more, true
}

func scanMemberValue(b []byte, keyEnd int) (int, int, bool) {
	i := skipWS(b, keyEnd)
	if i >= len(b) || b[i] != ':' {
		return 0, 0, false
	}
	valStart := skipWS(b, i+1)
	valEnd, ok := scanJSONValue(b, valStart)
	return valStart, valEnd, ok
}

func advanceObjectMember(b []byte, valEnd int) (int, bool) {
	i := skipWS(b, valEnd)
	if i < len(b) && b[i] == ',' {
		return skipWS(b, i+1), true
	}
	return i, false
}

func isModelKey(raw []byte) bool {
	if bytes.Equal(raw, []byte(`"model"`)) {
		return true
	}
	if !bytes.ContainsRune(raw, '\\') {
		return false
	}
	var s string
	return json.Unmarshal(raw, &s) == nil && s == "model"
}

func skipWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONString(b []byte, start int) (int, bool) {
	if start >= len(b) || b[start] != '"' {
		return 0, false
	}
	for i := start + 1; i < len(b); i++ {
		if b[i] == '\\' {
			i++
			if i >= len(b) {
				return 0, false
			}
			continue
		}
		if b[i] == '"' {
			return i + 1, true
		}
	}
	return 0, false
}

func scanJSONValue(b []byte, start int) (int, bool) {
	if start >= len(b) {
		return 0, false
	}
	switch b[start] {
	case '"':
		return scanJSONString(b, start)
	case '{', '[':
		return scanComposite(b, start)
	default:
		return scanPrimitive(b, start)
	}
}

func scanComposite(b []byte, start int) (int, bool) {
	depth := 0
	for i := start; i < len(b); i++ {
		switch b[i] {
		case '"':
			next, ok := scanJSONString(b, i)
			if !ok {
				return 0, false
			}
			i = next - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}

func scanPrimitive(b []byte, start int) (int, bool) {
	i := start
	for i < len(b) {
		switch b[i] {
		case ',', '}', ']', ' ', '\t', '\n', '\r':
			return i, i > start
		default:
			i++
		}
	}
	return i, i > start
}

// ParseGeminiCall extracts the raw model reference (supporting both literal "/"
// and "%2F" encoded slashes) and action suffix (e.g. "streamGenerateContent")
// from the segment after "/models/". Rejects path traversal and query injection.
func ParseGeminiCall(rest string) (modelRef, action string, ok bool) {
	colon := strings.LastIndex(rest, ":")
	if colon <= 0 || colon == len(rest)-1 {
		return "", "", false
	}
	rawModel := rest[:colon]
	action = rest[colon+1:]
	if !isValidGeminiAction(action) {
		return "", "", false
	}
	decoded, err := url.PathUnescape(rawModel)
	if err != nil || !isSafeModelPath(decoded) {
		return "", "", false
	}
	return decoded, action, true
}

func isValidGeminiAction(action string) bool {
	return geminiActionRe.MatchString(action)
}

// isSafeModelPath rejects traversal ("..", "."), empty segments, query/fragment
// injection, backslashes, whitespace, and control characters in model IDs.
func isSafeModelPath(s string) bool {
	if s == "" || strings.Contains(s, "..") || hasUnsafePathChars(s) {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func hasUnsafePathChars(s string) bool {
	if strings.ContainsAny(s, "?#\\ \t\r\n") {
		return true
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// EscapeModelPathSegments safely URL-escapes each slash-delimited segment of a model ID.
func EscapeModelPathSegments(model string) (string, bool) {
	if !isSafeModelPath(model) {
		return "", false
	}
	parts := strings.Split(model, "/")
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/"), true
}

// StripQueryAuth removes inbound credential query parameters (case-insensitive
// "key") while preserving all non-auth parameters such as alt=sse.
func StripQueryAuth(rawQuery string) string {
	if strings.TrimSpace(rawQuery) == "" {
		return ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ""
	}
	for k := range vals {
		if strings.EqualFold(k, "key") {
			delete(vals, k)
		}
	}
	return vals.Encode()
}
