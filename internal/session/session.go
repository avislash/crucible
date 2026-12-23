package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	sessionsDirName    = "sessions"
	defaultReplayBytes = 4 << 20
)

// ErrDetached is returned by Attach when the view leaves: the context was
// cancelled or its input reached end of file. The harness keeps running.
var ErrDetached = errors.New("session: detached")

// ErrConnect is wrapped by Attach when it cannot connect to the holder socket.
// No hello has been sent when it is returned, so the caller may still run the
// harness itself.
var ErrConnect = errors.New("session: connect failed")

// ErrBeforeHello is wrapped by Attach when the hello frame could not be sent.
// The harness has not been started, so the caller may still run it itself.
var ErrBeforeHello = errors.New("session: attach failed before hello")

// ErrTerminalWrite and ErrTerminalInput mark I/O failures on the attaching
// terminal rather than on the holder connection.
var (
	ErrTerminalWrite = errors.New("session: terminal write failed")
	ErrTerminalInput = errors.New("session: terminal input failed")
)

// StartError is returned by Attach when the holder reports that the harness
// could not be started. Code is the shell-style exit code to return and
// Message is the holder's explanation.
type StartError struct {
	Code    int
	Message string
}

// Error implements error.
func (e *StartError) Error() string { return e.Message }

// Size is a terminal size in cells.
type Size struct {
	Cols uint16
	Rows uint16
}

// Spec describes one session to host.
type Spec struct {
	// ID identifies the session; it must be 16 lowercase hex characters, as
	// returned by NewID. It is used in file names under the runtime folder.
	ID string
	// Name is the human-readable session name, such as "claude" or "claude-2".
	Name string
	// Argv is the harness command. Argv[0] is resolved through PATH taken
	// from Env, relative to Dir.
	Argv []string
	// Dir is the working directory for the harness.
	Dir string
	// Env is the harness environment. Host adds CRUCIBLE_SESSION_ID=<ID>,
	// replacing any existing value.
	Env []string
	// Size is the initial PTY size. A zero dimension falls back to 80x24.
	Size Size
	// ReplayBytes is how much recent output to keep for replay. Zero means
	// the default of 4 MiB.
	ReplayBytes int
	// StartOnAttach defers starting the harness until the first view attaches.
	// Host creates the socket and metadata first, then starts the harness at
	// the first view's size when its hello arrives. If no view attaches within
	// startOnAttachTimeout, Host cleans up and returns an error. When false,
	// the harness starts immediately, as before.
	StartOnAttach bool `json:"start_on_attach,omitempty"`
	// Umask, when non-nil, is applied with syscall.Umask before the harness
	// starts, so files the harness creates get the caller's umask rather than
	// the holder's. Nil leaves the holder's umask alone.
	Umask *uint32 `json:"umask,omitempty"`
	// RuntimeDir is the runtime folder the holder should use. Host already
	// receives that folder as an argument; this field carries it from the
	// service to the holder and does not change Host's behavior.
	RuntimeDir string `json:"runtime_dir,omitempty"`
	// redrawNudgeDelay overrides the default redraw nudge duration for tests.
	// It is unexported so it does not appear in the JSON form.
	redrawNudgeDelay time.Duration
	// setWinsizeHook overrides the PTY resize ioctl for tests. It is
	// unexported so it does not appear in the JSON form.
	setWinsizeHook winsizeFunc
}

// Meta is the on-disk record of a session, stored as sessions/<ID>.json.
type Meta struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Argv       []string  `json:"argv"`
	Dir        string    `json:"dir"`
	Started    time.Time `json:"started"`
	HolderPID  int       `json:"holder_pid"`
	HarnessPID int       `json:"harness_pid"`
	// Cols and Rows are the PTY size the harness was started at. They are
	// informational (the relay announces them); the effective size can change
	// as views attach and leave.
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
}

// NewID returns a new random session ID: 16 lowercase hex characters.
func NewID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("session: generate id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// SocketPath returns the Unix socket path for the session with the given ID.
func SocketPath(runtimeDir, id string) string {
	return filepath.Join(runtimeDir, sessionsDirName, id+".sock")
}

// SocketPathLimit returns the longest Unix socket path the platform accepts.
func SocketPathLimit() int {
	return socketPathLimit()
}

// CheckSocketPath returns an error when path is too long for the platform's
// Unix socket implementation.
func CheckSocketPath(path string) error {
	if limit := socketPathLimit(); len(path) >= limit {
		return fmt.Errorf("socket path %q is %d bytes, over the %d-byte limit", path, len(path), limit)
	}
	return nil
}

func metaPath(runtimeDir, id string) string {
	return filepath.Join(runtimeDir, sessionsDirName, id+".json")
}

// List returns metadata for the live sessions in runtimeDir, sorted by start
// time. Entries whose holder process is gone are deleted along with their
// socket; entries whose socket is missing are skipped but left in place;
// unreadable or invalid metadata files are skipped.
func List(runtimeDir string) ([]Meta, error) {
	dir := filepath.Join(runtimeDir, sessionsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("session: read sessions folder: %w", err)
	}

	metas := make([]Meta, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path) // #nosec G304 -- path is listed from the sessions folder
		if err != nil {
			continue
		}
		var meta Meta
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		sockPath := filepath.Join(dir, strings.TrimSuffix(entry.Name(), ".json")+".sock")
		if !processAlive(meta.HolderPID) {
			_ = os.Remove(path)
			_ = os.Remove(sockPath)
			continue
		}
		if _, err := os.Lstat(sockPath); err != nil {
			// The holder is alive but its socket is missing, so the entry is
			// unusable; leave the metadata alone for inspection.
			continue
		}
		metas = append(metas, meta)
	}

	sort.Slice(metas, func(i, j int) bool {
		if metas[i].Started.Equal(metas[j].Started) {
			return metas[i].ID < metas[j].ID
		}
		return metas[i].Started.Before(metas[j].Started)
	})
	return metas, nil
}

// processAlive reports whether pid is a running process. A process that
// exists but belongs to another user counts as alive.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return !errors.Is(err, syscall.ESRCH)
}
