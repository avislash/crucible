package gw

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// captureSink records every event for assertions.
type captureSink struct {
	mu     sync.Mutex
	events []event.Event
	notify chan struct{}
}

func newCaptureSink() *captureSink {
	return &captureSink{notify: make(chan struct{}, 1)}
}

func (s *captureSink) Send(ev event.Event) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *captureSink) snapshot() []event.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]event.Event(nil), s.events...)
}

func (s *captureSink) wait(t *testing.T, n int, timeout time.Duration) []event.Event {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if evs := s.snapshot(); len(evs) >= n {
			return evs
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for %d events; got %d: %+v", n, len(s.snapshot()), s.snapshot())
		}
		select {
		case <-s.notify:
		case <-time.After(remaining):
		}
	}
}

// newRecordingGateway starts the gateway with a local fake upstream and a sink.
func newRecordingGateway(t *testing.T, upstreamURL string, sink Sink, logOut io.Writer) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL %q: %v", upstreamURL, err)
	}
	s := New(Config{Log: logOut, Sink: sink, Tokens: newTestTokenLookup()})
	s.upstream = u
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

type gwFixture struct {
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           string            `json:"query"`
	RequestHeaders  map[string]string `json:"request_headers"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"response_headers"`
	RequestBody     json.RawMessage   `json:"request_body"`
	ResponseSSE     string            `json:"response_sse"`
	ResponseBody    json.RawMessage   `json:"response_body"`
}

func loadFixture(t *testing.T, name string) gwFixture {
	t.Helper()
	path := filepath.Join("..", "..", "..", "testdata", "gw", "claude-code-2.1.332", name)
	data, err := os.ReadFile(path) //nolint:gosec // path is a fixed fixture name under testdata
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	var fx gwFixture
	if err := json.Unmarshal(data, &fx); err != nil {
		t.Fatalf("decode fixture %s: %v", path, err)
	}
	return fx
}

func sendFixtureRequest(t *testing.T, gwSrv *httptest.Server, fx gwFixture) {
	t.Helper()
	rawURL := gwSrv.URL + anthropicPrefix + fx.Path
	if fx.Query != "" {
		rawURL += "?" + fx.Query
	}
	var body io.Reader
	if len(fx.RequestBody) > 0 {
		body = bytes.NewReader(fx.RequestBody)
	}
	req, err := http.NewRequestWithContext(context.Background(), fx.Method, rawURL, body)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for name, value := range fx.RequestHeaders {
		req.Header.Set(name, value)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("%s %s through gateway: %v", fx.Method, fx.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read response: %v", err)
	}
}

// serveFixture returns an upstream that answers with the fixture's status,
// headers and compressed SSE.
func serveFixture(t *testing.T, fx gwFixture) *httptest.Server {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != fx.Method {
			t.Errorf("upstream method = %s, want %s", r.Method, fx.Method)
		}
		if r.URL.Path != fx.Path {
			t.Errorf("upstream path = %s, want %s", r.URL.Path, fx.Path)
		}
		if r.URL.RawQuery != fx.Query {
			t.Errorf("upstream query = %q, want %q", r.URL.RawQuery, fx.Query)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		for name, value := range fx.ResponseHeaders {
			w.Header().Set(name, value)
		}
		w.WriteHeader(fx.Status)
		if fx.ResponseSSE != "" {
			zw := gzip.NewWriter(w)
			if _, err := zw.Write([]byte(fx.ResponseSSE)); err != nil {
				t.Errorf("gzip SSE: %v", err)
			}
			if err := zw.Close(); err != nil {
				t.Errorf("close gzip SSE: %v", err)
			}
		}
	})
}

func eventOfKind(t *testing.T, evs []event.Event, kind event.Kind) event.Event {
	t.Helper()
	for _, ev := range evs {
		if ev.Kind == kind {
			return ev
		}
	}
	t.Fatalf("no %s event in %+v", kind, evs)
	return event.Event{}
}

func eventNumber(t *testing.T, data map[string]any, key string) int64 {
	t.Helper()
	switch v := data[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			t.Fatalf("data[%q] = %v, want a number", key, v)
		}
		return n
	default:
		t.Fatalf("data[%q] = %v (%T), want a number", key, v, v)
		return 0
	}
}

func TestFixture01HeadProducesNoEvents(t *testing.T) {
	fx := loadFixture(t, "01-head-api_hello.json")
	sink := newCaptureSink()
	up := serveFixture(t, fx)
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	sendFixtureRequest(t, gwSrv, fx)

	// Give any asynchronous recorder a chance to (incorrectly) emit.
	time.Sleep(100 * time.Millisecond)
	if evs := sink.snapshot(); len(evs) != 0 {
		t.Fatalf("HEAD /api/hello produced events: %+v", evs)
	}
}

func TestFixture02GatewayEvents(t *testing.T) {
	fx := loadFixture(t, "02-post-v1_messages.json")
	sink := newCaptureSink()
	up := serveFixture(t, fx)
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	sendFixtureRequest(t, gwSrv, fx)
	evs := sink.wait(t, 3, 3*time.Second)
	if len(evs) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(evs), evs)
	}

	req := evs[0]
	if req.Kind != event.KindModelRequest {
		t.Fatalf("first event = %s, want model.request", req.Kind)
	}
	if req.Session != "cc_00000000-0000-4000-8000-000000000001" {
		t.Errorf("session = %q, want the header session", req.Session)
	}
	if got := req.Data["claude_session_id"]; got != "00000000-0000-4000-8000-000000000001" {
		t.Errorf("claude_session_id = %v", got)
	}
	if got := req.Data["class"]; got != "turn" {
		t.Errorf("class = %v, want turn", got)
	}
	if got := req.Data["model"]; got != "claude-opus-5-5" {
		t.Errorf("model = %v", got)
	}
	if got := eventNumber(t, req.Data, "tools_count"); got != 16 {
		t.Errorf("tools_count = %d, want 16", got)
	}
	if got := eventNumber(t, req.Data, "system_blocks"); got != 3 {
		t.Errorf("system_blocks = %d, want 3", got)
	}
	if got := eventNumber(t, req.Data, "messages_count"); got != 2 {
		t.Errorf("messages_count = %d, want 2", got)
	}
	if got := eventNumber(t, req.Data, "max_tokens"); got != 128000 {
		t.Errorf("max_tokens = %d, want 128000", got)
	}
	if got := req.Data["thinking"]; got != "adaptive" {
		t.Errorf("thinking = %v, want adaptive", got)
	}
	if got := req.Data["effort"]; got != "medium" {
		t.Errorf("effort = %v, want medium", got)
	}
	if got := req.Data["stream"]; got != true {
		t.Errorf("stream = %v, want true", got)
	}
	if got := eventNumber(t, req.Data, "request_bytes"); got <= 0 {
		t.Errorf("request_bytes = %d, want positive", got)
	}

	tool := evs[1]
	if tool.Kind != event.KindToolIntent {
		t.Fatalf("second event = %s, want tool.intent", tool.Kind)
	}
	if got := tool.Data["tool"]; got != "Bash" {
		t.Errorf("tool = %v, want Bash", got)
	}
	if got := tool.Data["tool_use_id"]; got != "toolu_000000000000000000000002" {
		t.Errorf("tool_use_id = %v", got)
	}
	if got := eventNumber(t, tool.Data, "index"); got != 0 {
		t.Errorf("index = %d, want 0", got)
	}

	resp := evs[2]
	if resp.Kind != event.KindModelResponse {
		t.Fatalf("third event = %s, want model.response", resp.Kind)
	}
	checkSharedRequestID(t, req, tool, resp)
	checkResponse(t, resp, responseWant{
		status:         200,
		stopReason:     "tool_use",
		input:          2,
		cacheCreation:  35195,
		cacheRead:      0,
		output:         74,
		thinking:       0,
		context:        35197,
		serviceTier:    "standard",
		speed:          "standard",
		inferenceGeo:   "global",
		safeguard:      false,
		incompleteWant: false,
	})
}

func TestFixture03GatewayEvents(t *testing.T) {
	fx := loadFixture(t, "03-post-v1_messages.json")
	sink := newCaptureSink()
	up := serveFixture(t, fx)
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	sendFixtureRequest(t, gwSrv, fx)
	evs := sink.wait(t, 2, 3*time.Second)
	if len(evs) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(evs), evs)
	}

	req := evs[0]
	if req.Kind != event.KindModelRequest || req.Data["class"] != "turn" {
		t.Fatalf("first event = %+v, want a turn model.request", req)
	}
	if got := eventNumber(t, req.Data, "messages_count"); got != 4 {
		t.Errorf("messages_count = %d, want 4", got)
	}

	resp := evs[1]
	checkSharedRequestID(t, req, resp)
	checkResponse(t, resp, responseWant{
		status:         200,
		stopReason:     "end_turn",
		input:          2,
		cacheCreation:  84,
		cacheRead:      35195,
		output:         3,
		thinking:       0,
		context:        35281,
		serviceTier:    "standard",
		speed:          "standard",
		inferenceGeo:   "global",
		safeguard:      false,
		incompleteWant: false,
	})
}

func checkSharedRequestID(t *testing.T, evs ...event.Event) {
	t.Helper()
	want := evs[0].Data["request_id"]
	if want == "" {
		t.Fatal("request_id is empty")
	}
	for _, ev := range evs[1:] {
		if got := ev.Data["request_id"]; got != want {
			t.Errorf("%s request_id = %v, want %v", ev.Kind, got, want)
		}
	}
}

type responseWant struct {
	status         int
	stopReason     string
	input          int64
	cacheCreation  int64
	cacheRead      int64
	output         int64
	thinking       int64
	context        int64
	serviceTier    string
	speed          string
	inferenceGeo   string
	safeguard      bool
	incompleteWant bool
}

func checkResponse(t *testing.T, resp event.Event, want responseWant) {
	t.Helper()
	data := resp.Data
	if got := eventNumber(t, data, "status"); got != int64(want.status) {
		t.Errorf("status = %d, want %d", got, want.status)
	}
	if got := data["stop_reason"]; got != want.stopReason {
		t.Errorf("stop_reason = %v, want %q", got, want.stopReason)
	}
	for key, expected := range map[string]int64{
		"input_tokens":                want.input,
		"cache_creation_input_tokens": want.cacheCreation,
		"cache_read_input_tokens":     want.cacheRead,
		"output_tokens":               want.output,
		"thinking_tokens":             want.thinking,
		"context_tokens":              want.context,
	} {
		if got := eventNumber(t, data, key); got != expected {
			t.Errorf("%s = %d, want %d", key, got, expected)
		}
	}
	for key, expected := range map[string]string{
		"service_tier":  want.serviceTier,
		"speed":         want.speed,
		"inference_geo": want.inferenceGeo,
	} {
		if got := data[key]; got != expected {
			t.Errorf("%s = %v, want %q", key, got, expected)
		}
	}
	if got := data["safeguard_results_present"]; got != want.safeguard {
		t.Errorf("safeguard_results_present = %v, want %v", got, want.safeguard)
	}
	_, incomplete := data["incomplete"]
	if incomplete != want.incompleteWant {
		t.Errorf("incomplete = %v, want %v; reason = %v; data = %+v", incomplete, want.incompleteWant, data["reason"], data)
	}
	if _, ok := data["cache_creation"]; !ok {
		t.Error("cache_creation split is missing")
	}
	if _, ok := data["ttft_ms"]; !ok {
		t.Error("ttft_ms is missing")
	}
	if _, ok := data["duration_ms"]; !ok {
		t.Error("duration_ms is missing")
	}
}

func TestClassifySyntheticBodies(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "turn",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}],"system":[{"type":"text","text":"s"}],"tools":[{"name":"Bash"}],"max_tokens":10}`,
			want: "turn",
		},
		{
			name: "title",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","title":"Answer"}},"max_tokens":10}`,
			want: "title",
		},
		{
			name: "quota",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1}`,
			want: "quota",
		},
		{
			name: "other",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`,
			want: "other",
		},
		{
			name: "long quota message is other",
			body: `{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("a", quotaShortMessageMax+1) + `"}],"max_tokens":1}`,
			want: "other",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(parseRequestBody([]byte(tc.body))); got != tc.want {
				t.Errorf("classify = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnlinkedSession(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":false}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	evs := sink.wait(t, 2, 3*time.Second)
	reqEv := eventOfKind(t, evs, event.KindModelRequest)
	if reqEv.Session != "" {
		t.Errorf("session = %q, want empty", reqEv.Session)
	}
	if got := reqEv.Data["unlinked"]; got != true {
		t.Errorf("unlinked = %v, want true", got)
	}
	if _, ok := reqEv.Data["claude_session_id"]; ok {
		t.Error("claude_session_id is present on an unlinked event")
	}
	if err := reqEv.Validate(); err != nil {
		t.Errorf("Validate(unlinked request) = %v", err)
	}
	respEv := eventOfKind(t, evs, event.KindModelResponse)
	if respEv.Session != "" || respEv.Data["unlinked"] != true {
		t.Errorf("response session = %q, unlinked = %v; want empty and true", respEv.Session, respEv.Data["unlinked"])
	}
}

func TestMetadataSessionFallback(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"session-from-metadata\"}"},"max_tokens":10,"stream":false}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	reqEv := eventOfKind(t, sink.wait(t, 2, 3*time.Second), event.KindModelRequest)
	if reqEv.Session != "cc_session-from-metadata" {
		t.Errorf("session = %q, want cc_session-from-metadata", reqEv.Session)
	}
	if got := reqEv.Data["claude_session_id"]; got != "session-from-metadata" {
		t.Errorf("claude_session_id = %v", got)
	}
}

func TestRequestTruncation(t *testing.T) {
	sink := newCaptureSink()
	var upstreamBytes atomic.Int64
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		upstreamBytes.Store(n)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":true,"pad":"` +
		strings.Repeat("a", maxSideBytes) + `"}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if got := upstreamBytes.Load(); got != int64(len(body)) {
		t.Errorf("upstream received %d bytes, want the whole %d-byte body", got, len(body))
	}
	evs := sink.wait(t, 1, 3*time.Second)
	reqEv := eventOfKind(t, evs, event.KindModelRequest)
	if got := reqEv.Data["truncated"]; got != true {
		t.Errorf("truncated = %v, want true", got)
	}
	if got := eventNumber(t, reqEv.Data, "request_bytes"); got != int64(len(body)) {
		t.Errorf("request_bytes = %d, want %d", got, len(body))
	}
}

// blockingSink blocks every Send until release is closed.
type blockingSink struct {
	release <-chan struct{}
}

func (s *blockingSink) Send(event.Event) { <-s.release }

func TestBlockingSinkDoesNotDelayForwarding(t *testing.T) {
	release := make(chan struct{})
	sink := &blockingSink{release: release}
	t.Cleanup(func() { close(release) })

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_x\",\"name\":\"Bash\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		ping := []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")
		for i := 0; i < 20000; i++ {
			if _, err := w.Write(ping); err != nil {
				return
			}
		}
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":true}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	elapsed := time.Since(start)
	if n == 0 {
		t.Fatal("client received no response bytes")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("forwarding took %s with a stuck side sink; want well under 3s", elapsed)
	}
}

func TestClientCancelMarksResponseIncomplete(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":true}`
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	br := bufio.NewReader(resp.Body)
	if err := readUntil(br, "text_delta"); err != nil {
		t.Fatalf("read first delta: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	evs := sink.wait(t, 2, 3*time.Second)
	respEv := eventOfKind(t, evs, event.KindModelResponse)
	if got := respEv.Data["incomplete"]; got != true {
		t.Errorf("incomplete = %v, want true", got)
	}
	if got := respEv.Data["reason"]; got != "client-cancelled" {
		t.Errorf("reason = %v, want client-cancelled", got)
	}
}

// apiCapture records the event batches the gateway posts.
type apiCapture struct {
	mu      sync.Mutex
	bodies  [][]byte
	headers []http.Header
	hits    chan struct{}
}

func newAPICapture() *apiCapture {
	return &apiCapture{hits: make(chan struct{}, 8)}
}

func (a *apiCapture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	a.mu.Lock()
	a.bodies = append(a.bodies, body)
	a.headers = append(a.headers, r.Header.Clone())
	a.mu.Unlock()
	select {
	case a.hits <- struct{}{}:
	default:
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"acked":"evt_test"}`)
}

func (a *apiCapture) eventCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	total := 0
	for _, body := range a.bodies {
		var batch struct {
			Events []event.Event `json:"events"`
		}
		if json.Unmarshal(body, &batch) == nil {
			total += len(batch.Events)
		}
	}
	return total
}

func (a *apiCapture) waitForEvents(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if a.eventCount() >= n {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for %d delivered events; got %d", n, a.eventCount())
		}
		select {
		case <-a.hits:
		case <-time.After(remaining):
		}
	}
}

func TestNoSecretsInEventsOrLogs(t *testing.T) {
	const (
		signInToken  = "test-token-should-not-appear"
		promptMarker = "prompt-text-should-not-appear"
	)
	logOut := &syncBuffer{}
	api := newAPICapture()
	apiSrv := httptest.NewServer(api)
	t.Cleanup(apiSrv.Close)

	delivery := NewDelivery(DeliveryConfig{
		APIURL: apiSrv.URL,
		Token:  "crucible-machine-token-for-tests",
		Log:    logOut,
	})
	t.Cleanup(delivery.Close)

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	gwSrv := newRecordingGateway(t, up.URL, delivery, logOut)

	body := `{"model":"m","messages":[{"role":"user","content":"` + promptMarker + `"}],"max_tokens":1,"stream":true}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+signInToken)
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	api.waitForEvents(t, 2, 3*time.Second)

	api.mu.Lock()
	bodies := append([][]byte(nil), api.bodies...)
	headers := append([]http.Header(nil), api.headers...)
	api.mu.Unlock()

	for _, marker := range []string{signInToken, promptMarker} {
		for _, body := range bodies {
			if bytes.Contains(body, []byte(marker)) {
				t.Errorf("an event sent to the API contains %q", marker)
			}
		}
		if strings.Contains(logOut.String(), marker) {
			t.Errorf("a gateway log line contains %q", marker)
		}
	}
	for _, header := range headers {
		if got := header.Get("Authorization"); got == "Bearer "+signInToken {
			t.Error("the sign-in token was sent to the API")
		}
	}
}

func TestUnknownResponseEncodingIsRecordedAsNotDecoded(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "br")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not-actually-brotli")
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":true}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	evs := sink.wait(t, 2, 3*time.Second)
	respEv := eventOfKind(t, evs, event.KindModelResponse)
	if got := respEv.Data["incomplete"]; got != true {
		t.Errorf("incomplete = %v, want true", got)
	}
	if got := respEv.Data["reason"]; got != "encoding-not-decoded" {
		t.Errorf("reason = %v, want encoding-not-decoded", got)
	}
	for _, key := range []string{"input_tokens", "output_tokens", "context_tokens"} {
		if _, ok := respEv.Data[key]; ok {
			t.Errorf("usage field %q is present despite an undecoded body", key)
		}
	}
}

func TestNonStreamingJSONResponse(t *testing.T) {
	sink := newCaptureSink()
	const response = `{"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":2}}`
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, response)
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":false}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	evs := sink.wait(t, 2, 3*time.Second)
	respEv := eventOfKind(t, evs, event.KindModelResponse)
	if got := respEv.Data["stop_reason"]; got != "end_turn" {
		t.Errorf("stop_reason = %v, want end_turn", got)
	}
	for key, want := range map[string]int64{
		"input_tokens":            5,
		"output_tokens":           7,
		"cache_read_input_tokens": 2,
		"context_tokens":          7,
	} {
		if got := eventNumber(t, respEv.Data, key); got != want {
			t.Errorf("%s = %d, want %d", key, got, want)
		}
	}
	if _, ok := respEv.Data["incomplete"]; ok {
		t.Errorf("non-streaming response marked incomplete: %+v", respEv.Data)
	}
}

func TestErrorResponseYieldsStatusWithoutUsage(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error"}}`)
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":true}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("client status = %d, want 429", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)

	evs := sink.wait(t, 2, 3*time.Second)
	if evs[0].Kind != event.KindModelRequest {
		t.Errorf("first event = %s, want model.request", evs[0].Kind)
	}
	respEv := eventOfKind(t, evs, event.KindModelResponse)
	if got := eventNumber(t, respEv.Data, "status"); got != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", got)
	}
	for _, key := range []string{"input_tokens", "output_tokens", "context_tokens"} {
		if _, ok := respEv.Data[key]; ok {
			t.Errorf("usage field %q is present on an error response", key)
		}
	}
	if _, ok := respEv.Data["incomplete"]; ok {
		t.Errorf("error response marked incomplete: %+v", respEv.Data)
	}
}

func TestParserPanicMarksCallIncomplete(t *testing.T) {
	sink := newCaptureSink()
	var log bytes.Buffer
	rec := newRecorder(context.Background(), sink, nil, &log, time.Now(), "")
	rec.parseHook = func() { panic("parser boom") }

	rec.startResponse(&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
	})
	rec.finish()

	events := sink.wait(t, 2, 2*time.Second)
	var response *event.Event
	for i := range events {
		if events[i].Kind == event.KindModelResponse {
			response = &events[i]
		}
	}
	if response == nil {
		t.Fatalf("no model.response event after the parser panic: %+v", events)
	}
	data := response.Data
	if data["incomplete"] != true || data["reason"] != "parser-panic" {
		t.Errorf("response data = %+v, want incomplete with reason parser-panic", data)
	}

	logged := log.String()
	if !strings.Contains(logged, "side response goroutine panicked") {
		t.Errorf("log = %q, want the panic line", logged)
	}
	if strings.Contains(logged, "parser boom") {
		t.Errorf("log leaked the panic value: %q", logged)
	}
}
