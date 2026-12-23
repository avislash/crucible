package localsvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/outbox"
)

// DefaultTokenRetryInterval is how often a service without a usable machine
// token asks the recorded store again.
const DefaultTokenRetryInterval = 60 * time.Second

// DefaultTokenRefreshInterval is how often a cached or rejected token is
// re-read from the token source so a changed token file or keychain entry is
// picked up without waiting for the next pair notification.
const DefaultTokenRefreshInterval = 5 * time.Second

// tokenHub wraps an HTTPHub with a machine token. While no usable token is
// available it waits instead of sending, so the forwarder keeps every event in
// the outbox without backing off or logging on each attempt.
//
// A service wrapped in tokenHub never sends a request without a token. Whether
// the hub wants authentication is never inferred from a reply: an unpaired
// service waits for `crucible pair` rather than probing the hub.
//
// State changes are logged once: unpaired, rejected by the hub, and resumed
// after a re-pair. The token itself is never logged.
type tokenHub struct {
	hub             *outbox.HTTPHub
	source          func() (string, error)
	retryInterval   time.Duration
	refreshInterval time.Duration
	log             io.Writer
	// changed wakes a waiting Send immediately after a re-pair notification.
	changed chan struct{}

	mu sync.Mutex
	// token is the cached token; rejectedToken is one the hub answered 401 to.
	token         string
	rejectedToken string
	// unpaired is true once "not paired" has been logged; rejected is true once
	// the current token was rejected.
	unpaired bool
	rejected bool
	// lastSource rate-limits source reads while no token is available and
	// marks how fresh a cached token is.
	lastSource time.Time
}

func newTokenHub(hub *outbox.HTTPHub, source func() (string, error), retryInterval, refreshInterval time.Duration, log io.Writer) *tokenHub {
	if retryInterval <= 0 {
		retryInterval = DefaultTokenRetryInterval
	}
	if refreshInterval <= 0 {
		refreshInterval = DefaultTokenRefreshInterval
	}
	if log == nil {
		log = io.Discard
	}
	return &tokenHub{
		hub:             hub,
		source:          source,
		retryInterval:   retryInterval,
		refreshInterval: refreshInterval,
		log:             log,
		changed:         make(chan struct{}, 1),
	}
}

// NotifyTokenChanged tells the hub wrapper that the stored machine token may
// have changed. It wakes a waiting Send and forces a source reload on the next
// attempt; it never blocks.
func (h *tokenHub) NotifyTokenChanged() {
	h.mu.Lock()
	h.lastSource = time.Time{}
	h.mu.Unlock()
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// Send implements outbox.Hub. It waits for a usable token, sends with it, and
// on a 401 remembers the rejected token so the next attempt waits for a re-pair
// instead of hammering the hub with the same credentials.
func (h *tokenHub) Send(ctx context.Context, body []byte) (string, error) {
	token, ok := h.waitForToken(ctx)
	if !ok {
		return "", ctx.Err()
	}

	h.hub.SetToken(token)
	acked, err := h.hub.Send(ctx, body)
	if err == nil {
		return acked, nil
	}

	var statusErr *outbox.HubStatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
		h.markRejected(token)
	}
	return acked, err
}

// waitForToken returns a usable token, waiting until one is available. With no
// token it logs the unpaired state once and retries the source every
// retryInterval until ctx is cancelled. A cached token is refreshed every
// refreshInterval so a changed token file or keychain entry is noticed even
// without a notification. It never returns an empty token.
func (h *tokenHub) waitForToken(ctx context.Context) (string, bool) {
	for {
		h.mu.Lock()
		now := time.Now()
		if h.token != "" && h.token != h.rejectedToken {
			if h.lastSource.IsZero() || now.Sub(h.lastSource) >= h.refreshInterval {
				h.lastSource = now
				token, err := h.source()
				if err == nil && token != "" && token != h.rejectedToken {
					if token != h.token {
						h.token = token
					}
					h.mu.Unlock()
					return token, true
				}
				// Keep serving with the last known token when the source is
				// briefly unreadable; the hub will answer 401 if it is stale.
				token = h.token
				h.mu.Unlock()
				return token, true
			}
			token := h.token
			h.mu.Unlock()
			return token, true
		}

		interval := h.retryInterval
		if h.rejected && h.refreshInterval < interval {
			interval = h.refreshInterval
		}
		due := h.lastSource.IsZero() || now.Sub(h.lastSource) >= interval
		if due {
			h.lastSource = now
			if token := h.loadTokenLocked(); token != "" {
				h.mu.Unlock()
				return token, true
			}
		}
		if !h.unpaired && !h.rejected {
			h.unpaired = true
			h.logf("not paired with the hub: run crucible pair")
		}
		h.mu.Unlock()

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false
		case <-h.changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// loadTokenLocked asks the token source for a token and records the state
// transition. The caller holds h.mu. It returns "" when no usable token is
// available, including when the source still returns a rejected token.
func (h *tokenHub) loadTokenLocked() string {
	token, err := h.source()
	if err != nil || token == "" {
		h.token = ""
		h.rejected = false
		h.rejectedToken = ""
		return ""
	}

	h.token = token
	if token == h.rejectedToken {
		return ""
	}

	h.rejectedToken = ""
	if h.unpaired {
		h.unpaired = false
		h.logf("paired with the hub; forwarding resumed")
	} else if h.rejected {
		h.rejected = false
		h.logf("machine token reloaded; forwarding resumed")
	}
	return token
}

// markRejected records that the hub answered 401 for a token. It logs once per
// rejected token.
func (h *tokenHub) markRejected(token string) {
	h.mu.Lock()
	if h.rejectedToken != token || !h.rejected {
		h.rejectedToken = token
		h.rejected = true
		// Reload the store on the next attempt: the machine may have been
		// re-paired since the token was issued.
		h.lastSource = time.Time{}
		h.mu.Unlock()
		h.logf("%s", clientcfg.RevokedTokenMessage)
		return
	}
	h.mu.Unlock()
}

func (h *tokenHub) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(h.log, "service: "+format+"\n", args...)
}

// ClientTokenSource loads the machine token recorded in client.json, but only
// when the configured hub matches. A missing config or token is reported as
// "no token", not as an error, so the service can wait for `crucible pair`.
//
// The shipped "crucible service run" passes this to Run so the service never
// forwards without a paired token.
func ClientTokenSource(hub string) func() (string, error) {
	canonical, _, err := outbox.ParseHubAddress(hub)
	if err != nil {
		return func() (string, error) { return "", err }
	}
	return func() (string, error) {
		cfg, err := clientcfg.Load()
		if errors.Is(err, clientcfg.ErrNotConfigured) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if cfg.Hub == "" || cfg.TokenStore == "" || cfg.Hub != canonical {
			return "", nil
		}
		return clientcfg.LoadToken(cfg.Hub, cfg.TokenStore)
	}
}
