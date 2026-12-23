package cli

import (
	"io"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func findSubcommand(t *testing.T, parent *cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, cmd := range parent.Commands() {
		if cmd.Name() == name {
			return cmd
		}
	}
	t.Fatalf("%s has no %q subcommand", parent.Name(), name)
	return nil
}

func TestServerGWCommandFlags(t *testing.T) {
	server := newServerCommand(io.Discard)
	gwCmd := findSubcommand(t, server, "gw")

	var names []string
	gwCmd.Flags().VisitAll(func(flag *pflag.Flag) {
		names = append(names, flag.Name)
	})
	sort.Strings(names)
	want := []string{"allow-non-loopback", "listen"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("gw flags = %v, want %v; the upstream must have no flag", names, want)
	}

	listen := gwCmd.Flags().Lookup("listen")
	if listen == nil {
		t.Fatal("gw has no --listen flag")
	}
	if listen.DefValue != defaultGWListen {
		t.Errorf("--listen default = %q, want %q", listen.DefValue, defaultGWListen)
	}
	if got := defaultGWListen; got != "127.0.0.1:8801" {
		t.Errorf("defaultGWListen = %q, want 127.0.0.1:8801", got)
	}
}

func TestServerGWRefusesNonLoopbackByDefault(t *testing.T) {
	code, _, stderr := run("server", "gw", "--listen", "0.0.0.0:8801")
	if code != 1 {
		t.Fatalf("Execute(server gw) = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "--allow-non-loopback") {
		t.Errorf("stderr = %q, want it to mention --allow-non-loopback", stderr)
	}
}

func TestServerGWRejectsInvalidListenAddress(t *testing.T) {
	code, _, stderr := run("server", "gw", "--listen", "not-an-address")
	if code != 1 {
		t.Fatalf("Execute(server gw) = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "invalid --listen") {
		t.Errorf("stderr = %q, want it to say the listen address is invalid", stderr)
	}
}
