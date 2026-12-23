-- 0007_purge_indexes.sql: indexes for the payload purge's orphan check.
--
-- The purge keeps a freshly used block for an hour because the gateway commits
-- blocks before it inserts the model_calls row. These indexes let the orphan
-- check find references per block instead of scanning every call for every
-- block.
CREATE INDEX model_calls_request_skeleton ON model_calls (request_skeleton);
CREATE INDEX model_calls_response_block ON model_calls (response_block);
CREATE INDEX model_calls_request_blocks ON model_calls USING GIN (request_blocks);
CREATE INDEX payload_blocks_last_used_at ON payload_blocks (last_used_at);
