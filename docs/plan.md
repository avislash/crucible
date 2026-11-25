# Crucible: build plan

Status: draft for review · last updated 2026-11-25 (M0: toolchain pinning, branch protection, `claude-spark` credential)

This is the plan for building crucible version 1. The design it implements
is in [architecture.md](architecture.md) (how it works) and
[setup.md](setup.md) (what using it looks like). Where this plan and those
documents disagree, raise it and fix one of them; don't silently pick.

## How the work is run

- **One milestone at a time.** Each milestone ends with something usable
  on its own and a "done when" checklist. The owner reviews before the
  next one starts.
- **Everything is built in Phase A first:** hub on the laptop, home
  network only, nothing exposed to the internet. Phase B (NetBird, hub on
  the VPS) is the last milestone.
- **Branches and pull requests:** each milestone is developed on a branch
  and merged into `main` through a pull request.
- **Tests come with the code.** A milestone isn't done until its checks
  are automated where possible, and the rest are written as a manual
  checklist in the pull request.

## Technical choices

Proposed; confirm during review.

| Area | Choice | Why |
|---|---|---|
| Language (CLI, local service, hub's custom parts) | Go 1.27.4 (latest), pinned in `go.mod` (`go 1.27.4`) and in CI (`GOTOOLCHAIN=local` plus a version check) | Single file per platform, good at long-running services and terminal sessions (decided) |
| CLI framework | `spf13/cobra` | Standard for multi-command Go CLIs, generates shell completion |
| Terminal sessions | `creack/pty` for PTYs, `golang.org/x/term` for raw mode and window size | The common, maintained choices in Go |
| WebSockets | `coder/websocket` | Small, context-aware, maintained |
| Hub database | PostgreSQL, one container with separate databases for crucible and LiteLLM; Go driver `jackc/pgx` | Decided 2026-11-25. Several hub processes write concurrently (API, gateway), LiteLLM likely needs Postgres for virtual keys anyway, and it leaves room for heavier queries later. Costs about 100–300 MB RAM; backups use `pg_dump`. |
| Client outbox | SQLite through `modernc.org/sqlite` (pure Go) | Embedded, no server; holds events only until the hub confirms them. Pure Go keeps cross-compiling easy. |
| Payload storage | Content-addressed files on disk, encrypted (AES-256-GCM), key in the hub's config | Implements "store large blocks once" and "encryption at rest" (architecture.md 3.1, 3.3) |
| Hub custom services | The same `crucible` binary, run as `crucible server api` and `crucible server gw` inside containers | One codebase, one release, shared event format |
| Off-the-shelf hub services | LiteLLM, Prometheus, OpenTelemetry Collector, SearXNG, MCP servers, in Docker Compose | As decided (architecture.md section 6) |
| Web UI | TypeScript, React, Vite; `xterm.js` for terminals; SVG plus CSS animation for the map (as in the mockup) | Mainstream, matches the mockup's approach |
| Serving the UI | Built UI files embedded into the Go binary and served by `crucible server api` | No separate web server to deploy |
| Releases | GoReleaser: Linux x86-64 and ARM64, macOS ARM64 and x86-64 | Single files per platform, checksums, changelog |
| CI | GitHub Actions: `go vet`, `go test`, UI build and lint, release on tags | Standard |

**Trace store:** version 1 keeps calls, payloads and events in crucible's
own Postgres database. Arize Phoenix comes after Phase B, as an extra
destination through the OpenTelemetry Collector (decided 2026-11-25;
architecture.md section 6, "Future direction: Phoenix").

## Repository layout

| Path | Contents |
|---|---|
| `cmd/crucible/` | Entry point for the single binary |
| `internal/session/` | PTY hosting, attach, replay buffer, sizing |
| `internal/service/` | The local background service (sessions, hook socket, OTLP receiver, forwarding) |
| `internal/hook/` | `crucible hook`: reads hook input, forwards, fails open |
| `internal/adapter/` | Harness adapters: `claude`, `hermes`, `generic` |
| `internal/event/` | The event format (architecture.md section 5) and its validation |
| `internal/server/api/` | `crucible-api`: event ingest, store, live stream, terminal relay, UI serving |
| `internal/server/gw/` | `crucible-gw`: the Anthropic pass-through |
| `internal/store/` | Hub store (Postgres) and encrypted payload blocks |
| `internal/outbox/` | Client outbox (SQLite): batching, delivery, caps |
| `internal/setup/` | `init`, `harness`, `config`, `doctor`, backup and restore |
| `deploy/hub/` | Compose file and configs for the hub stack |
| `web/` | The UI |
| `testdata/` | Sanitized captures and fixtures. Never real tokens or personal data. |
| `docs/` | Design and plan |

## Milestones

Each milestone lists what it delivers, what it depends on, and when it's
done. Milestones 1 and 2 are useful on the laptop before any hub exists.

### M0. Repository and pipeline

Delivers: Go module (Go 1.27.4, pinned by the `go 1.27.4` line in `go.mod`
and in CI; a separate `toolchain go1.27.4` line isn't possible, because Go
removes a toolchain line equal to the `go` line, verified 2026-11-25), folder layout, `crucible version`, CI running vet,
tests and lint, GoReleaser producing binaries for all four platforms,
`main` branch (set up by the owner; no branch protection needed, owner's decision 2026-11-25).

Done when:
- [ ] A tag produces downloadable binaries for Linux x86-64/ARM64 and macOS.
- [ ] The Linux ARM64 binary runs on a Spark (`crucible version`).
- [ ] CI fails on a failing test.

### M1. Hosted sessions, local only

Delivers: the local service (user-level systemd unit on Linux, launchd on
macOS); `crucible run`, `crucible attach`, `crucible ls`; replay buffer;
sizing; non-interactive pass-through; the interactive-only alias block
(architecture.md section 2, "What hosting looks like", "Shell aliases").

Depends on: M0.

Done when:
- [ ] `claude` (aliased) looks and behaves the same as the real binary in
      Ghostty, GNOME Terminal and inside tmux: colors, mouse, scrollback,
      copy and paste, resizing.
- [ ] Closing the window leaves Claude running; `crucible attach`
      restores the screen with recent output.
- [ ] Two terminals attached to one session can both type; the session
      takes the size of the last one used.
- [ ] `crucible run` with no terminal (piped, or `claude -p`) behaves
      byte-for-byte like the real binary, including the exit code.
- [ ] Claude Code's Bash tool still sees no aliases (`alias` prints
      nothing), confirming the block doesn't leak.
- [ ] `command claude` bypasses crucible.
- [ ] Killing the service doesn't kill running harnesses, or, if that
      can't be guaranteed, the limitation is documented.

### M2. Hooks and local events

Delivers: `crucible hook` for Claude Code's SessionStart,
UserPromptSubmit, PreToolUse, PostToolUse, SubagentStop and Stop; the
event format with schema validation; `CRUCIBLE_SESSION_ID` set on hosted
sessions; child-session detection; the client outbox; and
`crucible events --follow` for watching events in a terminal.

Client outbox design:

- Hooks never write to the database. `crucible hook` sends its event to
  the service over a local socket and exits; the service is the only
  writer.
- The service batches events (about every 50 ms) into one SQLite
  transaction, in write-ahead-log mode.
- Events are deleted once the hub confirms them; normally the outbox is
  nearly empty.
- Large payloads (big file reads, long logs) are compressed, stored
  separately and capped (for example 5 MB per payload, the rest truncated
  and marked).
- The outbox is capped (for example 1 GB or 7 days). Past the cap the
  oldest events are dropped and a `gap` event is recorded. An agent is
  never slowed or blocked by a full outbox.
- Terminal output is not stored here: it streams to the hub, and each
  session's replay buffer is a fixed-size ring.

Depends on: M1.

Done when:
- [ ] Every tool call in a Claude Code session appears as `tool.start` and
      `tool.end` with input, output and duration.
- [ ] A `claude -p` launched from a hosted session is reported as a child
      of it.
- [ ] With the service stopped, the hook exits 0 within 50 ms and Claude
      Code is unaffected (fail open).
- [ ] Hook overhead with the service running: under 10 ms median per
      call, measured.
- [ ] Load test: 200 simulated concurrent agent loops (parallel agents and
      their subagents) at 500 events/s sustained for 10 minutes, with hook
      p99 under 10 ms and no lost events.
- [ ] With the hub unreachable for an hour of that load, events are
      delivered in order once it returns; past the cap, a `gap` event is
      recorded and agents are unaffected.
- [ ] Installing and removing the hooks restores `~/.claude/settings.json`
      exactly (byte-compare against the backup).

### M3. Hub core: event API and Anthropic pass-through

Delivers: Postgres in the hub stack; `crucible server api` (ingest from clients, Postgres store,
WebSocket live stream, pairing and machine tokens) and `crucible server gw`
(byte-for-byte Anthropic pass-through with request classification, session
linking, usage parsing, tokens/s, `tool.intent`, deduplicated encrypted
payloads, redaction); Compose file with just these two; the client forwards
events to the hub; `crucible init server` and `crucible init client`
(pairing and Claude Code only).

Depends on: M2. Blocked by nothing: the pass-through was verified
(architecture.md 3.1).

Done when:
- [ ] Claude Code through the gateway works exactly as direct, interactive
      and `-p`, including streaming.
- [ ] Each request is stored with its class (`turn`, `title`, `quota`,
      `other`), session ID, token breakdown, context size, time to first
      token and tokens/s.
- [ ] Replay tests: sanitized SSE fixtures from the mitmproxy capture
      produce the expected usage and `tool.intent` events.
- [ ] A test asserts that no stored file, log line or error message
      contains an `Authorization` header value or an `sk-ant-` token.
- [ ] The system prompt and tool list are stored once across many turns
      (storage grows by the conversation, not by the whole request).
- [ ] If the hub is down, the client buffers events and Claude Code falls
      back to calling Anthropic directly.

### M4. UI, first version: feed, inspector and terminals

Delivers: the web UI served by the hub: login, command feed, inspector
with inputs and outputs, terminal tabs attached to live sessions
(`xterm.js`, typing from the browser), relay through the hub.

Depends on: M3.

Done when:
- [ ] Starting `claude` in a terminal makes it appear as a tab within a
      second; typing in either place works.
- [ ] The feed shows every tool call live; clicking one shows its input
      and output.
- [ ] Clicking a model call shows the request and response, with secrets
      masked and the email address pseudonymized.
- [ ] The UI is reachable from another device on the home network only
      after login.

### M5. Live map

Delivers: the orbital map from the mockup driven by live events: agent
cores with context rings, stations, pulses, spoke wear, `tool.intent`
pulses, child cores, click-to-focus filtering of the feed, inspector and
hardware panel.

Depends on: M4.

Done when:
- [ ] A real Claude Code session animates the map as in the mockup.
- [ ] Context ring values match `input + cache write + cache read` from
      the gateway.
- [ ] Title and quota requests don't animate the agent's main spoke.
- [ ] A delegated `claude -p` appears as a tethered child and fades when
      it exits.
- [ ] Smooth with 3 agents and 20 events per second on the laptop.

### M6. Hardware and Sparks

Delivers: Prometheus and the exporters in the hub stack; the light
`nvidia-smi` GPU exporter; `crucible node add` and `crucible init node`
with the model-server, NCCL/RDMA and memory checks; the TensorFold
model-server adapter (architecture.md 3.2, with load/unload/status in the
interface but unused); the hardware panel;
the machine registry with capabilities (architecture.md section 6,
"Future direction").

Depends on: M3 (can run in parallel with M4 and M5).

Done when:
- [ ] Both Sparks and the laptop show CPU, memory, GPU, power and
      temperature, updated every few seconds.
- [ ] `init node` reports its real memory use on a Spark (target: under
      100 MB) and leaves nothing of crucible running.
- [ ] `init node` detects the TensorFold recipe and reports, without
      changing anything, its port, model, key status, context setting and
      which interface NCCL and RDMA use.
- [ ] The DeepSeek model is registered with its state and memory needs,
      and added to LiteLLM automatically.
- [ ] Machines register as one identity with a set of capabilities, not
      as role-specific installs.

### M7. DeepSeek route, Hermes and `claude-spark`

Delivers: LiteLLM in the stack with the DeepSeek route (OpenAI format and
Anthropic format) and per-agent virtual keys; crucible-managed model-server
keys (generated, given to LiteLLM, rotated); the Hermes adapter;
`crucible harness add/remove/list`; `claude-spark` authenticating to the
DeepSeek route with a LiteLLM virtual key (never the Claude sign-in token;
architecture.md 3.1).

Depends on: M3. Blocked by: what Hermes exposes for tool events and
session IDs (architecture.md section 7).

Done when:
- [ ] Hermes runs hosted, its model calls go through LiteLLM to the
      Sparks, and they show on the map with tokens/s.
- [ ] Asking Claude Code to delegate runs `claude-spark`; the child's calls
      reach DeepSeek through the hub and show as a tethered child.
- [ ] Adding or removing Hermes doesn't change any Claude Code
      configuration (byte-compare).
- [ ] The model server only accepts requests with the crucible-managed
      key; LiteLLM holds it, agents never see it.
- [ ] Clients can't reach the Sparks' model-server port directly once the
      access rules apply (checked again in M10).

### M8. MCP servers and approvals

Delivers: GitHub, SearXNG search and fetch MCP servers behind an MCP
gateway on the hub; approval rules for write actions through Claude Code's
PreToolUse hook and the MCP gateway; Approve and Deny in the UI and the
local terminal.

Depends on: M4, M7. Blocked by: which MCP gateway (architecture.md
section 7).

Done when:
- [ ] Hermes can search the web, fetch pages and read GitHub through the
      hub, and each call appears on the map.
- [ ] A `git push` or GitHub write by either agent is held until approved,
      and a deny reaches the agent as a refusal.
- [ ] With crucible down, approval rules marked fail-closed deny, and all
      other hooks fail open.

### M9. Resume and chat view

Delivers: the past-sessions list from each harness's saved sessions,
one-click resume on a new hosted session, and the chat view alongside the
raw terminal.

Depends on: M4 (and M7 for Hermes).

Done when:
- [ ] Past Claude Code sessions are listed per machine and resume in the
      UI and in a terminal.
- [ ] The chat view shows the conversation with collapsible tool calls,
      and its input box types into the live session.

### M10. Setup polish, doctor and Phase B

Delivers: the full `crucible doctor` (all checks per capability,
`--fix` with confirmation, exit codes); `crucible uninstall`; NetBird
binding; `crucible server backup` and `restore`; `crucible config set
server`; a **security review by Mythos 5.2 before the move**, covering the
gateway (it sees the sign-in token), the terminal relay (it can type into
shells), pairing and machine tokens, payload encryption and redaction, and
the NetBird access rules; then the move to the VPS.

Depends on: everything above.

Done when:
- [ ] Following setup.md from scratch on a clean laptop and both Sparks
      works without improvising.
- [ ] `crucible uninstall` restores every changed file byte-for-byte.
- [ ] After the move, every service is bound to NetBird only, clients
      can't reach the Sparks directly, and the UI works from a phone.
- [ ] `crucible doctor` passes on every machine.
- [ ] The Mythos 5.2 security review is done before the hub leaves the
      home network, and every finding is fixed or explicitly accepted.

A final Mythos 5.2 security review of the whole codebase follows once
version 1 is complete.

## Cross-cutting requirements

These apply to every milestone; each pull request is checked against them.

- **Never break the harness.** Hooks fail open, the gateway forwards
  untouched, `crucible run` passes through when non-interactive.
- **Never store secrets.** Auth headers dropped, secret patterns masked,
  personal identifiers pseudonymized, fixtures sanitized.
- **Show before changing.** Every edit to a user file is previewed,
  backed up and reversible.
- **Bind narrowly.** Localhost or the configured interface, never all
  interfaces.
- **Measure, don't assume.** Memory, latency and throughput claims in the
  docs are replaced by measurements as milestones land.
- **Review dependencies periodically** (about monthly): pinned versions of
  LiteLLM, the model-server recipe, MCP servers, Postgres, exporters and
  Go modules, plus any change in Claude Code's traffic. Upgrade
  deliberately, one at a time, with the relevant checks rerun.

## Open questions that block milestones

| Question | Blocks |
|---|---|
| Which MCP gateway | M8 |
| What Hermes exposes (tool events, session IDs) | M7 |
| `claude-spark`: relation to the owner's existing sandboxed script, child linking inside its container (architecture.md section 7) | M7 |
| Playwright in version 1 | M8 scope |
| Request classification beyond `turn`, `title`, `quota`; other Claude Code paths | Refined during M3 |

## Not in version 1

- A local model route that skips the hub (architecture.md section 1).
- Automatic capability detection and a single `crucible init`.
- Phoenix (planned after Phase B: evaluations, datasets, experiments,
  model comparison). Langfuse is not planned.
- DCGM and Playwright unless chosen above.
- Dynamic model loading and unloading (architecture.md section 6); the
  adapter interface and model registry are ready for it.
- Model-server adapters other than TensorFold.
- Detaching without closing the window.
- Windows support.
