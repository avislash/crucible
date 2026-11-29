// Package setup implements the pieces that install crucible on a machine:
// the interactive-only shell alias block, previewed file changes with
// backups, and the systemd user unit and launchd job that run the local
// service.
//
// Every function takes explicit paths. The package never looks up the real
// home directory, edits a real rc file, or touches systemd or launchd on its
// own; callers decide what to read and write, and the tests use temporary
// directories.
package setup
