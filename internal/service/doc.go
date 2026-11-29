// Package service implements the local background service. It answers start
// requests on a Unix socket under the per-user runtime folder, names sessions,
// and starts one session holder process per session. Holders own the PTYs, so
// stopping the service never stops a running harness.
package service
