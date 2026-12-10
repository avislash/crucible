package event

import (
	"crypto/rand"
	"errors"
	"testing"

	"github.com/oklog/ulid/v2"
)

func TestNewIDBetween(t *testing.T) {
	prev := idPrefix + ulid.MustNew(1000, rand.Reader).String()
	next := idPrefix + ulid.MustNew(2000, rand.Reader).String()

	between, err := NewIDBetween(prev, next, nil)
	if err != nil {
		t.Fatalf("NewIDBetween: %v", err)
	}
	if prev >= between || between >= next {
		t.Errorf("between = %q, want strictly between %q and %q", between, prev, next)
	}

	lower, err := parseEventULID(prev)
	if err != nil {
		t.Fatalf("parse prev: %v", err)
	}
	excludedULID, _ := incULID(lower)
	excluded := map[string]struct{}{idPrefix + excludedULID.String(): {}}
	between, err = NewIDBetween(prev, next, excluded)
	if err != nil {
		t.Fatalf("NewIDBetween with excluded: %v", err)
	}
	if _, ok := excluded[between]; ok {
		t.Errorf("NewIDBetween returned the excluded ID %q", between)
	}
	if prev >= between || between >= next {
		t.Errorf("between = %q, want strictly between %q and %q", between, prev, next)
	}

	if _, err := NewIDBetween(prev, idPrefix+excludedULID.String(), nil); !errors.Is(err, ErrNoRoom) {
		t.Errorf("NewIDBetween(adjacent) = %v, want ErrNoRoom", err)
	}

	after, err := NewIDBetween(prev, "", nil)
	if err != nil || after <= prev {
		t.Errorf("NewIDBetween(prev, empty) = %q, %v; want an ID after %q", after, err, prev)
	}
	before, err := NewIDBetween("", next, nil)
	if err != nil || before >= next {
		t.Errorf("NewIDBetween(empty, next) = %q, %v; want an ID before %q", before, err, next)
	}
}
