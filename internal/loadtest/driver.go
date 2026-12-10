package loadtest

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avislash/crucible/internal/hook"
)

const (
	// hookOutputLimit bounds how much of one hook process's stdout or stderr the
	// tool keeps. The contract is that there is none.
	hookOutputLimit = 4 << 10
	// largePayloadThreshold splits hook times into typical and large-payload
	// groups. It matches the outbox's compression threshold.
	largePayloadThreshold = 64 << 10
)

// rateLimiter paces events at a fixed total rate. Callers queue for the next
// slot; a caller that finds the schedule already behind gets the current time,
// which lets the measured rate show that the tool cannot keep up.
type rateLimiter struct {
	mu       sync.Mutex
	next     time.Time
	interval time.Duration
	enabled  bool
}

func newRateLimiter(rate float64) *rateLimiter {
	if rate <= 0 {
		return &rateLimiter{}
	}
	interval := time.Duration(float64(time.Second) / rate)
	if interval <= 0 {
		interval = time.Nanosecond
	}
	return &rateLimiter{interval: interval, enabled: true}
}

// wait blocks until this caller's slot. It returns false when ctx ends or the
// slot would be past the deadline.
func (l *rateLimiter) wait(ctx context.Context, deadline time.Time) bool {
	if !l.enabled {
		return ctx.Err() == nil
	}
	l.mu.Lock()
	now := time.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	if !deadline.IsZero() && at.After(deadline) {
		l.mu.Unlock()
		return false
	}
	l.next = at.Add(l.interval)
	l.mu.Unlock()

	if d := time.Until(at); d > 0 {
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return ctx.Err() == nil
}

// hookResult is one hook process's outcome.
type hookResult struct {
	duration time.Duration
	exitErr  error
	stdout   string
	stderr   string
}

// runHook runs one real "<crucible> hook" process with payload on stdin and
// measures the wall time from spawn to exit.
func runHook(ctx context.Context, crucible string, env []string, payload []byte) hookResult {
	start := time.Now()
	// #nosec G204 -- crucible is the operator-supplied path to the built binary.
	cmd := exec.CommandContext(ctx, crucible, "hook")
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(payload)
	out := newCappedBuffer(hookOutputLimit)
	errOut := newCappedBuffer(hookOutputLimit)
	cmd.Stdout = out
	cmd.Stderr = errOut
	err := cmd.Run()
	return hookResult{
		duration: time.Since(start),
		exitErr:  err,
		stdout:   out.String(),
		stderr:   errOut.String(),
	}
}

// driver runs the simulated loops.
type driver struct {
	crucible    string
	limiter     *rateLimiter
	ctx         context.Context
	eventsLimit int64
	deadline    atomic.Int64
	sent        atomic.Int64
	wg          sync.WaitGroup

	mu             sync.Mutex
	latencies      []time.Duration
	smallLatencies []time.Duration
	largeLatencies []time.Duration
	markers        map[string][]sentMarker // session -> sent markers
	slowHooks      int64
	badExit        int64
	outputProblems int64
	firstProblem   string
}

func newDriver(ctx context.Context, crucible string, limiter *rateLimiter, eventsLimit int64) *driver {
	return &driver{
		crucible:    crucible,
		limiter:     limiter,
		ctx:         ctx,
		eventsLimit: eventsLimit,
		markers:     make(map[string][]sentMarker),
	}
}

func (d *driver) setDeadline(t time.Time) {
	if t.IsZero() {
		d.deadline.Store(0)
		return
	}
	d.deadline.Store(t.UnixNano())
}

func (d *driver) deadlineTime() time.Time {
	n := d.deadline.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func (d *driver) pastDeadline() bool {
	deadline := d.deadlineTime()
	return !deadline.IsZero() && time.Now().After(deadline)
}

// start launches one goroutine per loop.
func (d *driver) start(gens []*generator, envs [][]string) {
	d.wg.Add(len(gens))
	for i := range gens {
		go func(i int) {
			defer d.wg.Done()
			d.loop(gens[i], envs[i])
		}(i)
	}
}

// wait blocks until every loop has returned.
func (d *driver) wait() { d.wg.Wait() }

func (d *driver) loop(gen *generator, env []string) {
	for {
		if d.ctx.Err() != nil || d.pastDeadline() {
			return
		}
		if d.eventsLimit > 0 && d.sent.Load() >= d.eventsLimit {
			return
		}
		payload, _ := gen.next()
		seq := gen.seq
		if !d.limiter.wait(d.ctx, d.deadlineTime()) {
			return
		}
		if d.pastDeadline() {
			return
		}
		sentAt := time.Now()
		d.sent.Add(1)
		res := runHook(d.ctx, d.crucible, env, payload)
		exit := "ok"
		if res.exitErr != nil {
			exit = res.exitErr.Error()
		}
		d.record(res, len(payload), sentMarker{
			session:     "cc_" + gen.sessionID,
			seq:         seq,
			sentAt:      sentAt,
			wall:        res.duration,
			exit:        exit,
			wroteOutput: res.stdout != "" || res.stderr != "",
		})
	}
}

func (d *driver) record(res hookResult, payloadSize int, marker sentMarker) {
	d.mu.Lock()
	d.latencies = append(d.latencies, res.duration)
	d.markers[marker.session] = append(d.markers[marker.session], marker)
	if res.duration > hook.Deadline {
		d.slowHooks++
	}
	if payloadSize > largePayloadThreshold {
		d.largeLatencies = append(d.largeLatencies, res.duration)
	} else {
		d.smallLatencies = append(d.smallLatencies, res.duration)
	}
	if res.exitErr != nil {
		d.badExit++
		if d.firstProblem == "" {
			d.firstProblem = fmt.Sprintf("hook exited with an error: %v", res.exitErr)
		}
	}
	if res.stdout != "" || res.stderr != "" {
		d.outputProblems++
		if d.firstProblem == "" {
			d.firstProblem = fmt.Sprintf("hook wrote output: stdout %q stderr %q", res.stdout, res.stderr)
		}
	}
	d.mu.Unlock()
}

type driverResult struct {
	latencies      []time.Duration
	smallLatencies []time.Duration
	largeLatencies []time.Duration
	// markers is returned without copying; it is read-only after the loops
	// have returned.
	markers        map[string][]sentMarker
	slowHooks      int64
	badExit        int64
	outputProblems int64
	firstProblem   string
}

func (d *driver) result() driverResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	return driverResult{
		latencies:      append([]time.Duration(nil), d.latencies...),
		smallLatencies: append([]time.Duration(nil), d.smallLatencies...),
		largeLatencies: append([]time.Duration(nil), d.largeLatencies...),
		markers:        d.markers,
		slowHooks:      d.slowHooks,
		badExit:        d.badExit,
		outputProblems: d.outputProblems,
		firstProblem:   d.firstProblem,
	}
}
