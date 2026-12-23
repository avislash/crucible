-- 0011_event_content.sql: encrypt event content at rest and add the retention
-- index.
--
-- content holds the full event JSON sealed with the hub's event content key
-- (version byte 0x01, random 12-byte nonce, AES-256-GCM ciphertext, with the
-- event ID as additional authenticated data). New rows leave data, raw and
-- target NULL; rows stored before this migration are converted by the API's
-- startup backfill, which reads raw, applies redaction and pseudonyms, seals
-- it, and clears those columns. received_at is the hub clock used by the
-- retention purge, so it gets an index for batched deletes.
ALTER TABLE events ADD COLUMN content bytea;

ALTER TABLE events ALTER COLUMN data DROP NOT NULL;
ALTER TABLE events ALTER COLUMN raw DROP NOT NULL;
ALTER TABLE events ALTER COLUMN target DROP NOT NULL;

CREATE INDEX events_received_at ON events (received_at);
