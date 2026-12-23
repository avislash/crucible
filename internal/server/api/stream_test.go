package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

// streamMessage is one text frame of GET /v1/stream.
type streamMessage struct {
	Seq   int64       `json:"seq"`
	Event event.Event `json:"event"`
}

func streamURL(srv *httptest.Server, query string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/stream" + query
}

// streamDialOptions returns dial options carrying the fake store's seeded
// session cookie. The token is generated at run time, never a fixture.
func streamDialOptions() *websocket.DialOptions {
	return &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{sessionCookieName + "=" + testSessionToken}},
	}
}

// withSessionCookie adds the test session cookie to opts, preserving any other
// headers and options the caller set.
func withSessionCookie(opts *websocket.DialOptions) *websocket.DialOptions {
	merged := &websocket.DialOptions{}
	if opts != nil {
		*merged = *opts
	}
	header := http.Header{}
	if opts != nil && opts.HTTPHeader != nil {
		header = opts.HTTPHeader.Clone()
	}
	header.Set("Cookie", sessionCookieName+"="+testSessionToken)
	merged.HTTPHeader = header
	return merged
}

func dialStream(t *testing.T, srv *httptest.Server, query string, opts *websocket.DialOptions) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, streamURL(srv, query), withSessionCookie(opts))
	if resp != nil && resp.Body != nil {
		// On a successful upgrade resp.Body is http.NoBody; the WebSocket uses
		// the hijacked connection, not this body.
		_ = resp.Body.Close()
	}
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial /v1/stream%s: %v (status %d)", query, err, status)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func readStreamMessage(t *testing.T, conn *websocket.Conn) streamMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("message type = %v, want text", typ)
	}
	var msg streamMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatalf("decode stream message %q: %v", data, err)
	}
	return msg
}

func postBatch(t *testing.T, srv *httptest.Server, events []event.Event) {
	t.Helper()
	status, body, err := postEvents(srv.Client(), srv.URL, marshalBatch(t, events),
		http.Header{"Content-Type": []string{"application/json"}})
	if err != nil {
		t.Fatalf("POST /v1/events: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("POST /v1/events status = %d, want 200; body = %q", status, body)
	}
}

func expectNoMessage(t *testing.T, conn *websocket.Conn, wait time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err == nil {
		t.Fatalf("unexpected message: %q", data)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stream ended before the wait expired: %v", err)
	}
}

func TestStreamReplayThenLive(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	stored := []event.Event{
		testEvent(base, event.KindPrompt, map[string]any{"prompt": "one"}),
		testEvent(base.Add(time.Millisecond), event.KindToolStart, map[string]any{"tool": "Bash"}),
		testEvent(base.Add(2*time.Millisecond), event.KindToolEnd, map[string]any{"tool": "Bash"}),
	}
	postBatch(t, srv, stored)

	conn := dialStream(t, srv, "?after=0", nil)
	for i, want := range stored {
		msg := readStreamMessage(t, conn)
		if msg.Seq != int64(i+1) {
			t.Errorf("replay message %d seq = %d, want %d", i, msg.Seq, i+1)
		}
		if msg.Event.ID != want.ID {
			t.Errorf("replay message %d id = %q, want %q", i, msg.Event.ID, want.ID)
		}
	}

	live := []event.Event{
		testEvent(base.Add(3*time.Millisecond), event.KindPrompt, map[string]any{"prompt": "live"}),
		testEvent(base.Add(4*time.Millisecond), event.KindTurnEnd, map[string]any{"message": "done"}),
	}
	postBatch(t, srv, live)
	for i, want := range live {
		msg := readStreamMessage(t, conn)
		if msg.Seq != int64(len(stored)+i+1) {
			t.Errorf("live message %d seq = %d, want %d", i, msg.Seq, len(stored)+i+1)
		}
		if msg.Event.ID != want.ID {
			t.Errorf("live message %d id = %q, want %q", i, msg.Event.ID, want.ID)
		}
	}
}

func TestStreamResumeAfterSeqHasNoGapOrDuplicate(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	stored := make([]event.Event, 0, 5)
	for i := 0; i < 5; i++ {
		stored = append(stored, testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, map[string]any{"prompt": "p"}))
	}
	postBatch(t, srv, stored)

	// Resume after seq 2: the stream must start at 3.
	conn := dialStream(t, srv, "?after=2", nil)
	for i := 2; i < len(stored); i++ {
		msg := readStreamMessage(t, conn)
		if msg.Seq != int64(i+1) {
			t.Fatalf("resumed message seq = %d, want %d", msg.Seq, i+1)
		}
	}

	live := []event.Event{
		testEvent(base.Add(10*time.Millisecond), event.KindPrompt, map[string]any{"prompt": "next"}),
	}
	postBatch(t, srv, live)
	msg := readStreamMessage(t, conn)
	if msg.Seq != int64(len(stored)+1) {
		t.Errorf("live seq = %d, want %d", msg.Seq, len(stored)+1)
	}
	if msg.Event.ID != live[0].ID {
		t.Errorf("live id = %q, want %q", msg.Event.ID, live[0].ID)
	}
}

func TestStreamFiltersReplayAndLive(t *testing.T) {
	const sessionA = "cs_aaaaaaaaaaaaaaaa"
	const sessionB = "cs_bbbbbbbbbbbbbbbb"

	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	makeEvent := func(session, machine, prompt string, offset time.Duration) event.Event {
		ev := testEvent(base.Add(offset), event.KindPrompt, map[string]any{"prompt": prompt})
		ev.Session = session
		ev.Machine = machine
		return ev
	}
	stored := []event.Event{
		makeEvent(sessionA, "laptop", "a-laptop", 0),
		makeEvent(sessionB, "laptop", "b-laptop", time.Millisecond),
		makeEvent(sessionA, "desktop", "a-desktop", 2*time.Millisecond),
		makeEvent(sessionA, "laptop", "a-laptop-2", 3*time.Millisecond),
	}
	// Seed directly so the desktop event keeps its machine name; posting
	// through the API would attribute every event to the token's machine.
	if _, err := fake.InsertEvents(context.Background(), stored, 0); err != nil {
		t.Fatalf("seed events: %v", err)
	}

	conn := dialStream(t, srv, "?after=0&session="+sessionA+"&machine=laptop", nil)
	for _, want := range []event.Event{stored[0], stored[3]} {
		msg := readStreamMessage(t, conn)
		if msg.Event.ID != want.ID {
			t.Errorf("replay id = %q, want %q", msg.Event.ID, want.ID)
		}
	}

	liveMatch := makeEvent(sessionA, "laptop", "live-match", 4*time.Millisecond)
	liveOther := makeEvent(sessionB, "laptop", "live-other", 5*time.Millisecond)
	postBatch(t, srv, []event.Event{liveMatch, liveOther})
	msg := readStreamMessage(t, conn)
	if msg.Event.ID != liveMatch.ID {
		t.Errorf("live id = %q, want %q", msg.Event.ID, liveMatch.ID)
	}
	expectNoMessage(t, conn, 150*time.Millisecond)
}

// gatedStore pauses the second replay page so a test can insert an event while
// replay is in progress.
type gatedStore struct {
	*fakeStore
	gate func(after int64)
}

func (g *gatedStore) ReplayEvents(ctx context.Context, after int64, session, machine string, limit int) ([]store.StoredEvent, error) {
	if g.gate != nil {
		g.gate(after)
	}
	return g.fakeStore.ReplayEvents(ctx, after, session, machine, limit)
}

func TestStreamEventInsertedDuringReplayArrivesOnce(t *testing.T) {
	fake := newFakeStore()
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	const pre = 600
	for i := 0; i < pre; i++ {
		ev := testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, map[string]any{"prompt": "p"})
		if _, err := fake.InsertEvents(context.Background(), []event.Event{ev}, 0); err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}

	gateHit := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	gs := &gatedStore{
		fakeStore: fake,
		gate: func(after int64) {
			if after == replayPageSize {
				once.Do(func() {
					close(gateHit)
					<-release
				})
			}
		},
	}
	srv := newTestServer(t, gs, io.Discard)

	conn := dialStream(t, srv, "?after=0", nil)
	select {
	case <-gateHit:
	case <-time.After(5 * time.Second):
		t.Fatal("replay never reached the second page")
	}

	// Store an event while replay is paused. It is queued live and also appears
	// in the second replay page; the stream must send it once.
	during := testEvent(base.Add(time.Hour), event.KindPrompt, map[string]any{"prompt": "during"})
	postBatch(t, srv, []event.Event{during})
	close(release)

	seen := make(map[int64]int, pre+1)
	var last int64
	for i := 0; i < pre+1; i++ {
		msg := readStreamMessage(t, conn)
		seen[msg.Seq]++
		if msg.Seq <= last {
			t.Fatalf("message %d seq = %d, want greater than %d", i, msg.Seq, last)
		}
		last = msg.Seq
	}
	if len(seen) != pre+1 {
		t.Errorf("received %d distinct seqs, want %d", len(seen), pre+1)
	}
	for seq, n := range seen {
		if n != 1 {
			t.Errorf("seq %d was sent %d times, want once", seq, n)
		}
	}
	if got := seen[fake.seqOf(during.ID)]; got != 1 {
		t.Errorf("event inserted during replay was sent %d times, want once", got)
	}
}

func TestStreamSlowClientGetsTooSlowClose(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	// Live only: the client never reads while these are stored, so its queue
	// exceeds the byte limit and the broker drops it.
	conn := dialStream(t, srv, "", nil)
	// The test client must accept the large frames it is draining.
	conn.SetReadLimit(-1)
	payload := strings.Repeat("x", 200<<10)
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	for batch := 0; batch < 3; batch++ {
		events := make([]event.Event, 0, 20)
		for i := 0; i < 20; i++ {
			ev := testEvent(base.Add(time.Duration(batch*20+i)*time.Millisecond),
				event.KindPrompt, map[string]any{"payload": payload})
			events = append(events, ev)
		}
		postBatch(t, srv, events)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		_, data, err := conn.Read(ctx)
		cancel()
		if err != nil {
			var closeErr websocket.CloseError
			if !errors.As(err, &closeErr) {
				t.Fatalf("stream ended with %v, want a close error", err)
			}
			if closeErr.Code != websocket.StatusTryAgainLater {
				t.Errorf("close code = %d, want %d", closeErr.Code, websocket.StatusTryAgainLater)
			}
			if closeErr.Reason != "too slow" {
				t.Errorf("close reason = %q, want %q", closeErr.Reason, "too slow")
			}
			return
		}
		_ = data
	}
}

func TestStreamLimitReturns503(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	conns := make([]*websocket.Conn, 0, DefaultMaxStreams)
	for i := 0; i < DefaultMaxStreams; i++ {
		conns = append(conns, dialStream(t, srv, "", nil))
	}
	defer func() {
		for _, c := range conns {
			_ = c.CloseNow()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, streamURL(srv, ""), streamDialOptions())
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatalf("stream %d was accepted, want 503", DefaultMaxStreams+1)
	}
	if resp == nil {
		t.Fatalf("dial returned no response: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
}

func TestStreamOrigin(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test URL: %v", err)
	}
	sameOrigin := u.Scheme + "://" + u.Host

	// A non-browser client sends no Origin and is accepted.
	noOrigin := dialStream(t, srv, "", nil)
	_ = noOrigin.CloseNow()

	// A same-origin browser request is accepted.
	same := dialStream(t, srv, "", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{sameOrigin}},
	})
	_ = same.CloseNow()

	// Any other Origin is refused before the upgrade.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, streamURL(srv, ""), withSessionCookie(&websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"http://other.example"}},
	}))
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("cross-origin stream was accepted")
	}
	if resp == nil {
		t.Fatalf("dial returned no response: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

func TestStreamDoesNotResendDuplicates(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	conn := dialStream(t, srv, "", nil)
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	events := []event.Event{
		testEvent(base, event.KindPrompt, map[string]any{"prompt": "one"}),
		testEvent(base.Add(time.Millisecond), event.KindToolStart, map[string]any{"tool": "Bash"}),
	}
	postBatch(t, srv, events)
	for i, want := range events {
		msg := readStreamMessage(t, conn)
		if msg.Event.ID != want.ID {
			t.Errorf("message %d id = %q, want %q", i, msg.Event.ID, want.ID)
		}
	}

	// The same batch again is acked but inserts nothing, so nothing is sent.
	postBatch(t, srv, events)
	expectNoMessage(t, conn, 150*time.Millisecond)
}

func TestStreamInvalidAfterIsRejected(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	for _, query := range []string{"?after=-1", "?after=abc", "?after="} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, resp, err := websocket.Dial(ctx, streamURL(srv, query), streamDialOptions())
		cancel()
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("%s: stream was accepted", query)
		}
		if resp == nil {
			t.Fatalf("%s: dial returned no response: %v", query, err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", query, resp.StatusCode)
		}
	}
}

func TestStreamReplayFailureCloses(t *testing.T) {
	fake := newFakeStore()
	fake.setReplayErr(errors.New("database unavailable"))
	srv := newTestServer(t, fake, io.Discard)

	conn := dialStream(t, srv, "?after=0", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if err == nil {
		t.Fatal("stream stayed open after a replay failure")
	}
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) {
		t.Fatalf("stream ended with %v, want a close error", err)
	}
	if closeErr.Code != websocket.StatusInternalError {
		t.Errorf("close code = %d, want %d", closeErr.Code, websocket.StatusInternalError)
	}
}

// dialStreamStatus dials without a session cookie and returns the HTTP status
// of a refused upgrade.
func dialStreamStatus(t *testing.T, srv *httptest.Server, opts *websocket.DialOptions) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, streamURL(srv, ""), opts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("stream was accepted, want a refusal")
	}
	if resp == nil {
		t.Fatalf("dial returned no response: %v", err)
	}
	return resp.StatusCode
}

func TestStreamRequiresSession(t *testing.T) {
	srv := newTestServer(t, newFakeStore(), io.Discard)
	if status := dialStreamStatus(t, srv, nil); status != http.StatusUnauthorized {
		t.Errorf("stream without a session = %d, want 401", status)
	}
}

func TestStreamRefusesMachineToken(t *testing.T) {
	srv := newTestServer(t, newFakeStore(), io.Discard)
	opts := &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + testMachineToken}},
	}
	if status := dialStreamStatus(t, srv, opts); status != http.StatusUnauthorized {
		t.Errorf("stream with only a machine token = %d, want 401", status)
	}
}
