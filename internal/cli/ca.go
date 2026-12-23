package cli

import (
	"context"
	"fmt"
	"net/url"

	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
)

// caDirFor returns the CA folder for a harness environment.
func caDirFor(env harness.Env) string {
	return env.CADir()
}

// caCertPathFor returns the absolute CA certificate path for a harness
// environment.
func caCertPathFor(env harness.Env) string {
	return env.CACertPath()
}

// proxyURLFor returns the loopback proxy URL Claude Code should use.
func proxyURLFor(relayPort int) string {
	return fmt.Sprintf("http://127.0.0.1:%d", relayPort)
}

// proxyRouteKeys returns the three env keys written for proxy route mode.
func proxyRouteKeys(relayPort int, caCertPath string) map[string]string {
	return harness.Answers{
		RouteMode: harness.ProxyRouteMode,
		ProxyURL:  proxyURLFor(relayPort),
		CAPath:    caCertPath,
	}.RouteKeys()
}

// defaultRelayProbe is the real CONNECT-and-TLS probe gate: it asks the relay
// for CONNECT api.anthropic.com:443 and verifies the TLS handshake against the
// exact CA certificate file named. That also proves the name constraints and
// ALPN are in effect.
func defaultRelayProbe(ctx context.Context, relayBase, caCertPath string) error {
	u, err := url.Parse(relayBase)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid relay address %q", relayBase)
	}
	return relay.ProbeCONNECTWithCertFile(ctx, u.Host, caCertPath)
}
