package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/hubsetup"
	"github.com/avislash/crucible/internal/server/hubkey"
)

// fakeDocker records every call and returns canned results.
type fakeDocker struct {
	mu sync.Mutex

	imageExists bool
	imageErr    error

	imageID    string
	imageIDErr error

	containerImageIDs map[string]string
	containerImageErr error

	buildCalls []fakeBuildCall
	buildErr   error

	upCalls [][]string
	upErr   error

	statuses  []hubsetup.ServiceStatus
	statusErr error

	volumeLabels  map[string]map[string]string
	volumeErr     error
	containers    []hubsetup.ContainerInfo
	containersErr error

	execCalls  []fakeExecCall
	execOutput []byte
	execErr    error
	execStderr string
	upHook     func(services []string)
}

type fakeBuildCall struct {
	repoDir    string
	dockerfile string
	image      string
}

type fakeExecCall struct {
	hubFolder string
	service   string
	args      []string
	stdin     []byte
}

func (d *fakeDocker) ImageExists(context.Context, string) (bool, error) {
	return d.imageExists, d.imageErr
}

func (d *fakeDocker) ImageID(context.Context, string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.imageID, d.imageIDErr
}

func (d *fakeDocker) ContainerImageID(_ context.Context, _, service string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.containerImageErr != nil {
		return "", d.containerImageErr
	}
	return d.containerImageIDs[service], nil
}

func (d *fakeDocker) Build(_ context.Context, repoDir, dockerfile, image string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.buildCalls = append(d.buildCalls, fakeBuildCall{repoDir: repoDir, dockerfile: dockerfile, image: image})
	return d.buildErr
}

func (d *fakeDocker) Up(_ context.Context, _ string, services ...string) error {
	if d.upHook != nil {
		d.upHook(append([]string(nil), services...))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upCalls = append(d.upCalls, append([]string(nil), services...))
	return d.upErr
}

func (d *fakeDocker) Status(context.Context, string) ([]hubsetup.ServiceStatus, error) {
	return d.statuses, d.statusErr
}

func (d *fakeDocker) VolumeLabels(_ context.Context, name string) (map[string]string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.volumeErr != nil {
		return nil, false, d.volumeErr
	}
	labels, ok := d.volumeLabels[name]
	if !ok {
		return nil, false, nil
	}
	return labels, true, nil
}

func (d *fakeDocker) ProjectContainers(context.Context, string) ([]hubsetup.ContainerInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.containers, d.containersErr
}

func (d *fakeDocker) Exec(ctx context.Context, hubFolder, service string, args ...string) ([]byte, error) {
	return d.ExecInput(ctx, hubFolder, service, nil, args...)
}

func (d *fakeDocker) ExecInput(_ context.Context, hubFolder, service string, stdin []byte, args ...string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.execCalls = append(d.execCalls, fakeExecCall{
		hubFolder: hubFolder,
		service:   service,
		args:      append([]string(nil), args...),
		stdin:     append([]byte(nil), stdin...),
	})
	if d.execErr != nil {
		return nil, &hubsetup.ExecError{Service: service, Err: d.execErr, Stderr: d.execStderr}
	}
	return d.execOutput, nil
}

// fakeHealth records every health URL.
type fakeHealth struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (h *fakeHealth) Check(_ context.Context, url string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, url)
	return h.err
}

func testInitDeps(stdin string, docker hubsetup.Docker, health hubsetup.HealthChecker) initServerDeps {
	return initServerDeps{
		Docker:        docker,
		Health:        health,
		In:            strings.NewReader(stdin),
		Now:           func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
		UID:           1234,
		GID:           5678,
		HomeDir:       func() (string, error) { return "/home/test", nil },
		HealthTimeout: time.Second,
	}
}

// runInitServerCommand executes the command directly and translates errors the
// way the CLI entry point does.
func runInitServerCommand(t *testing.T, deps initServerDeps, opts initServerOptions) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	deps.Out = &out

	cmd := buildInitServerCommand(func(*cobra.Command) initServerDeps { return deps })
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	var args []string
	if opts.HubFolder != "" {
		args = append(args, "--hub", opts.HubFolder)
	}
	if opts.NoStart {
		args = append(args, "--no-start")
	}
	if opts.BuildRepo != "" {
		args = append(args, "--build", opts.BuildRepo)
	}
	if opts.Yes {
		args = append(args, "--yes")
	}
	cmd.SetArgs(args)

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

const (
	testGatewayToken  = "placeholder-not-a-real-token" //nolint:gosec // test fixture, not a real token.
	testAdminPassword = "test-admin-password-123"      //nolint:gosec // test fixture, not a real credential.
)

// findExec returns the exec call whose third argument (after crucible server)
// is want, for example "machine" or "reset-login".
func findExec(t *testing.T, calls []fakeExecCall, want string) fakeExecCall {
	t.Helper()
	for _, call := range calls {
		if len(call.args) >= 3 && call.args[2] == want {
			return call
		}
	}
	t.Fatalf("no exec call for %q; calls = %+v", want, calls)
	return fakeExecCall{}
}

// composeCommands parses each service's rendered `command:` array from the
// Compose file, keyed by service name.
func composeCommands(t *testing.T, compose string) map[string][]string {
	t.Helper()
	commands := make(map[string][]string)
	for _, line := range strings.Split(compose, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "command: ") {
			continue
		}
		var args []string
		if err := json.Unmarshal([]byte(strings.TrimPrefix(trimmed, "command: ")), &args); err != nil {
			t.Fatalf("parse compose command %q: %v", trimmed, err)
		}
		if len(args) >= 2 && args[0] == "server" {
			commands[args[1]] = args
		}
	}
	return commands
}

// allowedHosts returns the values passed with --allowed-host, in order, from a
// service command.
func allowedHosts(args []string) []string {
	var hosts []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--allowed-host" && i+1 < len(args):
			hosts = append(hosts, args[i+1])
			i++
		case strings.HasPrefix(args[i], "--allowed-host="):
			hosts = append(hosts, strings.TrimPrefix(args[i], "--allowed-host="))
		}
	}
	return hosts
}

// assertAllowedHosts checks the api service accepts exactly want and every
// other service passes no --allowed-host.
func assertAllowedHosts(t *testing.T, compose string, want []string) {
	t.Helper()
	commands := composeCommands(t, compose)
	if _, ok := commands["api"]; !ok {
		t.Fatalf("compose has no api command: %s", compose)
	}
	if got := allowedHosts(commands["api"]); !reflect.DeepEqual(got, want) {
		t.Errorf("api --allowed-host = %v, want %v", got, want)
	}
	for service, args := range commands {
		if service == "api" {
			continue
		}
		if got := allowedHosts(args); len(got) != 0 {
			t.Errorf("%s has --allowed-host %v, want none", service, got)
		}
	}
}

func tokenOutput() []byte {
	return []byte("created internal machine \"gateway\"\ntoken: " + testGatewayToken +
		"\nstore this token now; it is not shown again\n")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // path is a test temporary file.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

// makeBuildSource creates the two paths resolveBuildSource requires.
func makeBuildSource(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "cmd", "crucible"), 0o700); err != nil {
		t.Fatalf("mkdir cmd/crucible: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "deploy", "hub"), 0o700); err != nil {
		t.Fatalf("mkdir deploy/hub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "deploy", "hub", "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
}

func TestExpandHome(t *testing.T) {
	cases := map[string]string{
		"~":               "/home/test",
		"~/hub":           "/home/test/hub",
		"~other/hub":      "~other/hub",
		"/absolute/hub":   "/absolute/hub",
		"relative-folder": "relative-folder",
	}
	for input, want := range cases {
		if got := expandHome(input, "/home/test"); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestInitServerFirstRun(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	keyPath := hubsetup.PayloadKeyPath(hub)
	var keyCheckedBeforeAPI bool
	docker.upHook = func(services []string) {
		if strings.Join(services, ",") == "postgres,api" {
			if _, err := hubkey.LoadPayloadKey(keyPath); err != nil {
				t.Errorf("key was not usable before api started: %v", err)
			}
			keyCheckedBeforeAPI = true
		}
	}
	deps := testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health)
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t, deps, opts)
	if code != 0 {
		t.Fatalf("init server = %d, want 0; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}

	if got := fileMode(t, hub); got != 0o700 {
		t.Errorf("hub folder mode = %04o, want 0700", got)
	}

	envPath := hubsetup.EnvPath(hub)
	if got := fileMode(t, envPath); got != 0o600 {
		t.Errorf(".env mode = %04o, want 0600", got)
	}
	envBytes := readFile(t, envPath)
	env := hubsetup.ParseEnv(envBytes)
	if env.PostgresPassword == "" {
		t.Error(".env has no database password")
	}
	if env.GatewayToken != testGatewayToken {
		t.Errorf(".env gateway token = %q, want the token from add-internal", env.GatewayToken)
	}
	if env.UID != deps.UID || env.GID != deps.GID {
		t.Errorf(".env uid:gid = %d:%d, want %d:%d", env.UID, env.GID, deps.UID, deps.GID)
	}
	if env.BindAddress != "127.0.0.1" {
		t.Errorf(".env bind address = %q, want 127.0.0.1", env.BindAddress)
	}
	for _, key := range []string{
		hubsetup.EnvPostgresPassword,
		hubsetup.EnvGatewayToken,
		hubsetup.EnvUID,
		hubsetup.EnvGID,
		hubsetup.EnvBindAddress,
	} {
		if !strings.Contains(string(envBytes), key+"=") {
			t.Errorf(".env does not contain key %s", key)
		}
	}

	if !keyCheckedBeforeAPI {
		t.Error("api service started without key readiness check")
	}
	if got := fileMode(t, keyPath); got != 0o600 {
		t.Errorf("payload key mode = %04o, want 0600", got)
	}
	if info, err := os.Stat(keyPath); err != nil {
		t.Fatalf("stat payload key: %v", err)
	} else if info.Size() != 32 {
		t.Errorf("payload key size = %d, want 32", info.Size())
	}

	if got := fileMode(t, hubsetup.AnswersPath(hub)); got != 0o600 {
		t.Errorf("init-server.json mode = %04o, want 0600", got)
	}
	answers, found, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub))
	if err != nil || !found {
		t.Fatalf("LoadAnswers() = (%+v, %v, %v), want found", answers, found, err)
	}
	if answers.BindAddress != "127.0.0.1" || answers.RetentionDays != 30 {
		t.Errorf("answers = %+v, want loopback bind and 30 days", answers)
	}
	if answers.AdminUser != "admin" {
		t.Errorf("answers admin user = %q, want admin", answers.AdminUser)
	}
	if answers.HubID == "" {
		t.Error("answers hub id is empty; it must be recorded for ownership checks")
	}

	compose := string(readFile(t, hubsetup.ComposePath(hub)))
	for _, want := range []string{
		"image: crucible-hub:dev",
		"127.0.0.1:8800:8800",
		"127.0.0.1:8801:8801",
		`user: "${CRUCIBLE_UID}:${CRUCIBLE_GID}"`,
		`"720h"`,
		"./secrets/payload.key:/run/crucible/payload.key:ro",
		`CRUCIBLE_PAYLOAD_KEY_FILE: "/run/crucible/payload.key"`,
		hubsetup.HubFolderLabel + `: "` + hub + `"`,
		hubsetup.HubIDLabel + `: "` + answers.HubID + `"`,
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose does not contain %q", want)
		}
	}
	if got := strings.Count(compose, "./secrets/payload.key:/run/crucible/payload.key:ro"); got != 2 {
		t.Errorf("payload key mount appears %d times in compose, want 2 (api and gw)", got)
	}
	if got := strings.Count(compose, `CRUCIBLE_PAYLOAD_KEY_FILE: "/run/crucible/payload.key"`); got != 2 {
		t.Errorf("api key environment appears %d times in compose, want 2 (api and gw)", got)
	}
	// The gateway reaches the api service as http://api:8800, so "api" is
	// always accepted; the default loopback client address needs no extra flag.
	assertAllowedHosts(t, compose, []string{"api"})

	if len(docker.execCalls) != 2 {
		t.Fatalf("exec calls = %d, want 2 (reset-login and add-internal)", len(docker.execCalls))
	}
	wantExec := []string{"crucible", "server", "machine", "add-internal", "gateway"}
	gatewayCall := findExec(t, docker.execCalls, "machine")
	if gatewayCall.service != "api" || strings.Join(gatewayCall.args, " ") != strings.Join(wantExec, " ") {
		t.Errorf("add-internal call = %+v, want service api and args %v", gatewayCall, wantExec)
	}
	resetCall := findExec(t, docker.execCalls, "reset-login")
	wantReset := []string{"crucible", "server", "reset-login", "--username", "admin", "--stdin"}
	if resetCall.service != "api" || strings.Join(resetCall.args, " ") != strings.Join(wantReset, " ") {
		t.Errorf("reset-login call = %+v, want service api and args %v", resetCall, wantReset)
	}
	if string(resetCall.stdin) != testAdminPassword+"\n" {
		t.Errorf("reset-login stdin = %q, want the password on stdin", resetCall.stdin)
	}

	if len(docker.upCalls) != 2 {
		t.Fatalf("up calls = %v, want two", docker.upCalls)
	}
	if strings.Join(docker.upCalls[0], ",") != "postgres,api" {
		t.Errorf("first up call = %v, want postgres,api", docker.upCalls[0])
	}
	if strings.Join(docker.upCalls[1], ",") != "gw" {
		t.Errorf("second up call = %v, want gw", docker.upCalls[1])
	}

	wantHealth := []string{
		hubsetup.HealthURL("127.0.0.1", "8800"),
		hubsetup.HealthURL("127.0.0.1", "8801"),
	}
	if strings.Join(health.calls, ",") != strings.Join(wantHealth, ",") {
		t.Errorf("health calls = %v, want %v", health.calls, wantHealth)
	}

	combined := stdout + stderr
	if strings.Contains(combined, env.PostgresPassword) {
		t.Error("output leaks the database password")
	}
	if strings.Contains(combined, testGatewayToken) {
		t.Error("output leaks the gateway token")
	}
	if strings.Contains(combined, testAdminPassword) {
		t.Error("output leaks the admin password")
	}
	if !strings.Contains(stdout, "Back up "+keyPath) {
		t.Errorf("stdout does not tell the user to back up the payload key: %q", stdout)
	}
}

func TestInitServerRerunWithNoChanges(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("first init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	paths := []string{
		hubsetup.EnvPath(hub),
		hubsetup.ComposePath(hub),
		hubsetup.AnswersPath(hub),
		hubsetup.PayloadKeyPath(hub),
	}
	before := make(map[string][]byte, len(paths))
	for _, path := range paths {
		before[path] = readFile(t, path)
	}

	docker.mu.Lock()
	docker.upCalls = nil
	docker.execCalls = nil
	docker.mu.Unlock()
	health.mu.Lock()
	health.calls = nil
	health.mu.Unlock()

	// Address, bind, retention and the "change login?" question; no start
	// prompt because nothing changed.
	code, stdout, stderr = runInitServerCommand(t, testInitDeps("\n\n\n\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	for _, path := range paths {
		if got := readFile(t, path); !bytes.Equal(got, before[path]) {
			t.Errorf("%s changed on a re-run with no changes", path)
		}
	}
	if len(docker.upCalls) != 0 {
		t.Errorf("up calls on a no-change re-run = %v, want none", docker.upCalls)
	}
	if len(docker.execCalls) != 0 {
		t.Errorf("exec calls on a no-change re-run = %d, want none", len(docker.execCalls))
	}
	if !strings.Contains(stdout, "Nothing changed; containers were not restarted") {
		t.Errorf("stdout = %q, want the no-change line", stdout)
	}
}

func TestInitServerChangeBindAddress(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("first init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	env := hubsetup.ParseEnv(readFile(t, hubsetup.EnvPath(hub)))

	docker.mu.Lock()
	docker.upCalls = nil
	docker.execCalls = nil
	docker.mu.Unlock()
	health.mu.Lock()
	health.calls = nil
	health.mu.Unlock()

	// address, bind, exposure confirmation, retention, change-login, apply,
	// start.
	code, stdout, stderr = runInitServerCommand(t,
		testInitDeps("\n192.168.1.5\ny\n\n\ny\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "put a TLS front end or NetBird in front; the hub serves plain HTTP") {
		t.Errorf("output = %q, want a plain-HTTP warning for the non-loopback bind", combined)
	}
	if idx := strings.Index(stdout, "the hub serves plain HTTP"); idx < 0 || idx > strings.Index(stdout, "Apply?") {
		t.Errorf("warning is missing from the preview before Apply?: %q", stdout)
	}
	if strings.Contains(combined, env.PostgresPassword) {
		t.Error("preview leaks the database password")
	}
	if strings.Contains(combined, env.GatewayToken) {
		t.Error("preview leaks the gateway token")
	}
	if !strings.Contains(stdout, "[redacted]") {
		t.Errorf("preview does not mask secrets: %q", stdout)
	}

	envAfter := hubsetup.ParseEnv(readFile(t, hubsetup.EnvPath(hub)))
	if envAfter.BindAddress != "192.168.1.5" {
		t.Errorf(".env bind address = %q, want 192.168.1.5", envAfter.BindAddress)
	}
	compose := string(readFile(t, hubsetup.ComposePath(hub)))
	if !strings.Contains(compose, "192.168.1.5:8800:8800") ||
		!strings.Contains(compose, "192.168.1.5:8801:8801") {
		t.Errorf("compose does not publish on 192.168.1.5: %s", compose)
	}
	answers, _, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub))
	if err != nil {
		t.Fatalf("LoadAnswers() error = %v", err)
	}
	if answers.BindAddress != "192.168.1.5" {
		t.Errorf("saved bind address = %q, want 192.168.1.5", answers.BindAddress)
	}

	backups, err := os.ReadDir(hubsetup.BackupsPath(hub))
	if err != nil {
		t.Fatalf("read backups: %v", err)
	}
	if len(backups) == 0 {
		t.Error("no backup was written for the changed files")
	}

	if len(docker.upCalls) != 2 {
		t.Errorf("up calls = %v, want the stack restarted", docker.upCalls)
	}
	if len(docker.execCalls) != 0 {
		t.Errorf("exec calls = %d, want none (the token already exists)", len(docker.execCalls))
	}
}

func TestInitServerChangeAddressAddsAllowedHost(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("first init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	docker.mu.Lock()
	docker.upCalls = nil
	docker.execCalls = nil
	docker.mu.Unlock()
	health.mu.Lock()
	health.calls = nil
	health.mu.Unlock()

	// address, bind (unchanged), retention (unchanged), change-login, apply,
	// start.
	code, stdout, stderr = runInitServerCommand(t,
		testInitDeps("hub.lan\n\n\nn\ny\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	compose := string(readFile(t, hubsetup.ComposePath(hub)))
	// "api" is always accepted for the gateway; the non-loopback client address
	// adds a second flag on the api service only.
	assertAllowedHosts(t, compose, []string{"api", "hub.lan"})
	if !strings.Contains(stdout, "--allowed-host") {
		t.Errorf("preview does not show the compose change: %q", stdout)
	}
	answers, _, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub))
	if err != nil {
		t.Fatalf("LoadAnswers() error = %v", err)
	}
	if answers.Address != "hub.lan" {
		t.Errorf("saved address = %q, want hub.lan", answers.Address)
	}
	if len(docker.upCalls) != 2 {
		t.Errorf("up calls = %v, want the stack restarted after the address change", docker.upCalls)
	}
}

func TestInitServerRefusesAllInterfaces(t *testing.T) {
	for _, address := range []string{"0.0.0.0", "::"} {
		t.Run(address, func(t *testing.T) {
			hub := filepath.Join(t.TempDir(), "hub")
			docker := &fakeDocker{imageExists: true}
			deps := testInitDeps("\n"+address+"\n", docker, &fakeHealth{})
			code, stdout, stderr := runInitServerCommand(t, deps, initServerOptions{HubFolder: hub})
			if code != 1 {
				t.Fatalf("init server = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "binds every interface") {
				t.Errorf("stderr = %q, want it to refuse all interfaces", stderr)
			}
			if _, err := os.Stat(hubsetup.EnvPath(hub)); !errors.Is(err, os.ErrNotExist) {
				t.Error(".env was written despite the refused bind address")
			}
		})
	}
}

func TestInitServerNonLoopbackNeedsConfirmation(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true}
	deps := testInitDeps("\n192.168.1.5\nn\n", docker, &fakeHealth{})
	code, stdout, stderr := runInitServerCommand(t, deps, initServerOptions{HubFolder: hub})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "not confirmed") {
		t.Errorf("stderr = %q, want the unconfirmed-exposure message", stderr)
	}
	if _, err := os.Stat(hubsetup.EnvPath(hub)); !errors.Is(err, os.ErrNotExist) {
		t.Error(".env was written despite the declined exposure")
	}
}

func TestInitServerMissingImageStopsWithBuildCommand(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: false}
	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{}),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
	}
	want := "docker build -f deploy/hub/Dockerfile -t crucible-hub:dev ."
	if !strings.Contains(stdout, want) {
		t.Errorf("stdout = %q, want the build command %q", stdout, want)
	}
	if len(docker.upCalls) != 0 {
		t.Errorf("up calls = %v, want none before the image exists", docker.upCalls)
	}
	if len(docker.buildCalls) != 0 {
		t.Errorf("build calls = %v, want none without --build", docker.buildCalls)
	}
}

func TestInitServerBuildFlagBuildsImage(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	repo := t.TempDir()
	makeBuildSource(t, repo)
	docker := &fakeDocker{imageExists: false, execOutput: tokenOutput()}
	health := &fakeHealth{}
	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, health),
		initServerOptions{HubFolder: hub, Yes: true, BuildRepo: repo})
	if code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(docker.buildCalls) != 1 {
		t.Fatalf("build calls = %v, want one", docker.buildCalls)
	}
	got := docker.buildCalls[0]
	if got.repoDir != repo || got.dockerfile != hubsetup.DockerfilePath || got.image != "crucible-hub:dev" {
		t.Errorf("build call = %+v", got)
	}
	if !strings.Contains(stdout, "✓ Built image crucible-hub:dev") {
		t.Errorf("stdout = %q, want the build confirmation", stdout)
	}
	if len(docker.upCalls) != 2 {
		t.Errorf("up calls = %v, want the stack started", docker.upCalls)
	}
}

// TestInitServerBuildFlagBuildsEvenWhenImageExists checks that --build always
// rebuilds: an existing image with the same tag may be stale.
func TestInitServerBuildFlagBuildsEvenWhenImageExists(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	repo := t.TempDir()
	makeBuildSource(t, repo)
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, health),
		initServerOptions{HubFolder: hub, Yes: true, BuildRepo: repo})
	if code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(docker.buildCalls) != 1 {
		t.Fatalf("build calls = %v, want one even though the image exists", docker.buildCalls)
	}
	got := docker.buildCalls[0]
	if got.repoDir != repo || got.dockerfile != hubsetup.DockerfilePath || got.image != "crucible-hub:dev" {
		t.Errorf("build call = %+v", got)
	}
	if !strings.Contains(stdout, "✓ Built image crucible-hub:dev") {
		t.Errorf("stdout = %q, want the build confirmation", stdout)
	}
	if !strings.Contains(stdout, "✓ hub updated to the new image") {
		t.Errorf("stdout = %q, want the image-update confirmation", stdout)
	}
	if len(docker.upCalls) != 2 {
		t.Errorf("up calls = %v, want the stack started", docker.upCalls)
	}
}

func TestInitServerBuildValidatesSourceBeforePrompting(t *testing.T) {
	base := t.TempDir()
	fileNotDir := filepath.Join(base, "a-file")
	if err := os.WriteFile(fileNotDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	noCmd := filepath.Join(base, "no-cmd")
	if err := os.MkdirAll(filepath.Join(noCmd, "deploy", "hub"), 0o700); err != nil {
		t.Fatalf("mkdir no-cmd: %v", err)
	}
	if err := os.WriteFile(filepath.Join(noCmd, "deploy", "hub", "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	noDockerfile := filepath.Join(base, "no-dockerfile")
	if err := os.MkdirAll(filepath.Join(noDockerfile, "cmd", "crucible"), 0o700); err != nil {
		t.Fatalf("mkdir no-dockerfile: %v", err)
	}

	cases := []struct {
		name  string
		build string
		want  string
	}{
		{name: "missing folder", build: filepath.Join(base, "missing"), want: "does not exist"},
		{name: "not a folder", build: fileNotDir, want: "not a folder"},
		{name: "missing cmd/crucible", build: noCmd, want: "cmd/crucible"},
		{name: "missing Dockerfile", build: noDockerfile, want: "deploy/hub/Dockerfile"},
		{name: "tilde user name", build: "~repos/forge/crucible", want: "~/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := filepath.Join(t.TempDir(), "hub")
			docker := &fakeDocker{imageExists: true}
			code, stdout, stderr := runInitServerCommand(t,
				testInitDeps("", docker, &fakeHealth{}),
				initServerOptions{HubFolder: hub, BuildRepo: tc.build})
			if code != 1 {
				t.Fatalf("init server = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tc.want)
			}
			if strings.Contains(stdout, "Address clients use") || strings.Contains(stdout, "Admin username") {
				t.Errorf("init server asked questions before validating --build: %q", stdout)
			}
			assertNothingWritten(t, hub)
			if len(docker.buildCalls) != 0 {
				t.Errorf("build calls = %v, want none for an invalid source", docker.buildCalls)
			}
		})
	}
}

func TestInitServerBuildExpandsHomeTilde(t *testing.T) {
	home := t.TempDir()
	repo := filepath.Join(home, "src", "crucible")
	makeBuildSource(t, repo)
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: false, execOutput: tokenOutput()}
	deps := testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{})
	deps.HomeDir = func() (string, error) { return home, nil }

	code, stdout, stderr := runInitServerCommand(t, deps,
		initServerOptions{HubFolder: hub, Yes: true, BuildRepo: "~/src/crucible"})
	if code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(docker.buildCalls) != 1 {
		t.Fatalf("build calls = %v, want one", docker.buildCalls)
	}
	if got := docker.buildCalls[0].repoDir; got != repo {
		t.Errorf("build repoDir = %q, want expanded %q", got, repo)
	}
}

func TestInitServerLaterFailurePrintsResumeHint(t *testing.T) {
	const hint = "only partly set up"
	cases := []struct {
		name   string
		repo   bool
		docker func() *fakeDocker
		opts   func(hub, repo string) initServerOptions
		stdin  string
	}{
		{
			name: "build",
			repo: true,
			docker: func() *fakeDocker {
				return &fakeDocker{imageExists: false, buildErr: errors.New("build failed")}
			},
			opts: func(hub, repo string) initServerOptions {
				return initServerOptions{HubFolder: hub, Yes: true, BuildRepo: repo}
			},
			stdin: testAdminPassword + "\n" + testAdminPassword + "\n",
		},
		{
			name: "compose up",
			docker: func() *fakeDocker {
				return &fakeDocker{imageExists: true, upErr: errors.New("compose failed")}
			},
			opts: func(hub, _ string) initServerOptions {
				return initServerOptions{HubFolder: hub, Yes: true}
			},
			stdin: testAdminPassword + "\n" + testAdminPassword + "\n",
		},
		{
			name: "admin step",
			docker: func() *fakeDocker {
				return &fakeDocker{imageExists: true, execErr: errors.New("exec failed"), execStderr: "admin failed"}
			},
			opts: func(hub, _ string) initServerOptions {
				return initServerOptions{HubFolder: hub, Yes: true}
			},
			stdin: testAdminPassword + "\n" + testAdminPassword + "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := filepath.Join(t.TempDir(), "hub")
			repo := ""
			if tc.repo {
				repo = t.TempDir()
				makeBuildSource(t, repo)
				// Running makeBuildSource uses t; the source is kept for the command.
				_ = repo
			}
			docker := tc.docker()
			code, stdout, stderr := runInitServerCommand(t,
				testInitDeps(tc.stdin, docker, &fakeHealth{}), tc.opts(hub, repo))
			if code != 1 {
				t.Fatalf("init server = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if !strings.Contains(stdout, hint) {
				t.Errorf("stdout = %q, want the partly-set-up hint", stdout)
			}
			if !strings.Contains(stdout, "rerun crucible init server") {
				t.Errorf("stdout = %q, want it to say how to finish setup", stdout)
			}
			if !strings.Contains(stdout, "answers, key and database password") {
				t.Errorf("stdout = %q, want it to say the answers, key and password are kept", stdout)
			}
			if got := strings.Count(stdout, hint); got != 1 {
				t.Errorf("partly-set-up hint appeared %d times, want 1", got)
			}
		})
	}
}

func TestInitServerPasswordPromptStatesMinimum(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{}),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	want := fmt.Sprintf("New admin password (at least %d characters):", minAdminPasswordLength)
	if !strings.Contains(stdout, want) {
		t.Errorf("stdout = %q, want the password prompt %q", stdout, want)
	}
}

// TestInitServerRerunWithChangedImageRecreates checks that a re-run with no
// file changes still recreates the containers when the image behind the tag no
// longer matches what the running containers use.
func TestInitServerRerunWithChangedImageRecreates(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, imageID: "sha256:old", execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("first init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	// The tag now points at a new image, while api and gw still run the old
	// one. Nothing on disk changed, so only the image check can trigger a
	// restart.
	docker.mu.Lock()
	docker.imageID = "sha256:new"
	docker.containerImageIDs = map[string]string{"api": "sha256:old", "gw": "sha256:old"}
	docker.upCalls = nil
	docker.execCalls = nil
	docker.mu.Unlock()
	health.mu.Lock()
	health.calls = nil
	health.mu.Unlock()

	code, stdout, stderr = runInitServerCommand(t,
		testInitDeps("", docker, health), initServerOptions{HubFolder: hub, Yes: true})
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(docker.upCalls) != 2 {
		t.Fatalf("up calls on a changed-image re-run = %v, want the containers recreated", docker.upCalls)
	}
	if strings.Join(docker.upCalls[0], ",") != "postgres,api" {
		t.Errorf("first up call = %v, want postgres,api", docker.upCalls[0])
	}
	if strings.Join(docker.upCalls[1], ",") != "gw" {
		t.Errorf("second up call = %v, want gw", docker.upCalls[1])
	}
	if !strings.Contains(stdout, "✓ hub updated to the new image") {
		t.Errorf("stdout = %q, want the image-update confirmation", stdout)
	}
	if len(docker.execCalls) != 0 {
		t.Errorf("exec calls = %d, want none (the token and admin login already exist)", len(docker.execCalls))
	}
}

// TestInitServerExecFailureShowsStderrWithoutStdin checks that a failed command
// inside the api container shows its stderr and never the stdin secret.
func TestInitServerExecFailureShowsStderrWithoutStdin(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	const execStderr = "error: unknown flag: --username"
	password := "another-test-password-456" //nolint:gosec // test fixture, not a real credential.
	docker := &fakeDocker{
		imageExists: true,
		execErr:     errors.New("exit status 1"),
		execStderr:  execStderr,
	}
	health := &fakeHealth{}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+password+"\n"+password+"\ny\n", docker, health),
		initServerOptions{HubFolder: hub})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stdout=%q stderr=%q", code, stdout, stderr)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, execStderr) {
		t.Errorf("output does not show the command's stderr %q: %q", execStderr, combined)
	}
	if !strings.Contains(combined, "exit status 1") {
		t.Errorf("output does not show the command error: %q", combined)
	}
	if strings.Contains(combined, password) {
		t.Errorf("output contains the stdin password: %q", combined)
	}

	call := findExec(t, docker.execCalls, "reset-login")
	if string(call.stdin) != password+"\n" {
		t.Errorf("reset-login stdin = %q, want the password on stdin", call.stdin)
	}
}

func TestInitServerNoStartThenCreatesTokenOnStart(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub, NoStart: true}

	code, stdout, stderr := runInitServerCommand(t, testInitDeps("\n\n\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("init server --no-start = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(docker.upCalls) != 0 || len(docker.execCalls) != 0 {
		t.Errorf("--no-start called Docker: up=%v exec=%v", docker.upCalls, docker.execCalls)
	}
	env := hubsetup.ParseEnv(readFile(t, hubsetup.EnvPath(hub)))
	if env.GatewayToken != "" {
		t.Errorf("--no-start created a token without Postgres: %q", env.GatewayToken)
	}

	code, stdout, stderr = runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health),
		initServerOptions{HubFolder: hub})
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(docker.execCalls) != 2 {
		t.Fatalf("exec calls = %d, want reset-login and the token created on start", len(docker.execCalls))
	}
	env = hubsetup.ParseEnv(readFile(t, hubsetup.EnvPath(hub)))
	if env.GatewayToken != testGatewayToken {
		t.Errorf("gateway token = %q, want it written to .env only", env.GatewayToken)
	}
	if answers, _, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub)); err != nil {
		t.Fatalf("LoadAnswers: %v", err)
	} else if answers.AdminUser != "admin" {
		t.Errorf("answers admin user = %q, want admin", answers.AdminUser)
	}
	compose := string(readFile(t, hubsetup.ComposePath(hub)))
	if strings.Contains(compose, testGatewayToken) {
		t.Error("compose.yaml contains the gateway token")
	}
	if strings.Contains(stdout+stderr, testGatewayToken) {
		t.Error("output leaks the gateway token")
	}
}

func TestServerStatus(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	initDocker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	if code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", initDocker, &fakeHealth{}),
		initServerOptions{HubFolder: hub}); code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	env := hubsetup.ParseEnv(readFile(t, hubsetup.EnvPath(hub)))
	answers, _, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub))
	if err != nil {
		t.Fatalf("LoadAnswers() error = %v", err)
	}

	statusDocker := &fakeDocker{
		statuses: []hubsetup.ServiceStatus{
			{Service: "api", State: "running", Health: "healthy"},
			{Service: "gw", State: "running", Health: "healthy"},
			{Service: "postgres", State: "running", Health: "healthy"},
		},
		execOutput: []byte(`[
			{"name":"laptop","machine":"laptop","paired_at":"2026-01-01T00:00:00Z","last_seen_at":"2026-01-02T00:00:00Z","revoked":false,"internal":false},
			{"name":"desktop","machine":"desktop","paired_at":"2026-01-01T00:00:00Z","last_seen_at":"2026-01-02T00:00:00Z","revoked":false,"internal":false}
		]`),
	}

	var out, errOut bytes.Buffer
	deps := serverStatusDeps{
		Docker: statusDocker,
		Health: &fakeHealth{},
		Out:    &out,
	}
	cmd := buildServerStatusCommand(func(*cobra.Command) serverStatusDeps { return deps })
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--hub", hub})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("server status error = %v; stderr=%q", err, errOut.String())
	}

	text := out.String()
	for _, want := range []string{
		"hub folder: " + hub,
		"hub id: " + answers.HubID,
		"bind address: 127.0.0.1",
		"retention: 30 days",
		"payload key: present (0600)",
		"api  running (healthy)",
		"gw  running (healthy)",
		"postgres  running (healthy)",
		"api health: ok",
		"gateway health: ok",
		"paired machines: 2",
		"internal services: 0",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status output does not contain %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, env.PostgresPassword) {
		t.Error("status output leaks the database password")
	}
	if strings.Contains(text, env.GatewayToken) {
		t.Error("status output leaks the gateway token")
	}
	if len(statusDocker.execCalls) != 1 {
		t.Fatalf("status made %d exec calls, want 1", len(statusDocker.execCalls))
	}
	wantArgs := []string{"crucible", "server", "machine", "list", "--format", "json"}
	if got := statusDocker.execCalls[0].args; !reflect.DeepEqual(got, wantArgs) {
		t.Errorf("status exec args = %v, want %v", got, wantArgs)
	}
}

// TestServerStatusCountsWorkMachinesOnly checks that the status line excludes
// internal service machines and revoked machines.
func TestServerStatusCountsWorkMachinesOnly(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	initDocker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	if code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", initDocker, &fakeHealth{}),
		initServerOptions{HubFolder: hub}); code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	statusDocker := &fakeDocker{
		execOutput: []byte(`[
			{"name":"gateway","machine":"hub","paired_at":"2026-01-01T00:00:00Z","last_seen_at":null,"revoked":false,"internal":true},
			{"name":"laptop","machine":"laptop","paired_at":"2026-01-01T00:00:00Z","last_seen_at":null,"revoked":false,"internal":false},
			{"name":"desktop","machine":"desktop","paired_at":"2026-01-01T00:00:00Z","last_seen_at":null,"revoked":true,"internal":false}
		]`),
	}
	var out, errOut bytes.Buffer
	deps := serverStatusDeps{
		Docker: statusDocker,
		Health: &fakeHealth{},
		Out:    &out,
	}
	cmd := buildServerStatusCommand(func(*cobra.Command) serverStatusDeps { return deps })
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--hub", hub})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("server status error = %v; stderr=%q", err, errOut.String())
	}

	text := out.String()
	for _, want := range []string{"paired machines: 1", "internal services: 1"} {
		if !strings.Contains(text, want) {
			t.Errorf("status output does not contain %q:\n%s", want, text)
		}
	}
}

func TestServerStatusNotSetUp(t *testing.T) {
	var out, errOut bytes.Buffer
	deps := serverStatusDeps{
		Docker: &fakeDocker{},
		Health: &fakeHealth{},
		Out:    &out,
	}
	cmd := buildServerStatusCommand(func(*cobra.Command) serverStatusDeps { return deps })
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--hub", filepath.Join(t.TempDir(), "missing")})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("server status on a missing hub returned no error")
	}
	if !strings.Contains(err.Error(), "not set up") {
		t.Errorf("error = %q, want it to say the hub is not set up", err)
	}
}

// TestInitServerAdminPasswordOnlyOnStdin checks that the admin password is
// passed to the api container on stdin only, and never reaches an argument,
// output, error, the answers file, .env or compose.yaml.
// assertNothingWritten checks that a refused init server created no hub files
// and did not even create the hub folder.
func assertNothingWritten(t *testing.T, hub string) {
	t.Helper()
	for _, path := range []string{
		hubsetup.EnvPath(hub),
		hubsetup.ComposePath(hub),
		hubsetup.AnswersPath(hub),
		hubsetup.PayloadKeyPath(hub),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists after a refused init server", path)
		}
	}
	if _, err := os.Stat(hub); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("hub folder %s was created despite the refusal", hub)
	}
}

func TestInitServerRefusesForeignVolume(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{
		imageExists: true,
		volumeLabels: map[string]map[string]string{
			hubsetup.PostgresVolumeName: {
				hubsetup.HubFolderLabel: "/home/test/other-hub",
				hubsetup.HubIDLabel:     "another-hub-id",
			},
		},
	}

	code, _, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{}),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stderr=%q", code, stderr)
	}
	for _, want := range []string{
		"refusing to start",
		hubsetup.PostgresVolumeName,
		"/home/test/other-hub",
		"docker compose -f /home/test/other-hub/compose.yaml down -v",
		"--hub",
		"Nothing was changed",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr)
		}
	}
	assertNothingWritten(t, hub)
	if len(docker.upCalls) != 0 || len(docker.execCalls) != 0 || len(docker.buildCalls) != 0 {
		t.Errorf("refused init server called Docker to change things: up=%v exec=%v build=%v",
			docker.upCalls, docker.execCalls, docker.buildCalls)
	}
}

func TestInitServerRefusesUnlabelledVolume(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{
		imageExists: true,
		volumeLabels: map[string]map[string]string{
			hubsetup.PostgresVolumeName: {},
		},
	}

	code, _, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{}),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stderr=%q", code, stderr)
	}
	for _, want := range []string{"refusing to start", "no hub ownership labels"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr)
		}
	}
	assertNothingWritten(t, hub)
}

func TestInitServerRefusesForeignContainers(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{
		imageExists: true,
		containers: []hubsetup.ContainerInfo{
			{Name: "crucible-hub-api-1", Labels: map[string]string{
				hubsetup.HubFolderLabel: "/home/test/other-hub",
				hubsetup.HubIDLabel:     "another-hub-id",
			}},
		},
	}

	code, _, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{}),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stderr=%q", code, stderr)
	}
	for _, want := range []string{
		"refusing to start",
		"crucible-hub-api-1",
		"/home/test/other-hub",
		"docker compose -f /home/test/other-hub/compose.yaml down -v",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr)
		}
	}
	assertNothingWritten(t, hub)
	if len(docker.upCalls) != 0 || len(docker.execCalls) != 0 {
		t.Errorf("refused init server started or changed containers: up=%v exec=%v", docker.upCalls, docker.execCalls)
	}
}

// TestInitServerRefusesForeignHubID checks that a volume labelled with this
// folder but a different hub id is refused with the folder's removal command.
func TestInitServerRefusesForeignHubID(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{
		imageExists: true,
		volumeLabels: map[string]map[string]string{
			hubsetup.PostgresVolumeName: {
				hubsetup.HubFolderLabel: hub,
				hubsetup.HubIDLabel:     "another-hub-id",
			},
		},
	}

	code, _, stderr := runInitServerCommand(t,
		testInitDeps(testAdminPassword+"\n"+testAdminPassword+"\n", docker, &fakeHealth{}),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 1 {
		t.Fatalf("init server = %d, want 1; stderr=%q", code, stderr)
	}
	for _, want := range []string{
		"refusing to start",
		"another-hub-id",
		hub,
		"docker compose -f " + filepath.Join(hub, "compose.yaml") + " down -v",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr)
		}
	}
	assertNothingWritten(t, hub)
}

// TestInitServerRerunAcceptsOwnResources checks that resources labelled with
// this folder and the saved hub id are reused without a refusal.
func TestInitServerRerunAcceptsOwnResources(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("first init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	answers, _, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub))
	if err != nil {
		t.Fatalf("LoadAnswers() error = %v", err)
	}
	if answers.HubID == "" {
		t.Fatal("answers hub id is empty")
	}

	ownLabels := map[string]string{
		hubsetup.HubFolderLabel: hub,
		hubsetup.HubIDLabel:     answers.HubID,
	}
	docker.mu.Lock()
	docker.volumeLabels = map[string]map[string]string{hubsetup.PostgresVolumeName: ownLabels}
	docker.containers = []hubsetup.ContainerInfo{
		{Name: "crucible-hub-api-1", Labels: ownLabels},
		{Name: "crucible-hub-postgres-1", Labels: ownLabels},
	}
	docker.upCalls = nil
	docker.execCalls = nil
	docker.mu.Unlock()
	health.mu.Lock()
	health.calls = nil
	health.mu.Unlock()

	code, stdout, stderr = runInitServerCommand(t, testInitDeps("\n\n\n\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Nothing changed; containers were not restarted") {
		t.Errorf("stdout = %q, want the no-change line", stdout)
	}
	if len(docker.upCalls) != 0 {
		t.Errorf("up calls on an owned re-run = %v, want none", docker.upCalls)
	}
}

// TestServerStatusWarnsOnForeignFolder checks the status line's hub id and the
// warning for containers labelled with another hub folder.
func TestServerStatusWarnsOnForeignFolder(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	initDocker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	if code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", initDocker, &fakeHealth{}),
		initServerOptions{HubFolder: hub}); code != 0 {
		t.Fatalf("init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	answers, _, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hub))
	if err != nil {
		t.Fatalf("LoadAnswers() error = %v", err)
	}

	statusDocker := &fakeDocker{
		containers: []hubsetup.ContainerInfo{
			{Name: "crucible-hub-api-1", Labels: map[string]string{
				hubsetup.HubFolderLabel: hub,
				hubsetup.HubIDLabel:     answers.HubID,
			}},
			{Name: "crucible-hub-gw-1", Labels: map[string]string{
				hubsetup.HubFolderLabel: "/home/test/other-hub",
				hubsetup.HubIDLabel:     "another-hub-id",
			}},
			{Name: "crucible-hub-postgres-1"},
		},
		execOutput: []byte("[]"),
	}

	var out, errOut bytes.Buffer
	deps := serverStatusDeps{
		Docker: statusDocker,
		Health: &fakeHealth{},
		Out:    &out,
	}
	cmd := buildServerStatusCommand(func(*cobra.Command) serverStatusDeps { return deps })
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--hub", hub})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("server status error = %v; stderr=%q", err, errOut.String())
	}

	text := out.String()
	if !strings.Contains(text, "hub id: "+answers.HubID) {
		t.Errorf("status output does not show the hub id:\n%s", text)
	}
	if !strings.Contains(text, "warning: container crucible-hub-gw-1 belongs to hub folder /home/test/other-hub") {
		t.Errorf("status output does not warn about the other folder:\n%s", text)
	}
	if !strings.Contains(text, "warning: container crucible-hub-postgres-1 has no hub folder label") {
		t.Errorf("status output does not warn about the unlabelled container:\n%s", text)
	}
	if strings.Contains(text, "warning: container crucible-hub-api-1") {
		t.Errorf("status output warns about this hub's own container:\n%s", text)
	}
}

func TestInitServerAdminPasswordOnlyOnStdin(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	password := "another-test-password-456" //nolint:gosec // test fixture, not a real credential.

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+password+"\n"+password+"\ny\n", docker, health),
		initServerOptions{HubFolder: hub})
	if code != 0 {
		t.Fatalf("init server = %d, want 0; stdout=%q stderr=%q", code, stdout, stderr)
	}

	call := findExec(t, docker.execCalls, "reset-login")
	wantArgs := []string{"crucible", "server", "reset-login", "--username", "admin", "--stdin"}
	if strings.Join(call.args, " ") != strings.Join(wantArgs, " ") {
		t.Errorf("reset-login args = %v, want %v", call.args, wantArgs)
	}
	if string(call.stdin) != password+"\n" {
		t.Errorf("reset-login stdin = %q, want the password on stdin", call.stdin)
	}
	for _, arg := range call.args {
		if strings.Contains(arg, password) {
			t.Errorf("reset-login argument contains the password: %q", arg)
		}
	}

	combined := stdout + stderr
	if strings.Contains(combined, password) {
		t.Errorf("output contains the admin password: %q", combined)
	}
	for _, path := range []string{
		hubsetup.AnswersPath(hub),
		hubsetup.EnvPath(hub),
		hubsetup.ComposePath(hub),
	} {
		if strings.Contains(string(readFile(t, path)), password) {
			t.Errorf("%s contains the admin password", path)
		}
	}
}

func TestInitServerRerunUpdatesOldComposeForKeyMountAndKeepsKey(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	docker := &fakeDocker{imageExists: true, execOutput: tokenOutput()}
	health := &fakeHealth{}
	opts := initServerOptions{HubFolder: hub}

	code, stdout, stderr := runInitServerCommand(t,
		testInitDeps("\n\n\n\n"+testAdminPassword+"\n"+testAdminPassword+"\ny\n", docker, health), opts)
	if code != 0 {
		t.Fatalf("first init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	keyPath := hubsetup.PayloadKeyPath(hub)
	keyBefore := append([]byte(nil), readFile(t, keyPath)...)

	// Replace the rendered compose file with the pre-change template, which
	// had no key mount or key environment on the api service (gw kept both).
	composePath := hubsetup.ComposePath(hub)
	newCompose := string(readFile(t, composePath))
	//nolint:gosec // compose template text, not a credential
	const apiKeyBlock = `      # Event content and payload blocks share the hub's key file. Without a
      # usable key the API refuses event ingest and replay with 503 rather than
      # storing plain text.
      CRUCIBLE_PAYLOAD_KEY_FILE: "/run/crucible/payload.key"
    volumes:
      # Mounted read-only from the hub folder's secrets/ directory (mode 0600).
      - ./secrets/payload.key:/run/crucible/payload.key:ro
`
	if !strings.Contains(newCompose, apiKeyBlock) {
		t.Fatalf("rendered compose is missing the api key block")
	}
	oldCompose := strings.Replace(newCompose, apiKeyBlock, "", 1)
	if strings.Count(oldCompose, `CRUCIBLE_PAYLOAD_KEY_FILE: "/run/crucible/payload.key"`) != 1 {
		t.Fatalf("old compose should only configure the gw key environment")
	}
	if err := os.WriteFile(composePath, []byte(oldCompose), 0o644); err != nil { //nolint:gosec // compose files are written 0644
		t.Fatalf("write old compose: %v", err)
	}

	docker.mu.Lock()
	docker.upCalls = nil
	docker.execCalls = nil
	docker.mu.Unlock()
	health.mu.Lock()
	health.calls = nil
	health.mu.Unlock()

	// With --yes and an existing login there is no input; the changed compose
	// triggers a restart of api and gw.
	code, stdout, stderr = runInitServerCommand(t, testInitDeps("", docker, health),
		initServerOptions{HubFolder: hub, Yes: true})
	if code != 0 {
		t.Fatalf("second init server = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}

	keyAfter := readFile(t, keyPath)
	if !bytes.Equal(keyBefore, keyAfter) {
		t.Error("payload key changed on rerun; it must stay byte-identical")
	}
	if got := fileMode(t, keyPath); got != 0o600 {
		t.Errorf("payload key mode after rerun = %04o, want 0600", got)
	}
	if strings.Contains(stdout, "Generated payload encryption key") {
		t.Errorf("rerun regenerated the key: %q", stdout)
	}
	updated := string(readFile(t, composePath))
	for _, want := range []string{
		`CRUCIBLE_PAYLOAD_KEY_FILE: "/run/crucible/payload.key"`,
		"./secrets/payload.key:/run/crucible/payload.key:ro",
	} {
		if got := strings.Count(updated, want); got != 2 {
			t.Errorf("updated compose contains %q %d times, want 2 (api and gw)", want, got)
		}
	}
	if len(docker.upCalls) != 2 {
		t.Fatalf("up calls = %v, want api restart and gw", docker.upCalls)
	}
	if got := strings.Join(docker.upCalls[0], ","); got != "postgres,api" {
		t.Errorf("first up call = %q, want postgres,api to recreate api", got)
	}
	if got := strings.Join(docker.upCalls[1], ","); got != "gw" {
		t.Errorf("second up call = %q, want gw", got)
	}
	if len(docker.execCalls) != 0 {
		t.Errorf("exec calls = %d, want none", len(docker.execCalls))
	}
}
