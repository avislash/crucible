//go:build !unix

package cli

import "io/fs"

// fileOwnerIsCurrentUser is not checkable on platforms without Unix UIDs.
func fileOwnerIsCurrentUser(fs.FileInfo) bool { return true }
