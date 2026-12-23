package api

import (
	"sync"
	"sync/atomic"

	"github.com/avislash/crucible/internal/server/store"
)

const (
	// streamQueueEvents bounds one subscriber's queue by event count.
	streamQueueEvents = 1000
	// streamQueueBytes bounds one subscriber's queue by bytes of event JSON.
	streamQueueBytes = 8 << 20
)

// brokerItem is one event ready to send: its hub seq, the event JSON as it was
// stored, its filters, and the bytes it occupies in a subscriber's queue.
type brokerItem struct {
	seq     int64
	raw     []byte
	session string
	machine string
	size    int
}

// subscriber is one live stream's queue. The broker owns dropped, which is
// guarded by broker.mu; the stream goroutine owns reading ch.
type subscriber struct {
	session string
	machine string
	ch      chan brokerItem
	drop    chan struct{}
	queued  atomic.Int64
	dropped bool
}

// broker fans newly stored events out to live streams. Publish never waits for
// a subscriber: a full queue marks the subscriber too slow and closes its drop
// channel, so a stuck stream cannot hold up ingest or other streams.
type broker struct {
	mu   sync.Mutex
	subs map[*subscriber]struct{}
}

func newBroker() *broker {
	return &broker{subs: make(map[*subscriber]struct{})}
}

// subscribe registers a live stream. A non-empty session or machine restricts
// what the broker queues for it, matching the replay filters.
func (b *broker) subscribe(session, machine string) *subscriber {
	sub := &subscriber{
		session: session,
		machine: machine,
		ch:      make(chan brokerItem, streamQueueEvents),
		drop:    make(chan struct{}),
	}
	b.mu.Lock()
	b.subs[sub] = struct{}{}
	b.mu.Unlock()
	return sub
}

// unsubscribe removes a subscriber. It is safe to call after the broker has
// already dropped the subscriber.
func (b *broker) unsubscribe(sub *subscriber) {
	b.mu.Lock()
	delete(b.subs, sub)
	b.mu.Unlock()
}

// publish queues stored events for every matching subscriber. Events are queued
// in seq order. A subscriber whose queue would exceed the event or byte limit
// is marked dropped and its drop channel is closed; it receives nothing
// further. publish never blocks on a subscriber.
func (b *broker) publish(stored []store.StoredEvent) {
	if len(stored) == 0 {
		return
	}

	// Marshal once per event, outside the broker lock, and reuse the bytes for
	// every subscriber.
	items := make([]brokerItem, 0, len(stored))
	for _, se := range stored {
		raw, err := se.Event.MarshalJSON()
		if err != nil {
			// The store encoded the same event successfully, so this cannot
			// happen for an event that committed. Skipping it keeps publish
			// total.
			continue
		}
		items = append(items, brokerItem{
			seq:     se.Seq,
			raw:     raw,
			session: se.Event.Session,
			machine: se.Event.Machine,
			size:    len(raw) + 32,
		})
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		if sub.dropped {
			continue
		}
		for _, item := range items {
			if sub.session != "" && item.session != sub.session {
				continue
			}
			if sub.machine != "" && item.machine != sub.machine {
				continue
			}
			if !sub.enqueue(item) {
				sub.dropped = true
				close(sub.drop)
				delete(b.subs, sub)
				break
			}
		}
	}
}

// enqueue adds one item without blocking. It reports false when the queue is
// full or over its byte budget. A single item larger than the byte budget is
// accepted when the queue is empty, so one maximum-size event can still flow.
func (sub *subscriber) enqueue(item brokerItem) bool {
	size := int64(item.size)
	if queued := sub.queued.Load(); queued > 0 && queued+size > streamQueueBytes {
		return false
	}
	sub.queued.Add(size)
	select {
	case sub.ch <- item:
		return true
	default:
		sub.queued.Add(-size)
		return false
	}
}
