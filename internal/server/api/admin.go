package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

// adminPairRequest is one row of GET /v1/admin/pair-requests.
type adminPairRequest struct {
	ID        string `json:"id"`
	Code      string `json:"code"`
	Name      string `json:"name"`
	Machine   string `json:"machine"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
}

// adminMachine is one row of GET /v1/admin/machines.
type adminMachine struct {
	ID                     int64           `json:"id"`
	Name                   string          `json:"name"`
	Machine                string          `json:"machine"`
	PairedAt               string          `json:"paired_at"`
	LastSeenAt             *string         `json:"last_seen_at"`
	Revoked                bool            `json:"revoked"`
	Internal               bool            `json:"internal"`
	AllowedTerminal        bool            `json:"allowed_terminal"`
	ClientStatus           json.RawMessage `json:"client_status"`
	ClientStatusReceivedAt *string         `json:"client_status_received_at"`
}

// terminalRequest is the body of POST /v1/admin/machines/{name}/terminal.
type terminalRequest struct {
	Allowed *bool `json:"allowed"`
}

// approveRequest is the optional body of an approval.
type approveRequest struct {
	Name string `json:"name"`
}

// handleAdminPairRequests lists pending pairing requests, oldest first.
func (s *Server) handleAdminPairRequests(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	requests, err := s.store.ListPendingPairRequests(r.Context(), s.now())
	if err != nil {
		s.logf("admin pair list failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	rows := make([]adminPairRequest, 0, len(requests))
	for _, req := range requests {
		rows = append(rows, adminPairRequest{
			ID:        req.ID,
			Code:      req.Code,
			Name:      req.Name,
			Machine:   req.Machine,
			CreatedAt: formatTimeRFC3339(req.CreatedAt),
			ExpiresAt: formatTimeRFC3339(req.ExpiresAt),
		})
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleAdminApprove approves a pending request, optionally under a new
// display name. The store applies the same name checks as the hub CLI.
func (s *Server) handleAdminApprove(w http.ResponseWriter, r *http.Request, code string) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, s.maxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if int64(len(body)) > s.maxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var req approveRequest
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request")
			return
		}
	}
	// A display name must have the same safe shape as a pairing request's
	// name, so control characters and newlines cannot reach logs or routes.
	if req.Name != "" && !pairNamePattern.MatchString(req.Name) {
		writeError(w, http.StatusBadRequest, "invalid name")
		return
	}

	if _, err := s.store.ApprovePairRequest(r.Context(), code, req.Name, s.now()); err != nil {
		switch {
		case isPairNotFound(err):
			writeError(w, http.StatusNotFound, "not found")
		case errors.Is(err, store.ErrMachineNameTaken):
			writeJSON(w, http.StatusConflict, struct {
				Error string `json:"error"`
			}{Error: "name_taken"})
		default:
			s.logf("admin approve failed: %v", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable")
		}
		return
	}
	s.logf("admin approved pair request")
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminDeny denies a pending request.
func (s *Server) handleAdminDeny(w http.ResponseWriter, r *http.Request, code string) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if _, err := s.store.DenyPairRequest(r.Context(), code, s.now()); err != nil {
		if isPairNotFound(err) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.logf("admin deny failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.logf("admin denied pair request")
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminMachines lists every paired machine, including revoked and
// internal rows.
func (s *Server) handleAdminMachines(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	machines, err := s.store.ListMachines(r.Context())
	if err != nil {
		s.logf("admin machine list failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	rows := make([]adminMachine, 0, len(machines))
	for _, m := range machines {
		row := adminMachine{
			ID:              m.ID,
			Name:            m.Name,
			Machine:         m.Machine,
			PairedAt:        formatTimeRFC3339(m.PairedAt),
			Revoked:         m.RevokedAt != nil,
			Internal:        m.Internal,
			AllowedTerminal: m.AllowedTerminal,
		}
		if m.LastSeenAt != nil {
			lastSeen := formatTimeRFC3339(*m.LastSeenAt)
			row.LastSeenAt = &lastSeen
		}
		if m.ClientStatus != nil {
			row.ClientStatus = m.ClientStatus.Status
			received := formatTimeRFC3339(m.ClientStatus.ReceivedAt)
			row.ClientStatusReceivedAt = &received
		}
		rows = append(rows, row)
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleAdminRevoke revokes a work machine. Internal hub services cannot be
// revoked through the UI/API.
func (s *Server) handleAdminRevoke(w http.ResponseWriter, r *http.Request, name string) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	found, err := s.machineByName(r.Context(), name)
	if errors.Is(err, store.ErrMachineNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		s.logf("admin revoke: machine lookup failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if found.Internal {
		writeError(w, http.StatusConflict, "internal machine")
		return
	}
	if found.RevokedAt == nil {
		if err := s.store.RevokeMachine(r.Context(), name, s.now()); err != nil {
			if errors.Is(err, store.ErrMachineNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			s.logf("admin revoke failed: %v", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
	}
	// Revocation closes every relay link for the machine and every open
	// terminal view at once. Token checks consult the store on every request,
	// so revocation also takes effect on the next request without a cache.
	s.relay.closeMachine(name)
	s.logf("admin revoked machine")
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminRemove deletes a revoked machine by ID (or by name when the
// path segment is not numeric). Live machines answer 409, internal machines
// 403, and an unknown machine 404. Past events keep their history with
// paired_machine_id cleared by the database foreign key.
func (s *Server) handleAdminRemove(w http.ResponseWriter, r *http.Request, identifier string) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	id, name, status := s.resolveMachineIdentifier(r.Context(), identifier)
	if status != 0 {
		writeError(w, status, removeErrorMessage(status))
		return
	}
	remover, ok := s.store.(machineRemoveStore)
	if !ok {
		s.logf("admin remove: store does not support machine removal")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if err := remover.RemoveMachine(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, store.ErrMachineNotFound):
			writeError(w, http.StatusNotFound, "not found")
		case errors.Is(err, store.ErrMachineInternal):
			writeError(w, http.StatusForbidden, "internal machine")
		case errors.Is(err, store.ErrMachineNotRevoked):
			writeError(w, http.StatusConflict, "machine is not revoked")
		default:
			s.logf("admin remove failed: %v", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable")
		}
		return
	}
	if name != "" {
		s.relay.closeMachineByID(id)
	}
	s.logf("admin removed machine")
	w.WriteHeader(http.StatusNoContent)
}

// resolveMachineIdentifier turns a numeric id or a machine name into an id.
// It returns a non-zero HTTP status when the machine is unknown or the store
// cannot be read; name is filled when a name lookup succeeded.
func (s *Server) resolveMachineIdentifier(ctx context.Context, identifier string) (int64, string, int) {
	if id, err := strconv.ParseInt(identifier, 10, 64); err == nil {
		if id <= 0 {
			return 0, "", http.StatusNotFound
		}
		return id, "", 0
	}
	found, err := s.machineByName(ctx, identifier)
	if errors.Is(err, store.ErrMachineNotFound) {
		return 0, "", http.StatusNotFound
	}
	if err != nil {
		s.logf("admin remove: machine lookup failed: %v", err)
		return 0, "", http.StatusServiceUnavailable
	}
	return found.ID, found.Name, 0
}

func removeErrorMessage(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not found"
	case http.StatusServiceUnavailable:
		return "unavailable"
	default:
		return "invalid request"
	}
}

// machineRemoveStore is the store capability machine removal needs. Postgres
// implements it; a fake store without it answers 503.
type machineRemoveStore interface {
	RemoveMachine(ctx context.Context, id int64) error
}

// machineTerminalStore is the store capability the terminal permission
// endpoint needs. Postgres implements it; a fake store without it answers 503.
type machineTerminalStore interface {
	SetMachineTerminal(ctx context.Context, name string, allowed bool) error
}

// handleAdminTerminal allows or denies browser terminal access for a machine.
// Denying closes its open views at once.
func (s *Server) handleAdminTerminal(w http.ResponseWriter, r *http.Request, name string) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, s.maxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if int64(len(body)) > s.maxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var req terminalRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Allowed == nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}

	setter, ok := s.store.(machineTerminalStore)
	if !ok {
		s.logf("admin terminal: store does not support terminal access")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if err := setter.SetMachineTerminal(r.Context(), name, *req.Allowed); err != nil {
		if errors.Is(err, store.ErrMachineNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.logf("admin terminal update failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !*req.Allowed {
		machine, err := s.machineByName(r.Context(), name)
		if err != nil {
			s.logf("admin terminal: lookup for view close failed: %v", err)
		} else {
			s.relay.closeViewsByID(machine.ID)
		}
	}
	s.logf("admin set terminal access")
	w.WriteHeader(http.StatusNoContent)
}

// isPairNotFound reports whether err means a pairing request is unknown,
// expired, used or denied; all are answered with 404.
func isPairNotFound(err error) bool {
	return errors.Is(err, store.ErrPairCodeUnknown) ||
		errors.Is(err, store.ErrPairCodeExpired) ||
		errors.Is(err, store.ErrPairCodeUsed) ||
		errors.Is(err, store.ErrPairCodeDenied) ||
		errors.Is(err, store.ErrPairRequestNotFound)
}

// formatTimeRFC3339 renders a timestamp in UTC. The admin JSON contract uses
// RFC 3339 strings.
func formatTimeRFC3339(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
