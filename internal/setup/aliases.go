package setup

import (
	"bytes"
	"fmt"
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

// AliasBlock returns the shell block that routes each harness through
// crucible, for example:
//
//	# >>> crucible >>>
//	if [[ $- == *i* ]]; then
//	  alias claude='crucible run claude'
//	  alias hermes='crucible run hermes'
//	fi
//	# <<< crucible <<<
//
// The block ends with a newline and works unchanged in bash and zsh. The
// guard keeps it interactive-only, so a harness's non-interactive tool shell
// never sees the aliases.
//
// Each harness name must match ^[a-z][a-z0-9_-]*$; any other name is an
// error. Duplicate names are ignored. An empty list is an error: a block with
// no aliases would leave an empty if-body, which is a shell syntax error;
// callers that remove the last harness should call RemoveBlock instead.
func AliasBlock(harnesses []string) (string, error) {
	if len(harnesses) == 0 {
		return "", fmt.Errorf("setup: no harnesses given; use RemoveBlock to remove the alias block")
	}

	seen := make(map[string]struct{}, len(harnesses))
	var b strings.Builder
	b.WriteString(blockStartMarker + "\n")
	b.WriteString("if [[ $- == *i* ]]; then\n")
	for _, harness := range harnesses {
		if !harnessNamePattern.MatchString(harness) {
			return "", fmt.Errorf("setup: invalid harness name %q: must match %s", harness, harnessNamePattern)
		}
		if _, ok := seen[harness]; ok {
			continue
		}
		seen[harness] = struct{}{}
		b.WriteString("  alias " + harness + "='crucible run " + harness + "'\n")
	}
	b.WriteString("fi\n")
	b.WriteString(blockEndMarker + "\n")
	return b.String(), nil
}

// ApplyBlock returns content with block installed. If content already holds
// exactly one marked block, that block is replaced in place and nothing else
// changes. Otherwise block is appended after a blank separator line: if
// content is empty the result is just block; otherwise a missing final newline
// is added, then one separator newline, then block. The block therefore always
// starts on a line of its own, separated from the user's last line.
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
	out := make([]byte, 0, len(content)+2+len(block))
	out = append(out, content...)
	if content[len(content)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, '\n')
	out = append(out, block...)
	return out, nil
}

// RemoveBlock returns content with crucible's marked block removed: from the
// start marker line through the end marker line and its newline. It also
// removes the line immediately before the start marker when that line is
// empty, meaning the two bytes before the marker are "\n\n" (or the marker is
// at offset 1 after a lone "\n"). A non-empty preceding line is kept, so
// removing a block never joins two of the user's lines. Everything outside the
// markers is returned unchanged. If there is no block, content is returned as
// is.
//
// Malformed content (an unmatched marker or more than one block) is an error.
// For content that is empty or ends in a newline, ApplyBlock followed by
// RemoveBlock restores the original bytes exactly. For content without a final
// newline, the result is the original content plus one newline, because
// ApplyBlock had to add one.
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
