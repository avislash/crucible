package harness

import (
	"strconv"
	"strings"
	"testing"
)

func TestParseAndEncodeJSONPreservesOrder(t *testing.T) {
	input := `{"zeta":1,"alpha":{"b":2,"a":3},"list":[1,"two",true,null],"unicode":"café ☕"}`
	want := `{
  "zeta": 1,
  "alpha": {
    "b": 2,
    "a": 3
  },
  "list": [
    1,
    "two",
    true,
    null
  ],
  "unicode": "café ☕"
}
`
	doc, err := parseJSON([]byte(input))
	if err != nil {
		t.Fatalf("parseJSON: %v", err)
	}
	if got := string(encodeJSON(doc)); got != want {
		t.Errorf("encodeJSON =\n%s\nwant\n%s", got, want)
	}
}

func TestParseJSONRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantLine   int
		wantColumn int
	}{
		{"unterminated", "{", 1, 2},
		{"missing value", `{"a":}`, 1, 6},
		{"trailing comma", `{"a":1,}`, 1, 7},
		{"comment", "// comment\n{}", 1, 1},
		{"trailing content", `{"a":1} junk`, 1, 9},
		{"trailing object", `{"a":1}{}`, 1, 8},
		{"second line", "{\n  \"a\": 1,\n}", 2, 9},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseJSON([]byte(tt.input))
			if err == nil {
				t.Fatal("parseJSON accepted invalid JSON")
			}
			want := "line " + strconv.Itoa(tt.wantLine) + ", column " + strconv.Itoa(tt.wantColumn)
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to contain %q", err, want)
			}
		})
	}
}

func TestJSONStringValuesRoundTrip(t *testing.T) {
	doc := objectValue(
		jsonMember{key: "less", val: stringValue("<tag> & more")},
		jsonMember{key: "quote", val: stringValue(`he said "hi"`)},
		jsonMember{key: "unicode", val: stringValue("日本語 ☕")},
	)
	data := encodeJSON(doc)
	parsed, err := parseJSON(data)
	if err != nil {
		t.Fatalf("parseJSON: %v", err)
	}
	for _, key := range []string{"less", "quote", "unicode"} {
		want, _ := doc.member(key)
		got, ok := parsed.member(key)
		if !ok || got.str != want.str {
			t.Errorf("%s = %q, want %q", key, got.str, want.str)
		}
	}
}
