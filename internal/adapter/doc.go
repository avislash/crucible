// Package adapter contains harness adapters. Each adapter maps one harness's
// native observations, such as Claude Code hook payloads, to crucible events.
// Adapters are pure: they perform no I/O and can be tested in isolation.
package adapter
