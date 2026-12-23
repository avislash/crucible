package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/avislash/crucible/internal/server/store"
)

var (
	// errUnauthorized means the presented token is missing, malformed, unknown
	// or revoked.
	errUnauthorized = errors.New("api: unauthorized")
	// errAuthUnavailable means the store could not answer the token lookup.
	errAuthUnavailable = errors.New("api: auth store unavailable")
)

// machineAuth is the authenticated identity of the machine that sent a batch.
type machineAuth struct {
	ID       int64
	Name     string
	Machine  string
	Internal bool
}

// authenticateEvents checks the machine token on POST /v1/events. It returns
// errUnauthorized for a missing, malformed, unknown or revoked token, and
// errAuthUnavailable when the store cannot answer, so the caller can answer 503
// rather than blame the token. Tokens are compared through their SHA-256 hash;
// no raw token is stored or compared. The store is consulted on every request
// and nothing is cached, so a revocation or removal takes effect on the next
// request even when it happened in another process.
func (s *Server) authenticateEvents(r *http.Request) (machineAuth, error) {
	token, ok := bearerToken(r)
	if !ok {
		return machineAuth{}, errUnauthorized
	}
	m, err := s.store.MachineByTokenHash(r.Context(), store.HashToken(token))
	if errors.Is(err, store.ErrMachineNotFound) || errors.Is(err, store.ErrMachineRevoked) {
		return machineAuth{}, errUnauthorized
	}
	if err != nil {
		return machineAuth{}, errAuthUnavailable
	}
	return machineAuth{ID: m.ID, Name: m.Name, Machine: m.Machine, Internal: m.Internal}, nil
}

// bearerToken extracts the token from "Authorization: Bearer <token>". The
// scheme is case-insensitive; a missing header, another scheme or an empty
// token is rejected.
func bearerToken(r *http.Request) (string, bool) {
	scheme, rest, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	if token == "" {
		return "", false
	}
	return token, true
}
