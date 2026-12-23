package hubsetup

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDockerScript dispatches on the first two docker arguments and prints the
// output selected by FAKE_* environment variables. It lets the DockerCLI tests
// run without Docker and without contacting anything.
const fakeDockerScript = `#!/bin/sh
case "$1 $2" in
  "image inspect") out="$FAKE_IMAGE_OUT"; code="${FAKE_IMAGE_CODE:-0}" ;;
  "inspect --format") out="$FAKE_INSPECT_OUT"; code="${FAKE_INSPECT_CODE:-0}" ;;
  "inspect "*) out="$FAKE_INSPECT_JSON"; code="${FAKE_INSPECT_CODE:-0}" ;;
  "volume ls") out="$FAKE_VOLUME_LS"; code="${FAKE_VOLUME_LS_CODE:-0}" ;;
  "volume inspect") out="$FAKE_VOLUME_INSPECT"; code="${FAKE_VOLUME_INSPECT_CODE:-0}" ;;
  "ps -a") out="$FAKE_PS_A"; code="${FAKE_PS_A_CODE:-0}" ;;
  "compose ps") out="$FAKE_PS_OUT"; code="${FAKE_PS_CODE:-0}" ;;
  "compose up") out="$FAKE_UP_OUT"; code="${FAKE_UP_CODE:-0}" ;;
  "compose exec")
    if [ "${FAKE_EXEC_ECHO:-0}" = 1 ]; then out="$(cat)"; else cat >/dev/null; out="$FAKE_EXEC_OUT"; fi
    code="${FAKE_EXEC_CODE:-0}" ;;
  "build -f") out="$FAKE_BUILD_OUT"; code="${FAKE_BUILD_CODE:-0}" ;;
  *) out=""; code=0 ;;
esac
if [ -n "$FAKE_ERR" ]; then printf '%s' "$FAKE_ERR" >&2; fi
printf '%s' "$out"
exit "$code"
`

func installFakeDocker(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(fakeDockerScript), 0o700); err != nil { //nolint:gosec // an executable test helper
		t.Fatalf("write fake docker: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCoverageAnswersHelpers(t *testing.T) {
	id, err := NewHubID()
	if err != nil {
		t.Fatalf("NewHubID() error = %v", err)
	}
	if len(id) != 32 {
		t.Errorf("NewHubID() = %q, want 32 hex characters", id)
	}
	if second, _ := NewHubID(); second == id {
		t.Error("NewHubID() returned the same id twice")
	}

	home := t.TempDir()
	defaults := DefaultAnswers(home)
	if defaults.HubFolder != filepath.Join(home, ".crucible", "hub") {
		t.Errorf("HubFolder = %q, want under %q", defaults.HubFolder, home)
	}
	if defaults.Address != DefaultAddress || defaults.BindAddress != DefaultBindAddress ||
		defaults.RetentionDays != DefaultRetentionDays {
		t.Errorf("DefaultAnswers() = %+v, want the documented defaults", defaults)
	}

	cases := map[string]struct {
		got  string
		want string
	}{
		"answers":     {AnswersPath("/srv/hub"), "/srv/hub/" + AnswersFileName},
		"compose":     {ComposePath("/srv/hub"), "/srv/hub/" + ComposeFileName},
		"env":         {EnvPath("/srv/hub"), "/srv/hub/" + EnvFileName},
		"payload key": {PayloadKeyPath("/srv/hub"), "/srv/hub/" + SecretsDirName + "/" + PayloadKeyFileName},
		"backups":     {BackupsPath("/srv/hub"), "/srv/hub/" + BackupsDirName},
	}
	for name, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s path = %q, want %q", name, tc.got, tc.want)
		}
	}
}

func TestCoverageLoadAndMarshalAnswers(t *testing.T) {
	dir := t.TempDir()

	// A missing file is a first run.
	if _, found, err := LoadAnswers(filepath.Join(dir, "missing.json")); err != nil || found {
		t.Errorf("LoadAnswers(missing) = (_, %v, %v), want (_, false, nil)", found, err)
	}

	// A read failure is reported.
	if _, _, err := LoadAnswers(dir); err == nil {
		t.Error("LoadAnswers(directory) returned no error")
	}

	// Invalid JSON is reported.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write bad answers: %v", err)
	}
	if _, _, err := LoadAnswers(bad); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("LoadAnswers(bad) = %v, want a decode error", err)
	}

	// A zero retention is replaced with the default.
	zero := filepath.Join(dir, "zero.json")
	if err := os.WriteFile(zero, []byte(`{"retention_days":0}`), 0o600); err != nil {
		t.Fatalf("write zero answers: %v", err)
	}
	answers, found, err := LoadAnswers(zero)
	if err != nil || !found {
		t.Fatalf("LoadAnswers(zero) = (_, %v, %v), want found", found, err)
	}
	if answers.RetentionDays != DefaultRetentionDays {
		t.Errorf("retention = %d, want %d", answers.RetentionDays, DefaultRetentionDays)
	}

	// MarshalAnswers is deterministic and ends with a newline.
	data, err := MarshalAnswers(Answers{HubFolder: "/srv/hub", RetentionDays: 30})
	if err != nil {
		t.Fatalf("MarshalAnswers() error = %v", err)
	}
	again, _ := MarshalAnswers(Answers{HubFolder: "/srv/hub", RetentionDays: 30})
	if string(data) != string(again) {
		t.Error("MarshalAnswers() is not deterministic")
	}
	if !strings.HasSuffix(string(data), "\n") {
		t.Error("MarshalAnswers() did not end with a newline")
	}
}

func TestCoverageComposeHelpers(t *testing.T) {
	if got := VersionTag(""); got != "dev" {
		t.Errorf("VersionTag(\"\") = %q, want dev", got)
	}
	if got := VersionTag("1.2.3"); got != "1.2.3" {
		t.Errorf("VersionTag(1.2.3) = %q, want 1.2.3", got)
	}
	if got := VersionTag("   "); got != "dev" {
		t.Errorf("VersionTag(blank) = %q, want dev", got)
	}
	if got := ImageName("1.2.3"); got != "crucible-hub:1.2.3" {
		t.Errorf("ImageName() = %q, want crucible-hub:1.2.3", got)
	}
	if got := BuildCommand("1.2.3"); got != "docker build -f deploy/hub/Dockerfile -t crucible-hub:1.2.3 ." {
		t.Errorf("BuildCommand() = %q", got)
	}

	// RenderCompose rejects an empty bind address (the other validation
	// branches are already covered by the existing tests).
	if _, err := RenderCompose("dev", " ", "localhost", 30, "/srv/hub", "hub-id"); err == nil {
		t.Error("RenderCompose() accepted an empty bind address")
	}
}

func TestCoverageNewDatabasePassword(t *testing.T) {
	first, err := NewDatabasePassword()
	if err != nil {
		t.Fatalf("NewDatabasePassword() error = %v", err)
	}
	if len(first) != 48 {
		t.Errorf("password length = %d, want 48 hex characters", len(first))
	}
	if second, _ := NewDatabasePassword(); second == first {
		t.Error("NewDatabasePassword() returned the same value twice")
	}
	// The error branch is crypto/rand failing; it has no injection seam.
}

func TestCoverageHealthChecker(t *testing.T) {
	if got := HealthURL("127.0.0.1", "8800"); got != "http://127.0.0.1:8800/healthz" {
		t.Errorf("HealthURL() = %q", got)
	}
	if got := HealthURL("::1", "8800"); got != "http://[::1]:8800/healthz" {
		t.Errorf("HealthURL(IPv6) = %q", got)
	}

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(okSrv.Close)
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(badSrv.Close)

	ctx := context.Background()
	if err := (HTTPHealth{}).Check(ctx, okSrv.URL+"/healthz"); err != nil {
		t.Errorf("Check(ok) = %v", err)
	}
	if err := (HTTPHealth{}).Check(ctx, badSrv.URL+"/healthz"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("Check(bad status) = %v, want a 503 error", err)
	}
	// A malformed URL exercises the request-build error.
	if err := (HTTPHealth{}).Check(ctx, "http://bad host/healthz"); err == nil {
		t.Error("Check(bad URL) returned no error")
	}
	// A closed listener exercises the transport error.
	if err := (HTTPHealth{}).Check(ctx, "http://127.0.0.1:1/healthz"); err == nil {
		t.Error("Check(unreachable) returned no error")
	}

	// WaitHealth succeeds immediately.
	if err := WaitHealth(ctx, HTTPHealth{}, okSrv.URL+"/healthz", time.Second, time.Millisecond); err != nil {
		t.Errorf("WaitHealth(ok) = %v", err)
	}
	// A failing checker eventually times out. Passing zero timeout/interval
	// covers the default branches.
	shortCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := WaitHealth(shortCtx, HTTPHealth{}, badSrv.URL+"/healthz", 100*time.Millisecond, 10*time.Millisecond); err == nil {
		t.Error("WaitHealth(bad) returned no error")
	}
	// A context that is already cancelled stops the wait.
	cancelled, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if err := WaitHealth(cancelled, HTTPHealth{}, badSrv.URL+"/healthz", time.Second, time.Millisecond); err == nil {
		t.Error("WaitHealth(cancelled) returned no error")
	}
}

func TestCoverageDockerImageLookups(t *testing.T) {
	installFakeDocker(t)

	t.Run("ImageExists", func(t *testing.T) {
		t.Setenv("FAKE_IMAGE_CODE", "0")
		if exists, err := (DockerCLI{}).ImageExists(context.Background(), "crucible-hub:dev"); err != nil || !exists {
			t.Errorf("ImageExists(present) = (%v, %v), want (true, nil)", exists, err)
		}
		t.Setenv("FAKE_IMAGE_CODE", "1")
		if exists, err := (DockerCLI{}).ImageExists(context.Background(), "crucible-hub:dev"); err != nil || exists {
			t.Errorf("ImageExists(absent) = (%v, %v), want (false, nil)", exists, err)
		}
		t.Setenv("FAKE_IMAGE_CODE", "2")
		if _, err := (DockerCLI{}).ImageExists(context.Background(), "crucible-hub:dev"); err == nil {
			t.Error("ImageExists(failure) returned no error")
		}
	})

	t.Run("ImageID", func(t *testing.T) {
		t.Setenv("FAKE_IMAGE_CODE", "0")
		t.Setenv("FAKE_IMAGE_OUT", "sha256:abc\n")
		if id, err := (DockerCLI{}).ImageID(context.Background(), "crucible-hub:dev"); err != nil || id != "sha256:abc" {
			t.Errorf("ImageID(present) = (%q, %v)", id, err)
		}
		t.Setenv("FAKE_IMAGE_CODE", "1")
		if id, err := (DockerCLI{}).ImageID(context.Background(), "crucible-hub:dev"); err != nil || id != "" {
			t.Errorf("ImageID(absent) = (%q, %v), want empty", id, err)
		}
		t.Setenv("FAKE_IMAGE_CODE", "2")
		if _, err := (DockerCLI{}).ImageID(context.Background(), "crucible-hub:dev"); err == nil {
			t.Error("ImageID(failure) returned no error")
		}
	})

	t.Run("ContainerImageID", func(t *testing.T) {
		hub := t.TempDir()
		t.Setenv("FAKE_PS_CODE", "0")
		t.Setenv("FAKE_PS_OUT", "id1\nid2\n")
		t.Setenv("FAKE_INSPECT_CODE", "0")
		t.Setenv("FAKE_INSPECT_OUT", "sha256:def\n")
		if id, err := (DockerCLI{}).ContainerImageID(context.Background(), hub, "api"); err != nil || id != "sha256:def" {
			t.Errorf("ContainerImageID(running) = (%q, %v)", id, err)
		}
		t.Setenv("FAKE_PS_OUT", "")
		if id, err := (DockerCLI{}).ContainerImageID(context.Background(), hub, "api"); err != nil || id != "" {
			t.Errorf("ContainerImageID(no container) = (%q, %v), want empty", id, err)
		}
		t.Setenv("FAKE_PS_CODE", "1")
		if _, err := (DockerCLI{}).ContainerImageID(context.Background(), hub, "api"); err == nil {
			t.Error("ContainerImageID(ps failure) returned no error")
		}
		t.Setenv("FAKE_PS_CODE", "0")
		t.Setenv("FAKE_PS_OUT", "id1\n")
		t.Setenv("FAKE_INSPECT_CODE", "1")
		if _, err := (DockerCLI{}).ContainerImageID(context.Background(), hub, "api"); err == nil {
			t.Error("ContainerImageID(inspect failure) returned no error")
		}
	})
}

func TestCoverageDockerBuildUpStatus(t *testing.T) {
	installFakeDocker(t)

	t.Run("Build", func(t *testing.T) {
		repo := t.TempDir()
		t.Setenv("FAKE_BUILD_CODE", "0")
		t.Setenv("FAKE_BUILD_OUT", "build progress\n")
		var log strings.Builder
		if err := (DockerCLI{Log: &log}).Build(context.Background(), repo, "deploy/hub/Dockerfile", "crucible-hub:dev"); err != nil {
			t.Fatalf("Build() error = %v", err)
		}
		if log.String() != "build progress\n" {
			t.Errorf("Build log = %q, want the progress output", log.String())
		}
		t.Setenv("FAKE_BUILD_CODE", "1")
		if err := (DockerCLI{}).Build(context.Background(), repo, "deploy/hub/Dockerfile", "crucible-hub:dev"); err == nil {
			t.Error("Build(failure) returned no error")
		}
	})

	t.Run("Up", func(t *testing.T) {
		hub := t.TempDir()
		t.Setenv("FAKE_UP_CODE", "0")
		if err := (DockerCLI{}).Up(context.Background(), hub, "api", "gw"); err != nil {
			t.Errorf("Up() error = %v", err)
		}
		t.Setenv("FAKE_UP_CODE", "1")
		if err := (DockerCLI{}).Up(context.Background(), hub); err == nil {
			t.Error("Up(failure) returned no error")
		}
	})

	t.Run("Status", func(t *testing.T) {
		hub := t.TempDir()
		t.Setenv("FAKE_PS_CODE", "0")
		t.Setenv("FAKE_PS_OUT", `[{"Service":"api","State":"running","Health":"healthy"}]`)
		statuses, err := (DockerCLI{}).Status(context.Background(), hub)
		if err != nil {
			t.Fatalf("Status() error = %v", err)
		}
		if len(statuses) != 1 || statuses[0].Service != "api" || statuses[0].Health != "healthy" {
			t.Errorf("Status() = %+v", statuses)
		}
		t.Setenv("FAKE_PS_CODE", "1")
		if _, err := (DockerCLI{}).Status(context.Background(), hub); err == nil {
			t.Error("Status(failure) returned no error")
		}
		t.Setenv("FAKE_PS_CODE", "0")
		t.Setenv("FAKE_PS_OUT", "not json")
		if _, err := (DockerCLI{}).Status(context.Background(), hub); err == nil {
			t.Error("Status(invalid json) returned no error")
		}
	})
}

func TestCoverageDockerVolumeLabels(t *testing.T) {
	installFakeDocker(t)

	t.Setenv("FAKE_VOLUME_LS_CODE", "0")
	t.Setenv("FAKE_VOLUME_LS", "crucible_payloads\nother\n")
	t.Setenv("FAKE_VOLUME_INSPECT_CODE", "0")

	t.Setenv("FAKE_VOLUME_INSPECT", `{"owner":"hub"}`)
	labels, found, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads")
	if err != nil || !found || labels["owner"] != "hub" {
		t.Errorf("VolumeLabels(found) = (%v, %v, %v)", labels, found, err)
	}

	t.Setenv("FAKE_VOLUME_LS", "other\n")
	if _, found, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads"); err != nil || found {
		t.Errorf("VolumeLabels(missing) = (_, %v, %v), want not found", found, err)
	}

	t.Setenv("FAKE_VOLUME_LS", "crucible_payloads\n")
	t.Setenv("FAKE_VOLUME_INSPECT", "null")
	if labels, found, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads"); err != nil || !found || len(labels) != 0 {
		t.Errorf("VolumeLabels(null) = (%v, %v, %v), want an empty found map", labels, found, err)
	}
	t.Setenv("FAKE_VOLUME_INSPECT", "")
	if labels, found, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads"); err != nil || !found || len(labels) != 0 {
		t.Errorf("VolumeLabels(empty) = (%v, %v, %v), want an empty found map", labels, found, err)
	}
	t.Setenv("FAKE_VOLUME_INSPECT", "not json")
	if _, _, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads"); err == nil {
		t.Error("VolumeLabels(invalid labels) returned no error")
	}
	t.Setenv("FAKE_VOLUME_LS_CODE", "1")
	if _, _, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads"); err == nil {
		t.Error("VolumeLabels(list failure) returned no error")
	}
	t.Setenv("FAKE_VOLUME_LS_CODE", "0")
	t.Setenv("FAKE_VOLUME_INSPECT_CODE", "1")
	if _, _, err := (DockerCLI{}).VolumeLabels(context.Background(), "crucible_payloads"); err == nil {
		t.Error("VolumeLabels(inspect failure) returned no error")
	}
}

func TestCoverageDockerProjectContainers(t *testing.T) {
	installFakeDocker(t)

	t.Setenv("FAKE_PS_A_CODE", "0")
	t.Setenv("FAKE_PS_A", "id1\n")
	t.Setenv("FAKE_INSPECT_CODE", "0")
	t.Setenv("FAKE_INSPECT_JSON", `[{"Name":"/api","Config":{"Labels":{"owner":"hub"}}}]`)
	containers, err := (DockerCLI{}).ProjectContainers(context.Background(), "crucible")
	if err != nil {
		t.Fatalf("ProjectContainers() error = %v", err)
	}
	if len(containers) != 1 || containers[0].Name != "api" || containers[0].Labels["owner"] != "hub" {
		t.Errorf("ProjectContainers() = %+v", containers)
	}

	t.Setenv("FAKE_PS_A", "")
	if containers, err := (DockerCLI{}).ProjectContainers(context.Background(), "crucible"); err != nil || containers != nil {
		t.Errorf("ProjectContainers(empty) = (%v, %v), want nil", containers, err)
	}

	t.Setenv("FAKE_PS_A_CODE", "1")
	if _, err := (DockerCLI{}).ProjectContainers(context.Background(), "crucible"); err == nil {
		t.Error("ProjectContainers(ps failure) returned no error")
	}
	t.Setenv("FAKE_PS_A_CODE", "0")
	t.Setenv("FAKE_PS_A", "id1\n")
	t.Setenv("FAKE_INSPECT_CODE", "1")
	if _, err := (DockerCLI{}).ProjectContainers(context.Background(), "crucible"); err == nil {
		t.Error("ProjectContainers(inspect failure) returned no error")
	}
	t.Setenv("FAKE_INSPECT_CODE", "0")
	t.Setenv("FAKE_INSPECT_JSON", "not json")
	if _, err := (DockerCLI{}).ProjectContainers(context.Background(), "crucible"); err == nil {
		t.Error("ProjectContainers(invalid inspect JSON) returned no error")
	}
}

func TestCoverageExecAndExecInput(t *testing.T) {
	installFakeDocker(t)
	hub := t.TempDir()

	// Exec success.
	t.Setenv("FAKE_EXEC_CODE", "0")
	t.Setenv("FAKE_EXEC_OUT", "created machine\n")
	out, err := (DockerCLI{}).Exec(context.Background(), hub, "api", "machine", "create", "gateway")
	if err != nil || string(out) != "created machine\n" {
		t.Errorf("Exec() = (%q, %v)", out, err)
	}

	// Exec failure reports stderr through ExecError.
	t.Setenv("FAKE_EXEC_CODE", "1")
	t.Setenv("FAKE_ERR", "synthetic stderr")
	_, err = (DockerCLI{}).Exec(context.Background(), hub, "api", "machine", "create", "gateway")
	var execErr *ExecError
	if !errors.As(err, &execErr) {
		t.Fatalf("Exec(failure) error = %T %v, want *ExecError", err, err)
	}
	if !strings.Contains(execErr.Error(), "synthetic stderr") {
		t.Errorf("ExecError.Error() = %q, want stderr", execErr.Error())
	}
	if !errors.Is(execErr, execErr.Err) {
		t.Error("ExecError.Unwrap() does not expose the command error")
	}
	empty := (&ExecError{Service: "api", Err: errors.New("boom")}).Error()
	if strings.Contains(empty, "\n") {
		t.Errorf("ExecError.Error() with no stderr = %q, want no newline", empty)
	}

	// ExecInput passes stdin through and returns stdout.
	t.Setenv("FAKE_EXEC_CODE", "0")
	t.Setenv("FAKE_EXEC_ECHO", "1")
	const syntheticSecret = "synthetic-password-value" //nolint:gosec // test fixture, not a real credential.
	out, err = (DockerCLI{}).ExecInput(context.Background(), hub, "api", []byte(syntheticSecret), "login", "reset")
	if err != nil || string(out) != syntheticSecret {
		t.Errorf("ExecInput() = (%q, %v)", out, err)
	}

	// ExecInput failure must never echo the stdin secret.
	t.Setenv("FAKE_EXEC_CODE", "1")
	t.Setenv("FAKE_EXEC_ECHO", "0")
	t.Setenv("FAKE_ERR", "reset failed")
	_, err = (DockerCLI{}).ExecInput(context.Background(), hub, "api", []byte(syntheticSecret), "login", "reset")
	if err == nil {
		t.Fatal("ExecInput(failure) returned no error")
	}
	if strings.Contains(err.Error(), syntheticSecret) {
		t.Error("ExecInput error contains the stdin secret")
	}
}

func TestCoverageParseComposePS(t *testing.T) {
	statuses, err := parseComposePS([]byte(`[{"Service":"api","State":"running"}]`))
	if err != nil || len(statuses) != 1 || statuses[0].Service != "api" {
		t.Errorf("parseComposePS(array) = (%+v, %v)", statuses, err)
	}
	statuses, err = parseComposePS([]byte("{\"Service\":\"gw\",\"State\":\"running\"}\n{\"Service\":\"api\",\"State\":\"exited\"}\n"))
	if err != nil || len(statuses) != 2 || statuses[0].Service != "gw" {
		t.Errorf("parseComposePS(lines) = (%+v, %v)", statuses, err)
	}
	if statuses, err := parseComposePS(nil); err != nil || statuses != nil {
		t.Errorf("parseComposePS(empty) = (%+v, %v)", statuses, err)
	}
	if _, err := parseComposePS([]byte("not json\n")); err == nil {
		t.Error("parseComposePS(invalid) returned no error")
	}
	// An array that parses but is empty.
	if statuses, err := parseComposePS([]byte("[]")); err != nil || len(statuses) != 0 {
		t.Errorf("parseComposePS([]) = (%+v, %v)", statuses, err)
	}
}

func TestCoverageLogWriter(t *testing.T) {
	if w := (DockerCLI{}).logWriter(); w != io.Discard {
		t.Errorf("logWriter(nil) = %T, want io.Discard", w)
	}
	var buf strings.Builder
	if w := (DockerCLI{Log: &buf}).logWriter(); w != &buf {
		t.Error("logWriter(Log) did not return the configured writer")
	}
}
