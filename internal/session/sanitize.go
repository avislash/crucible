package session

import (
	"strings"
	"unicode"
)

// Sanitize replaces control characters and other non-printable runes with '?'
// so a session name, folder name or captured diagnostic cannot inject terminal
// escape sequences or break a one-line message.
func Sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}
