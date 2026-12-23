package setup

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func mustAliasBlock(t *testing.T, harnesses ...string) string {
	t.Helper()
	block, err := AliasBlock(harnesses)
	if err != nil {
		t.Fatalf("AliasBlock(%q): %v", harnesses, err)
	}
	return block
}

func TestAliasBlockGolden(t *testing.T) {
	t.Parallel()

	got := mustAliasBlock(t, "claude", "hermes")
	want := "# >>> crucible >>>\n" +
		"alias claude='crucible run claude'\n" +
		"alias hermes='crucible run hermes'\n" +
		"# <<< crucible <<<\n"
	if got != want {
		t.Errorf("AliasBlock = %q, want %q", got, want)
	}
}

func TestAliasBlockSingleHarness(t *testing.T) {
	t.Parallel()

	got := mustAliasBlock(t, "claude")
	want := "# >>> crucible >>>\n" +
		"alias claude='crucible run claude'\n" +
		"# <<< crucible <<<\n"
	if got != want {
		t.Errorf("AliasBlock = %q, want %q", got, want)
	}
}

func TestAliasBlockDeduplicates(t *testing.T) {
	t.Parallel()

	got := mustAliasBlock(t, "claude", "claude", "hermes", "claude")
	if strings.Count(got, "alias claude=") != 1 {
		t.Errorf("AliasBlock repeated a harness: %q", got)
	}
	if strings.Count(got, "alias hermes=") != 1 {
		t.Errorf("AliasBlock repeated a harness: %q", got)
	}
}

func TestAliasBlockValidNames(t *testing.T) {
	t.Parallel()

	names := []string{"a", "claude", "claude-code", "claude_code", "a1", "a-b_c9", "z9"}
	for _, name := range names {
		block, err := AliasBlock([]string{name})
		if err != nil {
			t.Errorf("AliasBlock(%q) error = %v, want nil", name, err)
			continue
		}
		wantLine := "alias " + name + "='crucible run " + name + "'\n"
		if !strings.Contains(block, wantLine) {
			t.Errorf("AliasBlock(%q) = %q, want line %q", name, block, wantLine)
		}
	}
}

func TestAliasBlockInvalidNames(t *testing.T) {
	t.Parallel()

	names := []string{
		"",
		"Claude",
		"1claude",
		"_claude",
		"-claude",
		"cla ude",
		"claude\t",
		"claude\n",
		"claude'",
		"claude;rm -rf /",
		"claude$(id)",
		"claude/x",
		"cLaude",
		"claude.",
	}
	for _, name := range names {
		if block, err := AliasBlock([]string{name}); err == nil {
			t.Errorf("AliasBlock(%q) = %q, nil; want error", name, block)
		}
	}
}

func TestAliasBlockEmptyList(t *testing.T) {
	t.Parallel()

	if block, err := AliasBlock(nil); err == nil {
		t.Errorf("AliasBlock(nil) = %q, nil; want error", block)
	}
	if block, err := AliasBlock([]string{}); err == nil {
		t.Errorf("AliasBlock([]string{}) = %q, nil; want error", block)
	}
}

func TestApplyBlock(t *testing.T) {
	t.Parallel()

	block := mustAliasBlock(t, "claude", "hermes")
	other := mustAliasBlock(t, "hermes")
	start := "# >>> crucible >>>\n"
	end := "# <<< crucible <<<\n"

	tests := []struct {
		name    string
		content string
		block   string
		want    string
	}{
		{
			name:    "empty content gets only the block",
			content: "",
			block:   block,
			want:    block,
		},
		{
			name:    "content without trailing newline gets one newline before the block",
			content: "export PATH=/bin",
			block:   block,
			want:    "export PATH=/bin\n" + block,
		},
		{
			name:    "content with trailing newline gets one separator",
			content: "export PATH=/bin\n",
			block:   block,
			want:    "export PATH=/bin\n\n" + block,
		},
		{
			name:    "CRLF content keeps its bytes",
			content: "line one\r\nline two\r\n",
			block:   block,
			want:    "line one\r\nline two\r\n\n" + block,
		},
		{
			name:    "existing block is replaced in place",
			content: "before\n" + block + "after\n",
			block:   other,
			want:    "before\n" + other + "after\n",
		},
		{
			name:    "block at the start is replaced in place",
			content: block + "after\n",
			block:   other,
			want:    other + "after\n",
		},
		{
			name:    "block at the end is replaced in place",
			content: "before\n" + block,
			block:   other,
			want:    "before\n" + other,
		},
		{
			name:    "same block is idempotent",
			content: "before\n" + block,
			block:   block,
			want:    "before\n" + block,
		},
		{
			name:    "CRLF block markers are recognized and replaced",
			content: "before\r\n" + strings.ReplaceAll(block, "\n", "\r\n") + "after\r\n",
			block:   other,
			want:    "before\r\n" + other + "after\r\n",
		},
		{
			name:    "near-miss marker lines are left alone",
			content: "# >>> crucible >>>>\n# <<< crucible <<<<\nnot a block\n",
			block:   block,
			want:    "# >>> crucible >>>>\n# <<< crucible <<<<\nnot a block\n\n" + block,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ApplyBlock([]byte(tt.content), tt.block)
			if err != nil {
				t.Fatalf("ApplyBlock: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("ApplyBlock = %q, want %q", got, tt.want)
			}
			if !HasBlock(got) {
				t.Errorf("HasBlock(ApplyBlock(...)) = false")
			}
			// The block's own markers must survive intact.
			if !strings.Contains(string(got), start) || !strings.Contains(string(got), end) {
				t.Errorf("result is missing block markers: %q", got)
			}
		})
	}
}

func TestRemoveBlock(t *testing.T) {
	t.Parallel()

	block := mustAliasBlock(t, "claude")

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "no block is unchanged",
			content: "export PATH=/bin\n",
			want:    "export PATH=/bin\n",
		},
		{
			name:    "empty content is unchanged",
			content: "",
			want:    "",
		},
		{
			name:    "block alone leaves nothing",
			content: block,
			want:    "",
		},
		{
			name:    "block at the end after a single newline drops that newline",
			content: "export PATH=/bin\n" + block,
			want:    "export PATH=/bin",
		},
		{
			name:    "block at the start leaves the rest",
			content: block + "after\n",
			want:    "after\n",
		},
		{
			name:    "block in the middle does not join the user's lines",
			content: "export A=1\n" + block + "export B=2\n",
			want:    "export A=1\nexport B=2\n",
		},
		{
			name:    "empty separator line before the block is removed",
			content: "before\n\n" + block + "after\n",
			want:    "before\nafter\n",
		},
		{
			name:    "CRLF line before the block keeps its carriage return",
			content: "before\r\n" + block,
			want:    "before\r",
		},
		{
			name:    "block after a lone leading newline removes it",
			content: "\n" + block + "after\n",
			want:    "after\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := RemoveBlock([]byte(tt.content))
			if err != nil {
				t.Fatalf("RemoveBlock: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("RemoveBlock = %q, want %q", got, tt.want)
			}
			if HasBlock(got) {
				t.Errorf("HasBlock(RemoveBlock(...)) = true")
			}
		})
	}
}

func TestHasBlock(t *testing.T) {
	t.Parallel()

	block := mustAliasBlock(t, "claude")

	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "empty", content: "", want: false},
		{name: "plain content", content: "export PATH=/bin\n", want: false},
		{name: "block alone", content: block, want: true},
		{name: "appended block", content: "export PATH=/bin\n" + block, want: true},
		{name: "block in the middle", content: "a\n" + block + "b\n", want: true},
		{name: "near-miss markers", content: "# >>> crucible >>>>\n# <<< crucible <<<<\n", want: false},
		{name: "start marker only", content: "# >>> crucible >>>\n", want: false},
		{name: "end marker only", content: "# <<< crucible <<<\n", want: false},
		{name: "two blocks", content: block + block, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := HasBlock([]byte(tt.content)); got != tt.want {
				t.Errorf("HasBlock(%q) = %v, want %v", tt.content, got, tt.want)
			}
		})
	}
}

func TestBlockMalformed(t *testing.T) {
	t.Parallel()

	block := mustAliasBlock(t, "claude")
	start := "# >>> crucible >>>\n"
	end := "# <<< crucible <<<\n"

	tests := []struct {
		name    string
		content string
	}{
		{name: "start marker without end", content: "before\n" + start + "alias x=y\n"},
		{name: "end marker without start", content: "before\n" + end},
		{name: "end before start", content: end + start},
		{name: "two complete blocks", content: block + block},
		{name: "two starts and one end", content: start + start + end},
		{name: "one start and two ends", content: start + end + end},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, err := ApplyBlock([]byte(tt.content), block); err == nil {
				t.Errorf("ApplyBlock(%q) = %q, nil; want error", tt.content, got)
			}
			if got, err := RemoveBlock([]byte(tt.content)); err == nil {
				t.Errorf("RemoveBlock(%q) = %q, nil; want error", tt.content, got)
			}
			if HasBlock([]byte(tt.content)) {
				t.Errorf("HasBlock(%q) = true; want false", tt.content)
			}
		})
	}
}

// TestBlockRoundTrip is the property the brief requires: removing a block
// that ApplyBlock added gives back the original bytes exactly, including
// content without a final newline.
func TestBlockRoundTrip(t *testing.T) {
	t.Parallel()

	blocks := []string{
		mustAliasBlock(t, "claude"),
		mustAliasBlock(t, "claude", "hermes"),
		mustAliasBlock(t, "a", "a-b_c9"),
		"# >>> crucible >>>\n# <<< crucible <<<\n",
		"# >>> crucible >>>\nsome line\n# <<< crucible <<<\n",
	}

	contents := []string{
		"",
		"\n",
		"\n\n",
		"a",
		"a\n",
		"a\nb",
		"a\nb\n",
		"a\n\nb\n",
		"   \n\t\n",
		"line with spaces\nline\twith\ttabs\n",
		"crlf\r\n",
		"crlf\r\nno newline",
		"crlf-no-final-newline\r",
		"before\n\nafter\n",
		"# >>> crucible >>>>\n",
		"# >>> crucible >>> \n",
		"  # >>> crucible >>>\n",
		"# <<< crucible <<<<\n",
		"\x00binary\x00\n",
	}

	for ci, content := range contents {
		if HasBlock([]byte(content)) {
			t.Fatalf("test content %d already has a block: %q", ci, content)
		}
		for bi, block := range blocks {
			applied, err := ApplyBlock([]byte(content), block)
			if err != nil {
				t.Fatalf("content %d, block %d: ApplyBlock: %v", ci, bi, err)
			}
			got, err := RemoveBlock(applied)
			if err != nil {
				t.Fatalf("content %d, block %d: RemoveBlock: %v", ci, bi, err)
			}
			want := []byte(content)
			if !bytes.Equal(got, want) {
				t.Errorf("round trip failed for content %d %q and block %d %q: got %q, want %q",
					ci, content, bi, block, got, want)
			}
		}
	}
}

func TestBlockRoundTripWithoutFinalNewline(t *testing.T) {
	t.Parallel()

	block := mustAliasBlock(t, "claude")
	for _, content := range []string{"export PATH=/bin", "line one\nline two", "crlf\r\nno newline"} {
		applied, err := ApplyBlock([]byte(content), block)
		if err != nil {
			t.Fatalf("ApplyBlock(%q): %v", content, err)
		}
		if !HasBlock(applied) {
			t.Fatalf("ApplyBlock(%q) has no block", content)
		}
		got, err := RemoveBlock(applied)
		if err != nil {
			t.Fatalf("RemoveBlock(%q): %v", content, err)
		}
		if string(got) != content {
			t.Errorf("round trip without final newline for %q = %q, want exact original", content, got)
		}
	}
}

func TestBlockApplyIsIdempotent(t *testing.T) {
	t.Parallel()

	first := mustAliasBlock(t, "claude")
	second := mustAliasBlock(t, "claude", "hermes")
	contents := []string{"", "x", "x\n", "x\r\n", "a\nb\n"}

	for _, content := range contents {
		once, err := ApplyBlock([]byte(content), first)
		if err != nil {
			t.Fatalf("ApplyBlock: %v", err)
		}
		twice, err := ApplyBlock(once, first)
		if err != nil {
			t.Fatalf("ApplyBlock: %v", err)
		}
		if !bytes.Equal(once, twice) {
			t.Errorf("applying the same block twice changed %q: %q then %q", content, once, twice)
		}

		replaced, err := ApplyBlock(once, second)
		if err != nil {
			t.Fatalf("ApplyBlock: %v", err)
		}
		fresh, err := ApplyBlock([]byte(content), second)
		if err != nil {
			t.Fatalf("ApplyBlock: %v", err)
		}
		if !bytes.Equal(replaced, fresh) {
			t.Errorf("replacing the block differs from a fresh apply for %q: %q vs %q",
				content, replaced, fresh)
		}
	}
}

func FuzzBlockRoundTrip(f *testing.F) {
	seeds := []struct {
		content string
		block   string
	}{
		{"", "# >>> crucible >>>\n# <<< crucible <<<\n"},
		{"x", "# >>> crucible >>>\na\n# <<< crucible <<<\n"},
		{"x\r\n", "# >>> crucible >>>\n# <<< crucible <<<\n"},
		{"a\nb", "# >>> crucible >>>\n  alias a='crucible run a'\n# <<< crucible <<<\n"},
	}
	for _, seed := range seeds {
		f.Add([]byte(seed.content), []byte(seed.block))
	}

	f.Fuzz(func(t *testing.T, content, block []byte) {
		// The property only covers content without a block and blocks that
		// are exactly one marked block.
		if HasBlock(content) {
			t.Skip()
		}
		if len(block) == 0 || !HasBlock(block) {
			t.Skip()
		}
		rest, err := RemoveBlock(block)
		if err != nil || len(rest) != 0 {
			t.Skip()
		}
		applied, err := ApplyBlock(content, string(block))
		if err != nil {
			// Malformed marker sequences in content are rejected by design.
			t.Skip()
		}
		got, err := RemoveBlock(applied)
		if err != nil {
			t.Fatalf("RemoveBlock after ApplyBlock: %v", err)
		}
		want := append([]byte(nil), content...)
		if !bytes.Equal(got, want) {
			t.Fatalf("round trip failed: content %q, block %q, got %q, want %q", content, block, got, want)
		}
	})
}

func ExampleAliasBlock() {
	block, err := AliasBlock([]string{"claude", "hermes"})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Print(block)
	// Output:
	// # >>> crucible >>>
	// alias claude='crucible run claude'
	// alias hermes='crucible run hermes'
	// # <<< crucible <<<
}

func TestBashrcSourcesAliases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		rc   string
		want bool
	}{
		{"plain dot", ". ~/.bash_aliases\n", true},
		{"source", "source ~/.bash_aliases\n", true},
		{"guarded and", "[ -f ~/.bash_aliases ] && . ~/.bash_aliases\n", true},
		{"debian block", "if [ -f ~/.bash_aliases ]; then\n    . ~/.bash_aliases\nfi\n", true},
		{"debian one line", "if [ -f ~/.bash_aliases ]; then . ~/.bash_aliases; fi\n", true},
		{"home variable", ". $HOME/.bash_aliases\n", true},
		{"quoted home", "source \"$HOME/.bash_aliases\"\n", true},
		{"braced home", "source \"${HOME}/.bash_aliases\"\n", true},
		{"guarded home", "[ -f \"$HOME/.bash_aliases\" ] && source \"$HOME/.bash_aliases\"\n", true},
		{"commented hash", "# . ~/.bash_aliases\n", false},
		{"commented indented", "   # source ~/.bash_aliases\n", false},
		{"inline comment", "echo hi # . ~/.bash_aliases\n", false},
		{"other file", ". ~/.profile\n", false},
		{"source without path", "source\n", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := BashrcSourcesAliases([]byte(tt.rc)); got != tt.want {
				t.Errorf("BashrcSourcesAliases(%q) = %v, want %v", tt.rc, got, tt.want)
			}
		})
	}
}

func TestBashAliasTarget(t *testing.T) {
	t.Parallel()
	home := "/home/tester"
	if got := BashAliasTarget(home, []byte("source ~/.bash_aliases\n")); got != home+"/.bash_aliases" {
		t.Errorf("BashAliasTarget sourcing = %q", got)
	}
	if got := BashAliasTarget(home, []byte("export PATH=/bin\n")); got != home+"/.bashrc" {
		t.Errorf("BashAliasTarget plain = %q", got)
	}
	if got := BashAliasTarget(home, []byte("# . ~/.bash_aliases\n")); got != home+"/.bashrc" {
		t.Errorf("BashAliasTarget commented = %q", got)
	}
}
