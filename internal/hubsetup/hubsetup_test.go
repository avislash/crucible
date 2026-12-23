package hubsetup

import (
	"strings"
	"testing"
	"time"
)

func TestRenderComposeSubstitutesInstallValues(t *testing.T) {
	const (
		hubFolder = "/srv/crucible/hub"
		hubID     = "0123456789abcdef0123456789abcdef"
	)
	compose, err := RenderCompose("0.1.0", "192.168.1.5", "localhost", 30, hubFolder, hubID)
	if err != nil {
		t.Fatalf("RenderCompose() error = %v", err)
	}
	text := string(compose)

	for _, want := range []string{
		"image: crucible-hub:0.1.0",
		"192.168.1.5:8800:8800",
		"192.168.1.5:8801:8801",
		`user: "${CRUCIBLE_UID}:${CRUCIBLE_GID}"`,
		`"720h"`,
		"./secrets/payload.key:/run/crucible/payload.key:ro",
		HubFolderLabel + `: "` + hubFolder + `"`,
		HubIDLabel + `: "` + hubID + `"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("compose does not contain %q", want)
		}
	}
	// Every service container and the volume carry the ownership labels.
	if got := strings.Count(text, HubFolderLabel); got != 4 {
		t.Errorf("%s appears %d times, want on three services and the volume", HubFolderLabel, got)
	}
	if got := strings.Count(text, HubIDLabel); got != 4 {
		t.Errorf("%s appears %d times, want on three services and the volume", HubIDLabel, got)
	}
	for _, placeholder := range []string{
		composeVersionPlaceholder,
		composeBindPlaceholder,
		composeRetentionPlaceholder,
		composeHubFolderPlaceholder,
		composeHubIDPlaceholder,
	} {
		if strings.Contains(text, placeholder) {
			t.Errorf("compose still contains placeholder %q", placeholder)
		}
	}
	if strings.Contains(text, "0.0.0.0:8800:8800") {
		t.Error("compose publishes the API on all interfaces")
	}
	// The gateway always posts to http://api:8800, so the api service must
	// accept the Compose service name regardless of the client address.
	if !strings.Contains(text, `"--allowed-host", "api"`) {
		t.Error("compose does not always allow the gateway's api service name")
	}
	if got := strings.Count(text, "--allowed-host"); got != 1 {
		t.Errorf("--allowed-host appears %d times, want only the api service name for a loopback client", got)
	}
}

func TestRenderComposeAllowedHost(t *testing.T) {
	cases := []struct {
		name     string
		address  string
		wantHost string // "" means no --allowed-host flag
	}{
		{name: "localhost", address: "localhost"},
		{name: "loopback IPv4", address: "127.0.0.1"},
		{name: "loopback IPv6", address: "::1"},
		{name: "LAN name", address: "hub.lan", wantHost: "hub.lan"},
		{name: "LAN name with port", address: "hub.lan:8800", wantHost: "hub.lan"},
		{name: "IPv4", address: "192.168.1.5", wantHost: "192.168.1.5"},
		{name: "IPv6", address: "2001:db8::1", wantHost: "2001:db8::1"},
		{name: "URL", address: "http://hub.lan:8800", wantHost: "hub.lan"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compose, err := RenderCompose("dev", "127.0.0.1", tc.address, 30, "/srv/hub", "hub-id")
			if err != nil {
				t.Fatalf("RenderCompose() error = %v", err)
			}
			text := string(compose)
			// The api service always accepts the gateway's Compose service
			// name, whatever client address the install uses.
			const gatewayHost = `"--allowed-host", "api"`
			if !strings.Contains(text, gatewayHost) {
				t.Errorf("compose does not contain %q:\n%s", gatewayHost, text)
			}
			if tc.wantHost == "" {
				if got := strings.Count(text, "--allowed-host"); got != 1 {
					t.Errorf("--allowed-host appears %d times, want only the gateway's api service name for %q", got, tc.address)
				}
				return
			}
			want := `"--allowed-host", "` + tc.wantHost + `"`
			if !strings.Contains(text, want) {
				t.Errorf("compose does not contain %q:\n%s", want, text)
			}
			// The gateway only serves /healthz and the pass-through, so it has
			// no Host check and must not be given a flag it does not define.
			if got := strings.Count(text, "--allowed-host"); got != 2 {
				t.Errorf("--allowed-host appears %d times, want the gateway name plus the client address", got)
			}
		})
	}
}

func TestRenderComposeRejectsBadRetention(t *testing.T) {
	if _, err := RenderCompose("dev", "127.0.0.1", "localhost", 0, "/srv/hub", "hub-id"); err == nil {
		t.Error("RenderCompose() with zero retention returned no error")
	}
}

func TestRenderComposeRejectsNonAbsoluteHubFolder(t *testing.T) {
	if _, err := RenderCompose("dev", "127.0.0.1", "localhost", 30, "hub", "hub-id"); err == nil {
		t.Error("RenderCompose() with a relative hub folder returned no error")
	}
}

func TestRenderComposeRejectsEmptyHubID(t *testing.T) {
	if _, err := RenderCompose("dev", "127.0.0.1", "localhost", 30, "/srv/hub", ""); err == nil {
		t.Error("RenderCompose() with an empty hub id returned no error")
	}
}

func TestNormalizeBindAddress(t *testing.T) {
	cases := []struct {
		input    string
		want     string
		loopback bool
		wantErr  bool
	}{
		{input: "127.0.0.1", want: "127.0.0.1", loopback: true},
		{input: "localhost", want: "127.0.0.1", loopback: true},
		{input: "::1", want: "::1", loopback: true},
		{input: "192.168.1.5", want: "192.168.1.5", loopback: false},
		{input: "10.0.0.2", want: "10.0.0.2", loopback: false},
		{input: "0.0.0.0", wantErr: true},
		{input: "::", wantErr: true},
		{input: "not-an-ip", wantErr: true},
		{input: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			got, loopback, err := NormalizeBindAddress(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeBindAddress(%q) returned no error", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeBindAddress(%q) error = %v", tc.input, err)
			}
			if got != tc.want || loopback != tc.loopback {
				t.Errorf("NormalizeBindAddress(%q) = (%q, %v), want (%q, %v)",
					tc.input, got, loopback, tc.want, tc.loopback)
			}
		})
	}
}

func TestComposeBindValue(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1":   "127.0.0.1",
		"192.168.1.5": "192.168.1.5",
		"::1":         "[::1]",
		"2001:db8::1": "[2001:db8::1]",
	}
	for address, want := range cases {
		if got := ComposeBindValue(address); got != want {
			t.Errorf("ComposeBindValue(%q) = %q, want %q", address, got, want)
		}
	}
}

func TestMaskEnvHidesSecrets(t *testing.T) {
	const password = "db-password-value"
	const token = "placeholder-token-value" //nolint:gosec // test fixture, not a real token.
	data := RenderEnv(Env{
		PostgresPassword: password,
		GatewayToken:     token,
		UID:              1,
		GID:              2,
		BindAddress:      "192.168.1.5",
	})

	masked := string(MaskEnv(data))
	if strings.Contains(masked, password) {
		t.Error("masked .env contains the database password")
	}
	if strings.Contains(masked, token) {
		t.Error("masked .env contains the gateway token")
	}
	if !strings.Contains(masked, EnvPostgresPassword+"=[redacted]") {
		t.Error("masked .env does not mark the database password redacted")
	}
	if !strings.Contains(masked, EnvGatewayToken+"=[redacted]") {
		t.Error("masked .env does not mark the gateway token redacted")
	}
	if !strings.Contains(masked, EnvUID+"=1") {
		t.Error("masked .env dropped a non-secret key")
	}
	if !strings.Contains(masked, EnvBindAddress+"=192.168.1.5") {
		t.Error("masked .env dropped the bind address")
	}
}

func TestRenderEnvRoundTrip(t *testing.T) {
	want := Env{ //nolint:gosec // test fixture, not a real credential.
		PostgresPassword: "abc123",
		GatewayToken:     "placeholder-token",
		UID:              1000,
		GID:              1001,
		BindAddress:      "127.0.0.1",
	}
	got := ParseEnv(RenderEnv(want))
	if got != want {
		t.Errorf("ParseEnv(RenderEnv(%+v)) = %+v", want, got)
	}
}

func TestParseInternalToken(t *testing.T) {
	output := []byte("created internal machine \"gateway\"\ntoken: placeholder-token\nstore this token now; it is not shown again\n")
	token, err := ParseInternalToken(output)
	if err != nil {
		t.Fatalf("ParseInternalToken() error = %v", err)
	}
	if token != "placeholder-token" { //nolint:gosec // test fixture, not a real token.
		t.Errorf("token = %q, want %q", token, "placeholder-token")
	}

	if _, err := ParseInternalToken([]byte("created internal machine \"gateway\"\n")); err == nil {
		t.Error("ParseInternalToken() without a token line returned no error")
	}
}

func TestCountMachines(t *testing.T) {
	cases := []struct {
		name         string
		output       string
		wantWork     int
		wantInternal int
	}{
		{
			// An empty JSON array is what `machine list --format json` prints when
			// there are no rows; the header is never counted.
			name:   "empty list",
			output: "[]",
		},
		{
			name: "only the gateway",
			output: `[{"name":"gateway","machine":"hub","paired_at":"2026-01-01T00:00:00Z",` +
				`"last_seen_at":null,"revoked":false,"internal":true}]`,
			wantInternal: 1,
		},
		{
			name: "two work machines, one revoked",
			output: `[{"name":"laptop","machine":"laptop","paired_at":"2026-01-01T00:00:00Z",` +
				`"last_seen_at":"2026-01-02T00:00:00Z","revoked":false,"internal":false},` +
				`{"name":"desktop","machine":"desktop","paired_at":"2026-01-01T00:00:00Z",` +
				`"last_seen_at":null,"revoked":true,"internal":false}]`,
			wantWork: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := ParseMachineList([]byte(tc.output))
			if err != nil {
				t.Fatalf("ParseMachineList() error = %v", err)
			}
			if got := CountWorkMachines(entries); got != tc.wantWork {
				t.Errorf("CountWorkMachines() = %d, want %d", got, tc.wantWork)
			}
			if got := CountInternalServices(entries); got != tc.wantInternal {
				t.Errorf("CountInternalServices() = %d, want %d", got, tc.wantInternal)
			}
		})
	}
}

func TestParseMachineListShape(t *testing.T) {
	output := []byte(`[{"name":"gateway","machine":"hub",` +
		`"paired_at":"2026-12-11T10:00:00Z","last_seen_at":null,` +
		`"revoked":false,"internal":true}]`)
	entries, err := ParseMachineList(output)
	if err != nil {
		t.Fatalf("ParseMachineList() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("ParseMachineList() returned %d entries, want 1", len(entries))
	}
	got := entries[0]
	if got.Name != "gateway" || got.Machine != "hub" || !got.Internal || got.Revoked {
		t.Errorf("entry = %+v, want gateway/hub internal", got)
	}
	if got.PairedAt == nil || !got.PairedAt.Equal(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("paired_at = %v, want 2026-12-11T10:00:00Z", got.PairedAt)
	}
	if got.LastSeenAt != nil {
		t.Errorf("last_seen_at = %v, want nil", got.LastSeenAt)
	}

	if _, err := ParseMachineList([]byte("not json")); err == nil {
		t.Error("ParseMachineList() accepted invalid JSON")
	}
}

func TestLoadAnswersMissingIsNotAnError(t *testing.T) {
	answers, found, err := LoadAnswers(t.TempDir() + "/init-server.json")
	if err != nil {
		t.Fatalf("LoadAnswers() error = %v", err)
	}
	if found {
		t.Error("LoadAnswers() reported a missing file as found")
	}
	if answers.RetentionDays != 0 {
		t.Errorf("answers = %+v, want zero value", answers)
	}
}
