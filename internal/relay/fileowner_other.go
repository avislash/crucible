//go:build !unix

package relay

import "io/fs"

// checkCAKeyOwner is skipped on platforms without Unix UIDs, matching the
// token file rules.
func checkCAKeyOwner(string, fs.FileInfo) error { return nil }
