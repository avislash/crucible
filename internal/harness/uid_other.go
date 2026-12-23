//go:build !unix

package harness

// currentUID returns -1 on platforms without a Unix user ID, so no /run/user
// folder is added to the temporary list.
func currentUID() int {
	return -1
}
