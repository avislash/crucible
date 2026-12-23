# Hub stack

The hub's first three services: PostgreSQL, `crucible server api`, which
ingests client events into Postgres, and `crucible server gw`, the Anthropic
pass-through that serves Claude Code's model calls forwarded by each client's
local HTTPS-proxy relay (legacy `ANTHROPIC_BASE_URL` clients use it directly).

## Set it up with crucible

The supported path is `crucible init server`. It asks for the hub folder, the
address clients use, the bind address, the retention window and the UI admin
login, then writes `.env`, `init-server.json` and `secrets/payload.key`
(private, 0600) and `compose.yaml`, sets the admin login, creates the gateway
token and starts the stack. Re-running it starts every question at the
saved answer, skips finished steps, and changes nothing when nothing changed.

```sh
crucible init server
```

The Compose file refers to an image named `crucible-hub:<version>`. If it is
missing, `init server` prints the build command from a source checkout, or
builds it itself with `--build <repo dir>`.

## Manual setup

These steps describe what `init server` writes, for anyone running the stack
from a source checkout by hand.

### Create the env file

Create `deploy/hub/.env` with a strong password made of URL-safe characters
(letters, digits, `-`, `_`). It is interpolated into the database URL, so a
password containing `@`, `/`, `:`, `?` or `#` must be percent-encoded. The
`api` and `gw` containers run as your user, so the payload key owned by you is
readable without changing its owner.

```sh
cd deploy/hub
printf 'POSTGRES_PASSWORD=%s\n' "$(openssl rand -hex 24)" > .env
printf 'CRUCIBLE_UID=%s\nCRUCIBLE_GID=%s\n' "$(id -u)" "$(id -g)" >> .env
chmod 600 .env
```

The repository ignores `.env`, so it is never committed. Keep it out of any
backup you share.

### Build and run

Build the image once from the repository root, then start the stack:

```sh
docker build -f deploy/hub/Dockerfile -t crucible-hub:dev .
cd deploy/hub
docker compose up -d
```

The API applies its SQL migrations at start. The database answers at
`GET /healthz`:

```sh
curl http://127.0.0.1:8800/healthz
```

It prints `ok` when Postgres answers, `unavailable` (HTTP 503) otherwise.

The gateway answers at `GET /healthz` and forwards everything under
`/anthropic/` to `https://api.anthropic.com` with the body and headers
unchanged, except `Accept-Encoding`, which it sets to `gzip, identity` so it can
decode the reply it records (the reply reaches the client as upstream sent it):

```sh
curl http://127.0.0.1:8801/healthz
```

The upstream is fixed; there is no flag or environment variable that changes
it, because the request's `Authorization` header carries the Claude sign-in
token and must only ever reach Anthropic.

Only paths under `/anthropic/` are forwarded. `/anthropic` without the
trailing slash gets 404, as does every other path except `GET /healthz`.

## Live event stream

`GET /v1/stream` upgrades to a WebSocket and sends every event the hub stores,
one text frame per event:

```json
{"seq": 42, "event": { ...the event as stored... }}
```

Query parameters:

- `after=<seq>`: send every stored event with a larger `seq` first (replay),
  then live events. Omit it for live only; `after=0` replays everything stored.
- `session=<id>` and `machine=<name>`: optional exact-match filters, applied to
  both replay and live.

`seq` is assigned by the hub at insert time and orders the stream; event IDs
come from many machines and do not give one order. Resume after a disconnect
with `after=<last seq received>` and nothing is missed or repeated.

A subscriber that falls more than 1,000 events or 8 MiB behind is disconnected
with WebSocket close code 1013 and reason `too slow`; reconnect with its cursor.
The hub pings every 30 seconds and closes a connection that does not answer
within 30 seconds. At most 64 streams run at once; more get HTTP 503.

The stream requires the UI's login session cookie (see below). A request
without a valid `crucible_session` cookie gets `401`; a machine token is not
accepted here. Same-origin requests and requests with no `Origin` header
(non-browser clients) are accepted; other origins get `403`. Open `/v1/stream`
sockets recheck the session every 30 seconds and close after logout or expiry.

## Admin login

The UI and the terminal relay need an admin login. `crucible init server` asks
for a username (default `admin`) and a password twice, with no echo. It stores
only a PBKDF2-SHA256 hash (600,000 iterations, a random 16-byte salt) and never
writes the password to a file, an argument or the environment. The password is
passed to the `api` container only through stdin of:

```sh
docker compose exec -T api crucible server reset-login --username admin --stdin
```

To set or change the password later, run on the hub:

```sh
crucible server reset-login --username admin
```

It prompts twice with no echo, requires at least 12 characters, stores the hash
and revokes every existing session. `--stdin` reads one line from standard
input instead (used by `init server`).

### Login endpoints

- `POST /v1/auth/login` with `{"username":"admin","password":"…","remember":false}`.
  Success is `204` with a `crucible_session` cookie (`HttpOnly`,
  `SameSite=Strict`, `Secure` over HTTPS). The session lasts 12 hours, or 30
  days with `remember`. A wrong username or password is the same `401`
  `{"error":"invalid","attempts_left":n}`. Five failures in a row lock the
  login for five minutes and answer `429`
  `{"error":"locked","retry_after_s":n}`. Lockout checks and failures are
  serialized per username, so parallel guesses cannot race past the failure
  count. The login body is capped at 4 KiB (`413` above that) and the username
  at 128 bytes (`400` above that). When too many password verifications are
  already running at once, the login answers `429` with `Retry-After: 1`. The
  failure count is kept in the API process's memory; restarting the API clears
  it.
- `POST /v1/auth/logout` with `X-Crucible-CSRF: 1` clears the cookie.
- `GET /v1/auth/me` returns `{"username":"…"}` or `401`.

The hub stores only the SHA-256 of each session token, with its owner and
expiry. Expired sessions are removed by the hourly purge.

### Admin endpoints

These need the session cookie **and** `X-Crucible-CSRF: 1`; without the header
they answer `403`, and without a session `401`.

- `GET /v1/admin/pair-requests` lists pending requests, oldest first.
- `POST /v1/admin/pair-requests/<code>/approve` approves one, optionally with
  `{"name":"…"}`. Unknown or expired codes are `404`; a name used by an active
  machine is `409 {"error":"name_taken"}`.
- `POST /v1/admin/pair-requests/<code>/deny` denies one (`404` if unknown or
  expired).
- `GET /v1/admin/machines` lists every paired machine, including revoked and
  internal ones. Each row carries the latest client status report
  (`client_status`, null when none) and the hub's receive time
  (`client_status_received_at`). These fields appear only on this endpoint,
  not on machine-token endpoints.
- `POST /v1/admin/machines/<name>/revoke` revokes a work machine (`404` if
  unknown). Internal hub services cannot be revoked here (`409`).
- `DELETE /v1/admin/machines/<id>` removes a revoked machine (by numeric id, or
  by name) and answers `204`. A machine that is still live is `409`, an internal
  hub service `403`, an unknown machine `404`. Its past events are kept, with
  their machine link cleared.

The admin handlers use the same store functions as the hub CLI, so approval
applies the same name checks.

## Pairing and machine tokens

A machine asks to pair by posting its display name and hostname:

```sh
curl -sS -X POST http://127.0.0.1:8800/v1/pair \
  -H 'Content-Type: application/json' \
  -d '{"name":"laptop","machine":"laptop"}'
```

The hub answers `201` with a request id, a pairing code (`XXX-XXX`, valid for
10 minutes) and a poll secret. Approve the request **on the hub machine**,
through the CLI inside the `api` container. The commands below run in the hub
folder; from anywhere else add `-f <hub folder>/compose.yaml`, which is the
form `crucible pair` prints along with the code's expiry time:

```sh
docker compose exec api crucible server pair list
docker compose exec api crucible server pair approve ABC-DEF
docker compose exec api crucible server pair approve ABC-DEF --name "work laptop"
docker compose exec api crucible server pair deny ABC-DEF
```

The code is case-insensitive and the dash is optional. Approve with this
hub-side command (shell access to the hub) or, signed in, with the admin API
(`POST /v1/admin/pair-requests/<code>/approve`) that the UI's Machines page uses. These commands read
`CRUCIBLE_DATABASE_URL` from the container's environment and never print it.

A display name must be free among active machines. Approving a request whose
name is already used fails and leaves the request pending; revoke the old
machine (`crucible server machine revoke <name>`) or approve with `--name`.
Revoking a machine frees its name, so a machine can pair again under the same
name. Collection keeps a defensive `409` for a name clash, but the approval
check makes that unreachable in normal use.

The machine then polls `GET /v1/pair/<id>` with `Authorization: Pair <secret>`.
While the request is pending it gets `{"status":"pending"}`; after a deny,
`{"status":"denied"}`. The first poll after approval returns
`{"status":"approved","token":"…","name":"…"}` exactly once; a second poll gets
`404`, as do an unknown id, a wrong secret and an expired request. Only the
token's SHA-256 hash is stored.

Every batch to `POST /v1/events` must then carry the machine token:

```sh
curl -sS -X POST http://127.0.0.1:8800/v1/events \
  -H 'Authorization: Bearer cru_mt_…' \
  -H 'Content-Type: application/json' \
  -d '{"events":[...]}'
```

A missing, malformed, unknown or revoked token gets `401`; the client keeps its
events and retries. If the API has no usable payload key (below), it refuses
every batch with `503` instead of storing event content unencrypted; the client
keeps those events too and retries. The live stream answers `503` in that case
as well. Revocation takes effect within 30 seconds. List and revoke
paired machines with:

```sh
docker compose exec api crucible server machine list
docker compose exec api crucible server machine revoke laptop
docker compose exec api crucible server machine remove 7
```

`machine remove <id>` deletes a revoked machine's row (the id from `machine
list`; a name also works). It refuses a machine that is not revoked and an
internal hub service. Past events stay, with their machine link cleared.

### Client status

The client service POSTs its status to `/v1/client/status` every 30 s and
when its settings, CA or token state changes:

```sh
curl -sS -X POST http://127.0.0.1:8800/v1/client/status \
  -H 'Authorization: Bearer cru_mt_…' \
  -H 'Content-Type: application/json' \
  -d '{"route_mode":"proxy","relay_ok":true,"hub_reachable":true,"recording_model_calls":true,"recording_hook_events":true,"ca_expires_at":"2028-12-20T00:00:00Z","ca_hosts":["api.anthropic.com"],"remote_control_possible":true,"version":"0.1.0","uptime_s":120}'
```

The body is a fixed schema: `route_mode` (`proxy`, `base-url` or `off`),
`relay_ok`, `hub_reachable`, `recording_model_calls`, `recording_hook_events`,
`ca_expires_at` (RFC 3339 or null), `ca_hosts` (up to 8 lowercase DNS names),
`remote_control_possible`, `version` (up to 64 printable ASCII bytes) and
`uptime_s` (0 to ten years). It carries no paths and no other hostnames.

The machine comes from the token. A missing, malformed, unknown or revoked
token gets `401`, and an internal hub service gets `403`. Bodies over 2 KiB
get `413`; a missing or unknown field or an invalid value gets `400` (the body
is not echoed). One accepted report per machine token is allowed every 10
seconds; a quicker one gets `429` with `Retry-After`. A report refused with
`400` or `413` does not use up the window. Success is `204`. The hub keeps the
latest report per machine with its own receive time; it is visible only in
`GET /v1/admin/machines` as `client_status` and `client_status_received_at`.

## Gateway recording (internal machine token)

The gateway reads a side copy of each `POST /v1/messages` call and sends
`model.request`, `model.response` and `tool.intent` events to the API. Events
carry metadata only (provider, model, model family, context window, class, token
counts, timings); payload text goes to the encrypted payload store described
below, never into an event. Hook events from work machines do carry text
(prompts, tool input and output); the API stores that content encrypted (see
"Event content" below).

Recording needs the gateway's own machine token. `crucible init server` creates
it after Postgres is up, writes it straight to `.env` and restarts the gateway;
the token is never shown. Recording also needs `CRUCIBLE_DATABASE_URL`, which
the gateway uses for the machine-token lookup, and a valid non-internal
`X-Crucible-Machine-Token` from the client's relay on the model call. Calls
without one are still forwarded but not recorded. Token lookups are cached for
60 s, so a revocation can take up to 60 s to stop recording.

An unrecorded `POST /v1/messages` call is not silent: the gateway emits a `gap`
event with reason `unrecorded` and cause `missing_token`, `invalid_token`,
`revoked`, `internal_token` or `lookup_error`. The event carries metadata only
(`model`, `class` when readable, `claude_session_id` when present,
`request_bytes`, and `count`), uses the same session and machine attribution as
model events (machine `unknown` unless a revoked or internal token identified
one), and is folded to at most one event per (cause, Claude session) per 60 s
with a `count` of the calls. The gateway logs one line per minute with counts
per cause and never logs the token.

`GET /anthropic/v1/crucible/recording` answers the recording question without
a model call. It reads the same `X-Crucible-Machine-Token` header and returns
HTTP 200 `{"recording": true|false, "cause": "...", "machine": "<name>"}` with
the same causes; the route is answered by the gateway, never forwarded to
Anthropic, and limited to 10 requests per minute per remote address. The local
relay forwards this path to the hub with the machine token, and `crucible
doctor` and the client status report use it (`recording_model_calls` is
refreshed at most every 5 minutes). To create the internal machine token by
hand on the hub without a pairing request:

```sh
docker compose exec api crucible server machine add-internal gateway
```

The command prints the token once. Put it in `deploy/hub/.env` and restart the
gateway:

```sh
printf 'CRUCIBLE_GW_TOKEN=%s\n' '<the printed token>' >> deploy/hub/.env
chmod 600 deploy/hub/.env
docker compose up -d gw
```

`CRUCIBLE_API_URL` defaults to `http://api:8800` on the compose network. Both
values come from the environment only. Without `CRUCIBLE_GW_TOKEN` or
`CRUCIBLE_DATABASE_URL` the gateway still forwards every request and response
as usual (only `Accept-Encoding` is rewritten, as above); it logs one line at
start saying recording is off.

The gateway's delivery queue holds up to 10,000 events. If the API is down, it
retries with backoff; on overflow it drops the oldest events and sends one `gap`
event with reason `queue` and the dropped count when delivery resumes. A 400,
413 or 422 drops that batch with a status-only log line and a `hub-rejected`
gap; 401, 403, 404, 405 and 421 mean a configuration problem, so the events are
kept and retried. The sign-in token in `Authorization`
is never stored, logged or sent to the API.

## Payload store (request and response text)

The gateway stores each model call's request and response content so the
inspector can show it later. The store is designed to be safe to keep on the
hub:

- **Headers are never stored.** Only the request body and the response content.
- **Redaction before storage.** Secret-shaped strings (`sk-ant-…`, `Bearer`
  values, GitHub/AWS tokens, private-key blocks) become `[redacted:<kind>]`.
- **Pseudonyms.** Email addresses become
  `user-<10 hex>@pseudonym.invalid`; `metadata.user_id`'s `account_uuid` and
  `device_id` become `acct-<10 hex>` and `dev-<10 hex>`. The same value maps to
  the same pseudonym on this hub.
- **Deduplication.** Each system block, tool definition, message and response
  is stored once by the SHA-256 hash of its redacted bytes. A long conversation
  re-sends the same system prompt and tools every turn; they are stored once.
- **Encryption at rest.** Every block is AES-256-GCM encrypted with the payload
  key, a random nonce per block and the block hash as additional data. The key
  lives outside the database.

### Event content

The API applies the same redaction and pseudonyms to each hook event at ingest,
then stores the event's content encrypted (AES-256-GCM) with a key derived from
the same payload key file, using the event id as additional data. Rows stored
before this was added are converted in batches when the API starts; it logs how
many. Without a usable key the API logs one line at start, leaves any old
plaintext rows as they are and refuses event ingest and the live stream with
`503`.

### Generate the key

Generate the key on the hub **before** starting the stack. The key file is
created with mode 0600 and keygen refuses to overwrite an existing file:

```sh
crucible server keygen --out deploy/hub/secrets/payload.key
```

The `gw` and `api` services run as your uid:gid (`CRUCIBLE_UID` and
`CRUCIBLE_GID` in `.env`), so the 0600 key file you own is readable in the
containers. No `chown` is needed; the key is mounted read-only at
`/run/crucible/payload.key` in both, and `CRUCIBLE_PAYLOAD_KEY_FILE` points
there.

Generate the key before `docker compose up`: Compose creates a directory for a
bind-mount source that does not exist yet, and keygen would then refuse the
path.

**Back the key up.** Losing it loses every stored payload and all stored event
content; the database alone cannot decrypt anything. Copy it somewhere private (mode 0600), for example:

```sh
cp -p deploy/hub/secrets/payload.key /secure/offline-backup/payload.key
```

Never commit it, put it in a shared backup, or print it.

Start or restart the gateway and the API:

```sh
docker compose up -d gw api
```

Without `CRUCIBLE_PAYLOAD_KEY_FILE` or `CRUCIBLE_DATABASE_URL` the gateway
still forwards every request as usual and records metadata events; it logs
one line saying payload storage is off. The API is stricter: without a usable
key file it answers `503` to event ingest and the live stream (see "Event
content"). It also refuses a key file that is a
symlink, is readable or writable by group or other, or is not exactly 32 bytes.

The gateway writes payloads asynchronously through a bounded queue. If the
database is slow or stuck, forwarding and the metadata events are unaffected;
calls whose payload could not be stored are recorded with `incomplete` set.
Every incomplete call also stores an `incomplete_reason` code (`upstream_error`,
`client_abort`, `stream_truncated`, `queue_full`, `store_error`,
`non_message_reply`, `encoding_not_decoded`, `parser_panic` or
`request_incomplete`), and the gateway logs one line per incomplete call with
its request id and reason only.

### Retention

The API runs the purge once at start and every hour, removing model calls older
than 30 days and then payload blocks that no remaining call references and that
have been unused for at least an hour (the gateway stores blocks just before the
call that uses them). It also deletes events the hub received (`received_at`)
more than 30 days ago. The window is the API's `--retention` (set from the
`init server` answer). Run it by hand with a different cutoff; it covers model
calls, payload blocks and events:

```sh
docker compose exec api crucible server purge --older-than 720h
```

It prints counts only, never content.

### Inspect a call

`call show` decrypts one call and prints the redacted, pseudonymized request
(reassembled from its blocks) and response as JSON. It needs the key file and
the database URL, so it runs inside the gateway container:

```sh
docker compose exec gw crucible server call show req_01…
```

## Ports

- `api`: published as `127.0.0.1:8800` on the host only by default. Inside the
  container it binds `0.0.0.0:8800` with `--allow-non-loopback` so the published
  port can reach it.
- `gw`: published as `127.0.0.1:8801` on the host only by default. Inside the
  container it binds `0.0.0.0:8801` with `--allow-non-loopback` so the published
  port can reach it.
- **Plain HTTP:** the hub serves plain HTTP on both published ports. If
  `crucible init server` is given a non-loopback bind address, browsers would
  send the admin password, session cookie and terminal keystrokes in clear on
  the LAN. Put a TLS front end or NetBird in front before exposing a
  non-loopback address; never expose these ports directly to an untrusted
  network.
- `postgres`: no published port. Only the `api` and `gw` services use it (the
  gateway writes payloads), over the compose network.
- Host check: the API answers only requests whose `Host` is `localhost`,
  `127.0.0.1`, `[::1]`, `api` (the gateway's internal address) or a host given
  with `--allowed-host`; anything else gets 421. `init server` adds the client
  address it was given.

## Terminal relay

- `GET /v1/relay`: each paired machine's service keeps one WebSocket here
  (machine token) and serves its hosted sessions through it.
- `GET /v1/terminals` (signed in): the hosted sessions of connected machines.
- `GET /v1/terminal/<machine>/<session>` (signed in, same-origin `Origin`,
  and the machine's terminal access allowed): one browser view of a session.
- Terminal access is off for each machine until allowed:
  `crucible server machine allow-terminal <name>` / `deny-terminal <name>`, or
  `POST /v1/admin/machines/<name>/terminal` with `{"allowed": true|false}`.
  Denying or revoking closes open views.
- Limits: 8 browser views per session, 64 overall, 1 MiB of unsent output per
  view. The hub stores no terminal output and logs no terminal content.
- Open `/v1/terminal` sockets recheck the login session every 30 seconds and
  close after logout or expiry.

## Logs and lifecycle

```sh
docker compose logs -f api
docker compose logs -f gw
docker compose down          # keep the pgdata volume
docker compose down -v       # also delete the database volume
```

The database URL, including the password, is passed to the API container in its
environment and is never written to a log line. The gateway logs one line per
request with the method, path (without the query), status, duration and bytes;
it never logs headers, query strings or bodies.
