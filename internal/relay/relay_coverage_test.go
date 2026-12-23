package relay

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCoverageHandlerAndUnwrap(t *testing.T) {
	s, err := New(Config{Port: 8803, HubURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.Handler() != http.Handler(s) {
		t.Error("Handler() did not return the server itself")
	}

	rec := httptest.NewRecorder()
	cw := &countingWriter{ResponseWriter: rec}
	if cw.Unwrap() != http.ResponseWriter(rec) {
		t.Error("Unwrap() did not return the recorder")
	}
}

func TestCoverageProbeTicks(t *testing.T) {
	s := &Server{probeEvery: time.Millisecond}

	// The default path uses a real ticker.
	ch, stop := s.probeTicks()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Error("default probe ticker did not fire")
	}
	stop()

	// A test seam is used when set.
	custom := make(chan time.Time)
	called := false
	s.ticks = func(d time.Duration) (<-chan time.Time, func()) {
		called = true
		if d != s.probeEvery {
			t.Errorf("ticks interval = %v, want %v", d, s.probeEvery)
		}
		return custom, func() {}
	}
	got, stopCustom := s.probeTicks()
	if !called || got != custom {
		t.Error("probeTicks did not use the test seam")
	}
	stopCustom()
}

func TestCoverageBodyWasRead(t *testing.T) {
	if bodyWasRead(io.NopCloser(strings.NewReader("plain"))) {
		t.Error("bodyWasRead reported a plain body as read")
	}

	rb := newRetryableBody(io.NopCloser(strings.NewReader("retryable")))
	if bodyWasRead(rb) {
		t.Error("bodyWasRead reported an unread retryable body as read")
	}
	buf := make([]byte, 4)
	if _, err := rb.Read(buf); err != nil {
		t.Fatalf("read retryable body: %v", err)
	}
	if !bodyWasRead(rb) {
		t.Error("bodyWasRead did not report the retryable body as read")
	}

	// Close before reading does not close the underlying reader; the second
	// close does. Closing after a read closes it at once.
	unread := newRetryableBody(io.NopCloser(strings.NewReader("x")))
	if err := unread.Close(); err != nil {
		t.Errorf("first Close() = %v", err)
	}
	if err := unread.Close(); err != nil {
		t.Errorf("second Close() = %v", err)
	}
	if err := unread.Close(); err != nil {
		t.Errorf("third Close() = %v", err)
	}

	read := newRetryableBody(io.NopCloser(strings.NewReader("x")))
	if _, err := read.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := read.Close(); err != nil {
		t.Errorf("Close() after read = %v", err)
	}
}

func TestCoverageServe(t *testing.T) {
	s, err := New(Config{
		Port:          8803,
		HubURL:        "http://127.0.0.1:1",
		ProbeInterval: time.Hour, // keep the probe loop quiet
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	// A non-forwarded path is answered by the handler, proving the listener is
	// serving.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ln.Addr().String()+"/healthz", nil)
	if err != nil {
		cancel()
		t.Fatalf("build health request: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve() after cancel = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}

	// A listener closed before Serve returns the accept error, not
	// http.ErrServerClosed.
	ln2, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_ = ln2.Close()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	if err := s.Serve(ctx2, ln2); err == nil {
		t.Error("Serve() on a closed listener returned no error")
	}
}
