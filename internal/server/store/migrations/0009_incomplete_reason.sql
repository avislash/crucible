-- 0009_incomplete_reason.sql: why a stored model call is incomplete.
--
-- A call row is incomplete when the gateway could not record a complete model
-- message reply (an upstream error, client abort, truncated stream,
-- non-message reply) or could not store it (queue full, store error). The
-- reason is a short fixed code; NULL means the call is complete (or predates
-- this column).
ALTER TABLE model_calls ADD COLUMN incomplete_reason text;
