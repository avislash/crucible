-- 0002_event_seq.sql: the hub's own order for the live stream.
--
-- Event IDs are ULIDs generated on many machines, so they do not give one
-- order. seq is assigned by the hub when it stores a row; the stream uses it,
-- and a client resumes with after=<last seq it received>. The unique index
-- makes a cursor identify exactly one point in the stream. Rows stored before
-- this migration get values in table order.
ALTER TABLE events ADD COLUMN seq bigint GENERATED ALWAYS AS IDENTITY;
CREATE UNIQUE INDEX events_seq ON events (seq);
