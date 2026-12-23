package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/gw"
)

// TestGatewayEventsWithComposeHostAreStored runs the real gateway delivery
// worker against this API in-process, with the Host header the gateway sends
// inside the Compose stack ("api:8800"). The API is configured the way the
// rendered compose file configures it: --allowed-host api. Before the API
// accepted "api", every gateway batch was refused with 421 and its events were
// lost even though the payloads were stored.
func TestGatewayEventsWithComposeHostAreStored(t *testing.T) {
	store := newFakeStore()
	srv := httptest.NewServer(New(Config{
		Store:        store,
		Key:          testAPIKey,
		Log:          io.Discard,
		AllowedHosts: []string{"api"},
	}))
	t.Cleanup(srv.Close)

	// Dial the test listener while keeping the URL host the gateway uses, so
	// the request carries Host "api:8800" exactly as it does on the Compose
	// network.
	dialer := &net.Dialer{}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}}

	d := gw.NewDelivery(gw.DeliveryConfig{
		APIURL:     "http://api:8800",
		Token:      testMachineToken,
		Client:     client,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	const count = 3
	events := make([]event.Event, 0, count)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "hello"}))
	}
	for _, ev := range events {
		d.Send(ev)
	}

	waitFor(t, 5*time.Second, "the gateway's events to be stored", func() bool {
		return store.count() == count
	})

	paired := store.machineID(testMachineName)
	for _, ev := range events {
		if got := store.pairedIDOf(ev.ID); got != paired {
			t.Errorf("event %s paired_machine_id = %d, want %d", ev.ID, got, paired)
		}
	}
}
