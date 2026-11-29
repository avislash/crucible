package session

import (
	"errors"
	"testing"
)

func TestAttachDetachesOnInputEOF(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)

	v.out.waitFor(t, "ID "+spec.ID, testTimeout)
	v.in.close()

	res := v.wait(t, testTimeout)
	if !errors.Is(res.err, ErrDetached) {
		t.Fatalf("Attach after input EOF returned (%d, %v), want ErrDetached", res.code, res.err)
	}
}
