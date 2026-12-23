package setup

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// The marker lines delimit crucible's block in an rc file. Everything
// outside them belongs to the user and is never touched.
const (
	blockStartMarker = "# >>> crucible >>>"
	blockEndMarker   = "# <<< crucible <<<"
)

// harnessNamePattern is the only shape of harness name accepted in an alias
// line, so a name can never inject shell syntax.
var harnessNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// AliasBlock returns the plain shell block that routes each harness through
// crucible, for example:
//
//	# >>> crucible >>>
//	alias claude='crucible run claude'
//	alias hermes='crucible run hermes'
//	# <<< crucible <<<
//
// The block ends with a newline and works unchanged in bash and zsh. It has no
// interactive guard (owner decision 2026-12-15): the alias loads exactly where
// the user's other aliases load and nowhere else, so crucible does not change
// how harness tool shells behave. For Claude Code, the standard Ubuntu
// ~/.bashrc interactive guard already stops the block from being seen by its
// non-interactive Bash tool.
//
// Each harness name must match ^[a-z][a-z0-9_-]*$; any other name is an
// error. Duplicate names are ignored. An empty list is an error: callers that
// remove the last harness should call RemoveBlock instead.
func AliasBlock(harnesses []string) (string, error) {
	if len(harnesses) == 0 {
		return "", fmt.Errorf("setup: no harnesses given; use RemoveBlock to remove the alias block")
	}

	seen := make(map[string]struct{}, len(harnesses))
	var b strings.Builder
	b.WriteString(blockStartMarker + "\n")
	for _, harness := range harnesses {
		if !harnessNamePattern.MatchString(harness) {
			return "", fmt.Errorf("setup: invalid harness name %q: must match %s", harness, harnessNamePattern)
		}
		if _, ok := seen[harness]; ok {
			continue
		}
		seen[harness] = struct{}{}
		b.WriteString("alias " + harness + "='crucible run " + harness + "'\n")
	}
	b.WriteString(blockEndMarker + "\n")
	return b.String(), nil
}

// BashAliasTarget returns the file bash aliases should be written to for home,
// given the content of the user's ~/.bashrc: ~/.bash_aliases when bashrc
// sources it, otherwise ~/.bashrc.
func BashAliasTarget(home string, bashrc []byte) string {
	if BashrcSourcesAliases(bashrc) {
		return filepath.Join(home, ".bash_aliases")
	}
	return filepath.Join(home, ".bashrc")
}

// BashrcSourcesAliases reports whether bashrc contains an active (uncommented)
// command that sources ~/.bash_aliases. It recognizes the common forms:
//
//	. ~/.bash_aliases
//	source ~/.bash_aliases
//	[ -f ~/.bash_aliases ] && . ~/.bash_aliases
//	if [ -f ~/.bash_aliases ]; then . ~/.bash_aliases; fi
//
// and the same forms using $HOME or "$HOME" and ${HOME}.
func BashrcSourcesAliases(bashrc []byte) bool {
	for _, raw := range strings.Split(string(bashrc), "\n") {
		line := stripShellComment(raw)
		if strings.TrimSpace(line) == "" {
			continue
		}
		words := shellWords(line)
		for i := 0; i+1 < len(words); i++ {
			if words[i] != "." && words[i] != "source" {
				continue
			}
			if isBashAliasesPath(words[i+1]) {
				return true
			}
		}
	}
	return false
}

// stripShellComment removes an unquoted shell comment from line.
func stripShellComment(line string) string {
	var quote rune
	escaped := false
	for i, r := range line {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case '#':
			return line[:i]
		}
	}
	return line
}

// shellWords splits one shell command line into words, dropping quotes and
// treating ; & | and parentheses as separators. It is only used to recognize
// simple source lines in a user's bashrc, never to execute anything.
func shellWords(line string) []string {
	var words []string
	var b strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if b.Len() > 0 {
			words = append(words, b.String())
			b.Reset()
		}
	}
	for _, r := range line {
		if escaped {
			b.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				b.WriteRune(r)
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case ' ', '\t', '\r', '\n', ';', '&', '|', '(', ')':
			flush()
		default:
			b.WriteRune(r)
		}
	}
	flush()
	return words
}

// isBashAliasesPath reports whether a shell word names ~/.bash_aliases in one
// of the common spellings.
func isBashAliasesPath(word string) bool {
	switch word {
	case "~/.bash_aliases", "$HOME/.bash_aliases", "${HOME}/.bash_aliases":
		return true
	default:
		return false
	}
}

// ApplyBlock returns content with block installed. If content already holds
// exactly one marked block, that block is replaced in place and nothing else
// changes. Otherwise block is appended on a line of its own: an empty file
// becomes just block; a file ending in a newline gets a blank separator line
// before the block; a file without a final newline gets one newline to start
// the block on its own line. That one newline is removed again by RemoveBlock,
// so removing the block restores the file byte for byte even when the original
// had no final newline.
//
// block should be a complete block ending with a newline, as AliasBlock
// returns. Malformed content (a start marker without an end marker, an end
// marker without a start marker, or more than one block) is an error rather
// than a guess.
func ApplyBlock(content []byte, block string) ([]byte, error) {
	start, end, found, err := findBlock(content)
	if err != nil {
		return nil, err
	}
	if found {
		out := make([]byte, 0, len(content)-(end-start)+len(block))
		out = append(out, content[:start]...)
		out = append(out, block...)
		out = append(out, content[end:]...)
		return out, nil
	}
	if len(content) == 0 {
		return []byte(block), nil
	}
	out := make([]byte, 0, len(content)+1+len(block))
	out = append(out, content...)
	out = append(out, '\n')
	out = append(out, block...)
	return out, nil
}

// RemoveBlock returns content with crucible's marked block removed: from the
// start marker line through the end marker line and its newline. It also
// removes the line immediately before the start marker when that line is a
// blank separator, meaning the two bytes before the marker are "\n\n" (or the
// marker is at offset 1 after a lone "\n"). When the block sits at the end of
// the file and is preceded by a single newline, that newline is removed too:
// it is the one ApplyBlock added to start the block after a file without a
// final newline. A preceding line in the middle of the file is kept, so
// removing a block never joins two of the user's lines. Everything outside the
// markers is returned unchanged. If there is no block, content is returned as
// is.
//
// Malformed content (an unmatched marker or more than one block) is an error.
// ApplyBlock followed by RemoveBlock restores the original bytes exactly,
// including files without a final newline.
func RemoveBlock(content []byte) ([]byte, error) {
	start, end, found, err := findBlock(content)
	if err != nil {
		return nil, err
	}
	if !found {
		return content, nil
	}
	if start >= 2 && content[start-1] == '\n' && content[start-2] == '\n' {
		// Remove the empty separator line, keeping the user's final newline.
		start--
	} else if start >= 1 && content[start-1] == '\n' && end == len(content) {
		// The block is at the end after a single newline: ApplyBlock added
		// that newline when the original file had no final newline.
		start--
	} else if start == 1 && content[0] == '\n' {
		// The block sits after a lone newline, which is an empty first line.
		start = 0
	}
	out := make([]byte, 0, len(content)-(end-start))
	out = append(out, content[:start]...)
	out = append(out, content[end:]...)
	return out, nil
}

// HasBlock reports whether content holds exactly one complete crucible block.
// It returns false for content with no block and for malformed marker
// sequences, which ApplyBlock and RemoveBlock reject with an error.
func HasBlock(content []byte) bool {
	_, _, found, err := findBlock(content)
	return err == nil && found
}

// markerLine is one line of content that matches a block marker. end is the
// offset just past the line's terminating newline, if any.
type markerLine struct {
	start, end, number int
}

// findBlock locates the single marked block in content. found is false when
// there are no markers at all.
func findBlock(content []byte) (start, end int, found bool, err error) {
	starts, ends := scanMarkers(content)
	switch {
	case len(starts) == 0 && len(ends) == 0:
		return 0, 0, false, nil
	case len(starts) > 1 || len(ends) > 1:
		return 0, 0, false, fmt.Errorf(
			"setup: found %d crucible start markers and %d end markers; expected at most one block",
			len(starts), len(ends))
	case len(starts) == 1 && len(ends) == 0:
		return 0, 0, false, fmt.Errorf(
			"setup: crucible start marker on line %d has no matching end marker", starts[0].number)
	case len(starts) == 0 && len(ends) == 1:
		return 0, 0, false, fmt.Errorf(
			"setup: crucible end marker on line %d has no matching start marker", ends[0].number)
	}

	startLine, endLine := starts[0], ends[0]
	if endLine.start < startLine.start {
		return 0, 0, false, fmt.Errorf(
			"setup: crucible end marker on line %d comes before the start marker on line %d",
			endLine.number, startLine.number)
	}
	return startLine.start, endLine.end, true, nil
}

// scanMarkers returns the start-marker and end-marker lines in content. Lines
// are compared after dropping a trailing newline and an optional carriage
// return, so a block installed in a CRLF file is still recognized.
func scanMarkers(content []byte) (starts, ends []markerLine) {
	for pos, number := 0, 1; ; number++ {
		lineEnd := len(content)
		if nl := bytes.IndexByte(content[pos:], '\n'); nl >= 0 {
			lineEnd = pos + nl + 1
		}
		text := bytes.TrimSuffix(content[pos:lineEnd], []byte("\n"))
		text = bytes.TrimSuffix(text, []byte("\r"))
		switch string(text) {
		case blockStartMarker:
			starts = append(starts, markerLine{start: pos, end: lineEnd, number: number})
		case blockEndMarker:
			ends = append(ends, markerLine{start: pos, end: lineEnd, number: number})
		}
		if lineEnd >= len(content) {
			return starts, ends
		}
		pos = lineEnd
	}
}
