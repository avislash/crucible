// Package hubsetup implements the mechanics of `crucible init server` and
// `crucible server status`: where a hub install keeps its files, how the
// non-secret answers are saved, how .env and compose.yaml are rendered, how
// secrets are read and generated, and the small Docker and HTTP interfaces
// those commands need.
//
// It never looks up the real home folder, never runs Docker itself (that is
// the Docker interface's job) and never prints a secret. Every path is passed
// in, so tests run against temporary folders and fakes.
package hubsetup
