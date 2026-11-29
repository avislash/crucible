package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/session"
)

// newLsCommand returns the ls subcommand.
func newLsCommand(out io.Writer) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List running sessions",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			runtimeDir, err := session.RuntimeDir()
			if err != nil {
				return err
			}
			metas, err := session.List(runtimeDir)
			if err != nil {
				return err
			}

			if asJSON {
				if metas == nil {
					metas = []session.Meta{}
				}
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(metas)
			}

			now := time.Now()
			for _, meta := range metas {
				_, err := fmt.Fprintf(out, "%s · %s · %s\n",
					sanitize(meta.Name), sanitize(filepath.Base(meta.Dir)), formatAge(now.Sub(meta.Started)))
				if err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print session metadata as JSON")
	return cmd
}

// sanitize replaces control characters and other non-printable runes with '?'
// so a name or folder name cannot inject terminal escape sequences or break
// the one-line listing. The JSON output keeps the original strings.
func sanitize(s string) string {
	return session.Sanitize(s)
}

// formatAge renders a session age as 45s, 12m, 2h or 3d.
func formatAge(age time.Duration) string {
	if age < 0 {
		age = 0
	}
	seconds := int(age / time.Second)
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 60*60:
		return fmt.Sprintf("%dm", seconds/60)
	case seconds < 24*60*60:
		return fmt.Sprintf("%dh", seconds/60/60)
	default:
		return fmt.Sprintf("%dd", seconds/24/60/60)
	}
}
