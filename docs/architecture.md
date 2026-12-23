# Crucible: architecture

Status: draft · last updated 2026-12-20

> **What exists today (2026-12-20).** Built and tested: hosted sessions (M1); hooks, the local event service
> and outbox (M2); the hub core (M3: event store with encrypted event content, pairing and machine tokens, live
> stream, the Anthropic pass-through with model-call recording, the encrypted payload store, `init server`, `init client` with the
> local HTTPS-proxy relay and its constrained CA); client status reporting; and from M4 the login API and
> the terminal relay. The web UI is built on the `ui` branch
> (separate worktree) and is not yet served by the hub. Everything else in this document (Sparks and model
> servers, LiteLLM, MCP, approvals, OTLP telemetry, Hermes, Phase B networking, resume) is the target design
> for later milestones (plan.md).

This document records the design for a personal AI control center. It
covers what each piece does, where it runs, how data moves between them,
and the decisions and open questions so far.

Everything lives in this repository, `crucible`:

- **crucible** is the control center itself: the `crucible`
  command-line tool, a small service on every machine you work from, the
  adapters that connect each agent harness, and the web UI (live map,
  inspector, command feed, hardware, terminals).
- **The crucible hub** is the server side: the machine running
  `crucible init server`. It hosts the model gateway, the MCP servers, the
  telemetry collector and storage, the terminal relay, and it serves the
  crucible web UI. Its two custom processes are `crucible-gw` and
  `crucible-api`, both the `crucible` binary. Its deployment files
  (Compose file, configs) live in this repository too.

Everything is named crucible. Which machine is the hub is a setting: the
laptop in Phase A, a VPS in Phase B.

Proposed layout (to be confirmed when coding starts):

| Path | Contents |
|---|---|
| `cmd/crucible/` | The CLI and local service (Go) |
| `internal/` | Shared Go packages, including the event format |
| `deploy/hub/` | The hub stack: Compose file and configs |
| `web/` | The crucible web UI |
| `docs/` | These documents |

One CLI with a role per machine: `crucible init server` installs and
configures the hub stack from the same release on the hub machine,
`crucible init node` sets up a Spark, and `crucible init client` sets up a
work machine. See [setup.md](setup.md).

Crucible is a **workbench, not a harness**. Harnesses (Claude Code,
Hermes, …) run the agent loop: they call models, choose tools, manage
context and run tools. Crucible starts and hosts harness processes, relays
their terminals, observes them, and offers controls *around* the loop
(resume, approve, delegate). It never calls models or runs tools itself,
and it never reads or rewrites a harness's prompts. This keeps it
harness-agnostic: a new harness plugs in through an adapter.

UI mockup: the "Crucible" design artifact (private to the owner).

## 1. Machines and what runs where

```
 laptop / any work machine              crucible hub                      DGX Spark ×2
 ┌──────────────────────────────┐      ┌───────────────────────────┐    ┌──────────────────────┐
 │ crucible service             │      │ gateway                   │    │ TensorFold · DeepSeek│
 │  ├─ claude   (PTY session)   │─────►│  ├─ /anthropic pass-thru  │───►│  TP=2 over ConnectX  │
 │  ├─ hermes   (PTY session)   │ net- │  └─ LiteLLM (OpenAI fmt)  │    │ node_exporter        │
 │  └─ claude-spark jobs        │ bird │ MCP gateway + servers     │◄───│ GPU exporter         │
 │ hooks · OTLP · exporters     │      │ OTel Collector            │    └──────────────────────┘
 │ your terminal attaches here  │      │ Prometheus · Postgres     │
 └──────────────────────────────┘      │ event API + terminal relay│──► api.anthropic.com
                                       │ crucible web UI           │
                 any browser ◄────────►└───────────────────────────┘
```

| Machine | Runs | Notes |
|---|---|---|
| Work machines (laptop, …) | crucible service, harnesses, `node_exporter` | Agents run where the code, files, git credentials and tools are. Output stays local. |
| Hub | Everything in section 3 | Phase A: runs on the laptop, home network only. Phase B: the Contabo VPS (Ohio) over NetBird. Possibly a home mini PC later. |
| spark-01, spark-02 (names are settings) | DeepSeek via the TensorFold recipe (section 3.2), `node_exporter`, a light `nvidia-smi`-based GPU exporter | **Reserved for inference** (node role only; owner's decision): about 40–70 MB for crucible's parts, nothing of crucible left running. No agents run here. |

Roles are `server` (hosts the hub), `node` (serves models) and `client`
(runs agents). They describe function, not hardware, and one machine can
have several. Version 1 routes all model traffic through the hub, even
from an agent on the same machine as the model. A local route that skips
the hub while still reporting events is a possible later addition.

### Networking

This is the Phase B target. In Phase A everything runs on the home LAN,
with services bound to localhost or the LAN interface (see
[setup.md](setup.md)).

- All machines join a **NetBird** network. Configs use NetBird DNS names,
  never raw IPs.
- Services bind to the NetBird interface or localhost, never `0.0.0.0`.
- NetBird access policies, by group:

  | From → To | Ports | Purpose |
  |---|---|---|
  | clients → hub | gateway, OTLP 4317/4318, event API, UI | Model calls, telemetry, terminal relay, UI |
  | hub → sparks | 8888 (model server), 9100 (node), GPU exporter | Proxy model calls, scrape metrics |
  | clients → sparks | none | All model traffic goes through the gateway, so nothing bypasses the map |

- **Spark-to-Spark traffic stays off NetBird.** The model's
  tensor-parallel traffic must use the direct ConnectX link (RDMA over
  RoCE). The recipe detects the link and sets `NCCL_SOCKET_IFNAME` and the
  RDMA devices itself; `crucible doctor` checks it never picks the NetBird
  interface.
- Connections go **outbound from clients to the hub**. The hub never dials
  into a laptop, so laptops can move between networks.

## 2. Crucible service (on each work machine)

Responsibilities:

1. **Host harness sessions.** Start each harness on a pseudo-terminal
   (PTY) and keep it alive after terminal windows close. A session is
   hosted only when the user runs it through `crucible run`: directly, or
   through the `claude` alias that `init client` and `harness add` offer to
   install and install only after the user says yes (see "Shell aliases").
   The local
   terminal and the web UI can attach to the same session and both can
   type. With several views attached, the session takes the smallest of
   their sizes.
2. **Relay terminals to the hub** so the UI can show and drive them from
   any device.
3. **Collect events**: receive hook events on a local socket and OTLP
   telemetry, then buffer and forward them to the hub.
4. **List and resume past sessions** by reading each harness's saved
   sessions on disk, then resuming with the harness's own command (for
   example `claude --resume <id>`) on a new PTY.
5. **Report local hardware** (or leave that to `node_exporter`).
6. **Report client status** to the hub every 30 s and when its settings, CA
   or token state changes: route mode, relay self-check, hub reachable,
   recording flags, CA expiry and hosts, whether Remote Control is possible,
   version and uptime. It sends no paths and no other hostnames.

If the hub is unreachable, sessions keep running and local attach still
works. Events wait in a local SQLite outbox until the hub confirms them;
past a size or age cap the oldest are dropped and a gap is recorded
(plan.md, M2).

### What hosting looks like

You keep launching harnesses in any terminal (Ghostty, Kitty, Alacritty,
GNOME Terminal, a tmux pane, …):

```console
~/code/project $ claude
```

With crucible's alias installed, this runs `crucible run claude`, which:

1. asks the local service to start `claude` on a new PTY it owns, in the
   current directory and with the current environment;
2. attaches the terminal window to that session as a direct pass-through:
   output goes straight to the terminal, keystrokes straight to the
   harness;
3. registers the session with the hub, so it appears on the map and as a
   tab in the UI.

What you see is identical to running `claude` directly: no status bar, no
prefix keys, no crucible chrome. The terminal's own fonts, colors,
scrollback, copy and paste, links and mouse support keep working. The only
optional change is the window title (for example `claude · project`).

| You do | What happens |
|---|---|
| Quit the harness (`/exit`, Ctrl+D) | The session ends, as today |
| Close the terminal window | Only the view detaches; the harness keeps running |
| `crucible ls` | Lists running sessions, e.g. `claude · project · 2h` |
| `crucible attach [name]` | Reattaches in any terminal, redrawing recent output. With one session, the name is optional. |
| Open the session in the UI | The same live session in the browser; type in either place |
| Start a session from the UI | It runs on that machine with no window; `crucible attach` brings it into a terminal later |

Details:

- **Names** are the harness plus the folder, numbered if needed
  (`claude`, `claude-2`).
- **Sizing:** a program draws for one size at a time, and without a
  terminal emulator in the holder every view gets the same bytes. So with
  several views attached, the session takes the smallest width and the
  smallest height among them (tmux's classic behaviour): output drawn for
  the smaller view also displays correctly in a larger one, with empty
  space around it. When the small view leaves, the session grows back.
  Owner-chosen 2026-11-26 after "whichever view last typed" garbled the
  other, differently sized terminal. Worth revisiting once there is an
  emulator, and before a phone view can shrink a desktop session.
  A view taller than the shared height gets a scroll region limited to
  the shared rows, and the rows below it are cleared. Claude Code's full
  redraw only erases the rows it draws for, so without this, old frames
  stayed visible below them. When a taller view attaches, its screen is
  first pushed into its own scrollback. If the harness resets the scroll
  region, the holder rewrites that reset for taller views. Detach, a lost
  connection and normal exit all reset the region. If the attach client is
  killed outright (SIGKILL, a crash), it can't send that reset, and the
  shell keeps the shortened scroll region until the terminal is reset
  (`reset`). Normal exit sends the full terminal reset, as detach does, so
  anything typed while the harness is exiting is discarded.
  Known limit (owner-tested 2026-11-29): resizing or snapping windows of
  different sizes next to each other can still leave a ghost frame.
  `Ctrl+L` doesn't clear it, but resizing again does. The cause isn't
  confirmed. A review later found that a taller view loses its scroll
  region when it is resized, which is the likely cause. That fix and
  related ones are in plan.md, "Known issues backlog"; the M5 emulator
  removes the whole class.
- **Terminal capabilities:** the attached terminal's type is passed
  through, so features like Kitty graphics work. While a less capable view
  (the browser) is driving, the harness gets the lesser capability set.
- **Scrollback:** while attached, the terminal's own scrollback works.
  On reattach it holds only the replayed recent output (configurable, for
  example 10,000 lines).
- **Inside tmux or zellij:** works; crucible adds no keybindings, so it
  never conflicts with a multiplexer's prefix key.
- **Escape hatch:** `command claude` (or `\claude`) runs the real binary
  without crucible.
- **Detach without closing the window:** press `Ctrl+]` (as in telnet).
  The terminal is reset, crucible prints how to reattach, and the harness
  keeps running. The harness never receives `Ctrl+]` while attached (shells
  don't use it; Claude Code isn't known to, not yet verified). Inside a bracketed paste it isn't
  interpreted. (Moved into M1 at the owner's request, 2026-11-25, to make
  testing practical. `Ctrl+.` isn't possible: most terminals can't send it.)

### How sessions are held (M1 design, decided 2026-11-25)

Each hosted session has its own small **holder** process (`crucible
session-host`, hidden from help), like `dtach` or `abduco`, rather than one
server process holding every PTY like tmux. The holder owns the PTY, the
harness, the replay buffer and one Unix socket. The service only starts
holders and names sessions. So:

- **Killing or restarting the service never kills a harness**, and a holder
  crash affects only its own session. The service starts holders in their
  own session (`setsid`); the systemd user unit uses `KillMode=process` and
  the launchd job `AbandonProcessGroup`, so stopping the service leaves
  holders running. On Linux with a reachable systemd user manager, each
  holder also runs in its own transient scope,
  `crucible-session-<id>.scope` (`systemd-run --user --scope`), so
  `systemctl --user kill crucible.service` or an OOM kill of the service
  can't reach hosted sessions. Without a user manager (or `systemd-run`),
  holders fall back to the service's cgroup and the service logs one line
  saying so.
- **`crucible ls` and `crucible attach` work without the service**: they
  read the runtime folder directly.
- **Runtime folder:** `$XDG_RUNTIME_DIR/crucible/` on Linux (or
  `/tmp/crucible-<uid>/` if `XDG_RUNTIME_DIR` is unset),
  `$TMPDIR/crucible-<uid>/` on macOS, mode `0700` and checked to be owned by
  the user before use. If the folder is unusable (for example another user
  created `/tmp/crucible-<uid>` first), `crucible run` runs the harness
  directly, unhosted, as when the service is down. It holds `service.sock`, and per session
  `sessions/<id>.sock` (mode `0600`) plus `sessions/<id>.json` (name,
  command, folder, start time, holder PID). Both sockets also check the
  connecting process's user ID and refuse any other user.
- **`crucible run <harness> [args]`**, when interactive, sends the command,
  folder, environment and terminal size to the service, which starts a
  holder; then it attaches. If the service isn't running, it prints one
  line to stderr and runs the harness directly, unhosted, rather than
  failing.
- **Attaching** switches the terminal to raw mode and passes bytes both
  ways in small framed messages (output, input, resize, exit). The holder
  remembers each view's size and sets the PTY to the smallest width and
  height among the attached views. Which view typed last only decides
  whose terminal reports reach the harness and which view applies
  back-pressure.
- **Start:** for `crucible run`, the holder starts the harness only when
  the terminal has attached, at that terminal's size, so even a harness that
  exits at once (a bad flag, `--version`) delivers its output and exit code.
- **Replay:** the holder keeps the most recent output (default 4 MiB,
  trimmed to a line start). On attach it first re-applies the terminal modes
  the harness last set (mouse, focus, bracketed paste, cursor, alternate
  screen), then sends the recent output with terminal queries removed (so
  the new terminal doesn't answer stale questions into the harness's input)
  and with side effects removed (clipboard writes, notifications, bells).
  Then it nudges the harness to redraw by briefly narrowing the PTY by one
  column, because Node-based harnesses only redraw when the size actually
  changes, and Claude Code only redraws cleanly from scratch when the width
  changes (a height-only nudge left a ghost prompt box in a larger second
  terminal; owner-confirmed 2026-11-26).
  Raw replay can still leave a half-drawn screen until that redraw; a
  terminal emulator inside the holder (as tmux has) is planned for M5,
  after the web UI (owner decision 2026-11-27).
- **Slow views:** like a real terminal, the view that last typed slows the
  harness down instead of losing output: when it is more than 1 MiB behind,
  the holder stops reading the PTY (so the harness waits on its writes)
  until the view catches up. A view that makes no progress for 10 s is
  disconnected and the harness carries on. Other views never slow the
  harness; one that falls more than 8 MiB behind (or the replay size, if
  larger) is disconnected. A disconnected terminal is reset and told whether
  the session is still running and how to reattach.
- **Start failures:** if the harness can't be started (not found, not
  executable, bad interpreter), the terminal gets the reason and the usual
  shell exit code (127 or 126). Any failure before the harness starts
  (service, runtime folder, socket path, arguments or environment that
  aren't valid UTF-8) makes `crucible run` print one line and run the
  harness directly.
- **Exit:** when the harness exits, the holder collects leftover output for
  at most about 2 seconds (a background process that keeps writing to the
  terminal can't hold the session open), removes the session's metadata so
  `ls` stops listing it and its name is free again, flushes what each view
  still has queued (for as long as that view keeps reading), sends the exit
  code (each view exits with it, so `crucible run` returns the harness's
  code), and finally removes its socket.
- **Terminal modes after a reattach:** the holder re-applies the kitty
  keyboard flags with a single push. If a harness pushed several levels
  before the reattach, its later pops can go below what the terminal had
  before the session; Claude Code's use of these flags is not yet checked.
- Every hosted harness gets `CRUCIBLE_SESSION_ID` in its environment
  ("Child sessions" below).
- **What the harness inherits:** the environment, folder and umask come
  from the terminal that ran `crucible run`. Resource limits and the
  systemd or launchd context come from the service, so they can differ
  from a harness started directly. On Linux the holder's cgroup is its own
  `crucible-session-<id>.scope` under the user manager (or the service's
  cgroup in the fallback above).
- **Logout (Linux):** holders live in the user's systemd manager. Unless
  lingering is enabled (`loginctl enable-linger`), logging out of the last
  session stops that manager and ends every hosted session.
  `crucible init client` should offer to enable it.
- **Who can reach the sockets:** the `0700` folder, `0600` sockets and the
  peer user-ID check keep other users out. Any process running as the same
  user can still start a command through `service.sock` or type into a
  session through its socket. That includes a sandboxed tool process if
  its sandbox allows Unix sockets. This is the same trust level as the
  user's own shell. It is on the list for the security review (plan.md,
  M10).
- M1 ships the systemd and launchd unit files as library code with tests;
  `crucible init client` installs them in its milestone. M1 also has
  library code for an alias block; `init client` and `harness add claude`
  now use it to offer the `claude` alias (owner decision, 2026-12-15; see
  "Shell aliases").

### Child sessions (`claude -p` launched by a harness)

When a hosted harness runs another harness non-interactively, for example
Claude Code's Bash tool running `claude -p`, the child is **not** a hosted
session and doesn't need an alias:

- crucible's alias loads only where the user's own aliases load (see
  "Shell aliases" below). Where a harness's tool shell doesn't load the
  user's aliases, as with Claude Code under the standard Ubuntu
  `~/.bashrc` guard, the alias never reaches it.
- A non-interactive child's output is read by the parent as text. Putting
  it on a PTY could change its formatting and what the parent receives.

The child is captured through inheritance instead:

1. crucible starts every hosted session with `CRUCIBLE_SESSION_ID` set.
   Every process the harness launches inherits it, including `claude -p`.
2. The child loads the same Claude Code settings, so its hooks fire. Its
   first hook sees its own Claude session ID plus the inherited
   `CRUCIBLE_SESSION_ID`, and reports itself as a child of that session.
3. The child's model calls carry its own `X-Claude-Code-Session-Id`, so the
   gateway attaches them to the child.

On the map, a child core appears tethered to its parent, with its own tool
calls and model traffic, and fades when the child exits. The parent's Bash
tool call is shown as the command that spawned it. This works with plain
`claude -p` and with crucible's `claude-spark` (section 4.2). It does **not**
yet work with the owner's current sandboxed `claude-spark` (checked
2026-11-25 by reading the script): its container receives only `ANTHROPIC_*`
and `CLAUDE_CODE_*` variables, so `CRUCIBLE_SESSION_ID` is dropped, and it has
no `~/.claude` hooks, no `crucible` binary and no service socket (section 7).
Clicking a child shows its conversation from events,
read-only: prompt, tool calls, final answer. An interactive delegated job
is just a normal hosted session.

**`crucible run` is safe in non-interactive contexts.** If it is invoked
without a terminal on input or output, or with `-p` for Claude (for
example from a script), it skips hosting and runs the program directly,
passing input, output and the exit code through unchanged. One known
difference: signals the caller had set to "ignore" (for example `nohup`'s
SIGHUP) may reach the harness reset to their defaults, because the Go
runtime installs its own handlers before handing over.

### Shell aliases

**`init client` and `harness add claude` offer a plain `claude` alias**
(owner decision, 2026-12-15; this replaces the 2026-11-29 "never installs
aliases" note, which was a misunderstanding). They ask first and show a
preview; nothing is written without a yes. The block is:

   ```bash
   # >>> crucible >>>
   alias claude='crucible run claude'
   # <<< crucible <<<
   ```

It has no interactive guard. It goes to `~/.bash_aliases` when
`~/.bashrc` sources that file, otherwise it is appended to `~/.bashrc`.
Only the marked block is ever changed; every other line stays the user's.
Removing it (answering no to "Keep Claude Code set up?" on an
`init client` rerun, or `harness remove claude`) restores the file byte
for byte when it hasn't changed since the install, removes only the marked block when it has, and deletes the file
if crucible created it. Only bash is set up for now; for other shells
setup says so and skips the alias. Without the alias, run
`crucible run <harness>` directly.

**Requirement (owner principle):** crucible never changes how a harness's
tool shells load aliases. The alias loads exactly where the user's own
aliases load and nowhere else. If Claude Code's Bash tool picks up the
user's aliases today, it picks up this one too; if it doesn't, crucible
doesn't make it start.

**What Claude Code does today (documented):** the Bash tool starts a
non-interactive shell, sources `~/.bashrc` (or `~/.zshrc`), and applies
the aliases, functions and shell options it captures to each command.
Exported variables don't persist between commands.
(code.claude.com/docs/en/tools-reference.md, "Bash tool behavior")

**Verified on the owner's laptop (2026-11-25, Pop!_OS 24.04, bash):**
Claude Code's Bash tool picks up **no** user aliases. It runs bash
non-interactively (flags `hmBc`, no `i`), and the standard Ubuntu guard at
the top of `~/.bashrc` (`case $- in *i*) ;; *) return;; esac`) returns
before any alias lines or the `~/.bash_aliases` include. Alias expansion
itself is on, and programs on `PATH` still resolve. On another machine,
check by asking Claude Code to run `alias` with its Bash tool.

So on a machine like this the alias never reaches Claude Code's Bash
tool, and `claude -p` inside Claude Code keeps running the real binary
exactly as before. Where a tool shell does load the user's aliases, it
also gets crucible's, and the non-interactive pass-through in
`crucible run` (above) runs the program directly.

### How a harness connects (the six channels)

| # | Channel | Mechanism | Gives crucible |
|---|---|---|---|
| 1 | Terminal | The harness runs on a PTY owned by the service | Live screen and input. Works for any harness. |
| 2 | Environment at launch | `CRUCIBLE_SESSION_ID` today; OTLP endpoint later. Model routing is set in Claude Code's settings by `init client` (the local relay's `HTTPS_PROXY`, `NO_PROXY` and `NODE_EXTRA_CA_CERTS`), not in the launch environment | Attribution with no harness changes. Child processes inherit the session ID. |
| 3 | Hooks | Claude Code settings call `crucible hook` on session, prompt, tool, subagent and stop events (section "How events are collected") | Every command and tool call with its inputs and outputs |
| 4 | Telemetry | Claude Code's OpenTelemetry export → local OTLP receiver | Tokens, cost estimates, context size, session metrics |
| 5 | Model calls | Harness → local relay (HTTPS proxy) → hub gateway, tagged with the session header | Request and response bodies, tokens/s, attribution |
| 6 | Session files | Read the harness's saved sessions | Resume list, backfill for the chat view |

Integration rules:

- **Fail open.** If the service is down, `crucible hook` exits 0
  immediately and the harness carries on. Approval rules may opt into
  failing closed (deny).
- **Stay fast.** Hooks send the event and return within a few
  milliseconds. Only approval hooks wait.

### How events are collected (M2 design, decided 2026-11-29)

Claude Code's hook contract (from the hooks reference,
code.claude.com/docs/en/hooks, read 2026-11-29; exact field names are to
be confirmed against a real capture during M2):

- Every event delivers JSON on stdin with `session_id`, `transcript_path`,
  `cwd` and `hook_event_name`, plus event-specific fields.
- `PostToolUse` fires only when a tool succeeds and includes
  `duration_ms`. A failed or interrupted tool fires `PostToolUseFailure`
  instead, with `error` and `is_interrupt`.
- Plain stdout from `SessionStart` and `UserPromptSubmit` hooks is added to
  Claude's context, and exit code 2 blocks an action. A hook process
  inherits Claude Code's environment, minus `OTEL_*`. Hooks also fire in
  `claude -p`. The default timeout is 600 s.

So:

- **Events hooked:** SessionStart, SessionEnd, UserPromptSubmit,
  PreToolUse, PostToolUse, PostToolUseFailure, SubagentStart,
  SubagentStop and Stop.
- **The hook is a pure observer.** `crucible hook` reads stdin, sends it to
  the service and exits 0. It never writes to stdout or stderr, whatever
  happens. If the service isn't there, or anything fails, it still exits
  0 within 50 ms (its own deadline is 25 ms). A hook that reaches its
  deadline before sending any part of its event gets up to 5 ms more to
  send a short "late" note on a new connection: only its start time, its
  crucible session ID and the step it was on (stdin, ancestry, dial or
  write), never the event itself. The service records it as a `late`
  gap. If the service isn't there, nothing is sent. The installed hook entries
  set a 5 s timeout, so a stuck hook can't hold Claude Code for 10
  minutes. They also discard stdout and stderr and force exit 0
  (`'<path>/crucible' hook >/dev/null 2>&1 || true`), because a Go
  runtime fatal error (out of memory, thread limits) can't be caught
  in-process, exit 2 would block the action, and stdout from some hooks
  goes into Claude's context.
- **The hook stays tiny; the service does the work.** The hook sends the
  raw hook JSON together with `CRUCIBLE_SESSION_ID` (if set), its
  ancestor process IDs, and the time it ran. It sends these over its own
  socket, `events.sock`, next to `service.sock` (same folder, same 0600
  and peer-UID rules). Before sending, the hook checks that the runtime
  folder is a real directory owned by the user with no group or other
  access, and that the process listening on the socket runs as the same
  user. Otherwise it sends nothing: without `XDG_RUNTIME_DIR` the folder is
  under `/tmp`, where another user could create it first. The hook creates
  nothing.
- **The service acknowledges as soon as the frame is read**, so a large
  payload doesn't hold Claude Code. One ordered worker then turns frames
  into events (section 5) through the Claude Code adapter, in arrival
  order: it redacts, validates, assigns IDs and queues them. Memory is
  bounded: in-flight request bytes, each follower's buffer and the pending
  queue all have caps. Past the queue cap, the oldest pending events are
  dropped and a `gap` event records them.
- **Which session an event belongs to:**
  - The process that ran the hook is the first ancestor that isn't a
    shell. If that is the hosted session's harness process (`harness_pid`
    in the session's metadata), the event belongs to the hosted session,
    `cs_<crucible id>`.
  - Otherwise, when `CRUCIBLE_SESSION_ID` is set, the event comes from a
    child launched inside it (such as `claude -p`). It gets the session
    `cc_<claude session id>`, with the hosted session as its
    `parent_session`.
  - Claude sessions not started through crucible get `cc_<claude session
    id>` and no parent.
  - The Claude session ID is always kept in `data`, so `/clear` (a new
    Claude ID in the same hosted session) stays traceable.
  - Known limit: a child of a child is linked to the hosted session, not
    to its direct parent, because the inherited variable only names the
    hosted session.
- **Event mapping:**

  | Hook | Event kind |
  |---|---|
  | SessionStart, SessionEnd | `session.start`, `session.end` |
  | UserPromptSubmit | `prompt` |
  | PreToolUse | `tool.start` |
  | PostToolUse, PostToolUseFailure | `tool.end` (a failure carries `error`) |
  | SubagentStart, SubagentStop | `subagent.start`, `subagent.end` |
  | Stop | `turn.end` |

  Start and end are matched by `tool_use_id`.
- **What Claude Code's hooks show and don't show** (checked against a real
  session, 2026-11-30):
  - `prompt_id`, `permission_mode` and `effort` are kept on every event
    that has them. `prompt_id` ties tool calls, stops and subagents to the
    prompt that started the turn.
  - Tool calls made inside a subagent carry its `agent_id` and
    `agent_type`; calls in the main session carry neither.
  - A `SubagentStop` with no `agent_type` is Claude Code's internal
    helper, not a visible subagent. It becomes `subagent.end` with
    `internal: true` and without its last message (a guess at the user's
    next prompt). `crucible events` hides it unless `--all` is given.
  - A background subagent's report arrives as a `UserPromptSubmit` whose
    text starts with `<agent-message from="…">`. It becomes a `prompt`
    with `origin: agent` and `from_agent_id`; typed prompts have
    `origin: user`. A typed prompt that starts with the same tag would be
    marked as an agent's too.
  - A background task's completion notice arrives as a `UserPromptSubmit`
    whose text starts with `<task-notification>`. It becomes a `prompt`
    with `origin: system`, with the same caveat for a typed prompt.
  - Some turns are invisible to hooks. Ctrl+C sends no `Stop`, so the next
    prompt simply follows. Bash mode (`!cmd`) fires no prompt or tool
    hooks, only a `Stop` with a `prompt_id` no prompt carried. Consumers
    must accept a `turn.end` with no prompt before it, and a prompt with
    no `turn.end` after it.
- **Redaction** happens in the service, before anything is stored. Strings
  that look like secrets (Anthropic and other API keys, `Bearer` values,
  private-key blocks, GitHub and AWS tokens) are replaced with
  `[redacted:<kind>]`. Everything else, such as prompts and tool output, is
  kept: showing it is the point. The outbox is therefore as private as the
  transcripts Claude Code already keeps under `~/.claude`.
- **The outbox** is one SQLite file,
  `$XDG_STATE_HOME/crucible/outbox.db` (default `~/.local/state/crucible`;
  `~/Library/Application Support/crucible` on macOS). It is mode 0600 in a
  0700 folder and runs in write-ahead-log mode.
  - The service commits queued events in one transaction about every
    50 ms. An event is acknowledged to the hook when it is queued, so a
    service crash can lose at most the last batch.
  - Payloads over 64 KiB are compressed and stored apart from the event.
    Anything over 5 MB is cut, and the event records the original size.
  - Caps are 1 GB and 7 days. Past a cap the oldest events are dropped and
    a `gap` event records how many and over what time range.
  - The hub doesn't exist until M3. The forwarder sends events in order
    to a configured hub address and deletes them once the hub confirms
    them, retrying with backoff while the hub is unreachable. With no hub
    configured, events stay until the caps remove them. Delivery is
    at-least-once, so the hub must ignore event IDs it has already seen
    (M3). An event's ID never changes once assigned. Delivery order is
    the order to trust: IDs usually sort the same way, but a `gap` placed
    at a trim boundary can carry an ID that sorts out of order.
    Requests are capped at 8 MiB and never follow redirects. A
    single event the hub keeps rejecting (400, 413 or 422) is replaced
    by a `gap` with reason `hub-rejected` after 5 tries, so it can't hold up
    the rest. Other 4xx
    replies (such as 401 or 404) mean the hub address or credentials are
    wrong: the forwarder retries with backoff and deletes nothing. A gap
    is never deleted, so a hub that rejects gaps holds up delivery until
    it is fixed.
- **`crucible events`** prints recent events from the outbox.
  `crucible events --follow` streams new ones live from the service, one
  line each, or one JSON object per line with `--json`. Like `tail -F`,
  it keeps going when the service stops: it says so on stderr, retries
  (250 ms backoff doubling to 2 s), and resumes when the service is back.
  It reports "reconnected" and resets the backoff only once a connection
  has stayed open for 1 s, so a service that accepts and closes at once
  cannot make it spin. Events from while it was down are not replayed;
  read them with `crucible events`. The service holds up to 16 MiB of queued
  events for each follower; a follower that falls further behind is
  dropped with a notice.
- **`crucible harness add claude` / `remove claude` / `list`** (the first
  version of the per-harness commands in setup.md) edit Claude Code's user
  settings (`~/.claude/settings.json`, or the file given with `--file`),
  showing a preview and keeping a backup. In M2 they add only the hooks.
  The saved answers and backups go in `~/.config/crucible/`, the same
  record that a re-run of `crucible init client` reads (setup.md). Remove
  takes out only crucible's entries. If the file wasn't changed in
  between, it comes back byte for byte. For `claude` on bash, `add` also
  offers crucible's alias block and `remove` takes it out again ("Shell
  aliases" in section 2); no other shell file lines are touched.
  When model routing is on, `harness add claude` also sets `env.HTTPS_PROXY`,
  `env.NO_PROXY` and `env.NODE_EXTRA_CA_CERTS` in Claude Code's user settings
  (section 3.1, "The local relay"), replacing an old crucible base URL when
  migrating, but only after the relay check passes; `remove` takes out only
  crucible's own entries.

### Adapters

Each harness gets a small adapter. Harnesses are set up independently
(`crucible harness add/remove`), each with its own config backups and
gateway key, so adding or removing one never affects
another. An adapter declares:

- the launch command;
- the resume command;
- where its saved sessions live and how to parse them;
- which channels it supports and how its events map to the event format
  (section 5).

| Harness | Channels | Notes |
|---|---|---|
| Claude Code | 1–6 | Full support. Signed in with a subscription, so model calls use the pass-through route (section 3.1). |
| Hermes | 1, 2, 5, 6, plus whatever event output it offers | Model traffic is fully visible through the gateway. Tool events come from Hermes hooks or logs if available, otherwise from the MCP gateway and the terminal. Needs checking. |
| `claude-spark` jobs | Same as Claude Code | See section 4.2. |

### UI

- **Top row:** hardware · live map · inspector and command feed (tabs).
- **Bottom row:** agent terminals, full width. Each session has a raw
  terminal view and a chat view. The chat view renders the conversation
  from events and its input box types into the live session.
- **Live map:** an orbital layout. Each agent is a core whose ring shows
  context-window use (amber at 70%, red at 90%). Stations sit on spokes:
  shared ones go through the hub band (Anthropic, DeepSeek, MCP
  servers), local ones sit below the core (shell, files, subagents, hooks,
  memory, skills). Pulses fly out and back per call, spoke thickness grows
  with use, and errors or held actions turn red. Delegated `claude-spark`
  jobs appear as child cores tethered to their parent.
- **Click any node** to filter the inspector (inputs and outputs), the
  feed and the hardware panel to that node.
- **Client chip:** shows this browser's machine (automatic with one
  machine, otherwise a picker) and the relay mode as text, coloured for
  health relative to the user's own setup: green "via hub"; blue "not
  routed" (routing deliberately off); amber "direct, hub down"; red "relay
  failing"; grey "not seen" (no report for 2 minutes, which includes a dead
  service). Its tooltip shows the details.

## 3. The crucible hub

Everything runs as one Docker Compose stack.

| Component | Choice | Purpose |
|---|---|---|
| Anthropic pass-through | Custom, small (`crucible-gw`) | Forwards Claude Code traffic to `api.anthropic.com` with request bodies and headers unchanged (only `Accept-Encoding` is set to `gzip, identity` so replies can be recorded), including the user's own auth header. Copies the response stream to record usage and tokens/s. Strips auth headers from anything stored. |
| OpenAI-format gateway | LiteLLM proxy | The long-term compatibility layer between harnesses and models: routes Hermes and `claude-spark` traffic to the model servers on the Sparks (and any future model or provider). Virtual keys per agent and machine. Also exposes an Anthropic-format endpoint for `claude-spark`. |
| MCP gateway | To decide (LiteLLM's MCP gateway or a dedicated one) | One entry point that logs every MCP call and can hold write actions for approval |
| MCP servers | GitHub, SearXNG + search, fetch, Playwright (optional) | Tools for agents that need the web and GitHub. stdio-only servers are wrapped to serve HTTP. |
| Telemetry | OpenTelemetry Collector | Receives OTLP from crucible services and fans it out |
| Metrics | Prometheus | Scrapes the Sparks' exporters, and model-server metrics where an engine has them (TensorFold serves `/metrics`, section 3.2; per-request tokens/s comes from the gateway). Receives pushed metrics from laptops. |
| Traces and payloads | crucible's own Postgres store (gateway, hooks, encrypted payload blocks, encrypted event content) | Inputs and outputs per call, grouped by session, shown in crucible's inspector. Arize Phoenix is added after Phase B (section 6, "Future direction: Phoenix"). |
| Event API and relay | Custom (`crucible-api`) | Merges events into one live stream (WebSocket) for the UI, and relays terminal streams |
| Database | PostgreSQL | crucible's events, calls and metadata, and LiteLLM's keys and spend, in separate databases in one container |
| UI | crucible web app, served by `crucible-api` | Open from any device on NetBird |

**Client status.** Each client service POSTs its status to
`/v1/client/status` with its machine token every 30 s and when its settings,
CA or token state changes: route mode, relay self-check, hub reachable,
recording flags, CA expiry and hosts, whether Remote Control is possible,
version and uptime. It sends no paths and no other hostnames. The hub takes
the machine identity from the token; internal machines get 403. Reports are
capped at 2 KiB (413), must match a strict schema (400), and are limited to
one per 10 s per token (429 with `Retry-After`); success is 204. The hub
stores the latest report per machine with its own receive time and exposes
it only in `GET /v1/admin/machines` as `client_status` and
`client_status_received_at`, which the UI's Client chip reads.

### 3.1 Claude Code through the gateway (confirmed)

Claude Code is signed in with a Claude subscription, not an API key. It
still talks to `api.anthropic.com`; the local HTTPS proxy relay intercepts
its traffic and sends `POST /v1/messages` on to the hub's `/anthropic`
pass-through (see "The local relay" below). The route forwards requests to
`api.anthropic.com` with the body and headers unchanged, auth included. The
one exception is `Accept-Encoding`, which the gateway sets to `gzip, identity`
so it can decode the reply it records; the reply itself reaches Claude Code as
upstream sent it.

**Tested 2026-11-25** with `mitmweb --mode reverse:https://api.anthropic.com`
and Claude Code 2.1.321: one-shot (`claude -p`) and interactive sessions
both worked through the proxy, with streaming intact and full request and
response bodies visible. If a future Claude Code version breaks this, the
fallback is unchanged: model calls go direct, and the map labels that edge
from telemetry and hooks.

#### What the traffic looks like

- **Endpoint:** `POST /v1/messages?beta=true`. The query string must be
  kept exactly.
- **Connectivity check:** before its first request, Claude Code sends
  `HEAD /api/hello` to `api.anthropic.com` (seen 2026-12-10). Under the proxy
  route the relay sends it straight to Anthropic; a legacy base-URL client
  reaching the hub's `/anthropic` pass-through has it forwarded like any
  other path.
- **Auth:** `Authorization: Bearer sk-ant-oat01-…`, an OAuth token for the
  subscription sign-in. Forwarded untouched and never stored (see 3.3).
- **Identity headers:** `X-Claude-Code-Session-Id` (the session ID),
  `User-Agent: claude-cli/<version> (external, cli)`, and `X-Stainless-*`
  SDK details, including the retry count.
- **`anthropic-beta`:** a long, version-dependent list of feature flags.
  A `context-1m` flag here, or a model name ending in `[1m]`, opts into the
  1M-token window; the gateway records `context_window` from it (section 5).
  On responses, `context_window` comes from `context_tokens` too: above 200,000
  it reports 1,000,000, and above 1,000,000 it is omitted.
- **Body fields that change between versions:** `context_management`,
  `safeguards`, `output_config`, `cache_control`, `thinking`, and a billing
  line inside `system`. `metadata.user_id` is a JSON string holding
  `device_id`, `account_uuid` and `session_id`.
- **Responses** stream as server-sent events: `message_start` → content
  blocks (thinking, text, `tool_use` with streamed `input_json_delta`) →
  `message_delta` (stop reason, final `usage`, `safeguard_results`) →
  `message_stop`.

#### Rules for `crucible-gw`

1. **Never rebuild requests.** Forward method, path, query, headers and body
   unchanged (except `Accept-Encoding`, set to `gzip, identity` because the
   side copy can only decode those; hop-by-hop headers are dropped as usual),
   and stream the response back as it arrives. Read a copy on
   the side. Rebuilding would break on the next Claude Code update.
2. **Classify each request** so the map shows real work, not housekeeping:

   | Class | How to recognize it | On the map |
   |---|---|---|
   | `turn` | Has `tools`, full system prompt, conversation | Animates the agent → model spoke |
   | `title` | `output_config.format` is a JSON schema with a `title` property | Quiet background call |
   | `quota` | `max_tokens: 1` and a single short user message | Quiet background call; counted, not drawn |
   | `other` | Anything else | Background call, logged for review |

   These heuristics come from one capture. Store the class with each
   request so they can be corrected later.
3. **Link to sessions** with the `X-Claude-Code-Session-Id` header, falling
   back to `metadata.user_id.session_id`. These match the session ID that
   hooks receive, so model calls, tool calls and telemetry join up without
   custom headers.
4. **Context size** for the ring is
   `input_tokens + cache_creation_input_tokens + cache_read_input_tokens`.
   Claude Code caches almost everything, so `input_tokens` alone is tiny
   (2 in the test, against about 47.8k actual context).
5. **Tokens per second:** time to first token is measured at the first
   content delta. The exact output count only arrives in `message_delta`,
   so the final rate is `output_tokens` over first-to-last token time.
   During generation, a live estimate uses the `estimated_tokens` hints on
   thinking deltas and the size of text and tool-input chunks, corrected at
   the end.
   Today the gateway records only the final rate; the live estimate comes
   later with the map (M5).
6. **Output breakdown:** `usage.output_tokens_details.thinking_tokens`
   splits thinking from visible output. Thinking text itself is not sent.
7. **Early tool pulses:** a `tool_use` block streams in before Claude Code
   runs the tool. Emit `tool.intent` as soon as the block starts, so the map
   can show a faint pulse that turns solid when the PreToolUse hook reports
   `tool.start`.
   Today `tool.intent` carries the tool name, `tool_use_id` and block index,
   not the tool's input.
8. **Store large blocks once.** Each turn re-sends tens of KB of system
   prompt and tool definitions. Store each block by content hash and keep
   references per request.
9. **Keep extra fields:** `cache_creation` (5-minute vs 1-hour cache
   writes), `service_tier`, `speed`, `inference_geo`, `stop_reason` and
   `safeguard_results` for cost estimates, cache hit rates and the
   inspector.
   Today only whether `safeguard_results` was present is recorded, not its
   content.
10. **Make unrecorded calls visible.** A `POST /v1/messages` call the gateway
    forwards without recording (because the machine token is missing,
    invalid, revoked, internal, or the token lookup failed) emits one `gap`
    event with reason `unrecorded` instead of disappearing. Its data is
    metadata only: `cause` (`missing_token`, `invalid_token`, `revoked`,
    `internal_token` or `lookup_error`), `count`, `request_bytes`, `model`
    and `class` when the request body was readable, and `claude_session_id`
    when the session header was present. The event uses the call's
    `cc_<session>` when linked and the sessionless gap form otherwise, and
    its `machine` is the authenticated machine when a revoked or internal
    token identified one, otherwise `unknown`. Events are folded per
    (cause, Claude session) with at most one per 60 s and a `count` for the
    calls folded in; the gateway logs one line per minute with counts per
    cause and never logs the token. `GET /anthropic/v1/crucible/recording`
    answers the same question locally (`{"recording": true|false, "cause":
    "...", "machine": "..."}`) with the machine token header, is limited to
    10 requests per minute per remote address, and is never forwarded
    upstream. The local relay forwards this path to the hub with the
    machine token, and `doctor` and the client status reporter use it.

#### The local relay (HTTPS proxy)

Claude Code doesn't point at the hub directly. `crucible init client` (and
`harness add claude`, `route claude on`) writes three keys into Claude Code's
user settings env:

- `HTTPS_PROXY=http://127.0.0.1:8803`;
- `NO_PROXY=localhost,127.0.0.1,::1`;
- `NODE_EXTRA_CA_CERTS=<absolute path to the crucible CA certificate>`
  (`~/.config/crucible/ca/ca.crt`, or under `$XDG_CONFIG_HOME/crucible/ca`
  when `XDG_CONFIG_HOME` is set).

Claude Code still talks to `api.anthropic.com`, so Remote Control keeps
working; any base URL other than `api.anthropic.com` disables Remote Control
since Claude Code 2.1.196. The owner checked this with a manual experiment,
twice. Routing on and off apply to new Claude Code sessions only; running
sessions keep their environment.

The local crucible service runs a CONNECT forward proxy on that same
loopback-only, socket-activated port:

- **Routing:** the relay decrypts only `api.anthropic.com:443`. On the
  decrypted connection, `POST /v1/messages` goes to the hub's `/anthropic`
  pass-through while the hub is healthy, and straight to
  `https://api.anthropic.com` when it isn't (two failed health checks, 5 s
  apart, switch to direct; two good ones switch back). A request whose
  connection to the hub fails before any byte was sent goes direct; once
  bytes reached the hub it is never sent again, so a model call can't run
  twice. The relay forwards byte for byte; the hub's pass-through then
  changes only `Accept-Encoding` (section 3.1). The sign-in token only ever
  goes to Anthropic or the paired hub's pass-through. Every other request
  on that connection (Remote Control, `count_tokens`, sign-in and so on) goes
  straight to Anthropic, streamed unbuffered.
- **Tunnels:** every other host and port is a blind byte tunnel, never
  decrypted and never logged by hostname. A CONNECT back to the relay itself
  (a loopback or unspecified address on the relay's port) gets 403, and
  plain `http://` proxy requests get 405.
- **Limits:** at most 512 concurrent connections (503 above that); blind
  tunnels close after 10 minutes idle; the CONNECT dial timeout is 10 s (502
  on failure).
- **Stop and restart:** blind tunnels, upgraded connections and event
  streams close after a 2 s grace period; only model calls in flight are
  waited for, up to the drain limit. The counts are logged.
- **CA:** the relay uses a per-machine CA in `~/.config/crucible/ca/`
  (`$XDG_CONFIG_HOME/crucible/ca` when set): `ca.crt` and `ca.key` (0600,
  created exclusively). It is ECDSA P-256, subject `crucible relay CA`, valid
  for 2 years, with `MaxPathLen 0` and critical name constraints permitting
  DNS `api.anthropic.com` (and its subdomains) and excluding IP ranges
  `0.0.0.0/0` and `::/0`. The files are refused if they are symlinks, not
  regular files or wider than their modes; `crucible doctor` also checks the
  key's owner. An existing CA is never silently regenerated; renewal is
  explicit: `route claude off --remove-ca`, then `route claude on`. The CA is
  trusted only through `NODE_EXTRA_CA_CERTS` in Claude Code's settings env,
  never system-wide. `scripts/relay-ca-check.sh` runs the real `claude` against
  wrong-name and IP-address leaves from a temporary CA; it passed on Claude
  Code 2.1.349.
- **Migration and off:** the first `route claude on` replaces an old crucible
  base URL (`http://127.0.0.1:<port>/anthropic`), and `route claude off`
  restores the bytes from before crucible when the file hasn't changed since.
  The old `/anthropic/...` base-URL path still works for sessions started
  before the switch.
- **Conflicts:** `route claude on` refuses, and explains, if
  `NODE_EXTRA_CA_CERTS` or any proxy variable (`HTTPS_PROXY`, `HTTP_PROXY`,
  `ALL_PROXY`, `NO_PROXY`, or their lowercase forms) is set by someone else
  in Claude Code's user, managed or project settings, or if any proxy
  variable is set in the shell environment. Shell proxy variables matter
  because the relay dials direct and would bypass a corporate proxy.
- **Why a relay:** a hub that goes down, even mid-session, doesn't break
  Claude Code. The cost is that Claude Code depends on the local service, so:
  1. On Linux the service is a systemd user unit with socket activation:
     `crucible.socket` holds `127.0.0.1:8803`, so connections wait while the
     service starts or restarts (`Restart=always`, no start limit). On macOS
     a launchd agent with `KeepAlive` (no socket activation there). Other
     platforms: no relay.
  2. The relay only handles requests and depends on nothing else in the
     service; a crash in one request affects only that request.
  3. `init client` (and `harness add claude`, `route claude on`) turn routing
     on only after the unit runs (on Linux an active `crucible.socket` is
     enough, since the probe starts the service through it) and the CONNECT +
     TLS probe through the relay, verified against the CA certificate Claude
     Code will trust, succeeds; `crucible doctor` checks `unit`, `ca`,
     `node ca`, `relay`, `proxy`, `route` (flagging an old base URL),
     `proxy conflicts`, `remote control`, `note`, `hub path`, `pairing` and
     `direct` (a revoked token says to run `crucible pair --force`).
  4. **Escape hatch:** `crucible route claude off` removes crucible's three
     proxy keys and Claude Code calls Anthropic directly again; it works even
     when the service or its config is broken. `route claude on` turns it back
     on. `route claude off --remove-ca` also removes the CA files; running
     sessions must be restarted first.

#### Sign-in lifetime

Interactive sign-ins expire, and Claude Code warns a few days ahead
(`claude auth login` to renew). Unattended sessions that call Anthropic
through the pass-through should use a long-lived token from
`claude setup-token` rather than the interactive sign-in.

**Rule:** the Claude sign-in token (interactive or `setup-token`) is only
ever sent to Anthropic, directly or through the local HTTPS proxy relay and
the paired hub's `/anthropic` pass-through. It is never
given to LiteLLM, a model server or any other route. `claude-spark` jobs
talk to DeepSeek, so they don't use it (section 4.2).

### 3.2 Model servers and the DeepSeek recipe

**What runs on the Sparks today** (from the recipe the owner uses,
github.com/MiaAI-Lab/DeepSeek-v4.1-Flash-1017-2x-DGX-Sparks; defaults, to be
confirmed against the running setup):

| | |
|---|---|
| Engine | TensorFold native (Zig), built from a pinned fork, in a locally built container on NVIDIA's PyTorch image. Not vLLM. |
| Model | DeepSeek-V4.1-Flash-1017, EXL3 quantization at 2.9 bits per weight; about 98 GiB of weights per Spark |
| Two Sparks | Tensor parallel, TP=2, one rank per Spark, over ConnectX with RDMA (RoCE) |
| API | Port 8888: OpenAI-compatible (`/v1/models`, `/v1/chat/completions`) and Anthropic-compatible (`/v1/messages`), model name `DeepSeek-V4.1-Flash-1017`. **Verified 2026-11-25:** a `/v1/messages` request returns an Anthropic-format message with `usage` (including cache fields and `output_tokens_details.thinking_tokens`); the owner's current `claude-spark` points Claude Code straight at it with no translation layer. |
| Tool calling and thinking | Tool calling supported without extra flags; thinking on by default |
| Context and concurrency | Recipe defaults: 1,048,576 tokens (`CONTEXT`; 524,288 is the practical limit if the head runs other software) and 4 parallel streams (`PARALLEL`). **Running setup (verified 2026-11-25):** 524,288 tokens and 2 parallel streams (`/health` reports `max_batch_size: 2`; the owner chose 2). |
| Memory guard | Refuses to start unless 112 GiB is free; the scripts warn a Spark can freeze if a rank takes all memory |
| Metrics | **Verified 2026-11-25:** Prometheus `/metrics` with about 37 `tensorfold:*` series (requests running and waiting, time to first token, request latency, prefill and decode time, KV-cache use, prompt-cache hits, device memory, rank-pair health), plus `/health` with live decode and prefill tokens/s and memory. Per-request generation speed still comes from the gateway's measurement of each response. |
| Security | By default listens on all interfaces with no API key: anyone who can reach port 8888 can use the GPUs |

**Why keep it rather than switch engines:** the quantization that makes a
model this size fit on two Sparks (EXL3) isn't supported by the
mainstream engines, and at 4-bit formats the model would likely exceed the
two Sparks' combined memory (an estimate, not tested). Switching would
mean a smaller model or more Sparks. Since the recipe already speaks the
OpenAI-compatible API and LiteLLM sits in front, harnesses see it like any
other model. The remaining differences are handled by an adapter.

**Model-server adapters.** Like harness adapters, one small adapter per
engine type declares:

- health check, port and the models it serves;
- where to read metrics, if any (for TensorFold: `/metrics` on the API port, plus `/health`);
- how to start, stop and restart it (for TensorFold: the recipe's
  `start.sh` with the chosen settings);
- **load, unload and status** for individual models, unused in version 1
  but part of the interface (section 6, "Future direction: dynamic model
  loading");
- its key (set and rotated by crucible, below);
- its safety checks (for TensorFold: the free-memory guard, the ConnectX
  link, the context setting).

When a node registers, its models are added to LiteLLM automatically, so a
new engine (vLLM, SGLang, llama.cpp, Ollama) means a new adapter and no
changes for harnesses or the map. Version 1 ships the TensorFold adapter
only.

**Key management.** crucible generates each model server's API key,
configures LiteLLM on the hub with it, and rotates it. Nothing reaches a
model server without a key, and the owner never handles these keys by
hand. Agents get LiteLLM virtual keys, never model-server keys. The
recipe's open-by-default port is closed this way, and by the NetBird rules
in Phase B.

**The Sparks are reserved for inference** (owner's decision). No agents
run on them. That also suits the hardware: with about 98 GiB of weights
per Spark and a 112 GiB free-memory guard, there is little room left.

### 3.3 Security

- **Secrets:** the Anthropic API key (if any), the GitHub token and
  LiteLLM's master key live only on the hub. Agents get virtual keys.
- **GitHub token:** fine-grained, limited to chosen repos, no admin or
  delete rights.
- **Prompt injection:** web content can steer an agent. Write actions
  (push, merge, PR creation) are held for approval in crucible.
- **Request bodies are highly sensitive.** One Claude Code turn contains
  the user's CLAUDE.md, memory notes, email address, private repo names,
  permission rules and environment details.
- **Redaction:** the `Authorization` and `x-api-key` headers are dropped
  entirely before anything is stored or logged, including debug logs and
  error reports. Known secret patterns (for example `sk-ant-…`, GitHub
  tokens) are masked in bodies. The email address, `account_uuid` and
  `device_id` are replaced with stable pseudonyms.
- **Encryption at rest** for the trace store, payload blocks and event
  content. Hook event content is redacted and pseudonymized at ingest and
  stored encrypted with a key derived from the payload key file; rows from
  before this are converted when the API starts. Payloads
  stay only on machines the owner controls, which favors a home hub over
  the VPS long-term.
- **Retention:** full payloads and events for about 30 days, enforced by a
  scheduled purge (events by the time the hub received them); metrics for
  longer.
- **Debug captures:** a token seen in a capture (screenshot, mitmproxy
  flow, log) must be treated as leaked: sign out and back in, and revoke
  the old sign-in.
- **Terminal relay:** typing into a session runs commands on that
  machine. Require a login on the UI, NetBird-only access, and per-machine
  permission to attach.
- **Local relay CA and proxy:** the CA is trusted only through
  `NODE_EXTRA_CA_CERTS` in Claude Code's settings env, never system-wide. Its
  critical name constraints permit only `api.anthropic.com` (and subdomains),
  exclude every IP address (`0.0.0.0/0`, `::/0`) and set `MaxPathLen 0`, so a
  leaf it signs cannot be used for another hostname or an IP address; every
  other host and port is a blind tunnel. Every process Claude Code launches
  inherits `NODE_EXTRA_CA_CERTS` and `HTTPS_PROXY` (accepted); `NO_PROXY` keeps
  loopback direct. A non-Node script that calls `api.anthropic.com` directly
  won't trust crucible's leaf certificate; give it the CA with `--cacert`,
  `SSL_CERT_FILE` or `REQUESTS_CA_BUNDLE`, or run it with
  `env -u HTTPS_PROXY`. Crucible's own HTTP clients avoid the proxy
  environment (`Proxy: nil`). The relay sees `api.anthropic.com` traffic in
  cleartext, including the sign-in token, but logs only method, path, route,
  status and duration (never headers, query strings or bodies) and stores
  nothing; only model calls sent through the gateway are recorded.

## 4. Data paths

### 4.1 A Hermes → DeepSeek call

1. Hermes (on a PTY hosted by crucible) calls the hub's LiteLLM route with
   its virtual key, which identifies the agent and machine.
2. LiteLLM forwards to `spark-01:8888` with the model server's key. The
   TensorFold engine runs it across both Sparks.
3. LiteLLM records tokens and timing, and emits a span to the collector.
4. `crucible-api` publishes `model.request` and `model.response` events. The
   map pulses the Hermes → DeepSeek spoke and updates tokens/s.

### 4.2 Claude Code delegating to the Spark (`claude-spark`)

Today the owner asks Claude Code in plain English, and it runs the owner's
own `claude-spark` script (`~/.local/bin/claude-spark`, checked 2026-11-25).
That script points `ANTHROPIC_BASE_URL` straight at the Spark's
`/v1/messages` with a dummy token, maps every Claude model name to DeepSeek,
snapshots the current folder, and runs `claude -p` inside a Docker sandbox
(`spark-sandbox`) that sees only the current folder, with the folder's
`.git` mounted read-only. With crucible:

- Parent and child are linked by inheritance when the child runs on the
  host (plain `claude -p`, or a wrapper that keeps the environment, hooks
  and service socket): the child inherits the parent's
  `CRUCIBLE_SESSION_ID`, its hooks report the link, and the gateway
  attaches its model calls by `X-Claude-Code-Session-Id` (section 2,
  "Child sessions"). No custom request headers are needed. A child inside
  the owner's current sandbox gets none of these, so until the section 7
  item is resolved only the parent's Bash tool call that launched it
  shows on the map.
- A wrapper, `claude-spark`, is about **routing**: it sets
  `ANTHROPIC_BASE_URL` to the hub's DeepSeek route (Anthropic format) and
  authenticates with a LiteLLM virtual key for that agent and machine,
  never the Claude sign-in token (section 3.1, "Sign-in lifetime"), then
  runs `claude -p`. One line in CLAUDE.md tells Claude Code to use it when
  asked to delegate. (Open, section 7: how crucible's wrapper relates to
  the owner's existing `claude-spark`, whose sandbox and snapshots should
  be kept, and how child linking reaches inside the sandbox.)
- Last-resort fallback, if the environment variable is lost: match the
  parent's Bash tool call that ran `claude -p` with a session that starts
  on the same machine moments later. This needs the child to report a
  session at all, so it doesn't help a sandboxed child with no hooks.

### 4.3 Approval of a held action

1. Claude Code is about to call a write tool. The PreToolUse hook runs
   `crucible hook`.
2. A rule matches. The hook waits while crucible shows Approve / Deny in
   the UI and the local terminal.
3. The decision goes back as the hook's response.

For Hermes, the hub's MCP gateway holds the call instead.

## 5. Event format (shared contract)

The hub (`crucible-api`) owns this format; every other part produces or consumes it. One JSON object per
event, versioned:

```json
{
  "v": 1,
  "id": "evt_01J…",
  "ts": "2026-11-24T14:02:12.345Z",
  "machine": "laptop",
  "session": "cs_…",
  "parent_session": null,
  "harness": "claude-code",
  "kind": "tool.start",
  "source": "claude",
  "target": "shell",
  "span": { "trace_id": "…", "span_id": "…", "parent_span_id": "…" },
  "data": { }
}
```

| `kind` | Emitted by | `data` |
|---|---|---|
| `session.start` / `session.end` | crucible | harness, cwd, model, parent link |
| `prompt` | hook | user text (redacted), `origin` (`user`, `agent` or `system`), `from_agent_id` for an agent's report |
| `tool.intent` | gateway (streamed `tool_use`) | tool name, `tool_use_id`, block index, `request_id` (no input today); the map turns it solid when the hook's `tool.start` arrives |
| `tool.start` / `tool.end` | hook, MCP gateway | tool, input, output, duration, error (Claude Code's hooks carry no exit code) |
| `subagent.start` / `subagent.end` | hook | agent ID and type; `subagent.end` also carries the last message and the subagent's transcript path (no last message for Claude Code's internal helper, which has `internal: true`) |
| `turn.end` | hook | last assistant message |
| `gap` | outbox, service queue, gateway | number of events dropped or calls not recorded, time range, reason (`size`, `age`, `queue`, `limit`, `write`, `rejected`, `hub-rejected`, `corrupt`, `incomplete`, `late`, `shutdown`, `unrecorded`). `unrecorded` is a forwarded gateway `/v1/messages` call not recorded because of the machine token; its data carries `cause` (`missing_token`, `invalid_token`, `revoked`, `internal_token`, `lookup_error`), `count`, `request_bytes`, and `model`, `class` and `claude_session_id` when available, with one event per (cause, Claude session) per 60 s. `hub-rejected` is a stored event the hub refused after 5 tries. `limit` is a hook report refused because the service's in-flight byte limit was full. `incomplete` is a hook whose frame was cut off mid-send, usually by its own 25 ms deadline. `late` is a hook that gave up before sending and sent a late note. `rejected` is a hook report the service read but could not use (malformed, failed conversion or validation, an internal error, or a cut-off report it could not identify); hook types crucible deliberately ignores are not counted. `shutdown` is a hook report read whole while the service was stopping. A hook still leaves no trace when the service is unreachable; when the whole machine stalls past the 5 ms grace so the late note can't be sent either (seen once in load tests: 3 of 23 losses during a ~150 ms stall); when it can't read its stdin, its runtime folder fails the safety check, or the peer check fails; and when its frame reached the socket whole but the service stopped or crashed before accepting it. Other gap reasons are refused by event validation. When the outbox trims, gaps per reason are merged into one; each service flush otherwise stores its own gap row. `session` is the dropped events' session when they all share one, otherwise null (also null when unknown, e.g. a refused hook was never read or an unlinked gateway call) |
| `model.request` / `model.response` | gateway | `provider` (`anthropic`), model, `model_family` (`opus`/`sonnet`/`haiku`/`fable`/`mythos`, omitted when the name shows none), `context_window` (200000, or 1000000 when the model ends in `[1m]` or `anthropic-beta` has a `context-1m` flag; on responses, above 200,000 `context_tokens` it reports 1000000, and above 1,000,000 it is omitted; omitted for non-Claude models), request class (`turn`/`title`/`quota`/`other`), tokens in/out/cache write/cache read/thinking, context size, TTFT, tokens/s, stop reason, `request_id` (the key of the call's encrypted payload in the hub's store). An incomplete `model.response` carries `incomplete: true` and a `reason` (`upstream-error`, `client-cancelled`, `stream-ended`, `non-message-reply`, `encoding-not-decoded`, `parser-panic`, `queue-full`, `store-error`, `request-incomplete`); a 4xx/5xx reply is a complete event, though its stored call has no response block |
| `approval.request` / `approval.decision` | hook, MCP gateway (M8; defined, not emitted yet) | action, rule, decision, decided by |
| `context` | telemetry (later; defined, not emitted yet) | tokens used, window size |
| `metric` | Prometheus bridge (M6; defined, not emitted yet) | host, name, value |

Model-call content is never inline in events: the gateway stores it redacted,
pseudonymized and encrypted in the hub's payload store, keyed by `request_id`
(section 3.1, rule 8). The stored call keeps the matching `incomplete_reason`
code, and the gateway logs one line per incomplete call (request ID and
reason only). Hook events do carry content (prompts, tool input and output);
the hub redacts and pseudonymizes it at ingest and stores it encrypted (section
3.3). Gateway events can have no session (`session` null,
`data.unlinked: true`) when a request carries no Claude session ID.

## 6. Decisions

| Decision | Choice |
|---|---|
| UI style | Graphical web app (rich map), not a TUI |
| Hub location | Laptop first (Phase A), then the Contabo VPS (Phase B), possibly a home mini PC later. Always-on machine is the target. |
| Network | Home LAN first; NetBird added in Phase B, before the hub moves off the home network. Every address and bind interface is a setting. |
| Proxy placement | On the hub (central), with a launcher fallback to direct calls if the hub is down |
| Databases | PostgreSQL on the hub; SQLite only as each client's local outbox (decided 2026-11-25) |
| Model compatibility | LiteLLM is the long-term compatibility layer between harnesses and models; model-server adapters handle engine differences. Pinned versions, upgraded deliberately. |
| Dependency upkeep | Periodic review (about monthly) of pinned versions: LiteLLM, the model-server recipe, MCP servers, Postgres, exporters, Claude Code behavior |
| Monitoring stack | Existing tools for collection (exporters, model-server metrics where available, LiteLLM, OpenTelemetry, Prometheus). Custom UI and glue only. |
| Trace store and evaluations | Version 1 uses crucible's own Postgres store. Arize Phoenix is a later stage, after Phase B, for evaluations, datasets, experiments and model comparison (decided 2026-11-25). Langfuse is not planned. |
| Filesystem MCP | None. Local file work happens on the client through the harness's own tools. |
| Crucible's role | Workbench and control plane, not a harness |
| Chat view and resume | Both in version 1 |

### Future direction: node and client become interchangeable

Version 1 keeps `node` and `client` as separate roles, set up with
separate commands. The long-term goal is for them to be interchangeable:
any machine can serve models, run agents, or both, without the owner
thinking in roles. The expected case is a workstation powerful enough to
run a lightweight model: registered as both a client (running agents)
and a node (serving that model to the gateway). The Sparks stay
inference-only.

To keep that cheap later, version 1 should already:

- Treat roles as **capabilities on a single machine identity**, not as
  separate installs. Registration with the hub records one machine with a
  set of capabilities (`serves-models`, `runs-agents`, `hosts-hub`).
- Keep **one installer and one config file per machine**, so adding a
  capability is a change to that machine, not a second setup.
- Have the gateway route to models by **what a machine serves**, not by
  its role name, so any machine that registers a model becomes a route.
- Keep `doctor` checks **per capability**, so they combine automatically.

Likely later steps: auto-detecting capabilities (a running model server, installed
harnesses), a single `crucible init` that offers whatever applies, and the
local model route from section 1.

### Future direction: dynamic model loading

Later, the hub should load and unload models on the Sparks on demand as
part of routing requests to specific models. Not in version 1, but the
design keeps room for it.

```
 agent asks for model X ──► LiteLLM ──► crucible model manager (hub)
                                          │ X loaded?  yes → route to it
                                          │            no  → pick node(s), free memory
                                          ▼                  (unload Y if needed), load X,
                                    node adapter             hold or retry the request
```

- **Model catalog:** each node reports the models it can serve (weights on
  disk, engine, memory needed, how many machines it spans, context size)
  and which are loaded.
- **Model manager on the hub:** decides what is loaded where. Pinned models
  never unload (for example DeepSeek as the default); idle models unload
  after a timeout; when memory is short, the least recently used unpinned
  model is unloaded.
- **Requests for an unloaded model** are held until it is ready when the
  load is short, or answered "loading, retry" when it is long. Holding is
  preferred, since harnesses handle retries poorly.
- **Node adapters do the loading** and enforce each engine's safety rules
  (for TensorFold, the free-memory guard). The manager never forces a load
  a node reports as unsafe.
- **The map** shows models as loaded, loading or unloaded, with progress
  and which requests are waiting.

Constraints on this hardware:

- **Cold starts are slow:** about 196 GiB of weights across two Sparks
  likely takes minutes (to be measured). Large models stay pinned; dynamic
  loading suits smaller or rarely used ones.
- **Multi-machine models are one unit:** DeepSeek spans both Sparks, so
  loading anything else on either means unloading DeepSeek entirely.
- **Unified memory, thin margins:** account conservatively, and wait for an
  unload to free memory fully before starting a load.

Prior art: llama-swap (a proxy that starts and stops model servers per
request) as a reference or a node-side component; Ollama, which loads on
demand itself, so its adapter mostly reports state. LiteLLM routes but
doesn't load models.

Version 1 already prepares for this: the adapter interface includes load,
unload and status; the machine registry records each model with a state
(available, loading, loaded, unloading) and its memory needs; and all
model traffic goes through the hub.

### Future direction: Phoenix (after Phase B)

Arize Phoenix is added as a later stage, after Phase B, once crucible is
running on the hub. It isn't needed to watch and steer agents, which is
version 1's job; it's for judging quality and choosing models, which is
where routing and dynamic loading lead.

What it adds:

- **Evaluations:** scoring responses (correctness, hallucination, tool-call
  correctness), often with another model as judge, to compare DeepSeek and
  Claude on real tasks.
- **Datasets and experiments:** saving real calls into datasets and
  re-running them against other models or prompts, side by side. This is
  the input for deciding what to route where.
- **Prompt playground:** replaying a captured call with edits or another
  model.
- **Human annotations:** marking responses good or bad.
- **Tracing code the owner writes:** Phoenix's instrumentation libraries
  trace custom agents and scripts that don't go through crucible's hooks.

How it's added:

- The hub sends its events to Phoenix through the OpenTelemetry Collector,
  converted to Phoenix's trace conventions (OpenInference), so Phoenix
  understands Claude Code and DeepSeek calls without changes to crucible.
- Self-hosted on the hub, storing its data in the hub's Postgres (its own
  database), with `PHOENIX_TELEMETRY_ENABLED=false` and
  `PHOENIX_ALLOW_EXTERNAL_RESOURCES=false`.
- It holds a second copy of prompts and responses, so the same rules apply
  as for crucible's store: NetBird-only access, encryption at rest,
  retention limits, redaction before export.
- Expected footprint: roughly 0.5–1 GB of RAM (to be measured).

## 7. Open questions

- [x] Does the Claude subscription work through the pass-through? Yes, confirmed 2026-11-25 (section 3.1).
- [x] Phoenix or Langfuse? Neither in version 1; Phoenix after Phase B (section 6).
- [ ] Which MCP gateway?
- [ ] What event or hook output does Hermes expose?
- [x] Which engine runs DeepSeek? TensorFold native, not vLLM (section 3.2).
- [x] Does the recipe's Anthropic frontend serve `/v1/messages`? Yes, verified 2026-11-25 (section 3.2). `claude-spark` needs no translation; LiteLLM stays either way.
- [x] Does TensorFold expose any usage or queue metrics beyond the API responses? Yes: Prometheus `/metrics` and `/health`, verified 2026-11-25 (section 3.2).
- [ ] How long does loading DeepSeek take on the Sparks? (Matters for dynamic loading.)
- [ ] Does NVIDIA's DCGM exporter support GB10? (Only matters if the richer DCGM metrics are wanted; the default is the light `nvidia-smi` exporter.)
- [x] Parent and child linking: no custom headers needed; the child inherits `CRUCIBLE_SESSION_ID` and its hooks report the link, and the gateway uses `X-Claude-Code-Session-Id` (section 2, "Child sessions").
- [x] Does Claude Code's Bash tool shell pick up user aliases? Documented: yes, from what sourcing the rc file non-interactively defines. On the owner's laptop: none, because of the `~/.bashrc` guard (verified 2026-11-25). Doesn't affect the design: crucible's alias loads exactly where the user's own aliases load, so a tool shell sees it only if it already sees the user's aliases (section 2, "Shell aliases").
- [ ] Request classification heuristics (`turn`, `title`, `quota`) hold across Claude Code versions?
- [ ] Which other paths does Claude Code call besides `/v1/messages`? So far `HEAD /api/hello` (2026-12-10); keep watching the gateway log.
- [ ] How Hermes passes a session ID to the gateway, if at all (otherwise attribute by virtual key only)
- [ ] Playwright in version 1, or later?
- [ ] `claude-spark` (section 4.2): crucible's wrapper and the owner's existing `~/.local/bin/claude-spark` share a name. Keep the existing sandbox and snapshots? Pass `CRUCIBLE_SESSION_ID`, hooks and the service socket into the container so child linking works? (Its credential is settled: a LiteLLM virtual key, never the Claude sign-in token, section 3.1.)

## 8. Build order

Everything below is built and tested in Phase A (hub on the laptop, home
network), then moved in Phase B. See [setup.md](setup.md).

The build order is the milestone list in [plan.md](plan.md) (M0–M10): the
CLI and pipeline first, then hosted sessions and hooks on the laptop, then
the hub core, UI, map, hardware, DeepSeek route, MCP, resume, and Phase B.
Each milestone ships the `init` and `doctor` pieces for what it adds.
