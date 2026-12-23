package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

func validClientStatusMap() map[string]any {
	return map[string]any{
		"route_mode":              "proxy",
		"relay_ok":                true,
		"hub_reachable":           true,
		"recording_model_calls":   true,
		"recording_hook_events":   false,
		"ca_expires_at":           "2027-01-01T00:00:00Z",
		"ca_hosts":                []string{"example.com", "localhost"},
		"remote_control_possible": false,
		"version":                 "0.1.0",
		"uptime_s":                int64(42),
	}
}

func encodeClientStatus(t *testing.T, fields map[string]any) string {
	t.Helper()
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("encode client status: %v", err)
	}
	return string(body)
}

func postClientStatus(t *testing.T, client *http.Client, baseURL, token, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		baseURL+"/v1/client/status", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build client status request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/client/status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read client status response: %v", err)
	}
	return resp.StatusCode, resp.Header.Clone(), string(data)
}

func TestClientStatusAuth(t *testing.T) {
	validBody := encodeClientStatus(t, validClientStatusMap())

	t.Run("no token is 401", func(t *testing.T) {
		fake := newFakeStore()
		srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
		t.Cleanup(srv.Close)
		status, _, _ := postClientStatus(t, srv.Client(), srv.URL, "", validBody)
		if status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", status)
		}
	})

	t.Run("revoked token is 401", func(t *testing.T) {
		fake := newFakeStore()
		revokedToken := newTestMachineToken()
		fake.addMachine("revoked", "revoked", revokedToken, true)
		srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
		t.Cleanup(srv.Close)
		status, _, _ := postClientStatus(t, srv.Client(), srv.URL, revokedToken, validBody)
		if status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", status)
		}
	})

	t.Run("internal machine is 403", func(t *testing.T) {
		fake := newFakeStore()
		internalToken := newTestMachineToken()
		addFakeMachine(fake, "gateway", "hub", internalToken, true)
		srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
		t.Cleanup(srv.Close)
		status, _, _ := postClientStatus(t, srv.Client(), srv.URL, internalToken, validBody)
		if status != http.StatusForbidden {
			t.Errorf("status = %d, want 403", status)
		}
	})
}

func TestClientStatusIdentityComesFromToken(t *testing.T) {
	fake := newFakeStore()
	otherToken := newTestMachineToken()
	fake.addMachine("other", "other", otherToken, false)
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	// A body trying to name another machine is an unknown field and is
	// rejected without touching either row.
	fields := validClientStatusMap()
	fields["machine"] = "other"
	status, _, bodyWithMachine := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, encodeClientStatus(t, fields))
	if status != http.StatusBadRequest {
		t.Fatalf("body naming another machine = %d, want 400; body = %q", status, bodyWithMachine)
	}
	machines, err := fake.ListMachines(context.Background())
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	for _, m := range machines {
		if m.ClientStatus != nil {
			t.Fatalf("rejected body changed machine %q status: %s", m.Name, m.ClientStatus.Status)
		}
	}

	// A valid report with the default machine's token updates only that
	// machine.
	status, _, body := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, encodeClientStatus(t, validClientStatusMap()))
	if status != http.StatusNoContent {
		t.Fatalf("valid status = %d, want 204; body = %q", status, body)
	}
	machines, err = fake.ListMachines(context.Background())
	if err != nil {
		t.Fatalf("ListMachines after report: %v", err)
	}
	for _, m := range machines {
		switch m.Name {
		case testMachineName:
			if m.ClientStatus == nil {
				t.Errorf("default machine has no status after its own report")
			} else if !strings.Contains(string(m.ClientStatus.Status), `"route_mode":"proxy"`) {
				t.Errorf("default machine status = %s, want the posted status", m.ClientStatus.Status)
			}
		case "other":
			if m.ClientStatus != nil {
				t.Errorf("other machine status changed by default token: %s", m.ClientStatus.Status)
			}
		}
	}
}

func TestClientStatusValidation(t *testing.T) {
	tooManyHosts := make([]string, maxCAHosts+1)
	for i := range tooManyHosts {
		tooManyHosts[i] = "host" + strconv.Itoa(i) + ".example.com"
	}

	cases := []struct {
		name      string
		status    int
		mutate    func(map[string]any)
		rawBody   string
		scaleBody bool
	}{
		{name: "unknown field", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["unexpected"] = true }},
		{name: "bad route mode", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["route_mode"] = "direct" }},
		{name: "ipv4 host", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["ca_hosts"] = []string{"192.168.1.10"} }},
		{name: "ipv6 host", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["ca_hosts"] = []string{"2001:db8::1"} }},
		{name: "wildcard host", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["ca_hosts"] = []string{"*.example.com"} }},
		{name: "uppercase host", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["ca_hosts"] = []string{"Example.com"} }},
		{name: "too many hosts", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["ca_hosts"] = tooManyHosts }},
		{name: "over-long version", status: http.StatusBadRequest, mutate: func(m map[string]any) {
			m["version"] = strings.Repeat("a", maxStatusVersionLength+1)
		}},
		{name: "non-printable version", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["version"] = "v1\n" }},
		{name: "bad ca expiry", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["ca_expires_at"] = "tomorrow" }},
		{name: "negative uptime", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["uptime_s"] = int64(-1) }},
		{name: "uptime over ten years", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["uptime_s"] = maxUptimeSeconds + 1 }},
		{name: "null bool", status: http.StatusBadRequest, mutate: func(m map[string]any) { m["relay_ok"] = nil }},
		{name: "missing field", status: http.StatusBadRequest, mutate: func(m map[string]any) { delete(m, "version") }},
		{name: "body over cap", status: http.StatusRequestEntityTooLarge, scaleBody: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeStore()
			srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
			t.Cleanup(srv.Close)

			var body string
			if tc.scaleBody {
				body = encodeClientStatus(t, validClientStatusMap())
				body += strings.Repeat(" ", int(clientStatusMaxBodyBytes)+1-len(body))
			} else {
				fields := validClientStatusMap()
				if tc.mutate != nil {
					tc.mutate(fields)
				}
				body = encodeClientStatus(t, fields)
			}
			status, _, respBody := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
			if status != tc.status {
				t.Errorf("status = %d, want %d; body = %q", status, tc.status, respBody)
			}
			if tc.status == http.StatusBadRequest || tc.status == http.StatusRequestEntityTooLarge {
				machines, err := fake.ListMachines(context.Background())
				if err != nil {
					t.Fatalf("ListMachines: %v", err)
				}
				for _, m := range machines {
					if m.ClientStatus != nil {
						t.Errorf("rejected report stored a status for %q", m.Name)
					}
				}
			}
		})
	}
}

func TestClientStatusValidBoundaries(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	fields := map[string]any{
		"route_mode":              "off",
		"relay_ok":                false,
		"hub_reachable":           false,
		"recording_model_calls":   false,
		"recording_hook_events":   false,
		"ca_expires_at":           nil,
		"ca_hosts":                []string{},
		"remote_control_possible": false,
		"version":                 strings.Repeat("v", maxStatusVersionLength),
		"uptime_s":                maxUptimeSeconds,
	}
	status, _, body := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, encodeClientStatus(t, fields))
	if status != http.StatusNoContent {
		t.Fatalf("boundary status = %d, want 204; body = %q", status, body)
	}
}

func TestClientStatusRateLimit(t *testing.T) {
	fake := newFakeStore()
	otherToken := newTestMachineToken()
	fake.addMachine("other", "other", otherToken, false)
	invalidToken := newTestMachineToken()
	fake.addMachine("third", "third", invalidToken, false)

	current := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return current },
	}))
	t.Cleanup(srv.Close)

	fields := validClientStatusMap()
	body := encodeClientStatus(t, fields)
	status, _, respBody := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
	if status != http.StatusNoContent {
		t.Fatalf("first report = %d, want 204; body = %q", status, respBody)
	}

	status, header, respBody := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
	if status != http.StatusTooManyRequests {
		t.Fatalf("second report = %d, want 429; body = %q", status, respBody)
	}
	retryAfter := header.Get("Retry-After")
	seconds, err := strconv.Atoi(retryAfter)
	if err != nil || seconds <= 0 {
		t.Errorf("Retry-After = %q, want a positive integer", retryAfter)
	}

	// Another token is independent.
	status, _, respBody = postClientStatus(t, srv.Client(), srv.URL, otherToken, body)
	if status != http.StatusNoContent {
		t.Errorf("other token report = %d, want 204; body = %q", status, respBody)
	}

	// A rejected report does not consume the window.
	status, _, _ = postClientStatus(t, srv.Client(), srv.URL, invalidToken, `{"route_mode":"bad"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid report = %d, want 400", status)
	}
	status, _, respBody = postClientStatus(t, srv.Client(), srv.URL, invalidToken, body)
	if status != http.StatusNoContent {
		t.Errorf("report after invalid = %d, want 204; body = %q", status, respBody)
	}

	// The window has passed, so the first token can report again.
	current = current.Add(clientStatusMinInterval)
	status, _, respBody = postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
	if status != http.StatusNoContent {
		t.Errorf("report after interval = %d, want 204; body = %q", status, respBody)
	}
}

func TestClientStatusAdminListAndLogOncePerChange(t *testing.T) {
	fake := newFakeStore()
	plainToken := newTestMachineToken()
	fake.addMachine("plain", "plain", plainToken, false)
	current := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	logs := &syncBuffer{}
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Key:   testAPIKey,
		Log:   logs,
		Now:   func() time.Time { return current },
	}))
	t.Cleanup(srv.Close)

	fields := validClientStatusMap()
	fields["version"] = "ver-MARKER"
	fields["ca_hosts"] = []string{"marker.example"}
	body := encodeClientStatus(t, fields)
	status, _, respBody := postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
	if status != http.StatusNoContent {
		t.Fatalf("report = %d, want 204; body = %q", status, respBody)
	}
	defaultID := fake.machineID(testMachineName)
	wantLog := "client status from " + strconv.FormatInt(defaultID, 10) + ": route=proxy relay_ok=true"
	if !strings.Contains(logs.String(), wantLog) {
		t.Errorf("logs = %q, want %q", logs.String(), wantLog)
	}
	if strings.Contains(logs.String(), "marker.example") || strings.Contains(logs.String(), "ver-MARKER") {
		t.Errorf("logs contain the request body: %q", logs.String())
	}

	// The same status after the rate-limit window updates received_at but is
	// not logged again.
	current = current.Add(clientStatusMinInterval + time.Second)
	status, _, respBody = postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
	if status != http.StatusNoContent {
		t.Fatalf("repeat report = %d, want 204; body = %q", status, respBody)
	}
	if got := strings.Count(logs.String(), "client status from"); got != 1 {
		t.Errorf("log lines after repeat = %d, want 1; logs = %q", got, logs.String())
	}

	// A changed status is logged once more.
	current = current.Add(clientStatusMinInterval + time.Second)
	fields["route_mode"] = "off"
	fields["relay_ok"] = false
	body = encodeClientStatus(t, fields)
	status, _, respBody = postClientStatus(t, srv.Client(), srv.URL, testMachineToken, body)
	if status != http.StatusNoContent {
		t.Fatalf("changed report = %d, want 204; body = %q", status, respBody)
	}
	if got := strings.Count(logs.String(), "client status from"); got != 2 {
		t.Errorf("log lines after change = %d, want 2; logs = %q", got, logs.String())
	}
	if !strings.Contains(logs.String(), ": route=off relay_ok=false") {
		t.Errorf("logs = %q, want the changed route and relay state", logs.String())
	}

	// The admin list carries the status and received_at, and null for a
	// machine that has not reported.
	status, adminBody := adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/machines", testSessionCookie(), true, "")
	if status != http.StatusOK {
		t.Fatalf("admin machines = %d, want 200; body = %q", status, adminBody)
	}
	var rows []map[string]any
	if err := json.Unmarshal(adminBody, &rows); err != nil {
		t.Fatalf("decode admin machines %q: %v", adminBody, err)
	}
	var defaultRow, plainRow map[string]any
	for _, row := range rows {
		switch row["name"] {
		case testMachineName:
			defaultRow = row
		case "plain":
			plainRow = row
		}
	}
	if defaultRow == nil || plainRow == nil {
		t.Fatalf("admin machines = %s, want both machines", adminBody)
	}
	statusObj, ok := defaultRow["client_status"].(map[string]any)
	if !ok {
		t.Fatalf("default client_status = %#v, want an object", defaultRow["client_status"])
	}
	if statusObj["route_mode"] != "off" || statusObj["relay_ok"] != false || statusObj["version"] != "ver-MARKER" {
		t.Errorf("client_status = %#v, want the reported values", statusObj)
	}
	hosts, ok := statusObj["ca_hosts"].([]any)
	if !ok || len(hosts) != 1 || hosts[0] != "marker.example" {
		t.Errorf("client_status.ca_hosts = %#v, want [marker.example]", statusObj["ca_hosts"])
	}
	received, ok := defaultRow["client_status_received_at"].(string)
	if !ok {
		t.Fatalf("client_status_received_at = %#v, want a string", defaultRow["client_status_received_at"])
	}
	receivedAt, err := time.Parse(time.RFC3339, received)
	if err != nil {
		t.Fatalf("parse client_status_received_at %q: %v", received, err)
	}
	if !receivedAt.Equal(current) {
		t.Errorf("client_status_received_at = %s, want the hub clock %s", receivedAt, current)
	}
	if age := current.Sub(receivedAt); age < 0 || age > time.Minute {
		t.Errorf("staleness = %s, want a small non-negative age", age)
	}
	if v, exists := plainRow["client_status"]; !exists || v != nil {
		t.Errorf("plain client_status = %#v (present %v), want null", v, exists)
	}
	if v, exists := plainRow["client_status_received_at"]; !exists || v != nil {
		t.Errorf("plain client_status_received_at = %#v (present %v), want null", v, exists)
	}

	// The admin list is not exposed to a plain machine token.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		srv.URL+"/v1/admin/machines", nil)
	if err != nil {
		t.Fatalf("build machine request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testMachineToken)
	machineResp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET admin machines with machine token: %v", err)
	}
	defer func() { _ = machineResp.Body.Close() }()
	machineBody, _ := io.ReadAll(machineResp.Body)
	if machineResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("machine token on admin list = %d, want 401", machineResp.StatusCode)
	}
	if strings.Contains(string(machineBody), "client_status") {
		t.Errorf("machine token response exposed client_status: %q", machineBody)
	}

	// The machine event API response does not expose the status either.
	evStatus, evBody, err := postEvents(srv.Client(), srv.URL,
		marshalBatch(t, []event.Event{testEvent(current, event.KindPrompt, map[string]any{"prompt": "x"})}), nil)
	if err != nil {
		t.Fatalf("post event: %v", err)
	}
	if evStatus != http.StatusOK {
		t.Fatalf("post event = %d, want 200; body = %q", evStatus, evBody)
	}
	if strings.Contains(evBody, "client_status") {
		t.Errorf("events response exposed client_status: %q", evBody)
	}
}
