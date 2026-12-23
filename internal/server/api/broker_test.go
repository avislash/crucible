package api

import (
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

func brokerTestEvent(seq int64, session, machine string) store.StoredEvent {
	return store.StoredEvent{
		Seq: seq,
		Event: event.Event{
			V:       event.Version,
			ID:      event.NewID(),
			TS:      event.NewTimestamp(time.Now()),
			Machine: machine,
			Session: session,
			Harness: "claude-code",
			Kind:    event.KindPrompt,
			Source:  "claude",
			Target:  "shell",
			Data:    map[string]any{"prompt": "x"},
		},
	}
}

func TestBrokerPublishesInOrder(t *testing.T) {
	b := newBroker()
	sub := b.subscribe("", "")
	defer b.unsubscribe(sub)

	stored := []store.StoredEvent{
		brokerTestEvent(1, testSession, "laptop"),
		brokerTestEvent(2, testSession, "laptop"),
		brokerTestEvent(3, testSession, "laptop"),
	}
	b.publish(stored)

	for i, want := range stored {
		select {
		case item := <-sub.ch:
			if item.seq != want.Seq {
				t.Errorf("item %d seq = %d, want %d", i, item.seq, want.Seq)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for item %d", i)
		}
	}
}

func TestBrokerDropsSlowSubscriberAndKeepsOthers(t *testing.T) {
	b := newBroker()
	stuck := b.subscribe("", "")
	active := b.subscribe("", "")
	defer b.unsubscribe(stuck)
	defer b.unsubscribe(active)

	// More events than one queue holds. The active subscriber is drained after
	// each batch, so it never falls behind; the stuck one never reads.
	total := streamQueueEvents + 100
	received := 0
	for start := 0; start < total; start += 100 {
		batch := make([]store.StoredEvent, 0, 100)
		for i := start; i < start+100 && i < total; i++ {
			batch = append(batch, brokerTestEvent(int64(i+1), testSession, "laptop"))
		}

		// Publish must return even though the stuck subscriber's queue is full.
		done := make(chan struct{})
		go func() {
			b.publish(batch)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("publish blocked on a stuck subscriber")
		}

		for range batch {
			select {
			case <-active.ch:
				received++
			case <-time.After(time.Second):
				t.Fatalf("active subscriber received %d of %d events", received, total)
			}
		}
	}

	if received != total {
		t.Errorf("active subscriber received %d events, want %d", received, total)
	}
	select {
	case <-stuck.drop:
	default:
		t.Error("slow subscriber was not dropped")
	}

	// The active subscriber is still registered and still receives events.
	b.publish([]store.StoredEvent{brokerTestEvent(int64(total+1), testSession, "laptop")})
	select {
	case item := <-active.ch:
		if item.seq != int64(total+1) {
			t.Errorf("seq = %d, want %d", item.seq, total+1)
		}
	case <-time.After(time.Second):
		t.Error("active subscriber stopped receiving after the other was dropped")
	}
}

func TestBrokerDropsOnByteLimit(t *testing.T) {
	b := newBroker()
	sub := b.subscribe("", "")
	defer b.unsubscribe(sub)

	payload := strings.Repeat("x", 1<<20)
	for i := 0; i < 32; i++ {
		ev := brokerTestEvent(int64(i+1), testSession, "laptop")
		ev.Event.Data = map[string]any{"payload": payload}
		b.publish([]store.StoredEvent{ev})
		select {
		case <-sub.drop:
			return
		default:
		}
	}
	t.Fatal("subscriber was not dropped when its queue exceeded the byte limit")
}

func TestBrokerFiltersSubscribers(t *testing.T) {
	const sessionA = "cs_aaaaaaaaaaaaaaaa"
	const sessionB = "cs_bbbbbbbbbbbbbbbb"

	b := newBroker()
	sub := b.subscribe(sessionA, "laptop")
	defer b.unsubscribe(sub)

	b.publish([]store.StoredEvent{
		brokerTestEvent(1, sessionA, "laptop"),
		brokerTestEvent(2, sessionB, "laptop"),
		brokerTestEvent(3, sessionA, "desktop"),
		brokerTestEvent(4, sessionA, "laptop"),
	})

	for _, want := range []int64{1, 4} {
		select {
		case item := <-sub.ch:
			if item.seq != want {
				t.Errorf("seq = %d, want %d", item.seq, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for seq %d", want)
		}
	}
	select {
	case item := <-sub.ch:
		t.Errorf("received non-matching seq %d", item.seq)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestBrokerNonMatchingEventsDoNotFillTheQueue(t *testing.T) {
	const sessionA = "cs_aaaaaaaaaaaaaaaa"
	const sessionB = "cs_bbbbbbbbbbbbbbbb"

	b := newBroker()
	sub := b.subscribe(sessionA, "")
	defer b.unsubscribe(sub)

	for i := 0; i < streamQueueEvents+100; i++ {
		b.publish([]store.StoredEvent{brokerTestEvent(int64(i+1), sessionB, "laptop")})
	}
	select {
	case <-sub.drop:
		t.Error("subscriber was dropped by events its filter excludes")
	default:
	}
	select {
	case item := <-sub.ch:
		t.Errorf("received non-matching seq %d", item.seq)
	default:
	}
}
