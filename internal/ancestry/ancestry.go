// Package ancestry describes the process ancestry a hook observed. It is kept
// separate from the harness adapter so that collecting ancestors does not pull
// the event format and its converter into the hook process.
package ancestry

// Ancestor is one process in the hook's ancestry, nearest first.
type Ancestor struct {
	PID     int    `json:"pid"`
	Command string `json:"command"`
}
