package event

import (
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"
)

// idPrefix marks event identifiers.
const idPrefix = "evt_"

// ErrNoRoom is returned when there is no unused event ID strictly between the
// requested neighbours.
var ErrNoRoom = errors.New("event: no event ID available between neighbours")

// NewID returns a new event ID: "evt_" followed by a ULID. ulid.Make is safe
// for concurrent use and its entropy is monotonic within a process, so IDs
// generated here are unique and ordered by generation time.
func NewID() string {
	return idPrefix + ulid.Make().String()
}

// NewIDBetween returns an unused event ID strictly between prev and next.
// Empty prev or next means that side is unbounded. IDs in excluded are never
// returned. It returns ErrNoRoom when every value in the interval is excluded
// or the interval is empty.
func NewIDBetween(prev, next string, excluded map[string]struct{}) (string, error) {
	var lower, upper *ulid.ULID
	if prev != "" {
		u, err := parseEventULID(prev)
		if err != nil {
			return "", err
		}
		lower = &u
	}
	if next != "" {
		u, err := parseEventULID(next)
		if err != nil {
			return "", err
		}
		upper = &u
	}
	if lower == nil && upper == nil {
		return NewID(), nil
	}

	free := func(u ulid.ULID) bool {
		_, found := excluded[idPrefix+u.String()]
		return !found
	}

	if lower == nil {
		candidate, ok := decULID(*upper)
		for ok {
			if free(candidate) {
				return idPrefix + candidate.String(), nil
			}
			candidate, ok = decULID(candidate)
		}
		return "", ErrNoRoom
	}
	if upper == nil {
		candidate, ok := incULID(*lower)
		for ok {
			if free(candidate) {
				return idPrefix + candidate.String(), nil
			}
			candidate, ok = incULID(candidate)
		}
		return "", ErrNoRoom
	}

	// Both bounds: walk up from prev, then down from next. The interval may
	// contain many excluded IDs (the events a trim is replacing).
	candidate, ok := incULID(*lower)
	for ok && candidate.Compare(*upper) < 0 {
		if free(candidate) {
			return idPrefix + candidate.String(), nil
		}
		candidate, ok = incULID(candidate)
	}
	candidate, ok = decULID(*upper)
	for ok && candidate.Compare(*lower) > 0 {
		if free(candidate) {
			return idPrefix + candidate.String(), nil
		}
		candidate, ok = decULID(candidate)
	}
	return "", ErrNoRoom
}

func parseEventULID(id string) (ulid.ULID, error) {
	if !strings.HasPrefix(id, idPrefix) {
		return ulid.ULID{}, fmt.Errorf("event: invalid id %q", id)
	}
	return ulid.ParseStrict(id[len(idPrefix):])
}

func incULID(u ulid.ULID) (ulid.ULID, bool) {
	for i := len(u) - 1; i >= 0; i-- {
		u[i]++
		if u[i] != 0 {
			return u, true
		}
	}
	return u, false
}

func decULID(u ulid.ULID) (ulid.ULID, bool) {
	for i := len(u) - 1; i >= 0; i-- {
		u[i]--
		if u[i] != 0xff {
			return u, true
		}
	}
	return u, false
}

func validEventID(id string) bool {
	if !strings.HasPrefix(id, idPrefix) {
		return false
	}
	_, err := ulid.ParseStrict(id[len(idPrefix):])
	return err == nil
}
