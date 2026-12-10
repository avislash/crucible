package loadtest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// cappedBuffer keeps at most limit bytes of output and counts everything
// written, so a chatty process cannot grow the tool's memory without bound.
type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	total int64
	limit int
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += int64(len(p))
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logEntry is one distinct line in the service log tail and how many times it
// repeated consecutively.
type logEntry struct {
	line  string
	count int
}

// repeatPrefix and repeatSuffix wrap a repeat count in the reported line.
const (
	repeatPrefix = " (repeated "
	repeatSuffix = " times)"
)

func repeatSuffixLen(count int) int {
	if count <= 1 {
		return 0
	}
	return len(repeatPrefix) + len(strconv.Itoa(count)) + len(repeatSuffix)
}

func formatRepeat(line string, count int) string {
	if count <= 1 {
		return line
	}
	return fmt.Sprintf("%s%s%d%s", line, repeatPrefix, count, repeatSuffix)
}

// tailBuffer keeps a bounded, line-aware tail of the service's stderr.
//
// Repeats are collapsed at write time rather than when the tail is read. A
// flood of identical lines therefore costs one entry with a count, so earlier
// distinct lines survive the byte cap instead of being pushed out of it. The
// buffer stores whole lines only; a line that was cut at the front because it
// was larger than the cap is dropped when it completes, rather than reported as
// a fragment.
type tailBuffer struct {
	mu      sync.Mutex
	entries []logEntry
	pending []byte
	partial bool // pending starts mid-line and must be dropped when it completes
	bytes   int
	limit   int
}

func newTailBuffer(limit int) *tailBuffer {
	return &tailBuffer{limit: limit}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = append(b.pending, p...)
	for {
		i := bytes.IndexByte(b.pending, '\n')
		if i < 0 {
			break
		}
		line := b.pending[:i]
		b.pending = b.pending[i+1:]
		if b.partial {
			// This line began before the retained window; drop the fragment.
			b.partial = false
			continue
		}
		b.addLocked(string(line))
	}
	// A single line without a newline must not grow without bound. Keep the
	// last limit bytes and remember that its start is missing.
	if len(b.pending) > b.limit {
		b.pending = append(b.pending[:0], b.pending[len(b.pending)-b.limit:]...)
		b.partial = true
	}
	return len(p), nil
}

func (b *tailBuffer) addLocked(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	if len(line) > b.limit {
		line = line[:b.limit]
	}
	if n := len(b.entries); n > 0 && b.entries[n-1].line == line {
		b.bytes += repeatSuffixLen(b.entries[n-1].count+1) - repeatSuffixLen(b.entries[n-1].count)
		b.entries[n-1].count++
	} else {
		b.entries = append(b.entries, logEntry{line: line, count: 1})
		b.bytes += len(line)
	}
	b.trimLocked()
}

// trimLocked drops the oldest whole lines until the byte cap is met. It always
// keeps at least the newest entry.
func (b *tailBuffer) trimLocked() {
	for len(b.entries) > 1 && b.bytes > b.limit {
		b.bytes -= len(b.entries[0].line) + repeatSuffixLen(b.entries[0].count)
		b.entries = b.entries[1:]
	}
}

// LogTail returns the last n collapsed lines. A trailing line without a newline
// is included; a leading fragment is not.
func (b *tailBuffer) LogTail(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	entries := append([]logEntry(nil), b.entries...)
	if len(b.pending) > 0 && !b.partial {
		line := string(b.pending)
		if strings.TrimSpace(line) != "" {
			if len(entries) > 0 && entries[len(entries)-1].line == line {
				entries[len(entries)-1].count++
			} else {
				entries = append(entries, logEntry{line: line, count: 1})
			}
		}
	}
	if n < 0 {
		n = 0
	}
	if len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, formatRepeat(e.line, e.count))
	}
	return out
}

// String returns every retained collapsed line, joined by newlines. It is used
// in error messages before the report is built.
func (b *tailBuffer) String() string {
	const allLines = 1 << 20
	return strings.Join(b.LogTail(allLines), "\n")
}

// splitRepeat separates a collapsed line from its "(repeated N times)" suffix.
func splitRepeat(s string) (string, int) {
	if !strings.HasSuffix(s, repeatSuffix) {
		return s, 1
	}
	i := strings.LastIndex(s, repeatPrefix)
	if i < 0 {
		return s, 1
	}
	n, err := strconv.Atoi(s[i+len(repeatPrefix) : len(s)-len(repeatSuffix)])
	if err != nil || n <= 0 {
		return s, 1
	}
	return s[:i], n
}

// tailLines returns the last n non-empty lines of s.
func tailLines(s string, n int) []string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	out := make([]string, 0, n)
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// procSample is one per-second memory and CPU reading.
type procSample struct {
	at       time.Time
	rss      int64
	cpuPct   float64
	cpuValid bool
}

// RSSSample is one per-second memory/CPU reading in the report.
type RSSSample struct {
	Second   float64 `json:"second"`
	RSSBytes int64   `json:"rss_bytes"`
	CPUPct   float64 `json:"cpu_percent"`
}

// procSampler samples a process's resident memory and CPU from /proc every
// interval. It is a no-op on platforms without /proc; the tool refuses to run
// there.
type procSampler struct {
	pid atomic.Int64

	mu      sync.Mutex
	peakRSS int64
	peakCPU float64
	lastCPU float64
	lastAt  time.Time
	hasLast bool
	current procSample
	series  []procSample
}

func newProcSampler(pid int) *procSampler {
	s := &procSampler{}
	s.pid.Store(int64(pid))
	return s
}

// SetPID switches sampling to a new process (a restart) and resets the CPU
// baseline so a delta is not computed across two different processes.
func (s *procSampler) SetPID(pid int) {
	s.pid.Store(int64(pid))
	s.mu.Lock()
	s.hasLast = false
	s.mu.Unlock()
}

func (s *procSampler) run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sample(time.Now())
		}
	}
}

func (s *procSampler) sample(now time.Time) {
	pid := int(s.pid.Load())
	if pid <= 0 {
		return
	}
	rss, cpu, ok := readProc(pid)
	if !ok {
		return
	}
	s.addSample(now, rss, cpu)
}

// addSample records one reading. cpu is the process's cumulative CPU seconds.
func (s *procSampler) addSample(now time.Time, rss int64, cpu float64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	pct := 0.0
	valid := false
	if s.hasLast {
		if elapsed := now.Sub(s.lastAt).Seconds(); elapsed > 0 {
			pct = (cpu - s.lastCPU) / elapsed * 100
			valid = true
			if pct > s.peakCPU {
				s.peakCPU = pct
			}
		}
	}
	if rss > s.peakRSS {
		s.peakRSS = rss
	}
	s.current = procSample{at: now, rss: rss, cpuPct: pct, cpuValid: valid}
	s.series = append(s.series, s.current)
	s.lastCPU = cpu
	s.lastAt = now
	s.hasLast = true
}

func (s *procSampler) peaks() (rssBytes int64, cpuPercent float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peakRSS, s.peakCPU
}

// currentValue returns the latest reading, not the peak.
func (s *procSampler) currentValue() (rssBytes int64, cpuPercent float64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current.rss, s.current.cpuPct, s.hasLast
}

func (s *procSampler) pidValue() int { return int(s.pid.Load()) }

// rssSeries returns the per-second samples, with seconds since the first one.
func (s *procSampler) rssSeries() []RSSSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.series) == 0 {
		return nil
	}
	start := s.series[0].at
	out := make([]RSSSample, 0, len(s.series))
	for _, sample := range s.series {
		cpu := sample.cpuPct
		if !sample.cpuValid {
			cpu = 0
		}
		out = append(out, RSSSample{
			Second:   sample.at.Sub(start).Seconds(),
			RSSBytes: sample.rss,
			CPUPct:   cpu,
		})
	}
	return out
}

// rssAverages returns the first-minute and last-minute RSS/CPU averages.
func (s *procSampler) rssAverages() (firstRSS, lastRSS int64, firstCPU, lastCPU float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return windowAverages(s.series)
}

func windowAverages(series []procSample) (firstRSS, lastRSS int64, firstCPU, lastCPU float64) {
	if len(series) == 0 {
		return 0, 0, 0, 0
	}
	firstAt := series[0].at
	lastAt := series[len(series)-1].at
	var firstCount, lastCount, firstCPUCount, lastCPUCount int
	var firstSum, lastSum, firstCPUSum, lastCPUSum float64
	for _, sample := range series {
		if !sample.at.After(firstAt.Add(time.Minute)) {
			firstSum += float64(sample.rss)
			firstCount++
			if sample.cpuValid {
				firstCPUSum += sample.cpuPct
				firstCPUCount++
			}
		}
		if !sample.at.Before(lastAt.Add(-time.Minute)) {
			lastSum += float64(sample.rss)
			lastCount++
			if sample.cpuValid {
				lastCPUSum += sample.cpuPct
				lastCPUCount++
			}
		}
	}
	if firstCount > 0 {
		firstRSS = int64(firstSum / float64(firstCount))
	}
	if lastCount > 0 {
		lastRSS = int64(lastSum / float64(lastCount))
	}
	if firstCPUCount > 0 {
		firstCPU = firstCPUSum / float64(firstCPUCount)
	}
	if lastCPUCount > 0 {
		lastCPU = lastCPUSum / float64(lastCPUCount)
	}
	return firstRSS, lastRSS, firstCPU, lastCPU
}

// readProc reads VmRSS and the utime+stime CPU seconds of pid. It returns ok
// false when /proc is unavailable or the process has gone.
func readProc(pid int) (rssBytes int64, cpuSeconds float64, ok bool) {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(status), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				rssBytes = kb * 1024
			}
		}
		break
	}

	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return rssBytes, 0, false
	}
	// The comm field can contain spaces and parentheses; everything after the
	// last ')' is space-separated and starts at field 3 (state).
	text := string(stat)
	end := strings.LastIndex(text, ")")
	if end < 0 || end+2 > len(text) {
		return rssBytes, 0, false
	}
	fields := strings.Fields(text[end+2:])
	// utime is field 14 and stime field 15; fields[0] is field 3.
	if len(fields) < 13 {
		return rssBytes, 0, false
	}
	utime, err1 := strconv.ParseInt(fields[11], 10, 64)
	stime, err2 := strconv.ParseInt(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return rssBytes, 0, false
	}
	// USER_HZ is 100 on Linux for every architecture this tool runs on.
	const clockTicks = 100
	cpuSeconds = float64(utime+stime) / clockTicks
	return rssBytes, cpuSeconds, true
}

// outboxSample is one per-second outbox size reading.
type outboxSample struct {
	at    time.Time
	bytes int64
}

// OutboxSample is one per-second outbox size reading in the report.
type OutboxSample struct {
	Second float64 `json:"second"`
	Bytes  int64   `json:"bytes"`
}

// outboxSampler tracks the outbox file's size over time.
type outboxSampler struct {
	path string

	mu     sync.Mutex
	peak   int64
	last   int64
	series []outboxSample
}

func newOutboxSampler(path string) *outboxSampler {
	return &outboxSampler{path: path}
}

func (s *outboxSampler) run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sample(time.Now())
		}
	}
}

func (s *outboxSampler) sample(now time.Time) {
	s.addSample(now, fileSize(s.path)+fileSize(s.path+"-wal"))
}

func (s *outboxSampler) addSample(now time.Time, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = n
	if n > s.peak {
		s.peak = n
	}
	s.series = append(s.series, outboxSample{at: now, bytes: n})
}

func (s *outboxSampler) peaks() (peak, last int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak, s.last
}

func (s *outboxSampler) lastValue() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *outboxSampler) outboxSeries() []OutboxSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.series) == 0 {
		return nil
	}
	start := s.series[0].at
	out := make([]OutboxSample, 0, len(s.series))
	for _, sample := range s.series {
		out = append(out, OutboxSample{
			Second: sample.at.Sub(start).Seconds(),
			Bytes:  sample.bytes,
		})
	}
	return out
}

func (s *outboxSampler) outboxAverages() (first, last int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.series) == 0 {
		return 0, 0
	}
	firstAt := s.series[0].at
	lastAt := s.series[len(s.series)-1].at
	var firstSum, lastSum float64
	var firstCount, lastCount int
	for _, sample := range s.series {
		if !sample.at.After(firstAt.Add(time.Minute)) {
			firstSum += float64(sample.bytes)
			firstCount++
		}
		if !sample.at.Before(lastAt.Add(-time.Minute)) {
			lastSum += float64(sample.bytes)
			lastCount++
		}
	}
	if firstCount > 0 {
		first = int64(firstSum / float64(firstCount))
	}
	if lastCount > 0 {
		last = int64(lastSum / float64(lastCount))
	}
	return first, last
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// waitFor polls cond until it is true, the timeout elapses or ctx ends.
func waitFor(ctx context.Context, timeout time.Duration, interval time.Duration, what string, cond func() bool) error {
	if interval <= 0 {
		interval = 25 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("loadtest: timed out waiting for %s", what)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
