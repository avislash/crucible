package hook

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMainRecoversPanics(t *testing.T) {
	original := testPanic
	testPanic = func() { panic("test panic") }
	t.Cleanup(func() { testPanic = original })

	// If the recover in Main were removed, this call would panic and the test
	// would fail instead of returning.
	Main()
}

func TestDeadlineIsWithinBudget(t *testing.T) {
	if Deadline > 25*time.Millisecond {
		t.Errorf("Deadline = %v, want at most 25 ms (50 ms must fail)", Deadline)
	}
}

func TestReadInputUnderCap(t *testing.T) {
	data, truncated, err := ReadInput(strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("ReadInput: %v", err)
	}
	if string(data) != "hello" || truncated {
		t.Errorf("ReadInput = (%q, %v), want (hello, false)", data, truncated)
	}
}

func TestReadInputExactlyCap(t *testing.T) {
	data, truncated, err := ReadInput(bytes.NewReader(bytes.Repeat([]byte("x"), MaxInput)))
	if err != nil {
		t.Fatalf("ReadInput: %v", err)
	}
	if len(data) != MaxInput || truncated {
		t.Errorf("ReadInput returned %d bytes truncated=%v, want %d false", len(data), truncated, MaxInput)
	}
}

func TestReadInputOverCap(t *testing.T) {
	data, truncated, err := ReadInput(bytes.NewReader(bytes.Repeat([]byte("x"), MaxInput+1)))
	if err != nil {
		t.Fatalf("ReadInput: %v", err)
	}
	if len(data) != MaxInput {
		t.Errorf("ReadInput returned %d bytes, want %d", len(data), MaxInput)
	}
	if !truncated {
		t.Error("ReadInput did not report truncation")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestReadInputReturnsReadErrors(t *testing.T) {
	if _, _, err := ReadInput(failingReader{}); err == nil {
		t.Error("ReadInput hid a read error")
	}
}
