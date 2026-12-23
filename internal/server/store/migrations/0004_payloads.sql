-- 0004_payloads.sql: encrypted, content-addressed model-call payloads.
--
-- Each request body is split into blocks (system blocks, tool definitions and
-- messages) plus one skeleton block; each block is stored once by the SHA-256
-- hash of its redacted canonical bytes. A response is one block. Blocks are
-- AES-256-GCM encrypted with the hub's payload key, a random 12-byte nonce per
-- block and the hash as additional data, so the ciphertext is bound to the
-- hash it is stored under. model_calls references the blocks by hash; a purge
-- removes old calls and then any block no remaining call references.
CREATE TABLE payload_blocks (
    hash         bytea PRIMARY KEY,
    nonce        bytea NOT NULL,
    ciphertext   bytea NOT NULL,
    plain_size   integer NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE model_calls (
    request_id        text PRIMARY KEY,
    session           text,
    claude_session_id text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    class             text NOT NULL,
    request_skeleton  bytea NOT NULL,
    response_block    bytea,
    request_blocks    bytea[] NOT NULL DEFAULT '{}',
    incomplete        boolean NOT NULL DEFAULT false
);

-- The purge deletes calls by age.
CREATE INDEX model_calls_created_at ON model_calls (created_at);
