// Package harness installs and removes a harness's integration with crucible.
//
// Each harness is represented by an Adapter. An adapter plans the file edits
// (as setup.Change values) and describes the saved record that lets crucible
// undo them later; the CLI only previews, confirms and applies the plan. The
// package performs no I/O on its own except reading and writing the paths it
// is given, so tests always use temporary folders and never touch a real home
// directory.
//
// The saved state lives in $XDG_CONFIG_HOME/crucible/harnesses.json (default
// ~/.config/crucible/harnesses.json, also on macOS, matching setup.md). It is
// versioned, 0600 inside a 0700 folder, and written atomically. Backups made
// while applying a change go to $XDG_CONFIG_HOME/crucible/backups through
// setup.Apply.
//
// Only the Claude Code adapter exists so far.
package harness
