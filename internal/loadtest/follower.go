package loadtest

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/hook"
)

// followDialTimeout bounds one attempt to connect to the events socket.
const followDialTimeout = 2 * time.Second

// streamStats accumulates what the service published to the follower. Publish
// happens after the store, so this is the service-side count of acked events.
type streamStats struct {
	mu          sync.Mutex
	frames      int64
	nonGap      int64
	gaps        int64
	gapDropped  map[string]int64
	notices     []string
	dropped     bool
	connections int
	delivered   map[string][]int64 // session -> published marker sequences
	order       *orderTracker
}

func newStreamStats() *streamStats {
	return &streamStats{
		gapDropped: make(map[string]int64),
		delivered:  make(map[string][]int64),
		order:      newOrderTracker(),
	}
}

func (s *streamStats) addEvent(ev wireEvent) {
	s.mu.Lock()
	s.frames++
	if ev.Kind == "gap" {
		s.gaps++
		addGapDropped(s.gapDropped, ev)
		s.mu.Unlock()
		return
	}
	s.nonGap++
	seq := markerSeq(ev.Data.TranscriptPath)
	if seq > 0 {
		s.delivered[ev.Session] = append(s.delivered[ev.Session], seq)
	}
	s.mu.Unlock()

	s.order.add(ev.Session, seq)
}

func (s *streamStats) addConnection() {
	s.mu.Lock()
	s.connections++
	s.mu.Unlock()
}

func (s *streamStats) setNotice(message string) {
	s.mu.Lock()
	s.notices = append(s.notices, message)
	if message == "dropped: follower is too slow" {
		s.dropped = true
	}
	s.mu.Unlock()
}

// stats is a copy of the counters.
type followerStats struct {
	Frames      int64
	NonGap      int64
	Gaps        int64
	GapDropped  map[string]int64
	Delivered   map[string][]int64
	Notices     []string
	Dropped     bool
	Connections int
	Order       OrderResult
}

func (s *streamStats) stats() followerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := make(map[string]int64, len(s.gapDropped))
	for k, v := range s.gapDropped {
		dropped[k] = v
	}
	delivered := make(map[string][]int64, len(s.delivered))
	for session, seqs := range s.delivered {
		delivered[session] = append([]int64(nil), seqs...)
	}
	return followerStats{
		Frames:      s.frames,
		NonGap:      s.nonGap,
		Gaps:        s.gaps,
		GapDropped:  dropped,
		Delivered:   delivered,
		Notices:     append([]string(nil), s.notices...),
		Dropped:     s.dropped,
		Connections: s.connections,
		Order:       s.order.result(),
	}
}

// follower reads the service's live event stream. One follower is created per
// service lifetime; restart runs create a second one after the service comes
// back.
type follower struct {
	socketPath string
	stats      *streamStats
	done       chan struct{}
	ready      chan struct{}
	readyOnce  sync.Once
}

func newFollower(socketPath string, stats *streamStats) *follower {
	return &follower{
		socketPath: socketPath,
		stats:      stats,
		done:       make(chan struct{}),
		ready:      make(chan struct{}),
	}
}

// start runs the follower in the background. done is closed when the stream
// ends, so a caller can wait for the final frames after a service shutdown.
func (f *follower) start(ctx context.Context) {
	go func() {
		defer close(f.done)
		f.run(ctx)
	}()
}

// waitReady blocks until the follower has sent its follow frame.
func (f *follower) waitReady(ctx context.Context, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-f.ready:
		return nil
	case <-timer.C:
		return fmt.Errorf("loadtest: follower did not connect within %s", timeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *follower) wait(ctx context.Context, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-f.done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (f *follower) run(ctx context.Context) {
	var dialer net.Dialer
	var conn net.Conn
	var err error
	deadline := time.Now().Add(followDialTimeout)
	for {
		dialCtx, cancel := context.WithTimeout(ctx, followDialTimeout)
		conn, err = dialer.DialContext(dialCtx, "unix", f.socketPath)
		cancel()
		if err == nil || ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err != nil {
		f.stats.setNotice(fmt.Sprintf("follower could not connect: %v", err))
		return
	}
	defer func() { _ = conn.Close() }()

	uc, ok := conn.(*net.UnixConn)
	if !ok {
		f.stats.setNotice("follower connection is not a Unix socket")
		return
	}
	if err := hook.CheckPeer(uc); err != nil {
		f.stats.setNotice(fmt.Sprintf("follower peer check failed: %v", err))
		return
	}
	if err := conn.SetWriteDeadline(time.Now().Add(followDialTimeout)); err != nil {
		f.stats.setNotice(fmt.Sprintf("follower set write deadline: %v", err))
		return
	}
	if err := hook.WriteFrame(conn, hook.FrameFollow, nil); err != nil {
		f.stats.setNotice(fmt.Sprintf("follower send follow frame: %v", err))
		return
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		f.stats.setNotice(fmt.Sprintf("follower clear deadline: %v", err))
		return
	}
	f.stats.addConnection()
	f.readyOnce.Do(func() { close(f.ready) })

	// Closing the connection unblocks the frame read when the run ends.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	for {
		op, payload, err := hook.ReadFrame(conn, hook.MaxHookPayload)
		if err != nil {
			return
		}
		switch op {
		case hook.FrameEvent:
			ev, err := decodeWireEvent(payload)
			if err != nil {
				f.stats.setNotice("follower could not decode an event")
				continue
			}
			f.stats.addEvent(ev)
		case hook.FrameNotice:
			f.stats.setNotice(string(payload))
			return
		default:
			// Unknown operations are ignored.
		}
	}
}
