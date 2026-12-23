package event

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// Fake secrets are assembled at runtime so no secret-shaped literal appears in
// the source for scanners to find.
func TestRedactStringRecognisesSecrets(t *testing.T) {
	privateKey := "-----BEGIN " + "RSA PRIVATE KEY-----" +
		"\n" + strings.Repeat("D", 64) + "\n" +
		"-----END " + "RSA PRIVATE KEY-----"

	anthropicKey := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	anthropicShort := "sk-" + "ant-" + strings.Repeat("b", 7) + "01"
	openaiKey := "sk-" + strings.Repeat("B", 20) + "1" + strings.Repeat("B", 19)
	bearerValue := strings.Repeat("C", 20) + "1" + strings.Repeat("C", 11)
	githubClassic := "ghp_" + strings.Repeat("E", 36)
	githubOAuth := "gho_" + strings.Repeat("e", 36)
	githubServer := "ghs_" + strings.Repeat("e", 36)
	githubUser := "ghu_" + strings.Repeat("e", 36)
	githubPAT := "github_" + "pat_" + strings.Repeat("F", 20) + "1" + strings.Repeat("F", 19)
	awsAKIA := "AKIA" + strings.Repeat("G", 16)
	awsASIA := "ASIA" + strings.Repeat("H", 16)

	cases := []struct {
		name   string
		input  string
		marker string
		secret string
	}{
		{"anthropic", "key=" + anthropicKey, "[redacted:anthropic]", anthropicKey},
		{"anthropic short", anthropicShort, "[redacted:anthropic]", anthropicShort},
		{"openai", "key=" + openaiKey, "[redacted:openai]", openaiKey},
		{"bearer", "Authorization: " + "Bearer " + bearerValue, "[redacted:bearer]", bearerValue},
		{"private key", privateKey, "[redacted:private-key]", privateKey},
		{"github classic", "token " + githubClassic, "[redacted:github]", githubClassic},
		{"github oauth", "token " + githubOAuth, "[redacted:github]", githubOAuth},
		{"github server", "token " + githubServer, "[redacted:github]", githubServer},
		{"github user", "token " + githubUser, "[redacted:github]", githubUser},
		{"github pat", "token " + githubPAT, "[redacted:github]", githubPAT},
		{"aws AKIA", "id " + awsAKIA, "[redacted:aws]", awsAKIA},
		{"aws ASIA", "id " + awsASIA, "[redacted:aws]", awsASIA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactString(tc.input)
			if !strings.Contains(got, tc.marker) {
				t.Errorf("RedactString(%q) = %q, want it to contain %q", tc.input, got, tc.marker)
			}
			if strings.Contains(got, tc.secret) {
				t.Errorf("RedactString(%q) left the secret %q: %q", tc.input, tc.secret, got)
			}
		})
	}
}

func TestRedactStringReplacesEveryMatch(t *testing.T) {
	first := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	second := "Bearer " + strings.Repeat("C", 20) + "1" + strings.Repeat("C", 11)
	got := RedactString("a " + first + " b " + second + " c")
	want := "a [redacted:anthropic] b [redacted:bearer] c"
	if got != want {
		t.Errorf("RedactString = %q, want %q", got, want)
	}
}

func TestRedactStringDistinctivePrefixesNeedNoBoundary(t *testing.T) {
	anthropicKey := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	for _, prefix := range []string{`\n`, `\t`, "\x1b[31m", "%3D", "MY_KEY_", "x-api-key-"} {
		input := prefix + anthropicKey
		want := prefix + "[redacted:anthropic]"
		if got := RedactString(input); got != want {
			t.Errorf("RedactString(%q) = %q, want %q", input, got, want)
		}
	}

	githubClassic := "ghp_" + strings.Repeat("E", 36)
	for _, prefix := range []string{"x", "MY_KEY_", "-"} {
		input := prefix + githubClassic
		want := prefix + "[redacted:github]"
		if got := RedactString(input); got != want {
			t.Errorf("RedactString(%q) = %q, want %q", input, got, want)
		}
	}

	githubPAT := "github_" + "pat_" + strings.Repeat("F", 20) + "1" + strings.Repeat("F", 19)
	input := "x" + githubPAT
	if got := RedactString(input); got != "x[redacted:github]" {
		t.Errorf("RedactString(%q) = %q, want x[redacted:github]", input, got)
	}
}

func TestRedactStringBearerRequiresDigit(t *testing.T) {
	noDigit := "Bearer " + strings.Repeat("C", 32)
	if got := RedactString(noDigit); got != noDigit {
		t.Errorf("RedactString(%q) = %q, want it unchanged without a digit", noDigit, got)
	}

	prose := "the bearer of " + strings.Repeat("x", 40)
	if got := RedactString(prose); got != prose {
		t.Errorf("RedactString(%q) = %q, want prose unchanged", prose, got)
	}

	path := "the bearer of /home/user/project"
	if got := RedactString(path); got != path {
		t.Errorf("RedactString(%q) = %q, want prose unchanged", path, got)
	}

	withDigit := "Bearer " + strings.Repeat("C", 20) + "1" + strings.Repeat("C", 11)
	if got := RedactString(withDigit); got != "[redacted:bearer]" {
		t.Errorf("RedactString(%q) = %q, want [redacted:bearer]", withDigit, got)
	}
}

func TestRedactStringAWSTrailingBoundary(t *testing.T) {
	key := "ASIA" + strings.Repeat("H", 16)

	if got := RedactString(key); got != "[redacted:aws]" {
		t.Errorf("RedactString(key at end) = %q, want [redacted:aws]", got)
	}
	if got := RedactString(key + " next"); got != "[redacted:aws] next" {
		t.Errorf("RedactString(key + space) = %q, want the trailing space preserved", got)
	}

	word := "ASIA" + strings.Repeat("F", 20)
	if got := RedactString(word); got != word {
		t.Errorf("RedactString(%q) = %q, want an all-caps word unchanged", word, got)
	}
	if got := RedactString(key + "X"); got != key+"X" {
		t.Errorf("RedactString(%q) = %q, want it unchanged before a letter", key+"X", got)
	}
}

func TestRedactStringGitHubLengthAndPrefix(t *testing.T) {
	classic36 := "ghp_" + strings.Repeat("E", 36)
	if got := RedactString("x" + classic36); got != "x[redacted:github]" {
		t.Errorf("36-char classic token after a letter = %q, want redacted", got)
	}

	classic35 := "ghp_" + strings.Repeat("E", 35)
	if got := RedactString(classic35); got != classic35 {
		t.Errorf("35-char classic token = %q, want unchanged", got)
	}

	pat := "github_" + "pat_" + strings.Repeat("F", 20) + "1" + strings.Repeat("F", 19)
	if got := RedactString("x" + pat); got != "x[redacted:github]" {
		t.Errorf("PAT after a letter = %q, want redacted", got)
	}

	pat21 := "github_" + "pat_" + strings.Repeat("F", 20) + "1"
	if got := RedactString(pat21); got != pat21 {
		t.Errorf("21-char PAT = %q, want unchanged", got)
	}

	patNoDigit := "github_" + "pat_" + strings.Repeat("F", 22)
	if got := RedactString(patNoDigit); got != patNoDigit {
		t.Errorf("digit-free PAT = %q, want unchanged", got)
	}

	pat22 := "github_" + "pat_" + strings.Repeat("F", 21) + "1"
	if got := RedactString(pat22); got != "[redacted:github]" {
		t.Errorf("22-char PAT with a digit = %q, want redacted", got)
	}
}

func TestRedactStringPrivateKeyBlocks(t *testing.T) {
	rsa := "-----BEGIN " + "RSA PRIVATE KEY-----" +
		"\n" + strings.Repeat("D", 64) + "\n" +
		"-----END " + "RSA PRIVATE KEY-----"
	pgp := "-----BEGIN " + "PGP PRIVATE KEY BLOCK-----" +
		"\n" + strings.Repeat("D", 64) + "\n" +
		"-----END " + "PGP PRIVATE KEY BLOCK-----"
	truncatedRSA := "-----BEGIN " + "RSA PRIVATE KEY-----" +
		"\n" + strings.Repeat("D", 64)
	truncatedPGP := "-----BEGIN " + "PGP PRIVATE KEY BLOCK-----" +
		"\n" + strings.Repeat("D", 64)

	for _, input := range []string{rsa, pgp, truncatedRSA, truncatedPGP} {
		if got := RedactString(input); got != "[redacted:private-key]" {
			t.Errorf("RedactString(%q) = %q, want [redacted:private-key]", input, got)
		}
	}

	prose := "the PRIVATE KEY is not a block"
	if got := RedactString(prose); got != prose {
		t.Errorf("RedactString(%q) = %q, want prose unchanged", prose, got)
	}

	// A line of code that only mentions the marker has no key data after it.
	marker := "-----BEGIN " + "RSA PRIVATE KEY" + "-----"
	code := "// " + marker + "\nfmt.Println(marker)"
	if got := RedactString(code); got != code {
		t.Errorf("RedactString(code mention) = %q, want unchanged", got)
	}
}

func TestRedactStringLeavesOrdinaryTextAlone(t *testing.T) {
	cases := []string{
		"The quick brown fox jumps over the lazy dog.",
		"commit 3f786850e387550fdab836ed7e6dc881de23001b",
		"sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"id 123e4567-e89b-12d3-a456-426614174000",
		"/home/user/project/main.go",
		"/home/user/.claude/projects/-home-user-project/session.jsonl",
		"The Bearer authentication scheme is described in the manual.",
		"sk-learn is a library for machine learning.",
		"sklearn",
		"ghp_short",
		"AKIA is a prefix, not a key.",
		"a normal private message",
		// The lead's verified false positives: "sk-" inside a word must not
		// be treated as an OpenAI key.
		"/home/user/desk-organizer-project-2026/main.go",
		"ls ~/code/task-runner-configuration",
		"the risk-assessment-framework-v2 doc",
		"sk-learn-preprocessing-pipeline",
		// Kebab-case paths and prose must survive too.
		"/home/user/code/risk-assessment-framework-v2/main.go",
		"/home/user/code/task-runner-configuration/README.md",
		"a kebab-case-identifier-is-not-a-secret",
		"the risk-assessment-framework-v2 document explains the process",
		// Bearer prose and digit-free values are not credentials.
		"the bearer of " + strings.Repeat("x", 40),
		"the bearer of /home/user/project",
		"Bearer " + strings.Repeat("C", 32),
		// An all-caps word starting ASIA is not an AWS key.
		"ASIA" + strings.Repeat("F", 20),
		// A short classic GitHub token is not a token.
		"ghp_" + strings.Repeat("E", 35),
		// "task-ant-colony" contains "sk-ant-" but has no digit in the body.
		"task-ant-colony-is-a-project-name",
		// The first segment must be lowercase letters plus exactly two digits.
		"task-ant-v2-notes",
		// A github_pat_ body without a digit is not a token.
		"github_" + "pat_" + strings.Repeat("F", 22),
	}
	for _, input := range cases {
		if got := RedactString(input); got != input {
			t.Errorf("RedactString(%q) = %q, want it unchanged", input, got)
		}
	}
}

func TestRedactStringRequiresTokenStart(t *testing.T) {
	key := "sk-" + strings.Repeat("B", 20) + "1" + strings.Repeat("B", 19)

	// A generic sk- key embedded in a larger token is not a key.
	for _, prefix := range []string{"desk-", "x", "_", "-"} {
		input := prefix + key
		if got := RedactString(input); got != input {
			t.Errorf("RedactString(%q) = %q, want it unchanged", input, got)
		}
	}

	// At the start of the string or after a non-token character it is.
	if got := RedactString(key); got != "[redacted:openai]" {
		t.Errorf("RedactString(start) = %q, want [redacted:openai]", got)
	}
	if got := RedactString(" " + key); got != " [redacted:openai]" {
		t.Errorf("RedactString(space) = %q, want a preserved space and the marker", got)
	}
}

func TestRedactStringRequiresDigitInOpenAIKey(t *testing.T) {
	noDigit := "sk-" + strings.Repeat("A", 40)
	if got := RedactString(noDigit); got != noDigit {
		t.Errorf("RedactString(%q) = %q, want it unchanged without a digit", noDigit, got)
	}

	identifier := "sk-learn-preprocessing-pipeline"
	if got := RedactString(identifier); got != identifier {
		t.Errorf("RedactString(%q) = %q, want a hyphenated identifier unchanged", identifier, got)
	}

	withDigit := "sk-" + strings.Repeat("A", 20) + "1" + strings.Repeat("B", 19)
	if got := RedactString(withDigit); got != "[redacted:openai]" {
		t.Errorf("RedactString(%q) = %q, want [redacted:openai]", withDigit, got)
	}
}

func TestRedactRecursesIntoData(t *testing.T) {
	anthropic := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	openai := "sk-" + strings.Repeat("B", 20) + "1" + strings.Repeat("B", 19)
	bearer := "Bearer " + strings.Repeat("C", 20) + "1" + strings.Repeat("C", 11)
	github := "ghp_" + strings.Repeat("E", 36)

	data := map[string]any{
		"prompt": anthropic,
		"nested": map[string]any{
			"key": openai,
		},
		"list": []any{
			bearer,
			42,
			map[string]any{"token": github},
		},
		"strings": []string{anthropic, "keep me"},
		"map":     map[string]string{"token": github, "plain": "keep me"},
		"keep":    "ordinary text",
		// Keys are never redacted.
		"sk-" + "ant-" + strings.Repeat("Z", 32): "value",
	}

	Redact(data)

	if data["prompt"] != "[redacted:anthropic]" {
		t.Errorf("prompt = %v", data["prompt"])
	}
	nested := data["nested"].(map[string]any)
	if nested["key"] != "[redacted:openai]" {
		t.Errorf("nested key = %v", nested["key"])
	}
	list := data["list"].([]any)
	if list[0] != "[redacted:bearer]" {
		t.Errorf("list[0] = %v", list[0])
	}
	if list[1] != 42 {
		t.Errorf("list[1] = %v, want 42", list[1])
	}
	if got := list[2].(map[string]any)["token"]; got != "[redacted:github]" {
		t.Errorf("list[2].token = %v", got)
	}
	if got := data["strings"].([]string)[0]; got != "[redacted:anthropic]" {
		t.Errorf("strings[0] = %v", got)
	}
	if got := data["strings"].([]string)[1]; got != "keep me" {
		t.Errorf("strings[1] = %v", got)
	}
	if got := data["map"].(map[string]string)["token"]; got != "[redacted:github]" {
		t.Errorf("map.token = %v", got)
	}
	if data["keep"] != "ordinary text" {
		t.Errorf("keep = %v", data["keep"])
	}
	redactedKey := "sk-" + "ant-" + strings.Repeat("Z", 32)
	if data[redactedKey] != "value" {
		t.Errorf("a data key was redacted or changed")
	}
}

func TestRedactStringIsLinearEnough(t *testing.T) {
	// A long run of near-miss text must not hang. Go's regexp engine is
	// linear-time, so this is a smoke test rather than a benchmark.
	input := strings.Repeat("sk-ant", 200000) + strings.Repeat("-----BEGIN ", 10000)
	if got := RedactString(input); got == "" {
		t.Fatal("RedactString returned an empty string")
	}
}

func TestRedactStringPrivateKeyInEscapedText(t *testing.T) {
	marker := "-----BEGIN " + "RSA PRIVATE KEY-----"
	body := strings.Repeat("D", 64)
	for _, escapedNewline := range []string{`\n`, `\r\n`} {
		input := marker + escapedNewline + body
		if got := RedactString(input); got != "[redacted:private-key]" {
			t.Errorf("RedactString(%q) = %q, want [redacted:private-key]", input, got)
		}
	}

	// A code mention with escaped newlines and no key data stays.
	code := "// " + marker + `\nfmt.Println(marker)`
	if got := RedactString(code); got != code {
		t.Errorf("RedactString(code mention) = %q, want unchanged", got)
	}
}

func TestRedactStringAnthropicRejectsProse(t *testing.T) {
	prose := "task-ant-colony-v2-notes"
	if got := RedactString(prose); got != prose {
		t.Errorf("RedactString(%q) = %q, want unchanged", prose, got)
	}

	// Real key shapes keep the type segment and a long base64url body.
	for _, body := range []string{
		"oat01-" + strings.Repeat("A", 40),
		"api03-" + strings.Repeat("B", 40) + "1",
	} {
		input := "sk-ant-" + body
		if got := RedactString(input); got != "[redacted:anthropic]" {
			t.Errorf("RedactString(%q) = %q, want [redacted:anthropic]", input, got)
		}
	}

	// A short key whose type segment is lowercase letters plus two digits is
	// still redacted.
	short := "sk-" + "ant-" + strings.Repeat("b", 7) + "01"
	if got := RedactString(short); got != "[redacted:anthropic]" {
		t.Errorf("RedactString(%q) = %q, want [redacted:anthropic]", short, got)
	}
}

func TestRedactStringAnthropicTypeSegment(t *testing.T) {
	redacted := []string{
		"api03", "oat01", "admin01",
	}
	for _, segment := range redacted {
		input := "sk-ant-" + segment + "-" + strings.Repeat("A", 40)
		if got := RedactString(input); got != "[redacted:anthropic]" {
			t.Errorf("RedactString(%q) = %q, want [redacted:anthropic]", input, got)
		}
	}
	unchanged := []string{
		"v2-notes",     // one digit
		"api3-notes",   // one digit
		"api003-notes", // three digits
		"API03-notes",  // uppercase letters
		"api-notes",    // no digits
		"api-03-notes", // hyphen inside the segment
	}
	for _, body := range unchanged {
		input := "sk-ant-" + body
		if got := RedactString(input); got != input {
			t.Errorf("RedactString(%q) = %q, want unchanged", input, got)
		}
	}
}

func TestRedactStringAnthropicFutureTypeShapes(t *testing.T) {
	// A future type prefix with one or three digits must be recognised even
	// when the key directly follows a token character, where the generic sk-
	// rule cannot match.
	for _, segment := range []string{"api3", "api100"} {
		key := "sk-ant-" + segment + "-" + strings.Repeat("A", 40)
		for _, prefix := range []string{"", "x", "7", "_", "-", "desk-"} {
			input := prefix + key
			want := prefix + "[redacted:anthropic]"
			if got := RedactString(input); got != want {
				t.Errorf("RedactString(%q) = %q, want %q", input, got, want)
			}
		}
	}
}

func TestRedactStringAnthropicProsePaths(t *testing.T) {
	// A short word after the type segment is prose, not a key body, so a path
	// containing "sk-ant-" is left whole instead of being partly redacted.
	for _, input := range []string{
		"desk-ant-api03-notes",
		"/home/user/desk-ant-api03-notes/main.go",
		"task-ant-api3-notes",
		"task-ant-api100-notes",
	} {
		if got := RedactString(input); got != input {
			t.Errorf("RedactString(%q) = %q, want unchanged", input, got)
		}
	}
}

func TestRedactStringAnthropicGeneratedKeys(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	// #nosec G404 -- deterministic synthetic keys, not cryptography
	rng := rand.New(rand.NewPCG(1, 2))
	contexts := []string{" ", "MY_KEY_", `prefix\n`}

	const keys = 20_000
	misses := 0
	for i := 0; i < keys; i++ {
		var b strings.Builder
		b.WriteString("sk-ant-api03-")
		for j := 0; j < 93; j++ {
			b.WriteByte(alphabet[rng.IntN(len(alphabet))])
		}
		b.WriteString("AA")
		key := b.String()

		for _, prefix := range contexts {
			got := RedactString(prefix + key)
			if strings.Contains(got, key) || !strings.Contains(got, "[redacted:anthropic]") {
				misses++
			}
		}
	}
	if misses != 0 {
		t.Errorf("missed %d of %d generated real-shaped keys", misses, keys*len(contexts))
	}
}
