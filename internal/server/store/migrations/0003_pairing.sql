-- 0003_pairing.sql: machine pairing and per-machine event attribution.
--
-- A machine creates a pair request, the hub's owner approves it through a
-- hub-side CLI command, and the machine collects a token exactly once. Only
-- hashes of the poll secret and the machine token are stored. paired_machine_id
-- records which paired machine sent an event; rows stored before pairing have
-- NULL there.
CREATE TABLE machines (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name         text NOT NULL,
    machine      text NOT NULL,
    token_hash   bytea NOT NULL UNIQUE,
    paired_at    timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz,
    revoked_at   timestamptz
);

-- A name is unique among active machines only: revoking a machine frees its
-- name for a later pairing, while revoked rows stay as history.
CREATE UNIQUE INDEX machines_name_active ON machines (name) WHERE revoked_at IS NULL;

CREATE TABLE pair_requests (
    id            text PRIMARY KEY,
    code          text NOT NULL UNIQUE,
    name          text NOT NULL,
    machine       text NOT NULL,
    secret_hash   bytea NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    approved_at   timestamptz,
    denied_at     timestamptz,
    collected_at  timestamptz,
    approved_name text
);

-- The pending list and the pending-limit check look only at requests that are
-- neither approved, denied nor collected, and that have not expired.
CREATE INDEX pair_requests_pending ON pair_requests (expires_at)
    WHERE approved_at IS NULL AND denied_at IS NULL AND collected_at IS NULL;

-- At most one approved, uncollected request may reserve a display name. This
-- is the database-level guard behind the approval check: two approvals racing
-- for the same name cannot both commit. Expired approved requests are removed
-- before an approval checks the name, so they do not hold a name forever.
CREATE UNIQUE INDEX pair_requests_reserved_name ON pair_requests (COALESCE(approved_name, name))
    WHERE approved_at IS NOT NULL AND denied_at IS NULL AND collected_at IS NULL;

ALTER TABLE events ADD COLUMN paired_machine_id bigint REFERENCES machines(id);
CREATE INDEX events_paired_machine_ts ON events (paired_machine_id, ts);
