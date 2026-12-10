package loadtest

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// hubMaxBody bounds one request body the fake hub reads. The forwarder caps a
// request at 8 MiB (or one larger event); 32 MiB leaves room for a single
// oversized event.
const hubMaxBody = 32 << 20

// fakeHub is a controllable hub on 127.0.0.1. It can be switched off (503) and
// back on, and records what it receives so the tool can count deliveries,
// duplicates, gaps and per-session order.
type fakeHub struct {
	ln  net.Listener
	srv *http.Server

	on atomic.Bool

	mu           sync.Mutex
	received     int64
	unique       map[string]struct{}
	uniqueNonGap int64
	duplicates   int64
	gaps         int64
	gapDropped   map[string]int64
	delivered    map[string][]deliveredMarker // session -> delivered markers
	trimFrom     time.Time                    // earliest size/age trim timestamp
	trimTo       time.Time                    // latest size/age trim timestamp
	order        *orderTracker
}

func newFakeHub() (*fakeHub, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	h := &fakeHub{
		ln:         ln,
		unique:     make(map[string]struct{}),
		gapDropped: make(map[string]int64),
		delivered:  make(map[string][]deliveredMarker),
		order:      newOrderTracker(),
	}
	h.on.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/events", h.handle)
	h.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() { _ = h.srv.Serve(ln) }()
	return h, nil
}

// URL returns the hub's base address, for example http://127.0.0.1:43121.
func (h *fakeHub) URL() string {
	return "http://" + h.ln.Addr().String()
}

// SetOn switches the hub off (503) or back on.
func (h *fakeHub) SetOn(on bool) { h.on.Store(on) }

// On reports whether the hub currently accepts events.
func (h *fakeHub) On() bool { return h.on.Load() }

func (h *fakeHub) Close() error { return h.srv.Close() }

func (h *fakeHub) handle(w http.ResponseWriter, r *http.Request) {
	if !h.on.Load() {
		http.Error(w, "hub is off", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/events" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, hubMaxBody))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var batch struct {
		Events []wireEvent `json:"events"`
	}
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(batch.Events) == 0 {
		http.Error(w, "empty batch", http.StatusBadRequest)
		return
	}

	type ordered struct {
		session string
		seq     int64
	}
	order := make([]ordered, 0, len(batch.Events))

	h.mu.Lock()
	h.received += int64(len(batch.Events))
	for _, ev := range batch.Events {
		if _, seen := h.unique[ev.ID]; seen {
			h.duplicates++
			continue
		}
		h.unique[ev.ID] = struct{}{}
		if ev.Kind == "gap" {
			h.gaps++
			addGapDropped(h.gapDropped, ev)
			reason := ev.Data.Reason
			if reason == "size" || reason == "age" {
				if !ev.Data.From.IsZero() && (h.trimFrom.IsZero() || ev.Data.From.Before(h.trimFrom)) {
					h.trimFrom = ev.Data.From
				}
				if ev.Data.To.After(h.trimTo) {
					h.trimTo = ev.Data.To
				}
			}
			continue
		}
		h.uniqueNonGap++
		if seq := markerSeq(ev.Data.TranscriptPath); seq > 0 {
			h.delivered[ev.Session] = append(h.delivered[ev.Session], deliveredMarker{seq: seq, ts: ev.TS})
			order = append(order, ordered{session: ev.Session, seq: seq})
		}
	}
	h.mu.Unlock()

	for _, o := range order {
		h.order.add(o.session, o.seq)
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{"acked": batch.Events[len(batch.Events)-1].ID}); err != nil {
		return
	}
}

// stats is the hub's counters, copied under the lock.
type hubStats struct {
	Received     int64
	Unique       int64
	UniqueNonGap int64
	Duplicates   int64
	Gaps         int64
	GapDropped   map[string]int64
	Delivered    map[string][]deliveredMarker
	TrimFrom     time.Time
	TrimTo       time.Time
	Order        OrderResult
}

func (h *fakeHub) stats() hubStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	dropped := make(map[string]int64, len(h.gapDropped))
	for k, v := range h.gapDropped {
		dropped[k] = v
	}
	delivered := make(map[string][]deliveredMarker, len(h.delivered))
	for session, markers := range h.delivered {
		delivered[session] = append([]deliveredMarker(nil), markers...)
	}
	return hubStats{
		Received:     h.received,
		Unique:       int64(len(h.unique)),
		UniqueNonGap: h.uniqueNonGap,
		Duplicates:   h.duplicates,
		Gaps:         h.gaps,
		GapDropped:   dropped,
		Delivered:    delivered,
		TrimFrom:     h.trimFrom,
		TrimTo:       h.trimTo,
		Order:        h.order.result(),
	}
}

// addGapDropped records a gap's event count by reason. The primary reason's
// count is in data.dropped; data.reasons holds every other reason folded into
// the gap by an outbox trim.
func addGapDropped(dst map[string]int64, ev wireEvent) {
	reason := ev.Data.Reason
	if reason == "" {
		reason = "unknown"
	}
	dst[reason] += int64(ev.Data.Dropped)
	for folded, n := range ev.Data.Reasons {
		dst[folded] += int64(n)
	}
}
