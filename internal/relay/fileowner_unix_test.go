//go:build unix

package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCARejectsKeyOwnedByAnotherUser(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	mustCA(t, dir)

	previous := effectiveUID
	t.Cleanup(func() { effectiveUID = previous })
	effectiveUID = func() int { return os.Geteuid() + 1 }

	for _, load := range []struct {
		name string
		call func(string) (*CA, error)
	}{
		{"LoadCA", LoadCA},
		{"LoadOrCreateCA", LoadOrCreateCA},
	} {
		t.Run(load.name, func(t *testing.T) {
			_, err := load.call(dir)
			if err == nil {
				t.Fatalf("%s accepted a CA key owned by another user", load.name)
			}
			if !strings.Contains(err.Error(), "owned by uid") {
				t.Errorf("%s error = %q, want an owner refusal", load.name, err)
			}
		})
	}
}
