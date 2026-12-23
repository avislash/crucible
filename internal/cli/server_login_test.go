package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

// runResetLogin executes `crucible server reset-login` with a scripted stdin.
func runResetLogin(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newServerCommand(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"reset-login"}, args...))

	code := 0
	if err := cmd.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.Code
		} else {
			code = 1
			_, _ = fmt.Fprintf(&errOut, "crucible: %v\n", err)
		}
	}
	return code, out.String(), errOut.String()
}

func TestServerResetLoginStdin(t *testing.T) {
	databaseURL, _ := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	const password = "correct-horse-battery" //nolint:gosec // test fixture, not a real credential.
	code, stdout, stderr := runResetLogin(t, password+"\n", "--username", "admin", "--stdin")
	if code != 0 {
		t.Fatalf("reset-login = %d, want 0; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, `Admin login set for "admin"`) {
		t.Errorf("stdout = %q, want the confirmation", stdout)
	}
	if strings.Contains(stdout+stderr, password) {
		t.Errorf("output contains the password: %q", stdout+stderr)
	}

	var hash string
	scanCLI(t, databaseURL, `SELECT password_hash FROM users WHERE username = $1`, []any{"admin"}, &hash)
	if !strings.HasPrefix(hash, "pbkdf2-sha256$600000$") {
		t.Errorf("password hash = %q, want the pbkdf2-sha256$600000 format", hash)
	}
	ok, err := store.VerifyPassword(password, hash)
	if err != nil {
		t.Fatalf("VerifyPassword: %v", err)
	}
	if !ok {
		t.Error("the stored hash does not verify the password")
	}

	var sessions int
	scanCLI(t, databaseURL, `SELECT COUNT(*) FROM sessions`, nil, &sessions)
	if sessions != 0 {
		t.Errorf("sessions = %d, want 0 after reset-login", sessions)
	}
}

func TestServerResetLoginRevokesExistingSessions(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)
	ctx := context.Background()
	now := time.Now()

	oldHash, err := store.HashPassword("old-password-123") //nolint:gosec // test fixture.
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := st.SetUserPassword(ctx, "admin", oldHash, now); err != nil {
		t.Fatalf("SetUserPassword: %v", err)
	}
	user, err := st.UserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	_, tokenHash, err := store.NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken: %v", err)
	}
	if err := st.CreateSession(ctx, tokenHash, user.ID, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.SessionUser(ctx, tokenHash, now); err != nil {
		t.Fatalf("SessionUser before reset: %v", err)
	}

	const password = "new-password-456" //nolint:gosec // test fixture.
	code, stdout, stderr := runResetLogin(t, password+"\n", "--stdin")
	if code != 0 {
		t.Fatalf("reset-login = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := st.SessionUser(ctx, tokenHash, now); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("SessionUser after reset = %v, want ErrSessionNotFound", err)
	}
}

func TestServerResetLoginRejectsShortPassword(t *testing.T) {
	databaseURL, _ := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	const password = "too-short"
	code, stdout, stderr := runResetLogin(t, password+"\n", "--stdin")
	if code != 1 {
		t.Fatalf("reset-login = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "at least 12 characters") {
		t.Errorf("stderr = %q, want the minimum-length message", stderr)
	}
	if strings.Contains(stdout+stderr, password) {
		t.Errorf("output contains the password: %q", stdout+stderr)
	}
}

func TestServerResetLoginPromptStatesMinimum(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "")

	// A scripted stdin reads two lines; the passwords match but are too short,
	// so the command fails before touching the database.
	code, _, stderr := runResetLogin(t, "short-pw\nshort-pw\n")
	if code != 1 {
		t.Fatalf("reset-login = %d, want 1; stderr=%q", code, stderr)
	}
	want := fmt.Sprintf("New password (at least %d characters):", minAdminPasswordLength)
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr = %q, want the prompt %q", stderr, want)
	}
	if !strings.Contains(stderr, "Repeat password:") {
		t.Errorf("stderr = %q, want the repeat prompt", stderr)
	}
}

func TestServerResetLoginRejectsMismatchedPasswords(t *testing.T) {
	databaseURL, _ := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	code, stdout, stderr := runResetLogin(t,
		"first-password-123\nsecond-password-456\n", "--username", "admin")
	if code != 1 {
		t.Fatalf("reset-login = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "do not match") {
		t.Errorf("stderr = %q, want the mismatch message", stderr)
	}
}

func TestServerResetLoginRequiresDatabaseURL(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "")
	code, _, stderr := runResetLogin(t, "correct-horse-battery\n", "--stdin")
	if code != 1 {
		t.Fatalf("reset-login = %d, want 1", code)
	}
	if !strings.Contains(stderr, "CRUCIBLE_DATABASE_URL") {
		t.Errorf("stderr = %q, want it to name the missing setting", stderr)
	}
}
