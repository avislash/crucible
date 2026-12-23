package event

import (
	"regexp"
	"strings"
	"sync"
	"unicode"
)

// keyBoundary matches the start of the string or one character that cannot be
// part of a key token: not a letter, a number, "_" or "-". Only the generic
// "sk-" pattern uses it; distinctive prefixes are safe to match anywhere.
const keyBoundary = `(^|[^\p{L}\p{N}_-])`

// secretPattern is one kind of secret recognised by RedactString.
type secretPattern struct {
	name        string
	re          *regexp.Regexp
	replacement string
	replace     func(string) string
}

// loadSecretPatterns compiles the patterns on first use. Package initialisation
// does no regex work, which keeps the hook's start-up cheap; the patterns are
// compiled at most once, on the first redaction.
var loadSecretPatterns = sync.OnceValue(func() []secretPattern {
	return []secretPattern{
		{
			name: "private-key",
			re: regexp.MustCompile(
				`(?s)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----(?:.*?-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----|.*)`,
			),
			replace: redactPrivateKey,
		},
		{
			name:    "bearer",
			re:      regexp.MustCompile(`(?i:Bearer)\s+[A-Za-z0-9._~+/=-]{16,}`),
			replace: redactBearer,
		},
		{
			name:    "anthropic",
			re:      regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{8,}`),
			replace: redactAnthropic,
		},
		{
			name:    "openai",
			re:      regexp.MustCompile(keyBoundary + `(sk-[A-Za-z0-9_-]{20,})`),
			replace: redactOpenAI,
		},
		{
			name:        "github-classic",
			re:          regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`),
			replacement: "[redacted:github]",
		},
		{
			name:    "github-pat",
			re:      regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),
			replace: redactGitHubPAT,
		},
		{
			name:        "aws",
			re:          regexp.MustCompile(`((?:AKIA|ASIA)[0-9A-Z]{16})([^A-Za-z0-9]|$)`),
			replacement: "[redacted:aws]${2}",
		},
	}
})

// RedactString replaces every secret-shaped substring in s with
// "[redacted:<kind>]".
func RedactString(s string) string {
	for _, pattern := range loadSecretPatterns() {
		if pattern.replace != nil {
			s = pattern.re.ReplaceAllStringFunc(s, pattern.replace)
		} else {
			s = pattern.re.ReplaceAllString(s, pattern.replacement)
		}
	}
	return s
}

// redactPrivateKey redacts a full block. A BEGIN marker with no END is
// redacted to the end only when a following line looks like key data; a line
// of code that merely mentions the marker stays.
func redactPrivateKey(match string) string {
	if strings.Contains(match, "-----END ") || looksLikeKeyData(match) {
		return "[redacted:private-key]"
	}
	return match
}

// looksLikeKeyData reports whether a line after the BEGIN marker has a run of
// 40 or more base64 characters. A literal `\n` or `\r\n` (backslash sequences
// in escaped text, such as a JSON string) counts as a line break too.
func looksLikeKeyData(match string) bool {
	lines := splitKeyLines(match)
	for _, line := range lines[1:] {
		run := 0
		for i := 0; i < len(line); i++ {
			c := line[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
				(c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
				run++
				if run >= 40 {
					return true
				}
			} else {
				run = 0
			}
		}
	}
	return false
}

// splitKeyLines splits on real newlines and on the escaped sequences `\n` and
// `\r\n`, so a private key inside an escaped string is still inspected.
func splitKeyLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\n':
			lines = append(lines, s[start:i])
			i++
			start = i
		case s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n':
			lines = append(lines, s[start:i])
			i += 2
			start = i
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == 'n':
			lines = append(lines, s[start:i])
			i += 2
			start = i
		case s[i] == '\\' && i+3 < len(s) && s[i+1] == 'r' && s[i+2] == '\\' && s[i+3] == 'n':
			lines = append(lines, s[start:i])
			i += 4
			start = i
		default:
			i++
		}
	}
	return append(lines, s[start:])
}

// anthropicMinBody is the shortest base64url body accepted after the type
// segment. Real keys carry a long body; a short trailing word is prose, such
// as the "notes" in "desk-ant-api03-notes".
const anthropicMinBody = 12

// redactAnthropic looks at the first segment of the body, the type part, and
// the body after it. Real keys look like sk-ant-api03-<base64url>,
// sk-ant-oat01-<base64url> or sk-ant-admin01-<base64url>: lowercase letters
// followed by one or more digits, a hyphen, and a long base64url body. The
// digits are not fixed at two, so a future api3 or api100 shape is recognised.
// A type segment needs at least two letters, which keeps prose such as "v2"
// from being a type. A hyphenated match also needs a long body, so a path like
// "desk-ant-api03-notes" is left alone. Looking at later segments is unsafe:
// base64url contains "-", so a chance lowercase segment would suppress
// redaction of a real key.
func redactAnthropic(match string) string {
	body := strings.TrimPrefix(match, "sk-ant-")
	if i := strings.IndexByte(body, '-'); i >= 0 {
		if !isAnthropicTypeSegment(body[:i]) || len(body)-i-1 < anthropicMinBody {
			return match
		}
		return "[redacted:anthropic]"
	}
	// No separate body: a truncated key such as "sk-ant-api03" is still
	// redacted when the whole remainder is a type segment.
	if !isAnthropicTypeSegment(body) {
		return match
	}
	return "[redacted:anthropic]"
}

// isAnthropicTypeSegment reports whether s is at least two lowercase letters
// followed by one or more digits, such as api03, oat01, admin01, api3 or
// api100.
func isAnthropicTypeSegment(s string) bool {
	i := 0
	for i < len(s) && s[i] >= 'a' && s[i] <= 'z' {
		i++
	}
	if i < 2 || i == len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// redactGitHubPAT requires a digit in the body of a github_pat_ token.
func redactGitHubPAT(match string) string {
	if !containsASCIIDigit(strings.TrimPrefix(match, "github_pat_")) {
		return match
	}
	return "[redacted:github]"
}

// redactOpenAI keeps the token-start boundary for the generic sk- pattern and
// requires a digit, so hyphenated English identifiers are not redacted.
func redactOpenAI(match string) string {
	keyStart := strings.Index(match, "sk-")
	if keyStart < 0 || !containsASCIIDigit(match[keyStart+3:]) {
		return match
	}
	return match[:keyStart] + "[redacted:openai]"
}

// redactBearer requires a digit in the value so prose such as "the bearer of
// ..." followed by a long word is not treated as a credential.
func redactBearer(match string) string {
	space := strings.IndexFunc(match, unicode.IsSpace)
	if space < 0 || !containsASCIIDigit(match[space:]) {
		return match
	}
	return "[redacted:bearer]"
}

func containsASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

// Redact applies RedactString to every string inside data, recursively.
// Map keys are left untouched; unknown value types are returned unchanged.
func Redact(data map[string]any) {
	for key, value := range data {
		data[key] = redactValue(value)
	}
}

func redactValue(value any) any {
	switch v := value.(type) {
	case string:
		return RedactString(v)
	case map[string]any:
		Redact(v)
		return v
	case []any:
		for i := range v {
			v[i] = redactValue(v[i])
		}
		return v
	case map[string]string:
		for key := range v {
			v[key] = RedactString(v[key])
		}
		return v
	case []string:
		for i := range v {
			v[i] = RedactString(v[i])
		}
		return v
	default:
		return value
	}
}
