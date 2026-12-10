package service

import (
	"context"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/outbox"
)

// TestServiceConcurrentHooksIntoRealOutbox sends hundreds of hooks through the
// real service into a real SQLite outbox and checks that every event arrives
// once, in delivery order.
func TestServiceConcurrentHooksIntoRealOutbox(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	ob, err := outbox.Open(outbox.Config{
		Path: filepath.Join(t.TempDir(), "state", "crucible", "outbox.db"),
		Log:  io.Discard,
	})
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	t.Cleanup(func() {
		if err := ob.Close(); err != nil {
			t.Errorf("close outbox: %v", err)
		}
	})

	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = ob })
	fixture := loadHookFixture(t, "session_start.json")

	const hooks = 300
	errs := make(chan error, hooks)
	var wg sync.WaitGroup
	for i := 0; i < hooks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- sendHookResult(runtimeDir, hook.Payload{}, fixture)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent hook: %v", err)
		}
	}

	deadline := time.Now().Add(testTimeout)
	for {
		records, err := ob.Next(0, hooks*2)
		if err != nil {
			t.Fatalf("read outbox: %v", err)
		}
		if len(records) >= hooks {
			seen := make(map[string]struct{}, len(records))
			previousSeq := int64(0)
			for _, record := range records {
				if record.Event.Kind != event.KindSessionStart {
					t.Errorf("event kind = %q, want session.start", record.Event.Kind)
				}
				if _, ok := seen[record.Event.ID]; ok {
					t.Errorf("duplicate event ID %q", record.Event.ID)
				}
				seen[record.Event.ID] = struct{}{}
				if record.Seq <= previousSeq {
					t.Errorf("sequence %d came after %d", record.Seq, previousSeq)
				}
				previousSeq = record.Seq
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("outbox holds %d events, want %d", len(records), hooks)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// blockingSink holds the first Store call until unblock is called, so a test
// can cancel the service while a periodic flush is inside the real outbox.
type blockingSink struct {
	ob          *outbox.Outbox
	started     chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

func newBlockingSink(ob *outbox.Outbox) *blockingSink {
	return &blockingSink{
		ob:      ob,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (s *blockingSink) Store(ctx context.Context, batch []event.Event) error {
	s.startOnce.Do(func() {
		close(s.started)
		<-s.release
	})
	return s.ob.Store(ctx, batch)
}

func (s *blockingSink) unblock() {
	s.releaseOnce.Do(func() { close(s.release) })
}

// TestShutdownStoresEveryAckedEventWithRealOutbox cancels the service while a
// periodic Store is in flight and checks that every acked hook reaches the
// real outbox. Store must not receive the cancelled service context.
func TestShutdownStoresEveryAckedEventWithRealOutbox(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	ob, err := outbox.Open(outbox.Config{
		Path: filepath.Join(t.TempDir(), "state", "crucible", "outbox.db"),
		Log:  io.Discard,
	})
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	t.Cleanup(func() {
		if err := ob.Close(); err != nil {
			t.Errorf("close outbox: %v", err)
		}
	})

	sink := newBlockingSink(ob)
	svc := New(Config{
		RuntimeDir: runtimeDir,
		Log:        io.Discard,
		Machine:    "laptop",
		Sink:       sink,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		done <- svc.Run(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		sink.unblock()
		select {
		case <-stopped:
		case <-time.After(testTimeout):
		}
		cleanupSessions(t, runtimeDir)
	})
	waitForSocket(t, hook.EventsSocketPath(runtimeDir))

	const hooks = 20
	for i := 0; i < hooks; i++ {
		sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))
	}

	select {
	case <-sink.started:
	case <-time.After(testTimeout):
		t.Fatal("no periodic Store reached the sink")
	}
	cancel()
	sink.unblock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("service Run: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("service did not stop")
	}

	count, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != hooks {
		t.Fatalf("outbox holds %d events, want all %d acked events", count, hooks)
	}
}
