package api

import (
	"context"
	"time"
)

// StartPurge runs the payload purge in the background until ctx is cancelled.
// It runs once at start and then every PurgeInterval. Only counts are logged;
// payload content is never touched or printed.
func (s *Server) StartPurge(ctx context.Context) {
	go func() {
		s.purgeOnce(ctx)
		ticker := time.NewTicker(s.purgeInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.purgeOnce(ctx)
			}
		}
	}()
}

// purgeOnce removes model calls older than the retention window, the blocks
// they leave unreferenced, events received older than the same window, and
// expired sessions.
func (s *Server) purgeOnce(ctx context.Context) {
	cutoff := s.now().Add(-s.purgeRetention)
	calls, blocks, err := s.store.PurgePayloads(ctx, cutoff)
	if err != nil {
		s.logf("payload purge failed: %v", err)
	} else if calls > 0 || blocks > 0 {
		s.logf("payload purge: removed %d calls and %d blocks", calls, blocks)
	}

	events, err := s.store.PurgeEvents(ctx, cutoff)
	if err != nil {
		s.logf("event purge failed: %v", err)
	} else if events > 0 {
		s.logf("event purge: removed %d events", events)
	}

	sessions, err := s.store.PurgeExpiredSessions(ctx, s.now())
	if err != nil {
		s.logf("session purge failed: %v", err)
	} else if sessions > 0 {
		s.logf("session purge: removed %d sessions", sessions)
	}
}
