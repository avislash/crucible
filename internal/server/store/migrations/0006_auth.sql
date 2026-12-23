-- 0006_auth.sql: the hub's admin login and its sessions.
--
-- M4 has one admin account. Only the PBKDF2 hash of its password is stored;
-- the password itself never reaches the database, a log or the wire.
--
-- A session row holds the SHA-256 of the opaque cookie token, its owner and
-- its expiry. The raw token is never stored. Expired rows are removed by the
-- API's hourly purge (and by reset-login, which revokes every session).
CREATE TABLE users (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    username      text NOT NULL UNIQUE,
    password_hash text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE sessions (
    token_hash bytea PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);

-- The purge deletes expired sessions by age.
CREATE INDEX sessions_expires_at ON sessions (expires_at);
-- reset-login revokes every session of one user.
CREATE INDEX sessions_user_id ON sessions (user_id);
