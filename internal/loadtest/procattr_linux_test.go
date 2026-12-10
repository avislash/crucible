//go:build linux

package loadtest

import (
	"syscall"
	"testing"
)

// TestChildSysProcAttr checks that the service child is killed if the load tool
// dies, so a killed run does not leave a service behind.
func TestChildSysProcAttr(t *testing.T) {
	attr := childSysProcAttr()
	if attr == nil {
		t.Fatal("childSysProcAttr returned nil on Linux")
	}
	if attr.Pdeathsig != syscall.SIGKILL {
		t.Errorf("Pdeathsig = %v, want SIGKILL", attr.Pdeathsig)
	}
}
