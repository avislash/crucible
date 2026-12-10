//go:build !linux && !darwin

package hook

import "github.com/avislash/crucible/internal/ancestry"

// Ancestors returns no ancestors on platforms without a process-tree lookup.
func Ancestors() []ancestry.Ancestor {
	return nil
}
