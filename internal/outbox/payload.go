package outbox

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"unicode/utf8"
)

const (
	// compressThreshold is the encoded data size above which a payload is
	// compressed and stored in the payloads table instead of the event row.
	compressThreshold = 64 << 10
	// maxPayloadBytes is the largest encoded data kept for one event. A larger
	// payload is truncated, still as valid JSON, and marked.
	maxPayloadBytes = 5 << 20
	// outboxTruncatedKey marks data truncated by the outbox. It is distinct
	// from the hook's "truncated" field, which describes truncated hook input.
	outboxTruncatedKey = "outbox_truncated"
)

// marshalNoEscape encodes v without escaping HTML characters. Payloads are
// shown in a terminal and stored as-is, so "<", ">" and "&" must survive.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// prepareData encodes an event's data object for storage. Data larger than
// maxPayloadBytes is truncated by shortening its largest string values, which
// keeps the result valid JSON, and the data records outbox_truncated and
// original_bytes. The returned originalBytes is the encoded size before
// truncation (zero when nothing was truncated).
func prepareData(data map[string]any) (encoded []byte, truncated bool, originalBytes int, err error) {
	// Encode once before cloning: most events fit and never need a copy.
	encoded, err = marshalNoEscape(data)
	if err != nil {
		return nil, false, 0, err
	}
	if len(encoded) <= maxPayloadBytes {
		return encoded, false, 0, nil
	}

	originalBytes = len(encoded)
	m, ok := cloneJSON(data).(map[string]any)
	if !ok {
		// A nil map encodes as JSON null. Events are validated before they are
		// stored, so this is only a defensive path.
		return encoded, false, 0, nil
	}
	truncatedMap := truncateToLimit(m, maxPayloadBytes, originalBytes)
	encoded, err = marshalNoEscape(truncatedMap)
	if err != nil {
		return nil, false, 0, err
	}
	if len(encoded) > maxPayloadBytes {
		fallback, fallbackErr := marshalNoEscape(truncationFallback(originalBytes))
		if fallbackErr != nil {
			return nil, false, 0, fallbackErr
		}
		encoded = fallback
	}
	return encoded, true, originalBytes, nil
}

// truncateToLimit shrinks m in place until its encoding is at most limit bytes.
// It computes each string's encoded length once, then shortens the largest
// strings in one pass; it never re-encodes the whole object per string. Rune
// boundaries are respected, so the result stays valid JSON.
func truncateToLimit(m map[string]any, limit, originalBytes int) map[string]any {
	total := originalBytes
	if _, ok := m[outboxTruncatedKey]; ok {
		total = -1
	}
	if _, ok := m["original_bytes"]; ok {
		total = -1
	}
	if total < 0 {
		// The marker keys already exist, so replacing them changes the size in
		// a way this arithmetic path does not model; encode to be exact.
		m[outboxTruncatedKey] = true
		m["original_bytes"] = originalBytes
		encoded, err := marshalNoEscape(m)
		if err != nil {
			return truncationFallback(originalBytes)
		}
		total = len(encoded)
	} else {
		added := jsonStringLen(outboxTruncatedKey) + 1 + len("true") +
			jsonStringLen("original_bytes") + 1 + len(strconv.Itoa(originalBytes))
		if len(m) == 0 {
			added++ // one comma for two new entries in an empty map
		} else {
			added += 2 // two new entries add two commas
		}
		total += added
		m[outboxTruncatedKey] = true
		m["original_bytes"] = originalBytes
	}

	leaves := collectStringLeaves(m)
	sort.Slice(leaves, func(i, j int) bool {
		return leaves[i].encodedLen > leaves[j].encodedLen
	})
	sumStrings := 0
	for _, leaf := range leaves {
		sumStrings += leaf.encodedLen
	}
	nonStringLen := total - sumStrings
	budget := limit - nonStringLen
	if budget < 2 {
		return truncationFallback(originalBytes)
	}
	excess := sumStrings - budget
	if excess <= 0 {
		return m
	}

	for _, leaf := range leaves {
		if excess <= 0 {
			break
		}
		// An empty string encodes as `""`: two bytes.
		reducible := leaf.encodedLen - 2
		if reducible <= 0 {
			continue
		}
		reduce := excess
		if reduce > reducible {
			reduce = reducible
		}
		prefix := maxPrefixForEncodedLen(leaf.value, leaf.encodedLen-reduce, leaf.encodedLen)
		leaf.set(prefix)
		excess -= leaf.encodedLen - jsonStringLen(prefix)
	}
	if excess > 0 {
		return truncationFallback(originalBytes)
	}
	return m
}

func truncationFallback(originalBytes int) map[string]any {
	return map[string]any{
		outboxTruncatedKey: true,
		"original_bytes":   originalBytes,
		"omitted":          "payload too large",
	}
}

// jsonStringLen is the length of s as a JSON string, including quotes and
// escapes, matching encoding/json's appendString with HTML escaping disabled.
// It computes the length arithmetically instead of allocating, which keeps
// truncating an object with many strings fast.
func jsonStringLen(s string) int {
	n := 2 // surrounding quotes
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\':
				n += 2
			case c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
				n += 2
			case c < 0x20:
				n += 6 // \u00XX
			default:
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += 3 // one replacement rune (U+FFFD) per invalid byte
		case r == '\u2028' || r == '\u2029':
			n += 6 // escaped unconditionally by encoding/json
		default:
			n += size
		}
		i += size
	}
	return n
}

// maxPrefixForEncodedLen returns the longest rune-safe prefix of s whose JSON
// encoding is at most target bytes. encodedLen is the encoding length of the
// whole string; when the string has no escapes (the common case) the prefix
// length follows directly and no binary search is needed.
func maxPrefixForEncodedLen(s string, target, encodedLen int) string {
	if target <= 2 {
		return ""
	}
	if encodedLen == len(s)+2 {
		n := target - 2
		if n >= len(s) {
			return s
		}
		return s[:floorRuneBoundary(s, n)]
	}
	lo, hi := 0, len(s)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		mid = floorRuneBoundary(s, mid)
		if mid <= lo {
			break
		}
		if jsonStringLen(s[:mid]) <= target {
			lo = mid
		} else {
			hi = floorRuneBoundary(s, mid-1)
		}
	}
	return s[:lo]
}

// cloneJSON copies the maps and slices in v so truncation never changes the
// event the caller still holds (followers encode it concurrently). Typed string
// containers are converted to their generic form so truncation can see them.
func cloneJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		if t == nil {
			return t
		}
		out := make(map[string]any, len(t))
		for key, value := range t {
			out[key] = cloneJSON(value)
		}
		return out
	case []any:
		if t == nil {
			return t
		}
		out := make([]any, len(t))
		for i, value := range t {
			out[i] = cloneJSON(value)
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(t))
		for key, value := range t {
			out[key] = value
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, value := range t {
			out[i] = value
		}
		return out
	default:
		return v
	}
}

// stringLeaf is one string value in the data tree and where it lives, so it can
// be replaced without rebuilding the tree.
type stringLeaf struct {
	parent     any // map[string]any or []any
	key        string
	index      int
	value      string
	encodedLen int
}

func (l stringLeaf) set(s string) {
	switch p := l.parent.(type) {
	case map[string]any:
		p[l.key] = s
	case []any:
		p[l.index] = s
	}
}

func collectStringLeaves(v any) []stringLeaf {
	var leaves []stringLeaf
	var walk func(any)
	walk = func(value any) {
		switch t := value.(type) {
		case map[string]any:
			for key, child := range t {
				if s, ok := child.(string); ok {
					leaves = append(leaves, stringLeaf{parent: t, key: key, value: s, encodedLen: jsonStringLen(s)})
					continue
				}
				walk(child)
			}
		case []any:
			for i, child := range t {
				if s, ok := child.(string); ok {
					leaves = append(leaves, stringLeaf{parent: t, index: i, value: s, encodedLen: jsonStringLen(s)})
					continue
				}
				walk(child)
			}
		}
	}
	walk(v)
	return leaves
}

// floorRuneBoundary returns the largest index at most n that does not split a
// UTF-8 rune.
func floorRuneBoundary(s string, n int) int {
	if n <= 0 {
		return 0
	}
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gzipDecompress(data []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("outbox: open compressed payload: %w", err)
	}
	defer func() { _ = zr.Close() }()
	out, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("outbox: decompress payload: %w", err)
	}
	return out, nil
}
