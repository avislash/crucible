package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultHTTPTimeout bounds one hub request.
const DefaultHTTPTimeout = 30 * time.Second

// Hub sends one encoded request body and confirms the last event it accepted.
// The forwarder deletes events through the confirmed event's sequence.
type Hub interface {
	Send(ctx context.Context, body []byte) (ackedThrough string, err error)
}

// HubStatusError is returned when the hub answers with a non-2xx status.
type HubStatusError struct {
	StatusCode int
	Status     string
}

// Error implements error. It never quotes the response body, which could
// contain payload data.
func (e *HubStatusError) Error() string {
	return fmt.Sprintf("hub returned %s", e.Status)
}

// HTTPHub sends batches to POST <base>/v1/events. When a machine token is set,
// every request carries "Authorization: Bearer <token>".
type HTTPHub struct {
	endpoint string
	client   *http.Client

	// tokenMu guards token: the forwarder reads it for each send while the
	// service may replace it after a re-pair.
	tokenMu sync.RWMutex
	token   string
}

// NewHTTPHub validates a hub address and returns an HTTP client for it. Plain
// http:// is allowed only for localhost, 127.0.0.1 and ::1; every other host
// needs https://. The returned hub sends no Authorization header until SetToken
// is called.
func NewHTTPHub(baseURL string, timeout time.Duration) (*HTTPHub, error) {
	return newHTTPHub(baseURL, timeout, "")
}

// NewHTTPHubWithToken is NewHTTPHub with a machine token already set.
func NewHTTPHubWithToken(baseURL string, timeout time.Duration, token string) (*HTTPHub, error) {
	return newHTTPHub(baseURL, timeout, token)
}

func newHTTPHub(baseURL string, timeout time.Duration, token string) (*HTTPHub, error) {
	canonical, _, err := ParseHubAddress(baseURL)
	if err != nil {
		return nil, err
	}
	endpoint := canonical + "/v1/events"

	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       90 * time.Second,
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		// Never follow a redirect: a hub must not re-post the body to another
		// origin (an https hub could redirect to plain http anywhere, bypassing
		// the localhost-only rule above). Any 3xx is reported as an error.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &HTTPHub{endpoint: endpoint, client: client, token: token}, nil
}

// ParseHubAddress validates a hub address with the same rules NewHTTPHub
// applies. It returns the canonical base URL (no trailing slash) and the host
// in host:port form, which identifies the machine token in the keychain.
func ParseHubAddress(baseURL string) (canonical, host string, err error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return "", "", errors.New("outbox: hub address is empty")
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", "", fmt.Errorf("outbox: invalid hub address: %w", err)
	}
	switch u.Scheme {
	case "http":
		switch strings.ToLower(u.Hostname()) {
		case "localhost", "127.0.0.1", "::1":
		default:
			return "", "", fmt.Errorf("outbox: plain http is allowed only for localhost, 127.0.0.1 or ::1; use https for %q", u.Host)
		}
	case "https":
	default:
		return "", "", fmt.Errorf("outbox: hub address must use http or https, not %q", u.Scheme)
	}
	if u.Host == "" {
		return "", "", errors.New("outbox: hub address has no host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("outbox: hub address must not have a query or fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), u.Host, nil
}

// SetToken sets the machine token sent as "Authorization: Bearer <token>". An
// empty token removes the header. The token is never logged.
func (h *HTTPHub) SetToken(token string) {
	h.tokenMu.Lock()
	h.token = token
	h.tokenMu.Unlock()
}

func (h *HTTPHub) currentToken() string {
	h.tokenMu.RLock()
	defer h.tokenMu.RUnlock()
	return h.token
}

// Send implements Hub. The forwarder has already encoded the body.
func (h *HTTPHub) Send(ctx context.Context, body []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("outbox: build hub request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token := h.currentToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("outbox: send to hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Drain a bounded amount so the connection can be reused; the body is
		// not logged because it could contain payload data.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return "", &HubStatusError{StatusCode: resp.StatusCode, Status: resp.Status}
	}

	var reply struct {
		Acked string `json:"acked"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return "", fmt.Errorf("outbox: decode hub reply: %w", err)
	}
	if reply.Acked == "" {
		return "", errors.New("outbox: hub reply did not name an acked event")
	}
	return reply.Acked, nil
}
