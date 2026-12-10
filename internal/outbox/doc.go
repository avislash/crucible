// Package outbox implements the client outbox (SQLite): storage, payload
// compression and truncation, size and age caps, and forwarding to a hub.
//
// The outbox is the only writer of events on a client machine. The service
// queues hook events and hands batches to Store; the forwarder reads them with
// Next and deletes them with Ack once the hub confirms delivery. Nothing here
// runs in the hook path, so a slow or full outbox never holds a harness.
package outbox
