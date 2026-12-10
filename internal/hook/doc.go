// Package hook implements the hidden `crucible hook` command. It reads a
// harness hook payload from stdin, reports it to the local service over the
// events socket, and always exits successfully and silently (fail open).
//
// It also defines the events socket wire format, which the service and the
// `crucible events --follow` client share.
//
// The hook keeps its input to MaxInput (16 MiB) and writes the raw payload
// directly into the frame, so a large hook cannot dominate memory. Go runtime
// fatal errors (out of memory, thread exhaustion) still bypass recover: the
// runtime prints a stack trace to stderr and exits 2, and exit 2 blocks the
// action in Claude Code. The installed hook entry must therefore discard stdout
// and stderr and force exit 0; internal/harness writes that installation code.
// This package deliberately does not install hooks.
//
// Known limitation: hooks around 15 MiB and larger may not finish reading stdin
// within the 25 ms deadline. The hook then exits 0 without sending, and the
// service never sees that event. When the hook does send a truncated payload,
// the service logs the truncation and queues a minimal event if it can read the
// top-level session and hook name; a hook that times out before sending leaves
// no trace. The service-side log is enough for now.
package hook
