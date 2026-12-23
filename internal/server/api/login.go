package api

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

const (
	// sessionCookieName is the browser cookie carrying the opaque session
	// token. The hub stores only its SHA-256.
	sessionCookieName = "crucible_session"
	// sessionLifetime is the default session lifetime.
	sessionLifetime = 12 * time.Hour
	// sessionRememberLifetime is the lifetime when "remember" is set.
	sessionRememberLifetime = 30 * 24 * time.Hour
	// loginMaxFailures locks an account after this many failures in a row.
	loginMaxFailures = 5
	// loginLockDuration is how long a locked account stays locked.
	loginLockDuration = 5 * time.Minute
	// maxTrackedLoginNames bounds the in-memory lockout map.
	maxTrackedLoginNames = 1024
	// loginMaxBodyBytes caps the login request body. The body carries only a
	// short username and password, so 4 KiB is ample.
	loginMaxBodyBytes int64 = 4 << 10
	// loginMaxUsernameBytes caps the username. It also bounds how many distinct
	// lockout entries a caller can create from one request.
	loginMaxUsernameBytes = 128
	// loginMaxConcurrentVerifications bounds password hashes in flight across
	// the whole API process, so unauthenticated requests cannot use PBKDF2 as
	// a CPU sink.
	loginMaxConcurrentVerifications = 4
	// csrfHeader and csrfValue are the anti-CSRF guard for cookie-authenticated
	// state-changing requests.
	csrfHeader = "X-Crucible-CSRF"
	csrfValue  = "1"
)

// loginRequest is the body of POST /v1/auth/login.
type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Remember bool   `json:"remember"`
}

// invalidLoginResponse is the 401 body. It is identical for an unknown user
// and a wrong password.
type invalidLoginResponse struct {
	Error        string `json:"error"`
	AttemptsLeft int    `json:"attempts_left"`
}

// lockedLoginResponse is the 429 body.
type lockedLoginResponse struct {
	Error       string `json:"error"`
	RetryAfterS int    `json:"retry_after_s"`
}

// meResponse is the body of GET /v1/auth/me.
type meResponse struct {
	Username string `json:"username"`
}

// loginAttempt is one username's in-memory failure state.
type loginAttempt struct {
	failures    int
	last        time.Time
	lockedUntil time.Time
}

// loginAttempts counts failed logins per username and serializes password
// verification per username, so parallel guesses cannot all pass the lock check
// before the first failure is recorded. M4 runs one API process, so this
// process-local state is the whole lockout state; a restart clears it.
type loginAttempts struct {
	mu      sync.Mutex
	entries map[string]*loginAttempt
	locks   map[string]*usernameLock
}

// usernameLock is one username's verification mutex with a reference count so
// the map entry can be dropped when nobody holds or waits for it.
type usernameLock struct {
	mu   sync.Mutex
	refs int
}

func newLoginAttempts() *loginAttempts {
	return &loginAttempts{
		entries: make(map[string]*loginAttempt),
		locks:   make(map[string]*usernameLock),
	}
}

// lockUser acquires the per-username verification lock and returns the unlock
// function. Requests for the same username are serialized; different
// usernames proceed independently.
func (a *loginAttempts) lockUser(username string) func() {
	a.mu.Lock()
	if a.locks == nil {
		a.locks = make(map[string]*usernameLock)
	}
	lock := a.locks[username]
	if lock == nil {
		lock = &usernameLock{}
		a.locks[username] = lock
	}
	lock.refs++
	a.mu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		a.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(a.locks, username)
		}
		a.mu.Unlock()
	}
}

// check reports whether username is locked and, if so, the whole seconds left.
func (a *loginAttempts) check(username string, now time.Time) (locked bool, retryAfterS int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.entries[username]
	if !ok {
		return false, 0
	}
	if now.Before(entry.lockedUntil) {
		return true, int(math.Ceil(entry.lockedUntil.Sub(now).Seconds()))
	}
	if !entry.lockedUntil.IsZero() {
		// The lock has elapsed; start counting again.
		entry.failures = 0
		entry.lockedUntil = time.Time{}
	}
	return false, 0
}

// fail records one failed attempt. It reports whether this attempt triggered a
// lock, and otherwise how many attempts remain before the lock.
func (a *loginAttempts) fail(username string, now time.Time) (locked bool, retryAfterS, attemptsLeft int) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.prune(now)

	entry, ok := a.entries[username]
	if !ok {
		if len(a.entries) >= maxTrackedLoginNames {
			a.evictOldest(now)
		}
		if len(a.entries) >= maxTrackedLoginNames {
			// The map is full of active locks. Do not grow it further; the
			// caller still answers 401, and a real account's entry is kept.
			return false, 0, loginMaxFailures - 1
		}
		entry = &loginAttempt{}
		a.entries[username] = entry
	}
	entry.last = now
	entry.failures++
	if entry.failures >= loginMaxFailures {
		entry.failures = 0
		entry.lockedUntil = now.Add(loginLockDuration)
		return true, int(loginLockDuration.Seconds()), 0
	}
	return false, 0, loginMaxFailures - entry.failures
}

// success clears a username's failure count.
func (a *loginAttempts) success(username string) {
	a.mu.Lock()
	delete(a.entries, username)
	a.mu.Unlock()
}

// prune drops entries that no longer matter: an elapsed lock, or a failure
// count older than the lock window.
func (a *loginAttempts) prune(now time.Time) {
	for name, entry := range a.entries {
		if !entry.lockedUntil.IsZero() {
			if !now.Before(entry.lockedUntil) {
				delete(a.entries, name)
			}
			continue
		}
		if now.Sub(entry.last) > loginLockDuration {
			delete(a.entries, name)
		}
	}
}

// evictOldest drops the least recently failed entry that is not currently
// locked. If every entry is locked, it drops nothing.
func (a *loginAttempts) evictOldest(now time.Time) {
	var (
		oldestName string
		oldest     time.Time
	)
	for name, entry := range a.entries {
		if now.Before(entry.lockedUntil) {
			continue
		}
		if oldestName == "" || entry.last.Before(oldest) {
			oldestName, oldest = name, entry.last
		}
	}
	if oldestName != "" {
		delete(a.entries, oldestName)
	}
}

// dummy hash: the unknown-user path verifies against a real hash so its timing
// matches the wrong-password path. It is computed once per process.
var (
	dummyHashOnce sync.Once
	dummyHash     string
)

func unknownUserHash() string {
	dummyHashOnce.Do(func() {
		hash, err := store.HashPassword("crucible-dummy-password-not-a-secret")
		if err == nil {
			dummyHash = hash
		}
	})
	return dummyHash
}

// handleLogin checks credentials, applies the lockout, creates a session and
// sets the session cookie. It never logs the password, the body or the token.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, loginMaxBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if int64(len(body)) > loginMaxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var req loginRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if len(req.Username) > loginMaxUsernameBytes {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}

	unlock := s.attempts.lockUser(req.Username)
	defer unlock()
	now := s.now()
	if locked, retryAfterS := s.attempts.check(req.Username, now); locked {
		s.logf("login locked")
		writeJSON(w, http.StatusTooManyRequests, lockedLoginResponse{Error: "locked", RetryAfterS: retryAfterS})
		return
	}

	select {
	case s.verifySem <- struct{}{}:
		defer func() { <-s.verifySem }()
	default:
		w.Header().Set("Retry-After", "1")
		s.logf("login rejected: too many concurrent verifications")
		writeJSON(w, http.StatusTooManyRequests, lockedLoginResponse{Error: "locked", RetryAfterS: 1})
		return
	}

	user, ok, err := s.checkCredentials(r, req.Username, req.Password)
	if err != nil {
		s.logf("login failed: database unavailable")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !ok {
		locked, retryAfterS, attemptsLeft := s.attempts.fail(req.Username, now)
		if locked {
			s.logf("login locked")
			writeJSON(w, http.StatusTooManyRequests, lockedLoginResponse{Error: "locked", RetryAfterS: retryAfterS})
			return
		}
		s.logf("login failed")
		writeJSON(w, http.StatusUnauthorized, invalidLoginResponse{Error: "invalid", AttemptsLeft: attemptsLeft})
		return
	}

	s.attempts.success(req.Username)

	token, tokenHash, err := store.NewSessionToken()
	if err != nil {
		s.logf("login failed: session generation")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	lifetime := sessionLifetime
	if req.Remember {
		lifetime = sessionRememberLifetime
	}
	expires := now.Add(lifetime)
	if err := s.store.CreateSession(r.Context(), tokenHash, user.ID, now, expires); err != nil {
		// The error can name the session row, so only a fixed line is logged.
		s.logf("login failed: could not store session")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	s.setSessionCookie(w, r, token, expires, lifetime)
	s.logf("login succeeded")
	w.WriteHeader(http.StatusNoContent)
}

// checkCredentials looks up the user and verifies the password. An unknown
// user still runs a PBKDF2 verification against a dummy hash, so a caller
// cannot tell the two cases apart by timing. It returns (user, false, nil) for
// a bad password or an unknown user.
func (s *Server) checkCredentials(r *http.Request, username, password string) (store.User, bool, error) {
	user, err := s.store.UserByUsername(r.Context(), username)
	if errors.Is(err, store.ErrUserNotFound) {
		_, _ = s.verifyPassword(password, unknownUserHash())
		return store.User{}, false, nil
	}
	if err != nil {
		return store.User{}, false, err
	}
	ok, err := s.verifyPassword(password, user.PasswordHash)
	if err != nil {
		// A corrupted stored hash is a server-side problem, not a bad
		// password. The error never carries the password or the hash.
		s.logf("login failed: stored password hash is unusable")
		return store.User{}, false, err
	}
	return user, ok, nil
}

// handleLogout clears the session. It requires the CSRF header; the cookie is
// cleared even when no session is presented.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if token, ok := sessionToken(r); ok {
		if err := s.store.DeleteSession(r.Context(), store.HashSessionToken(token)); err != nil {
			// The cookie is still cleared; the row expires or is purged. The
			// error is not logged because it can name the session row.
			s.logf("logout: could not delete session")
		}
	}
	s.clearSessionCookie(w, r)
	s.logf("logout")
	w.WriteHeader(http.StatusNoContent)
}

// handleMe returns the logged-in username.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user, err := s.sessionUser(r)
	if err != nil {
		s.writeSessionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meResponse{Username: user.Username})
}

// sessionUser resolves the session cookie. It returns errUnauthorized for a
// missing or invalid session and errAuthUnavailable when the store cannot
// answer.
func (s *Server) sessionUser(r *http.Request) (store.User, error) {
	token, ok := sessionToken(r)
	if !ok {
		return store.User{}, errUnauthorized
	}
	user, err := s.store.SessionUser(r.Context(), store.HashSessionToken(token), s.now())
	if errors.Is(err, store.ErrSessionNotFound) {
		return store.User{}, errUnauthorized
	}
	if err != nil {
		return store.User{}, errAuthUnavailable
	}
	return user, nil
}

// writeSessionError answers a failed session lookup: 401 for a missing or
// invalid session, 503 when the database is unavailable.
func (s *Server) writeSessionError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAuthUnavailable) {
		s.logf("session check failed: database unavailable")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeError(w, http.StatusUnauthorized, "unauthorized")
}

// requireAdmin enforces the session cookie and the CSRF header. The session is
// checked first, so an anonymous request gets 401 rather than 403.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (store.User, bool) {
	user, err := s.sessionUser(r)
	if err != nil {
		s.writeSessionError(w, err)
		return store.User{}, false
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "forbidden")
		return store.User{}, false
	}
	return user, true
}

// sessionToken extracts the session cookie value.
func sessionToken(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	return cookie.Value, true
}

// setSessionCookie writes the session cookie. It is HttpOnly and
// SameSite=Strict, and Secure when the request arrived over TLS.
func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time, lifetime time.Duration) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure, HttpOnly and SameSite are all set explicitly.
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
		Expires:  expires,
		MaxAge:   int(lifetime / time.Second),
	})
}

// clearSessionCookie expires the session cookie in the browser.
func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure, HttpOnly and SameSite are all set explicitly.
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
		Expires:  time.Unix(1, 0).UTC(),
		MaxAge:   -1,
	})
}

// csrfOK reports whether the request carries the anti-CSRF header.
func csrfOK(r *http.Request) bool {
	return r.Header.Get(csrfHeader) == csrfValue
}

// writeJSON writes one JSON response. It is used for the login and admin
// bodies, never for request content.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
