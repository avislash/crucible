//go:build e2e

package gw

import "net/url"

// SetUpstreamForTest points the gateway at upstream instead of Anthropic.
//
// It exists only so the cross-package end-to-end tests in internal/e2e can
// replay a local fake Anthropic capture instead of contacting the real
// upstream. It is deliberately not a Config field: the shipped gateway must
// never be able to send a sign-in token anywhere but api.anthropic.com.
// Production code never calls it.
func SetUpstreamForTest(s *Server, upstream *url.URL) {
	if s == nil || upstream == nil {
		return
	}
	s.upstream = upstream
}
