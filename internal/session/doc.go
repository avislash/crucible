// Package session hosts harness processes on pseudo-terminals and lets
// terminals attach to them.
//
// A holder (Host) owns one PTY, the harness running on it, a replay buffer
// and one Unix socket under the per-user runtime folder. Views (Attach)
// connect to that socket, send input and terminal sizes, and receive output
// and the harness exit code. A view can detach without stopping the harness,
// and a later view replays the recent output. The package does not touch
// terminal modes, print anything, or read configuration; callers (the CLI)
// handle raw mode, signals and presentation.
package session
