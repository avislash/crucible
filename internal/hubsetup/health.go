package hubsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// HealthChecker checks one published endpoint's /healthz.
type HealthChecker interface {
	Check(ctx context.Context, url string) error
}

// HTTPHealth checks /healthz over HTTP.
type HTTPHealth struct {
	// Client is used for the request. Nil uses a client with a short timeout.
	Client *http.Client
}

// Check reports nil only when the endpoint answers GET /healthz with 200.
func (h HTTPHealth) Check(ctx context.Context, url string) error {
	client := h.Client
	if client == nil {
		client = &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Proxy: nil,
				DialContext: (&net.Dialer{
					Timeout:   3 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("hubsetup: build health request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("hubsetup: %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hubsetup: %s answered HTTP %d", url, resp.StatusCode)
	}
	return nil
}

// HealthURL returns the /healthz URL for a published port.
func HealthURL(bindAddress, port string) string {
	return "http://" + net.JoinHostPort(bindAddress, port) + "/healthz"
}

// WaitHealth polls url until it answers or the timeout expires.
func WaitHealth(ctx context.Context, checker HealthChecker, url string, timeout, interval time.Duration) error {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastErr error
	for {
		err := checker.Check(waitCtx, url)
		if err == nil {
			return nil
		}
		lastErr = err
		select {
		case <-waitCtx.Done():
			if lastErr == nil {
				lastErr = errors.New("health check did not run")
			}
			return fmt.Errorf("hubsetup: %s did not become healthy: %w", url, lastErr)
		case <-ticker.C:
		}
	}
}
