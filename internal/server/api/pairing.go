package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

// pairNamePattern is the allowed shape of a request's display name and machine
// hostname: 1-64 characters from letters, digits, dot, underscore and hyphen.
var pairNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// pairMaxBodyBytes caps POST /v1/pair. A pairing request carries two short
// names, so anything larger is refused with 413 before parsing; the general
// API body cap is far too generous for this unauthenticated endpoint.
const pairMaxBodyBytes int64 = 4 << 10

// pairCreateRequest is the body of POST /v1/pair.
type pairCreateRequest struct {
	Name    string `json:"name"`
	Machine string `json:"machine"`
}

// pairCreateResponse is the body returned by POST /v1/pair. Code and secret are
// shown to the requesting machine only; they are never logged.
type pairCreateResponse struct {
	ID        string `json:"id"`
	Code      string `json:"code"`
	Secret    string `json:"secret"`
	ExpiresAt string `json:"expires_at"`
}

// pairPollResponse is the body returned by GET /v1/pair/<id>. Token and Name
// are present only for an approved request.
type pairPollResponse struct {
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
	Name   string `json:"name,omitempty"`
}

// handlePairCreate accepts a machine's request to pair. It creates a pending
// request and returns the pairing code and poll secret. Approval happens on the
// hub through the CLI or the authenticated admin API
// (POST /v1/admin/pair-requests/<code>/approve), never by the requesting
// machine over this unauthenticated endpoint.
func (s *Server) handlePairCreate(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, pairMaxBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if int64(len(body)) > pairMaxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var req pairCreateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if !pairNamePattern.MatchString(req.Name) || !pairNamePattern.MatchString(req.Machine) {
		writeError(w, http.StatusBadRequest, "invalid name or machine")
		return
	}

	id, err := store.NewPairRequestID()
	if err != nil {
		s.logf("pair request generation failed")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	code, err := store.NewPairCode()
	if err != nil {
		s.logf("pair request generation failed")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	secret, secretHash, err := store.NewPairSecret()
	if err != nil {
		s.logf("pair request generation failed")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	now := s.now()
	pr := store.NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       req.Name,
		Machine:    req.Machine,
		SecretHash: secretHash,
		CreatedAt:  now,
		ExpiresAt:  now.Add(store.PairRequestTTL),
	}
	if err := s.store.CreatePairRequest(r.Context(), pr); err != nil {
		if errors.Is(err, store.ErrTooManyPending) {
			s.logf("pair request rejected: too many pending")
			writeError(w, http.StatusTooManyRequests, "too many pending pair requests")
			return
		}
		s.logf("pair request failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	s.logf("pair request created")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(pairCreateResponse{ //nolint:gosec // returned once to the requesting machine
		ID:        id,
		Code:      code,
		Secret:    secret,
		ExpiresAt: pr.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// handlePairPoll reports a request's status and, the first time an approved
// request is polled, returns its machine token. Unknown ids, wrong secrets and
// expired or collected requests all get 404 so the caller cannot tell them
// apart.
func (s *Server) handlePairPoll(w http.ResponseWriter, r *http.Request, id string) {
	secret, ok := pairSecret(r)
	if !ok {
		s.logf("pair poll rejected: authorization")
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	result, err := s.store.PollPairRequest(r.Context(), id, store.HashSecret(secret), s.now())
	if errors.Is(err, store.ErrPairRequestNotFound) {
		s.logf("pair poll: not found")
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if errors.Is(err, store.ErrMachineNameTaken) {
		// Approval checks the name against active machines and reserved
		// requests, so this should not happen in normal use. It is kept as a
		// defensive guard against a race or a row approved before the check.
		s.logf("pair poll failed: machine name already paired")
		writeError(w, http.StatusConflict, "machine name already paired")
		return
	}
	if err != nil {
		s.logf("pair poll failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	switch result.Status {
	case store.PairPending:
		writePairPoll(w, pairPollResponse{Status: "pending"})
	case store.PairDenied:
		writePairPoll(w, pairPollResponse{Status: "denied"})
	case store.PairApproved:
		s.logf("pair request collected")
		writePairPoll(w, pairPollResponse{Status: "approved", Token: result.Token, Name: result.Name})
	default:
		writeError(w, http.StatusServiceUnavailable, "unavailable")
	}
}

// pairSecret extracts the poll secret from "Authorization: Pair <secret>". The
// scheme is case-insensitive; a missing header, another scheme or an empty
// secret is rejected.
func pairSecret(r *http.Request) (string, bool) {
	scheme, rest, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Pair") {
		return "", false
	}
	secret := strings.TrimSpace(rest)
	if secret == "" {
		return "", false
	}
	return secret, true
}

func writePairPoll(w http.ResponseWriter, reply pairPollResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(reply)
}
