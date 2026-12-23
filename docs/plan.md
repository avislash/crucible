# Crucible: build plan

Status: last updated 2026-12-11. M0 released (`v0.0.0`); M1 and M2 committed on `dev`; M3 built and reviewed, owner's hands-on test pending (together with the M4 login API and terminal relay); the M4 web UI is built on the `ui` branch, not yet served by the hub.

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
| Payload storage | Content-addressed payload blocks in Postgres, encrypted (AES-256-GCM), key in the hub's `secrets/payload.key`; the same key file (through a derived key) also encrypts hook event content | Implements "store large blocks once" and "encryption at rest" (architecture.md 3.1, 3.3) |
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
| `internal/adapter/` | Harness adapters: `claude` today; `hermes`, `generic` later |
| `internal/event/` | The event format (architecture.md section 5) and its validation |
| `internal/server/api/` | `crucible-api`: event ingest, store, live stream, terminal relay, UI serving |
| `internal/server/gw/` | `crucible-gw`: the Anthropic pass-through |
| `internal/server/store/` | Hub store (Postgres), encrypted payload blocks and encrypted event content |
| `internal/outbox/` | Client outbox (SQLite): batching, delivery, caps |
| `internal/setup/` | `init`, `harness`, `config`, `doctor`, backup and restore |
| `deploy/hub/` | Compose file and configs for the hub stack |
| `web/` | The UI (on the `ui` branch until merged) |
| `testdata/` | Sanitized captures and fixtures. Never real tokens or personal data. |
| `docs/` | Design and plan |

## Milestones

Each milestone lists what it delivers, what it depends on, and when it's
done. Milestones 1 and 2 are useful on the laptop before any hub exists.

### M0. Repository and pipeline (done 2026-11-25, released as `v0.0.0`)

Delivers: Go module (Go 1.27.4, pinned by the `go 1.27.4` line in `go.mod`
and in CI; a separate `toolchain go1.27.4` line isn't possible, because Go
removes a toolchain line equal to the `go` line, verified 2026-11-25), folder layout, `crucible version`, CI running vet,
tests and lint, GoReleaser producing binaries for all four platforms,
`main` branch (set up by the owner; no branch protection needed, owner's decision 2026-11-25).

Done when:
- [x] A tag produces downloadable binaries for Linux x86-64/ARM64 and macOS (`v0.0.0`: 4 archives plus `checksums.txt`; Linux x86-64 binary checksum-verified and run).
- [x] The Linux ARM64 binary runs on a Spark (`crucible version`; checked by the owner).
- [x] CI fails on a failing test (accepted without a GitHub run by the owner's decision; CI's test step fails when `go test` exits non-zero, and a failing test was shown to exit 1 locally).

### M1. Hosted sessions, local only (done 2026-11-25, pending release as `v0.1.0`)

Delivers: the local service (user-level systemd unit on Linux, launchd on
macOS); `crucible run`, `crucible attach`, `crucible ls`; replay buffer;
sizing; detaching with `Ctrl+]` (moved from "Not in version 1", owner's decision 2026-11-25);
non-interactive pass-through; the alias block
(architecture.md section 2, "What hosting looks like", "Shell aliases"). (In M1 the alias block was
library code only. Since the owner decision of 2026-12-15, `init client` and `harness add claude`
offer to install it as a plain `alias claude='crucible run claude'`, with no interactive guard; it
loads exactly where the user's own aliases load.)

Depends on: M0.

Done when:
- [x] `claude` (aliased) looks and behaves the same as the real binary in
      Ghostty, GNOME Terminal and inside tmux: colors, mouse, scrollback,
      copy and paste, resizing. (Owner's manual test, 2026-11-25. Like plain
      `claude`, it draws inline: no screen clear on start or detach, by the
      owner's choice.)
- [x] Closing the window leaves Claude running; `crucible attach`
      restores the screen with recent output. (Owner's manual test; also
      `Ctrl+]` detaches without closing the window.)
- [x] Two terminals attached to one session can both type; the session
      takes the size of the last one used. (Owner's manual test, after a fix:
      terminals' automatic answers to queries no longer count as typing.)
- [x] `crucible run` with no terminal (piped, or `claude -p`) behaves
      byte-for-byte like the real binary, including the exit code. (Automated:
      the process is replaced by the harness via exec; tested with a shell
      command's stdout, stderr and exit code. Real `claude -p` not run by hand.)
- [x] Claude Code's Bash tool still sees no aliases (`alias` prints
      nothing), confirming the block doesn't leak. (The generated block,
      sourced from a temp file: no aliases non-interactively, the alias
      interactively; the Bash tool's shell has none. At the time it was not
      installed in `~/.bashrc`; the block is now plain, without the
      interactive guard, and setup offers to install it (owner decision
      2026-12-15), relying on the `~/.bashrc` guard as for the user's own
      aliases.)
- [x] `command claude` bypasses crucible. (Checked in an interactive bash
      with the alias set.)
- [x] Killing the service doesn't kill running harnesses, or, if that
      can't be guaranteed, the limitation is documented. (Automated: SIGKILL
      of the service, sessions keep running and can be attached. Under the
      systemd unit: deferred to `crucible init client`, which installs it.
      Logout without lingering ends sessions: documented.)

### M2. Hooks and local events

Delivers: `crucible hook` for Claude Code's SessionStart, SessionEnd,
UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure,
SubagentStart, SubagentStop and Stop (design: architecture.md section 2,
"How events are collected"); `crucible harness add/remove/list` for
Claude Code, hooks only (setup.md); the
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
- [x] Every tool call in a Claude Code session appears as `tool.start` and
      `tool.end` with input, output and duration.
- [x] A `claude -p` launched from a hosted session is reported as a child
      of it.
- [x] With the service stopped, the hook exits 0 within 50 ms and Claude
      Code is unaffected (fail open).
- [x] Hook overhead with the service running: under 10 ms median per
      call, measured.
- [x] Load test: 200 simulated concurrent agent loops (parallel agents and
      their subagents) at 500 events/s sustained for 10 minutes, with hook
      p99 under 25 ms (the hook's own give-up limit) and no lost events.
      Measured on the owner's laptop under normal use, as the median p99
      of 3 runs. p99 under 10 ms stays a goal, not a gate (owner's decision
      2026-11-30: the 10 ms p99 swung 9-21 ms with machine activity while
      the median stayed at 3 ms).
- [x] With the hub unreachable for an hour of that load, events are
      delivered in order once it returns; past the cap, a `gap` event is
      recorded and agents are unaffected.
- [x] `crucible harness add claude` then `remove claude` restores
      `~/.claude/settings.json` exactly (byte-compare against the backup),
      and neither touches any shell file. (Since 2026-12-15 `harness add
      claude` offers the bash alias block, which `remove claude` takes out
      again; see architecture.md section 2, "Shell aliases".)

### M3. Hub core: event API and Anthropic pass-through

Delivers: Postgres in the hub stack; `crucible server api` (ingest from clients, Postgres store,
WebSocket live stream, pairing and machine tokens) and `crucible server gw`
(Anthropic pass-through that forwards request bodies and headers unchanged
except `Accept-Encoding`, with request classification, session
linking, usage parsing, tokens/s, `tool.intent`, deduplicated encrypted
payloads, redaction); hook event content pseudonymized at ingest, encrypted
at rest with a key derived from the payload key, purged after the retention
window, with older plaintext rows converted at start; Compose file with just these two; the client forwards
events to the hub; `crucible init server` and `crucible init client`
(pairing and Claude Code only), re-runnable as setup.md describes.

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
- [ ] Re-running `crucible init client` shows each saved setting (hub,
      pairing, Claude Code, routing, alias, service) with its current value
      in a checklist where you mark which to change (none by default); only
      marked settings are asked again, starting at the current value. It changes nothing when
      nothing is changed (files byte-compared), and can add or remove a
      harness and change a setting, each after a preview (owner decision,
      2026-12-15). `harness add/remove` and
      `init client` give the same result from the same answers.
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

Also in M5 (owner-placed 2026-11-27, after the web UI exists): a terminal
emulator inside each session holder, so it keeps its own copy of the screen
and redraws it for each view at that view's size, as tmux does. This
replaces raw replay plus the redraw nudge and removes M1's known limits:
odd history after attaching at a new width, the scroll-region workaround
for taller views, and the ghost frame that can remain after resizing or
snapping windows of different sizes. It also lets views of different sizes
(desktop and browser) each see a correct screen; revisit "smallest size
wins" then.
- [ ] Attaching from a different-size terminal shows a clean screen with no
      `Ctrl+L`, and two views of different sizes (including a short split
      pane, and while resizing or snapping either window) never show ghost
      frames.

Also in M5, after the emulator (owner-requested 2026-11-29): a status row
at the bottom of every attached view saying how many views are attached
(terminals and browsers), so nobody can watch a session unnoticed. The
emulator makes this possible: the holder draws the row itself and gives
the harness one row less. Without the emulator, the row would fight the
harness's own drawing.
- [ ] Every view of a session shows the current number of attached views,
      and it updates within a second when one attaches or leaves.
- [ ] When a new view attaches, the views already attached are told so
      visibly (not only by the number changing).
- [ ] The web UI shows the same count for each session.
- [ ] The row never overlaps the harness's output, at any view size.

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
Hermes in `crucible harness add/remove/list` and `init client`; `claude-spark` authenticating to the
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
one-click resume on a new hosted session, starting a new session from the
UI, and the chat view alongside the raw terminal.

Depends on: M4 (and M7 for Hermes).

Done when:
- [ ] Past Claude Code sessions are listed per machine and resume in the
      UI and in a terminal.
- [ ] A new session can be started from the UI on a chosen machine,
      harness and folder. It runs on that machine with no window, opens in
      the browser right away, and `crucible attach` brings it into a
      terminal later. It needs a login and the machine's permission, like
      terminal access (owner decision, 2026-12-15).
- [ ] The chat view shows the conversation with collapsible tool calls,
      and its input box types into the live session.

### M10. Setup polish, doctor and Phase B

Delivers: the full `crucible doctor` (all checks per capability,
`--fix` with confirmation, exit codes); `crucible uninstall`; NetBird
binding; a configurable detach key (M1 hard-codes `Ctrl+]`; owner's request 2026-11-25); a phone layout for the UI (one panel at a time, chat view first, a key bar for the terminal; owner's decision
2026-11-25 to do it here rather than in M4); `crucible server backup` and `restore`; `crucible config set
server`; a **security review by Mythos 5.2 before the move**, covering the
gateway (it sees the sign-in token), the terminal relay (it can type into
shells), the local service and session sockets (any same-user process can use them;
architecture.md section 2), pairing and machine tokens, payload and event content encryption, redaction and pseudonyms, and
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

## Known issues backlog

Found but deferred by the owner (2026-11-29) as not blocking. To be fixed
before version 1 ships, at the latest with the M10 polish. Each fix needs
a test that fails without it.

**Terminal sizing and scroll region (M1; from Mythos review #8 of F14 and
F15):**
- [x] A taller view that resizes but stays taller loses its scroll region
      for good. Terminals drop the region on resize, and the holder
      doesn't re-send it. Probably the cause of the owner's remaining
      resize-and-snap ghost (not confirmed). Fix: re-send the region and
      the clear below on every resize of a view that is still taller.
- [x] Holder sequences can land inside one of the harness's sequences or
      characters. Example: tall view 40 rows, short view 20; output
      `ESC[38;5;`, the short view leaves, then `196mRED` prints as text.
      The same happens with a split UTF-8 character, and when a view
      becomes taller. Fix: scan every view's output all the time, and
      insert holder sequences only between the harness's sequences.
- [x] Harness sequences that drop or widen the region slip through:
      - `ESC c` (full reset) and `CSI ! p` (soft reset): re-send the region
        after them;
      - `CSI 1;24;5 r` with three parameters, and a CSI with a control
        character inside: rewrite these too;
      - `CSI 30;40 r` with 20 shared rows becomes invalid: clamp the top
        value as well.
- [x] The holder's `ESC 7`/`ESC 8` overwrite the terminal's single
      saved-cursor slot. If the harness has its own save open at that
      moment, its restore goes to the wrong place.
- [x] No full redraw when the shared size grows in height only (the
      smallest view gets taller). Nudge on any change of the shared size.
- [x] An attach can be dropped silently when the replay buffer is full and
      the view is very tall: the added scrollback newlines and rewrites
      push it over the pending limit. Cap the newlines and leave room.
- [x] macOS: the non-blocking PTY master is registered with kqueue, which
      creack/pty avoids on purpose (creack/pty#52 and #53, golang/go#22099).
      If kqueue accepts it but never fires, the session shows no output.
      Fix before macOS is used: keep the blocking master on darwin. That
      loses only the 2-second bound on exit there.
- [x] Tests:
      - ten plausible regressions pass the current tests, including a
        clear-below off by one row, the missing `ESC 8` after setting the
        region, a dropped re-apply after a nudge, and the EAGAIN retry
        removed;
      - add tests that pin literal bytes;
      - session tests fail when `TMPDIR` is a long path (as on macOS),
        because socket paths get too long; they should use a short
        runtime folder and report the host's real error.
- [ ] (owner's manual check, list in the lead's tests folder) Check once in each terminal the owner uses (Windows Terminal in
      particular) that scrollback is kept under a scroll region, and that
      the region survives the alternate screen.

**Client outbox (M2-T2; minor items left after Mythos review #14,
2026-11-29). Added by the lead; the owner can promote any of them.**

- [x] Anthropic key redaction depends on today's `<letters><2 digits>`
      type prefix (`api03`, `oat01`). A future shape (`api3`, `api100`)
      is missed when the key directly follows a letter, digit, `_` or
      `-`; at a token boundary the generic `sk-` rule still catches it.
      A path like "desk-ant-api03-notes" is partly redacted.
- [ ] (accepted as harmless, 2026-12-11) Gap counts overstate when a size trim lands during a send (accepted
      in the spec; counts never understate).
- [x] A second age gap can exist briefly after a clock anomaly (hook times
      far in the past), until the boundary passes it.
- [x] `Reject` doesn't confirm the row at that sequence is still the same
      event before replacing it; only the gap's reason label can be wrong.
- [x] No test fails if the forwarder leaves its in-flight range set after
      replacing a corrupt row (it only delays one age trim).

**Harness setup (M2-T3; minor items from Mythos review #15, 2026-11-29).
Added by the lead; the owner can promote any of them.**

- [x] Old backups in `~/.config/crucible/backups/` are never pruned. Keep
      the ones a record points at, and prune the rest after a while.
- [x] If saving `harnesses.json` fails after the settings file was
      written, the hooks are installed with no record (a second `add`
      repairs it). Say so clearly when it happens.
- [x] The preview header names a symlinked settings file, not the file it
      resolves to.
- [x] The diff preview prints file content to the terminal unsanitised
      (escape sequences in a settings value would reach the terminal).
- [x] From Mythos review #16 (2026-11-30): binaries under `/dev/shm` or
      `/run/user/<uid>` are not refused as temporary.
- [x] With `TMPDIR` set to the home folder or `/`, every binary path is
      refused as temporary.
- [x] A binary not named `crucible` (for example `crucible-linux-amd64`)
      makes every `add` report "installed" and write another backup, and
      its entries are only recognised through the state record.
- [x] A state folder the user made read-only (`chmod 500`) is silently
      set back to 0700.
- [x] From the owner's M2 test (2026-11-30): `remove` deletes a settings
      file it created but leaves the empty `.claude/` folder it also
      created. Remove the folder too when crucible made it and it is empty.

**M2 events (from the Mythos review of M2-T6..T9, 2026-12-05):**
- [x] The hook sends a late note on any dial or write error, not only at
      its deadline, so with the service down every hook dials twice.
- [x] Runtime-folder lookup, its lstat and the peer check run outside the
      hook's deadline; a stalled filesystem could exceed 25/30 ms.
- [x] Late-note tests assert wall times under `-race`; may flake on a
      busy machine.
- [x] The service reads a late note up to 16 MiB before refusing it over
      512 bytes; cap by frame type once the header is read.
- [x] A gap event that fails validation is dropped with only a log line.
- [x] Back-to-back batches over 1,000 events could still drop a healthy
      follower (suspected, not reproduced).
- [x] `events --follow` prints no "reconnected" line after a dial-error
      outage.
- [x] The text view shows gap events with no reason or count; show
      `reason ×dropped`.
- [x] Pre-existing: a failed outbox write folds a gap standing for N
      losses into a `write` gap counting 1, and loses its reason.
- [x] Pre-existing: a panic inside the queue's enqueue would deadlock
      with the recover handler (no current panic source).
- [x] Pre-existing: Ctrl+C can hang `events --follow` while stdout is
      blocked by a paused reader.
- [x] Tests: negative checks by sleeping (200 ms, 100 ms); no tests for
      backoff doubling, the dial-error message, the late-note `dial` and
      `write` stages, the late-path deadline and grace check, the final
      flush storing shutdown gaps, and the truncated conversion and
      validation reject paths.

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
- Windows support.
- An expanded topology view of the live map: every active session (not
  only three), machines as groups, the hub with its gateway, MCP servers
  and model servers, child sessions and delegation, with zoom and pan.
  Planned towards the end; the compact map is enough for the MVP/PoC
  (owner, 2026-12-15).
