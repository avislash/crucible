//go:build e2e

// Benchmarks for hub ingest and live-stream fan-out against the sandbox
// Postgres. They use the real API handler and store; no external host is
// contacted.

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/api"
	"github.com/avislash/crucible/internal/server/store"
)

// benchAPIEnv is a real hub API on a fresh Postgres schema, with a machine
// token for ingest and a signed-in cookie for the live stream.
type benchAPIEnv struct {
	tb     testing.TB
	st     *store.Postgres
	dbURL  string
	srv    *httptest.Server
	url    string
	token  string
	cookie *http.Cookie
	client *http.Client
}

func newBenchAPIEnv(tb testing.TB) *benchAPIEnv {
	tb.Helper()
	st, dbURL := benchDB(tb)

	now := time.Now().UTC()
	token, err := st.CreateInternalMachine(context.Background(), "bench-gw", "hub", now)
	if err != nil {
		tb.Fatalf("CreateInternalMachine: %v", err)
	}

	// A signed-in user is needed only for GET /v1/stream, which deliberately
	// does not accept machine tokens.
	username := "bench-user-" + benchRandHex(tb, 4)
	password := benchRandHex(tb, 16)
	hash, err := store.HashPassword(password)
	if err != nil {
		tb.Fatalf("HashPassword: %v", err)
	}
	if err := st.SetUserPassword(context.Background(), username, hash, now); err != nil {
		tb.Fatalf("SetUserPassword: %v", err)
	}

	key := newTestPayloadKey(tb)
	st.SetEventKey(key)
	srv := httptest.NewServer(api.New(api.Config{Store: st, Key: key, Log: io.Discard}))
	tb.Cleanup(srv.Close)

	env := &benchAPIEnv{
		tb:     tb,
		st:     st,
		dbURL:  dbURL,
		srv:    srv,
		url:    srv.URL,
		token:  token,
		client: benchHTTPClient(),
	}
	tb.Cleanup(env.client.CloseIdleConnections)
	env.cookie = env.login(username, password)
	return env
}

// login signs in through the real endpoint and returns the session cookie.
func (e *benchAPIEnv) login(username, password string) *http.Cookie {
	e.tb.Helper()
	body, err := json.Marshal(map[string]any{"username": username, "password": password})
	if err != nil {
		e.tb.Fatalf("encode login: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.url+"/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		e.tb.Fatalf("build login: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		e.tb.Fatalf("login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusNoContent {
		e.tb.Fatalf("login status = %d, want 204", resp.StatusCode)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "crucible_session" {
			return cookie
		}
	}
	e.tb.Fatalf("login did not set crucible_session")
	return nil
}

// postEvents sends one batch to POST /v1/events with the machine token.
func (e *benchAPIEnv) postEvents(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/v1/events", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("events status = %d, want 200", resp.StatusCode)
	}
	return nil
}

// maxSeq returns the highest stored seq in this benchmark's schema.
func (e *benchAPIEnv) maxSeq(tb testing.TB) int64 {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, e.dbURL)
	if err != nil {
		tb.Fatalf("connect to benchmark database: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var seq int64
	if err := conn.QueryRow(ctx, "SELECT coalesce(max(seq), 0) FROM events").Scan(&seq); err != nil {
		tb.Fatalf("read max seq: %v", err)
	}
	return seq
}

// benchEvents builds n valid events for the ingest path.
func benchEvents(tb testing.TB, n int) []event.Event {
	tb.Helper()
	evs := make([]event.Event, n)
	for i := range evs {
		evs[i] = event.Event{
			V:       event.Version,
			ID:      event.NewID(),
			TS:      event.NewTimestamp(time.Now()),
			Machine: "hub",
			Session: event.CrucibleSession("0123456789abcdef"),
			Harness: "claude-code",
			Kind:    event.KindToolStart,
			Source:  "hook",
			Target:  "tool",
			Data:    map[string]any{"name": "bench", "index": i},
		}
	}
	return evs
}

type benchEventsRequest struct {
	Events []event.Event `json:"events"`
}

func benchBatchBody(tb testing.TB, evs []event.Event) []byte {
	tb.Helper()
	body, err := json.Marshal(benchEventsRequest{Events: evs})
	if err != nil {
		tb.Fatalf("encode events batch: %v", err)
	}
	return body
}

// BenchmarkHubIngest measures POST /v1/events for batches of 1, 50, 100 and
// 500 events. Each iteration is one batch; the log line reports batch median
// and p99, and events/s is the aggregate ingest rate.
func BenchmarkHubIngest(b *testing.B) {
	env := newBenchAPIEnv(b)
	for _, size := range []int{1, 50, 100, 500} {
		size := size
		b.Run(fmt.Sprintf("batch=%d", size), func(b *testing.B) {
			bodies := make([][]byte, b.N)
			for i := 0; i < b.N; i++ {
				bodies[i] = benchBatchBody(b, benchEvents(b, size))
			}
			totalEvents := b.N * size

			durations := make([]time.Duration, 0, b.N)
			ctx := context.Background()
			b.ResetTimer()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				iterStart := time.Now()
				if err := env.postEvents(ctx, bodies[i]); err != nil {
					b.Fatalf("POST /v1/events: %v", err)
				}
				durations = append(durations, time.Since(iterStart))
			}
			elapsed := time.Since(start)
			b.StopTimer()

			eventsPerSecond := float64(totalEvents) / elapsed.Seconds()
			b.ReportMetric(eventsPerSecond, "events/s")
			b.ReportMetric(float64(benchPercentile(durations, 0.50)), "median_ns")
			b.ReportMetric(float64(benchPercentile(durations, 0.99)), "p99_ns")
			b.Logf("batch=%d events/s=%.0f", size, eventsPerSecond)
			benchLogLatency(b, "batch", durations)
		})
	}
}

// openLiveStreams opens n live-only streams. It first publishes a marker and
// replays it from each stream: the broker subscribes before replay, so reading
// the marker proves each stream is in live mode and will see later publishes.
func (e *benchAPIEnv) openLiveStreams(tb testing.TB, n int) ([]*websocket.Conn, func()) {
	tb.Helper()

	marker := benchEvents(tb, 1)
	if err := e.postEvents(context.Background(), benchBatchBody(tb, marker)); err != nil {
		tb.Fatalf("publish marker: %v", err)
	}
	seq := e.maxSeq(tb)
	if seq < 1 {
		tb.Fatalf("marker was not stored")
	}
	wsURL := "ws" + strings.TrimPrefix(e.url, "http") +
		fmt.Sprintf("/v1/stream?after=%d", seq-1)

	// The dial context must outlive the connection: net/http ties the upgraded
	// connection's lifetime to it.
	ctx, cancel := context.WithCancel(context.Background())
	conns := make([]*websocket.Conn, 0, n)
	closeAll := func() {
		for _, c := range conns {
			_ = c.CloseNow()
		}
		cancel()
	}

	for i := 0; i < n; i++ {
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPClient: noProxyHTTPClient(),
			HTTPHeader: http.Header{"Cookie": []string{e.cookie.Name + "=" + e.cookie.Value}},
		})
		if err != nil {
			closeAll()
			tb.Fatalf("dial stream %d: %v", i, err)
		}
		conns = append(conns, conn)
	}

	for i, c := range conns {
		readCtx, readCancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, _, err := c.Read(readCtx)
		readCancel()
		if err != nil {
			closeAll()
			tb.Fatalf("read marker on stream %d: %v", i, err)
		}
	}
	return conns, closeAll
}

// readFrames reads n frames from every stream concurrently.
func readFrames(conns []*websocket.Conn, n int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, len(conns))
	for _, c := range conns {
		c := c
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				if _, _, err := c.Read(ctx); err != nil {
					errCh <- err
					cancel()
					return
				}
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

// BenchmarkStreamFanout measures live delivery to 1, 8 and 32 subscribers.
// Each iteration publishes a 50-event batch and waits for every subscriber to
// receive all 50 frames. events/s is the aggregate delivery rate during the
// fan-out phase (ingest time is logged separately).
func BenchmarkStreamFanout(b *testing.B) {
	const batchSize = 50
	env := newBenchAPIEnv(b)
	for _, subscribers := range []int{1, 8, 32} {
		subscribers := subscribers
		b.Run(fmt.Sprintf("subscribers=%d", subscribers), func(b *testing.B) {
			conns, cleanup := env.openLiveStreams(b, subscribers)
			defer cleanup()

			bodies := make([][]byte, b.N)
			for i := 0; i < b.N; i++ {
				bodies[i] = benchBatchBody(b, benchEvents(b, batchSize))
			}
			totalEvents := b.N * batchSize

			postDur := make([]time.Duration, 0, b.N)
			fanDur := make([]time.Duration, 0, b.N)
			ctx := context.Background()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				postStart := time.Now()
				if err := env.postEvents(ctx, bodies[i]); err != nil {
					b.Fatalf("POST /v1/events: %v", err)
				}
				postDur = append(postDur, time.Since(postStart))

				fanStart := time.Now()
				if err := readFrames(conns, batchSize); err != nil {
					b.Fatalf("read stream frames: %v", err)
				}
				fanDur = append(fanDur, time.Since(fanStart))
			}
			b.StopTimer()

			var totalFan time.Duration
			for _, d := range fanDur {
				totalFan += d
			}
			delivered := float64(totalEvents * subscribers)
			eventsPerSecond := delivered / totalFan.Seconds()
			b.ReportMetric(eventsPerSecond, "events/s")
			b.Logf("subscribers=%d events/s delivered=%.0f", subscribers, eventsPerSecond)
			benchLogLatency(b, "post", postDur)
			benchLogLatency(b, "fanout", fanDur)
		})
	}
}
