package cli

import (
	"context"
	"fmt"

	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/unit"
)

// relayGateDeps are the facts the routing gate checks. It is shared by
// `init client`, `harness add claude` and `route claude on` so all three
// refuse to write routing unless the relay is actually working.
type relayGateDeps struct {
	Env      harness.Env
	Platform unit.Platform
	Manager  unit.Manager
	// RelayProbe is the real CONNECT-and-TLS probe. Tests may set RelayTest
	// instead as a simpler fake.
	RelayProbe func(ctx context.Context, relayBase, caCertPath string) error
	RelayTest  func(ctx context.Context, relayBase string) error
}

// checkRelayGate reports nil only when the service unit files are installed,
// the service unit or (on Linux) its socket-activation socket is active, the
// constrained CA exists, and the real CONNECT-and-TLS probe against the relay
// succeeds. The probe is the real proof: it starts the service through the
// socket when only the socket is active and verifies the in-memory leaf with the
// crucible CA and ALPN http/1.1.
func checkRelayGate(ctx context.Context, deps relayGateDeps, relayPort int) error {
	if relayPort < 1 || relayPort > 65535 {
		return fmt.Errorf("the local relay port %d is not configured", relayPort)
	}
	if !unit.Supported(deps.Platform) {
		return fmt.Errorf("the local relay is not supported on %s", deps.Platform)
	}

	configHome := configHomeFor(deps.Env)
	files, err := unit.Files(deps.Platform, deps.Env.BinaryPath, relayPort, configHome, deps.Env.Home)
	if err != nil {
		return fmt.Errorf("the service unit files cannot be planned: %w", err)
	}
	for _, file := range files {
		_, exists, readErr := readOptional(file.Path)
		if readErr != nil {
			return fmt.Errorf("the service unit cannot be read: %w", readErr)
		}
		if !exists {
			return fmt.Errorf("the service unit %s is not installed", file.Path)
		}
	}

	units, err := unit.Units(deps.Platform, configHome, deps.Env.Home)
	if err != nil {
		return err
	}
	if deps.Manager == nil {
		return fmt.Errorf("the service manager is not configured")
	}
	active, err := deps.Manager.IsActive(ctx, units[len(units)-1])
	if err != nil {
		return fmt.Errorf("the service state cannot be checked: %w", err)
	}
	if !active && deps.Platform == unit.Linux && len(units) > 1 {
		// The relay is socket-activated: crucible.service stays inactive until
		// the first connection, while crucible.socket is active. The relay
		// probe below is the real proof and starts the service through it.
		socketActive, sockErr := deps.Manager.IsActive(ctx, units[0])
		if sockErr != nil {
			return fmt.Errorf("the relay socket state cannot be checked: %w", sockErr)
		}
		active = socketActive
	}
	if !active {
		if deps.Platform == unit.Linux {
			return fmt.Errorf("the service unit is not running; start the relay socket with: systemctl --user start crucible.socket")
		}
		return fmt.Errorf("the service unit is not running")
	}

	relayBase := fmt.Sprintf("http://127.0.0.1:%d", relayPort)
	if deps.RelayProbe == nil && deps.RelayTest == nil {
		return fmt.Errorf("the relay check is not configured")
	}
	// Ensure the CA exists before probing: the CONNECT probe verifies the
	// relay's in-memory leaf against it, and routing on always writes its
	// absolute path into Claude Code's settings.
	ca, caErr := relay.LoadOrCreateCA(caDirFor(deps.Env))
	if caErr != nil {
		return fmt.Errorf("the crucible CA is unavailable: %w", caErr)
	}
	if deps.RelayProbe != nil {
		if probeErr := deps.RelayProbe(ctx, relayBase, ca.CertPath()); probeErr != nil {
			return fmt.Errorf("the relay proxy at %s did not complete CONNECT + TLS: %w", relayBase, probeErr)
		}
		return nil
	}
	if err := deps.RelayTest(ctx, relayBase); err != nil {
		return fmt.Errorf("the relay at %s did not answer: %w", relayBase, err)
	}
	return nil
}
