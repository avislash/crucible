package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/avislash/crucible/internal/relay"
)

func recordingDoctorDeps(t *testing.T, relayHandler http.HandlerFunc) doctorDeps {
	t.Helper()
	relaySrv := httptest.NewServer(relayHandler)
	t.Cleanup(relaySrv.Close)
	hubSrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	t.Cleanup(hubSrv.Close)
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(directSrv.Close)
	return doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, true)
}

func TestDoctorRecordingCheckOK(t *testing.T) {
	type call struct{ method, path string }
	gotCh := make(chan call, 1)
	deps := recordingDoctorDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == relay.RecordingPath {
			select {
			case gotCh <- call{method: r.Method, path: r.URL.Path}:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	code, stdout := runDoctorCommand(t, deps)
	if code != 0 {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "✓ recording") ||
		!strings.Contains(stdout, "model calls are recorded on the hub as laptop") {
		t.Errorf("doctor output missing recording success:\n%s", stdout)
	}
	select {
	case got := <-gotCh:
		if got.method != http.MethodGet || got.path != relay.RecordingPath {
			t.Errorf("doctor called %s %s, want GET %s", got.method, got.path, relay.RecordingPath)
		}
	default:
		t.Error("doctor never called the relay's recording check")
	}
}

func TestDoctorRecordingCheckCauses(t *testing.T) {
	cases := []struct {
		cause   string
		wantFix string
	}{
		{
			cause:   "missing_token",
			wantFix: "restart the crucible service (`systemctl --user restart crucible.service`), and update it if the hub was updated",
		},
		{cause: "invalid_token", wantFix: "run `crucible pair --force`"},
		{cause: "revoked", wantFix: "run `crucible pair --force`"},
		{cause: "internal_token", wantFix: "run `crucible pair --force`"},
		{cause: "lookup_error", wantFix: "check the hub gateway and its database connection"},
	}
	for _, tc := range cases {
		t.Run(tc.cause, func(t *testing.T) {
			deps := recordingDoctorDeps(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == relay.RecordingPath {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, fmt.Sprintf(
						`{"recording":false,"cause":%q,"machine":"unknown"}`, tc.cause))
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			code, stdout := runDoctorCommand(t, deps)
			if code != 1 {
				t.Fatalf("doctor = %d, want 1\n%s", code, stdout)
			}
			for _, want := range []string{"✗ recording", "model calls are not recorded: " + tc.cause, tc.wantFix} {
				if !strings.Contains(stdout, want) {
					t.Errorf("doctor output missing %q:\n%s", want, stdout)
				}
			}
		})
	}
}

func TestDoctorRecordingCheckHubUnreachable(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	relayURL := relaySrv.URL
	relaySrv.Close()

	hubSrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	t.Cleanup(hubSrv.Close)
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(directSrv.Close)

	deps := doctorTestDeps(t, relayURL, hubSrv.URL, directSrv.URL, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 {
		t.Fatalf("doctor = %d, want 1\n%s", code, stdout)
	}
	for _, want := range []string{"✗ recording", "hub unreachable", "check the hub and the gateway address"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("doctor output missing %q:\n%s", want, stdout)
		}
	}
}

func TestDoctorRecordingCheckRoutingOff(t *testing.T) {
	var hits atomic.Int32
	deps := recordingDoctorDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == relay.RecordingPath {
			hits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	})
	settings := filepath.Join(deps.Env.Home, ".claude", "settings.json")
	if err := os.WriteFile(settings, []byte(`{"model":"opus"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	code, stdout := runDoctorCommand(t, deps)
	if code != 0 {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "✓ recording") ||
		!strings.Contains(stdout, "routing is off; model calls are not recorded") {
		t.Errorf("doctor output missing routing-off recording note:\n%s", stdout)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("recording check hit the relay %d times with routing off, want 0", got)
	}
}
