//go:build e2e

package relay

import "net/url"

// SetDirectURLForTest replaces the direct upstream used when the hub is
// unreachable.
//
// It exists only so the cross-package end-to-end tests in internal/e2e can
// observe the fallback route without contacting Anthropic. It is deliberately
// not a Config field: the shipped relay must never send a sign-in token
// anywhere but api.anthropic.com. Production code never calls it.
func SetDirectURLForTest(s *Server, direct *url.URL) {
	if s == nil || direct == nil {
		return
	}
	s.directURL = direct
}
