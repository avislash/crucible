package loadtest

import (
	"fmt"
	"sync"
)

// orderTracker checks that per-session events arrive in the order they were
// sent. Each payload carries a monotonically increasing sequence number in its
// transcript_path marker, so a later event with a lower sequence for the same
// session is a reordering.
type orderTracker struct {
	mu         sync.Mutex
	last       map[string]int64
	sessions   map[string]struct{}
	checked    int64
	violations int64
	examples   []string
}

func newOrderTracker() *orderTracker {
	return &orderTracker{
		last:     make(map[string]int64),
		sessions: make(map[string]struct{}),
	}
}

// add records one delivered event. Duplicates must be filtered out by the
// caller; a repeated sequence would otherwise look like a reordering.
func (o *orderTracker) add(session string, seq int64) {
	if session == "" || seq <= 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	o.checked++
	o.sessions[session] = struct{}{}
	last, seen := o.last[session]
	if seen && seq <= last {
		o.violations++
		if len(o.examples) < 5 {
			o.examples = append(o.examples,
				fmt.Sprintf("session %s: seq %d after seq %d", session, seq, last))
		}
		return
	}
	o.last[session] = seq
}

func (o *orderTracker) result() OrderResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	examples := append([]string(nil), o.examples...)
	return OrderResult{
		Checked:    o.checked,
		Sessions:   len(o.sessions),
		Violations: o.violations,
		OK:         o.violations == 0,
		Examples:   examples,
	}
}
