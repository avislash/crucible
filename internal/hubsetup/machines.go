package hubsetup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// MachineEntry is one row of `crucible server machine list --format json`. It
// mirrors the fields the hub prints; times are RFC 3339 (or null when unset).
type MachineEntry struct {
	Name       string     `json:"name"`
	Machine    string     `json:"machine"`
	PairedAt   *time.Time `json:"paired_at"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	Revoked    bool       `json:"revoked"`
	Internal   bool       `json:"internal"`
}

// ParseMachineList decodes the JSON array printed by
// `crucible server machine list --format json`. Empty output is treated as an
// empty list so a command that printed nothing is not reported as a parse
// failure.
func ParseMachineList(output []byte) ([]MachineEntry, error) {
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var entries []MachineEntry
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, fmt.Errorf("hubsetup: decode machine list: %w", err)
	}
	return entries, nil
}

// CountWorkMachines counts the user's paired machines: paired, not revoked and
// not an internal hub service such as the gateway.
func CountWorkMachines(entries []MachineEntry) int {
	count := 0
	for _, entry := range entries {
		if entry.Revoked || entry.Internal {
			continue
		}
		count++
	}
	return count
}

// CountInternalServices counts the internal hub service machines that are still
// active.
func CountInternalServices(entries []MachineEntry) int {
	count := 0
	for _, entry := range entries {
		if entry.Internal && !entry.Revoked {
			count++
		}
	}
	return count
}
