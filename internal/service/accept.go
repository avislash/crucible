package service

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

const (
	// acceptRetryMin is the first retry delay after an accept error.
	acceptRetryMin = 5 * time.Millisecond
	// acceptRetryMax caps the retry delay.
	acceptRetryMax = time.Second
	// acceptErrorLogInterval limits how often one accept error is logged.
	acceptErrorLogInterval = time.Second
)

// acceptLoop accepts connections until ctx is done or the listener is closed.
//
// Any other accept error (for example EMFILE when hundreds of hooks arrive at
// once) is retried with the backoff net/http uses: 5 ms doubling to 1 s,
// reset after a successful accept. Without this, one transient error would
// stop the service from ever taking events again while it keeps running.
// Errors are logged at most once per second.
func (s *Service) acceptLoop(ctx context.Context, ln net.Listener, logPrefix string, handle func(net.Conn), wg *sync.WaitGroup) {
	var delay time.Duration
	var lastLog time.Time

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}

			if delay == 0 {
				delay = acceptRetryMin
			} else {
				delay *= 2
				if delay > acceptRetryMax {
					delay = acceptRetryMax
				}
			}

			if now := time.Now(); now.Sub(lastLog) >= acceptErrorLogInterval {
				s.logf("%saccept: %v (retrying in %v)", logPrefix, err, delay)
				lastLog = now
			}

			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}

		delay = 0
		if ctx.Err() != nil {
			_ = conn.Close()
			return
		}
		if wg != nil {
			// Add before spawning so a shutdown cannot Wait while a handler is
			// still about to be counted.
			wg.Add(1)
			go func() {
				defer wg.Done()
				handle(conn)
			}()
		} else {
			go handle(conn)
		}
	}
}
