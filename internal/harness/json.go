package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// jsonKind is the kind of an ordered JSON value.
type jsonKind int

const (
	jsonNull jsonKind = iota
	jsonBool
	jsonNumber
	jsonString
	jsonArray
	jsonObject
)

// jsonValue is an order-preserving JSON value. Go maps lose key order, so a
// settings file is parsed into this tree instead and written back member by
// member in the original order.
//
// start and end are the byte range of the value in the source text. They are
// used only to compare the user's original formatting with the canonical
// 2-space encoding; they are ignored when writing.
type jsonValue struct {
	kind    jsonKind
	boolVal bool
	number  string
	str     string
	arr     []*jsonValue
	obj     []jsonMember
	start   int64
	end     int64
}

// jsonMember is one key/value pair of a jsonObject.
type jsonMember struct {
	key string
	val *jsonValue
}

func objectValue(members ...jsonMember) *jsonValue {
	return &jsonValue{kind: jsonObject, obj: members}
}

func arrayValue(items ...*jsonValue) *jsonValue {
	return &jsonValue{kind: jsonArray, arr: items}
}

func stringValue(s string) *jsonValue {
	return &jsonValue{kind: jsonString, str: s}
}

func numberValue(n string) *jsonValue {
	return &jsonValue{kind: jsonNumber, number: n}
}

// member returns the last member named key. JSON decoders conventionally let
// the last duplicate key win.
func (v *jsonValue) member(key string) (*jsonValue, bool) {
	for i := len(v.obj) - 1; i >= 0; i-- {
		if v.obj[i].key == key {
			return v.obj[i].val, true
		}
	}
	return nil, false
}

// setMember replaces the last member named key, or appends a new one.
func (v *jsonValue) setMember(key string, val *jsonValue) {
	for i := len(v.obj) - 1; i >= 0; i-- {
		if v.obj[i].key == key {
			v.obj[i].val = val
			return
		}
	}
	v.obj = append(v.obj, jsonMember{key: key, val: val})
}

// deleteMember removes every member named key.
func (v *jsonValue) deleteMember(key string) {
	out := v.obj[:0]
	for _, m := range v.obj {
		if m.key != key {
			out = append(out, m)
		}
	}
	v.obj = out
}

// parseJSON decodes data into an ordered tree. Comments, trailing commas and
// trailing content are rejected, and errors name the line and column.
func parseJSON(data []byte) (*jsonValue, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	value, err := decodeJSONValue(dec, data, 0)
	if err != nil {
		return nil, describeJSONError(data, err, dec.InputOffset()+1)
	}

	before := dec.InputOffset()
	tok, err := dec.Token()
	if err == nil {
		return nil, describeJSONError(data,
			fmt.Errorf("unexpected %s after the top-level value", tokenDescription(tok)), before+1)
	}
	if !errors.Is(err, io.EOF) {
		return nil, describeJSONError(data, err, dec.InputOffset()+1)
	}
	return value, nil
}

// parseSettings decodes a settings file. An empty or whitespace-only file is
// treated as an empty object, so add fills it and remove restores the exact
// empty bytes. A byte-order mark is refused rather than guessed at.
func parseSettings(data []byte) (*jsonValue, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return objectValue(), nil
	}
	if bytes.HasPrefix(trimmed, []byte{0xef, 0xbb, 0xbf}) {
		return nil, errors.New("the file starts with a byte-order mark (BOM); remove it first")
	}
	return parseJSON(data)
}

// decodeJSONValue reads one value, recursing through arrays and objects. hint
// is the byte offset just before the value (after '[' for a first array
// element, after a key for an object member, or after the previous element).
func decodeJSONValue(dec *json.Decoder, data []byte, hint int64) (*jsonValue, error) {
	start := valueStart(data, hint)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}

	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := &jsonValue{kind: jsonObject, start: start}
			for dec.More() {
				keyTok, keyErr := dec.Token()
				if keyErr != nil {
					return nil, keyErr
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("object key is %T, want a string", keyTok)
				}
				val, valErr := decodeJSONValue(dec, data, dec.InputOffset())
				if valErr != nil {
					return nil, valErr
				}
				obj.obj = append(obj.obj, jsonMember{key: key, val: val})
			}
			end, endErr := dec.Token()
			if endErr != nil {
				return nil, endErr
			}
			if end != json.Delim('}') {
				return nil, fmt.Errorf("object ended with %v", end)
			}
			obj.end = dec.InputOffset()
			return obj, nil
		case '[':
			arr := &jsonValue{kind: jsonArray, start: start}
			for dec.More() {
				item, itemErr := decodeJSONValue(dec, data, dec.InputOffset())
				if itemErr != nil {
					return nil, itemErr
				}
				arr.arr = append(arr.arr, item)
			}
			end, endErr := dec.Token()
			if endErr != nil {
				return nil, endErr
			}
			if end != json.Delim(']') {
				return nil, fmt.Errorf("array ended with %v", end)
			}
			arr.end = dec.InputOffset()
			return arr, nil
		default:
			return nil, fmt.Errorf("unexpected delimiter %v", t)
		}
	case string:
		return &jsonValue{kind: jsonString, str: t, start: start, end: dec.InputOffset()}, nil
	case json.Number:
		return &jsonValue{kind: jsonNumber, number: t.String(), start: start, end: dec.InputOffset()}, nil
	case bool:
		return &jsonValue{kind: jsonBool, boolVal: t, start: start, end: dec.InputOffset()}, nil
	case nil:
		return &jsonValue{kind: jsonNull, start: start, end: dec.InputOffset()}, nil
	default:
		return nil, fmt.Errorf("unexpected token %T", tok)
	}
}

// valueStart skips the whitespace and, when present, the separator before a
// value: ':' after an object key or ',' before a later array element.
func valueStart(data []byte, hint int64) int64 {
	i := skipJSONWhitespace(data, hint)
	if i < int64(len(data)) {
		switch data[i] {
		case ':', ',':
			i = skipJSONWhitespace(data, i+1)
		}
	}
	return i
}

// skipJSONWhitespace advances past JSON whitespace.
func skipJSONWhitespace(data []byte, offset int64) int64 {
	for offset < int64(len(data)) {
		switch data[offset] {
		case ' ', '\t', '\n', '\r':
			offset++
		default:
			return offset
		}
	}
	return offset
}

// tokenDescription names a token for an error message.
func tokenDescription(tok json.Token) string {
	switch t := tok.(type) {
	case json.Delim:
		return fmt.Sprintf("delimiter %q", rune(t))
	case string:
		return fmt.Sprintf("string %q", t)
	default:
		return fmt.Sprintf("value %v", t)
	}
}

// describeJSONError adds a line and column to a parse error. offset is the
// 1-based byte position of the offending byte.
func describeJSONError(data []byte, err error, offset int64) error {
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		// encoding/json reports truncated input as a SyntaxError whose offset is
		// the last byte read, not the end of the input. Point at the end.
		if strings.Contains(syntax.Error(), "unexpected end of JSON") {
			line, column := lineColumn(data, int64(len(data))+1)
			return fmt.Errorf("invalid JSON at line %d, column %d: unexpected end of JSON", line, column)
		}
		offset = syntax.Offset
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		// Truncated input fails at the end of the file, whatever the decoder's
		// last token offset says.
		line, column := lineColumn(data, int64(len(data))+1)
		return fmt.Errorf("invalid JSON at line %d, column %d: unexpected end of JSON", line, column)
	}
	line, column := lineColumn(data, offset)
	return fmt.Errorf("invalid JSON at line %d, column %d: %w", line, column, err)
}

// lineColumn converts a 1-based byte offset to a 1-based line and column.
func lineColumn(data []byte, offset int64) (line, column int) {
	if offset < 1 {
		offset = 1
	}
	if maxOffset := int64(len(data)) + 1; offset > maxOffset {
		offset = maxOffset
	}
	before := data[:offset-1]
	line = 1 + bytes.Count(before, []byte{'\n'})
	lastNewline := bytes.LastIndexByte(before, '\n')
	column = len(before) - lastNewline
	return line, column
}

// encodeJSON writes a value with two-space indentation and a trailing newline.
func encodeJSON(v *jsonValue) []byte {
	var b strings.Builder
	v.write(&b, 0)
	b.WriteByte('\n')
	return []byte(b.String())
}

func (v *jsonValue) write(b *strings.Builder, depth int) {
	switch v.kind {
	case jsonNull:
		b.WriteString("null")
	case jsonBool:
		if v.boolVal {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case jsonNumber:
		b.WriteString(v.number)
	case jsonString:
		b.WriteString(encodeJSONString(v.str))
	case jsonArray:
		if len(v.arr) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[\n")
		for i, item := range v.arr {
			writeIndent(b, depth+1)
			item.write(b, depth+1)
			if i < len(v.arr)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		writeIndent(b, depth)
		b.WriteByte(']')
	case jsonObject:
		if len(v.obj) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, m := range v.obj {
			writeIndent(b, depth+1)
			b.WriteString(encodeJSONString(m.key))
			b.WriteString(": ")
			m.val.write(b, depth+1)
			if i < len(v.obj)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		writeIndent(b, depth)
		b.WriteByte('}')
	}
}

func writeIndent(b *strings.Builder, depth int) {
	for range depth {
		b.WriteString("  ")
	}
}

// encodeJSONString quotes a string without HTML escaping, so values the user
// wrote stay readable.
func encodeJSONString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

// kindName names a value's type for a wrong-type error.
func kindName(v *jsonValue) string {
	switch v.kind {
	case jsonNull:
		return "null"
	case jsonBool:
		return "a boolean"
	case jsonNumber:
		return "a number"
	case jsonString:
		return "a string"
	case jsonArray:
		return "an array"
	case jsonObject:
		return "an object"
	default:
		return "an unknown value"
	}
}
