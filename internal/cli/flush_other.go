//go:build !linux && !darwin

package cli

// flushTerminalInput is a no-op on platforms without a known terminal input
// flush ioctl.
func flushTerminalInput(int) {}
