package api

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

func TestPurgeOnceUsesRetentionWindow(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	fake.purgeCalls = 3
	fake.purgeBlocks = 7
	fake.purgeEventCalls = 5

	var logs bytes.Buffer
	srv := New(Config{
		Store:          fake,
		Log:            &logs,
		PurgeRetention: 30 * 24 * time.Hour,
		Now:            func() time.Time { return now },
	})
	srv.purgeOnce(context.Background())

	fake.mu.Lock()
	cutoffs := append([]time.Time(nil), fake.purgeCutoffs...)
	fake.mu.Unlock()
	if len(cutoffs) != 1 {
		t.Fatalf("purge calls = %d, want 1", len(cutoffs))
	}
	wantCutoff := now.Add(-30 * 24 * time.Hour)
	if !cutoffs[0].Equal(wantCutoff) {
		t.Errorf("cutoff = %v, want %v", cutoffs[0], wantCutoff)
	}
	if !strings.Contains(logs.String(), "3 calls") || !strings.Contains(logs.String(), "7 blocks") {
		t.Errorf("logs = %q, want the purge counts", logs.String())
	}
	if !strings.Contains(logs.String(), "5 events") {
		t.Errorf("logs = %q, want the event purge count", logs.String())
	}
	fake.mu.Lock()
	eventCutoffs := append([]time.Time(nil), fake.purgeEventCutoffs...)
	fake.mu.Unlock()
	if len(eventCutoffs) != 1 || !eventCutoffs[0].Equal(wantCutoff) {
		t.Errorf("event purge cutoffs = %v, want [%v]", eventCutoffs, wantCutoff)
	}
}

func TestPurgeFailureIsLoggedWithoutContent(t *testing.T) {
	fake := newFakeStore()
	fake.purgeErr = errors.New("database unavailable")
	var logs bytes.Buffer
	srv := New(Config{Store: fake, Log: &logs})
	srv.purgeOnce(context.Background())
	if !strings.Contains(logs.String(), "purge failed") {
		t.Errorf("logs = %q, want a purge failure line", logs.String())
	}
}

func TestStartPurgeRunsImmediatelyAndOnInterval(t *testing.T) {
	fake := newFakeStore()
	srv := New(Config{
		Store:         fake,
		PurgeInterval: 10 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	srv.StartPurge(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for {
		fake.mu.Lock()
		got := len(fake.purgeCutoffs)
		fake.mu.Unlock()
		if got >= 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("purge ran %d times, want at least 2", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
}

func TestPurgeRemovesExpiredSessions(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	_, expiredHash, err := store.NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken: %v", err)
	}
	fake.mu.Lock()
	fake.sessions[string(expiredHash)] = fakeSession{
		userID:    1,
		createdAt: now.Add(-2 * time.Hour),
		expiresAt: now.Add(-time.Hour),
	}
	fake.mu.Unlock()

	srv := New(Config{Store: fake, Now: func() time.Time { return now }})
	srv.purgeOnce(context.Background())

	fake.mu.Lock()
	_, stillThere := fake.sessions[string(expiredHash)]
	hits := fake.sessionPurgeHits
	fake.mu.Unlock()
	if stillThere {
		t.Error("the expired session survived the purge")
	}
	if hits != 1 {
		t.Errorf("session purge calls = %d, want 1", hits)
	}
}
