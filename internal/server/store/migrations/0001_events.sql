-- 0001_events.sql: the hub's event table.
--
-- id is the event ULID and is the primary key, so an at-least-once resend of a
-- batch is a no-op for events already stored. session is NULL for the
-- sessionless gap events event.Validate allows (JSON null on the wire);
-- parent_session is NULL when the event has no parent.
CREATE TABLE events (
    id             text PRIMARY KEY,
    ts             timestamptz NOT NULL,
    machine        text NOT NULL,
    session        text,
    parent_session text,
    harness        text NOT NULL,
    kind           text NOT NULL,
    source         text NOT NULL,
    target         text NOT NULL,
    data           jsonb NOT NULL,
    raw            jsonb NOT NULL,
    received_at    timestamptz NOT NULL DEFAULT now()
);

-- The three access paths the hub will use for the feed, the machine view and
-- kind-filtered queries.
CREATE INDEX events_session_ts ON events (session, ts);
CREATE INDEX events_machine_ts ON events (machine, ts);
CREATE INDEX events_kind_ts ON events (kind, ts);
