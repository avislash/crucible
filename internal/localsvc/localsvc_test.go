package localsvc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunOpensOutboxAndStops checks the shared wiring: Run opens the outbox at
// the configured path, starts the service on the configured runtime dir, and
// returns when the context is cancelled.
func TestRunOpensOutboxAndStops(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	outboxPath := filepath.Join(dir, "outbox.db")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var log bytes.Buffer
	if err := Run(ctx, Config{RuntimeDir: runtimeDir, OutboxPath: outboxPath, Log: &log}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(outboxPath); err != nil {
		t.Fatalf("outbox was not created: %v", err)
	}
	if !strings.Contains(log.String(), "listening on") {
		t.Errorf("service did not log that it started:\n%s", log.String())
	}
}

// TestRunKeepsHostingWhenOutboxUnavailable checks the fail-open storage path:
// a bad outbox path is reported and the service still runs with the discard
// sink, so hosting never depends on the outbox.
func TestRunKeepsHostingWhenOutboxUnavailable(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	// A path under a regular file cannot be opened as a database.
	outboxPath := filepath.Join(blocker, "outbox.db")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var log bytes.Buffer
	if err := Run(ctx, Config{RuntimeDir: runtimeDir, OutboxPath: outboxPath, Log: &log}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(log.String(), "outbox unavailable") {
		t.Errorf("missing outbox-unavailable line:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "listening on") {
		t.Errorf("service did not run without an outbox:\n%s", log.String())
	}
}
