# First-time setup

Status: draft design · last updated 2026-11-25

This describes what setting up crucible **will** look like. None of these
commands exist yet; this document is the spec for them. For how the
pieces fit together, see [architecture.md](architecture.md).

There is one command-line tool, `crucible`, with a role per machine:

| Where | Command | What it does |
|---|---|---|
| Hub | `crucible init server` | Installs and configures the hub stack |
| Each Spark | `crucible init node` | Exporters and model-server checks, using a join token from the server |
| Each work machine | `crucible init client` | Pairing, harness adapters, background service |
| Anywhere | `crucible doctor` | Checks whichever roles this machine has |
| Hub | `crucible node add <name>` | Prints the join command for a Spark |
| Work machine | `crucible harness add/remove/list` | Sets up or removes one harness at a time, any time after `init client` |

Roles describe what a machine does, not its hardware: **server** hosts the
hub, **node** serves models, **client** runs agents. One machine can have
several roles (see [One machine, several roles](#one-machine-several-roles)).
Separate `node` and `client` setup is a version 1 simplification. The goal
is for the two to become interchangeable, so any machine can serve models,
run agents or both (architecture.md, section 6, "Future direction").

The CLI and the hub stack live in the same repository and ship in the
same release, so their versions always match.

## Two phases

Setup happens in two phases, so everything can be made to work before any
networking is added:

```
 Phase A: everything at home, hub on the laptop             Phase B: secure the network, move the hub
 ┌─────────────────────┐   ┌──────────────────────┐   ┌─────────────────────┐   ┌──────────────────────────┐
 │ 1. crucible init    │──►│ 2. crucible node add │──►│ 3. crucible init    │──►│ 4. NetBird on all        │
 │    server  (laptop) │   │    crucible init node│   │    client  (laptop) │   │ 5. move hub → VPS        │
 │    hub over LAN     │   │    (each Spark)      │   │    hub = localhost  │   │ 6. point clients at it   │
 └─────────────────────┘   └──────────────────────┘   └─────────────────────┘   └──────────────────────────┘
```

- **Phase A** runs entirely on your home network. The laptop is both the
  hub and a work machine, and it reaches the Sparks over the LAN. Nothing
  is exposed to the internet.
- **Phase B** adds NetBird and moves the hub to the VPS. The hub can't
  live on the VPS before NetBird is in place: reaching the Sparks would
  mean opening ports on your home router, or exposing the gateway (which
  carries your Claude sign-in) and the terminal relay (which can type into
  your shells) to the internet.

To keep Phase B painless, Phase A is built as if the network will change:

- Every address is a setting. `crucible init` accepts any hostname or IP.
- Every service binds to a configurable address: localhost or the LAN
  interface by default, never all interfaces.
- `crucible doctor` warns if anything is reachable from a public address.

Rough time for Phase A: 30–45 minutes. Phase B: about 30 minutes.

---

## Phase A: get everything working at home

### 1. Hub on the laptop: `crucible init server`

Requirements: Docker with Compose (Docker Desktop on macOS), and about
8 GB of free RAM for the stack.

```console
$ <install crucible, see step 3>
$ crucible init server
```

It asks a few questions, installs the hub stack under
`~/.crucible/hub` on a laptop (or `/opt/crucible` on a server), and
writes `.env` plus generated configs. It never prints secrets back.

```
crucible init server

  Address clients use to reach this hub   › localhost        (LAN-only for now)
  Bind services to                        › 127.0.0.1 + LAN interface en0
  Sparks (comma-separated)                › spark-01.lan, spark-02.lan
  Model server on the head node           › http://spark-01.lan:8888   ✓ TensorFold, model: DeepSeek-V4.1-Flash-1017
  GitHub token (fine-grained)             › ••••••••   ✓ scopes: contents:write, pull_requests:write on 3 repos
  Web search                              › SearXNG (self-hosted, no key)
  Browser tool (Playwright)               › no   (can enable later)
  Keep full inputs/outputs for            › 30 days
  Admin login for the crucible UI         › admin / ••••••••

  ✓ Generated LiteLLM master key, crucible-api signing key
  ✓ Wrote .env, config/litellm.yaml, config/otel-collector.yaml, config/prometheus.yml
  ✓ Installed hub stack 0.1.0 to ~/.crucible/hub
  Start it now? [Y/n]   ✓ docker compose up -d
```

```console
$ crucible doctor
  role: server
  ✓ gateway        /anthropic pass-through up · LiteLLM up · DeepSeek route answers
  ✓ MCP            github, search, fetch up
  ✓ telemetry      OTLP 4317/4318 listening on 127.0.0.1, en0
  ✓ metrics        Prometheus scraping 0 / 2 Sparks   ← expected until step 2
  ✓ UI             http://localhost:8800
  ✓ exposure       nothing bound to a public address
  · network        LAN mode: NetBird not configured (Phase B)
```

### 2. Sparks: `crucible init node` (once each)

On the hub, create a join command for each Spark:

```console
$ crucible node add spark-01
  Run this on spark-01 (token valid 15 minutes):
    crucible init node --server laptop.lan --token 3f9c…
```

Install crucible on the Spark (it is ARM64), then run that command. It:

1. Installs `node_exporter` and a GPU exporter, bound to the LAN
   interface. The default GPU exporter is a small `nvidia-smi`-based one
   (about 20–40 MB). NVIDIA's DCGM exporter is offered as an option for
   richer GPU metrics: it uses roughly 150–400 MB and its GB10 support is
   unconfirmed.
2. Detects the model server (the TensorFold recipe) and **reports,
   without changing anything**:
   - the port (8888) and served model, reachable from the hub;
   - whether an API key is set; if not, it offers to have crucible manage
     one (see architecture.md 3.2, key management);
   - the context setting and whether the free-memory guard leaves room;
   - which interface NCCL and RDMA use, warning if it isn't the ConnectX
     link.
3. Registers the Spark with the hub, so it appears on the hardware panel.
4. Reports what it installed and how much memory it actually uses. The
   expected total is about 40–70 MB with the default exporter. On a Spark
   that matters because the GPU and system share the 128 GB of unified
   memory with the model server, whose guard needs 112 GiB free to start.

The node role leaves nothing running of crucible itself: `init node`
installs and registers the exporters, then exits.

Then `crucible doctor` on the hub should show Prometheus scraping
2 / 2 Sparks.

Note: the hub scrapes the Sparks, so it needs to know their addresses. If
the laptop's LAN address changes, nothing breaks for scraping. The Sparks
only need the hub's address for registration.

### 3. Work machine: `crucible init client`

In Phase A, this is the same laptop that runs the hub.

#### Install

To be decided when crucible is packaged. It ships as a single binary per
platform (macOS, Linux x86-64, Linux ARM64), for example:

```console
$ brew install crucible          # macOS
$ curl -fsSL <release URL> | sh  # Linux, including the Sparks
```

#### `crucible init client`

An interactive walkthrough. Every change to existing files is shown first,
backed up, and undoable with `crucible uninstall`.

```
crucible init client

  1/7  Find the hub
       Hub address › localhost                      ✓ crucible hub 0.1.0 on this machine

  2/7  Pair this machine
       Approve this device in the crucible UI:  http://localhost:8800/pair
       Code: KQ7-M4X                             … waiting
       ✓ Approved as "laptop" · machine token saved to the system keychain

  3/7  Harnesses found (choose any; add others later with `crucible harness add`)
       [x] Claude Code 2.x   (~/.claude)
       [x] Hermes            (~/.hermes)

  4/7  Claude Code   (only if selected)
       a. Hooks → add `crucible hook` to ~/.claude/settings.json
          (SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStop, Stop)
          Show diff? [y/N]   Apply? [Y/n]   ✓ backed up settings.json
       b. Telemetry → export OpenTelemetry to the local crucible service   ✓
       c. Model traffic through the hub (subscription pass-through)
          Testing one small request through the hub… ✓ works: usage recorded
          Route Claude Code through the hub? [Y/n]
          (If the test fails, this step is skipped and Claude Code calls Anthropic
           directly; the map still works from hooks + telemetry.)
       d. Delegation to the Sparks → install `claude-spark` and add one line to
          ~/.claude/CLAUDE.md so "delegate to the Spark" uses it? [Y/n]

  5/7  Hermes        (only if selected)
       Point Hermes's model endpoint at the hub (key: hermes@laptop)? [Y/n]   ✓
       Tool events: using Hermes's event output   (or: gateway-only, see docs)

  6/7  Service
       (Shell files are never touched: harnesses start as they always have.
        Run a hosted session with `crucible run claude`, or add your own alias.)
       Install the crucible service (starts at login, launchd/systemd)? [Y/n]
       Report this machine's hardware to the hub? [Y/n]

  7/7  Check
       Starting a 5-second test session…
       ✓ terminal stream reached the hub
       ✓ hook event received
       ✓ telemetry received
       ✓ "laptop" is on the map

  Done. Run `crucible run claude` for a hosted session; plain `claude` works as before.
  Watch it live at http://localhost:8800
```

What it changes, for reference:

| File or setting | Change | Undo |
|---|---|---|
| `~/.claude/settings.json` | Hooks; telemetry env; `ANTHROPIC_BASE_URL` (if 4c accepted) | Restored from backup |
| `~/.claude/CLAUDE.md` | One delegation line (if 4d accepted) | Line removed |
| Hermes config | Model base URL and key | Restored from backup |
| Login items | crucible service (and `node_exporter`, if chosen) | Removed |
| Keychain | Machine token | Deleted and revoked on the hub |

Every setting that points at the hub goes through one value,
`crucible config get server`, so moving the hub in Phase B changes one
setting per machine.

#### First look at the UI

Open `http://localhost:8800` and log in.

1. **Hardware panel:** the laptop and both Sparks, live. (No separate hub
   card yet: the laptop is the hub.)
2. **Live map:** the hub's band, DeepSeek and the MCP stations. No agent
   cores yet.
3. Run `claude` in your normal terminal. A core appears on the map, and
   the session shows up as a tab at the bottom. Type in either place.
4. Close the terminal window. The session keeps running. Reattach later
   from the UI, or with `crucible attach claude`.
5. **Past sessions:** the terminal pane's session menu lists earlier
   Claude Code and Hermes sessions. Click one to resume it.

In Phase A the UI is only reachable from your home network. Remote access
from your phone or elsewhere arrives with Phase B.

### Phase A limits

- **The hub sleeps when the laptop sleeps.** Sessions keep running when
  it wakes, but the map has gaps, and Spark metrics aren't collected while
  it's closed.
- **Harnesses fall back to direct calls** when the hub is down, through
  the launcher's fallback check. You can keep working, just without the
  map.
- **Laptop RAM:** the stack uses a few GB alongside your normal work.

---

## Phase B: secure the network and move the hub

### 4. NetBird

1. Install NetBird on the VPS, both Sparks and each work machine, and log
   them into your network.
2. Create groups: `hub`, `sparks`, `clients`.
3. Add the access policies from architecture.md (section 1, Networking).
   The key rule: clients reach the Sparks only through the hub.
4. Note the NetBird DNS names, for example `<vps-name>.<your-netbird-domain>`
   for the VPS that becomes the hub.
5. Check that Spark-to-Spark traffic still uses ConnectX:
   `crucible doctor` on each Spark warns if NCCL picks the NetBird
   interface.

### 5. Move the hub to the VPS

```console
# on the laptop
$ crucible server backup ~/crucible-hub-backup.tar.zst      # configs, keys, data volumes
$ crucible server stop

# on the VPS (crucible installed)
$ crucible server restore ~/crucible-hub-backup.tar.zst \
    --address <vps-name>.<your-netbird-domain> --bind netbird
$ crucible doctor
  role: server
  ✓ gateway, MCP, telemetry, metrics, UI
  ✓ exposure       services bound to wt0 (NetBird) only
  ✓ network        NetBird policies: clients ✗→ sparks:8888 (good), hub → sparks ✓
```

The restore keeps every key and pairing, so clients and Sparks stay
trusted. The Sparks are re-pointed by the hub itself, since the hub
scrapes them.

### 6. Point each work machine at the new hub

```console
$ crucible config set server <vps-name>.<your-netbird-domain>
  ✓ updated Claude Code base URL, Hermes endpoint, OTLP endpoint, claude-spark
  ✓ reconnected · "laptop" is on the map
```

Then, on the laptop, remove the old hub's containers and data:
`crucible server uninstall`.

Remote access now works from anything on NetBird, your phone included:
`https://<vps-name>.<your-netbird-domain>`.

---

## Adding another machine later

Install crucible, run `crucible init client`, and approve the pairing code
in the UI. The hub and the Sparks don't change.

## Adding or removing a harness

#### Running `crucible init client` again (owner decision, 2026-11-29)

`init client` is the one command a user needs to remember. Run it again at
any time to add a harness, change a setting or check what is set up:

- **It remembers your answers.** Each choice is saved in
  `~/.config/crucible/` (the machine token stays in the keychain). Next
  time, every question starts at what you chose before, so pressing Enter
  keeps it.
- **Done steps aren't redone.** Pairing, the service and the hub address
  show ✓ with their current value and are skipped. You can choose to
  change one (for example, a new hub address), and only then does that
  step run again.
- **Harnesses:** the ones already set up show as ticked; new ones it finds
  show as unticked. Ticking a new one runs its setup steps. Unticking one
  that is set up removes it, the same as `crucible harness remove`, after
  showing exactly what will be undone and asking again.
- **Per-harness settings** (such as routing model traffic through the hub)
  start at your last answer. Changing one applies only that change.
- **Nothing changes without a preview.** Before applying, it lists every
  change the run will make, including removals, with a final yes/no. A run
  where you change nothing changes no files.

`crucible harness add/remove/list` run exactly the same steps for a single
harness, using the same saved answers. So the two commands never disagree,
and a user can use either.

Harnesses are set up one at a time, so you can start with Claude Code and
add Hermes, or any other harness, whenever you like. Pairing, the
background service and the hub address are set up once by
`crucible init client` and shared by every harness.

```console
$ crucible harness add hermes
  Hermes found (~/.hermes)
  1. Point its model endpoint at the hub (key: hermes@laptop)   [Y/n]
  2. Tool events: Hermes event output                           ✓
  3. Test session…                                              ✓ on the map
```

| Command | What it does |
|---|---|
| `crucible harness list` | Harnesses that are set up, ones installed but not set up, and the health of each |
| `crucible harness add <name>` | Runs only that harness's setup steps, with the same rules as `init client`: changes shown first, files backed up |
| `crucible harness remove <name>` | Undoes only that harness's changes; the others are untouched |
| `crucible harness add --generic <name> --cmd "<command>"` | For a harness with no adapter: hosted sessions, the terminal in the UI, and model calls through the gateway if it accepts a base URL, but no detailed tool events |

Each adapter keeps its changes separate: its own backups and its own
gateway key. Removing one never affects another. No adapter touches shell
rc files.

## One machine, several roles

Roles combine. The expected case is a workstation that runs agents and
is also powerful enough to serve a lightweight model (for example with
Ollama or llama.cpp). The Sparks are reserved for inference and stay node
only.

On such a workstation:

```console
$ crucible init node --server <hub> --token …
$ crucible init client
```

Order doesn't matter: the second setup detects what the first installed
and skips anything shared.

| | Shared or added |
|---|---|
| Hardware exporters | Shared: installed once, one hardware card |
| Registration with the hub | Shared: one machine identity listing both roles |
| crucible background service | Added by client |
| Hooks, harnesses | Added by client |
| Model-server checks | Added by node |
| `crucible doctor` | Runs the checks for every role the machine has |

Two things to watch:

- **Memory.** Agents and the model share the same unified memory and GPU.
  Each agent session adds a few hundred MB, plus whatever its commands use
  (builds, tests). Leave that headroom in the model server's memory
  settings. `crucible doctor` warns when free memory is low with both
  roles active. (Not a concern on the Sparks, which run no agents.)
- **Model calls still go through the hub,** even though the model is on
  the same machine. In Phase A (hub on the home network) the detour is a
  few milliseconds. In Phase B (hub on the VPS) each request goes to Ohio
  and back. That's acceptable for version 1. A possible later addition is
  a local route, where the crucible service sends calls straight to the
  machine's own model server while still reporting the same events to the hub.

## Removing a machine

- On a work machine: `crucible uninstall`, which restores every backed-up
  file and removes the service.
- In the UI: Machines → laptop → Revoke, which invalidates its token and
  its gateway keys.

## Checking health: `crucible doctor`

`crucible doctor` answers one question: is everything on this machine
working, and is it safe? It matters because crucible is designed to fail
quietly. Hooks fail open, Claude Code falls back to direct calls when the
hub is down, and events are buffered when the network drops. That keeps
your agents working, but it also means problems don't announce
themselves. `doctor` makes them visible.

It checks every role the machine has:

| Role | Checks |
|---|---|
| client | Background service running; hub reachable; pairing valid; per harness: hooks installed, telemetry flowing, model traffic going through the gateway (or falling back); Claude sign-in close to expiring; supported harnesses installed but not set up (with the command: `crucible init client` or `crucible harness add <name>`) |
| server | Every container up; both gateway routes answering; MCP servers responding; each Spark being scraped; disk space; retention purge running; payload encryption on |
| node | Exporters up and reachable from the hub; model server healthy and keyed; NCCL and RDMA on the ConnectX link; free-memory headroom; memory used by crucible's own components |
| every machine | Nothing bound to a public address; in Phase B, NetBird rules match the design (for example, clients can't reach the Sparks directly) |

How it reports:

- One line per check: `✓` ok, `!` warning, `✗` broken. Each problem names
  the exact fix, for example
  `✗ hooks missing from ~/.claude/settings.json → crucible harness add claude`.
- **It changes nothing on its own.** `crucible doctor --fix` offers the
  safe fixes and asks before applying each one.
- The exit code is 0 only when every check passes, so scripts and
  scheduled checks can use it.

When it runs:

- At the end of every `init` and `harness add`, as the final check.
- Whenever something seems off: it's the first thing to try.
- Optionally on a schedule, with the result shown as a health badge on
  each machine's card in the UI.

## Troubleshooting (planned `crucible doctor` checks)

| Symptom | Likely cause | Fix |
|---|---|---|
| Laptop missing from the map | Service not running, or the hub is unreachable | `crucible status`; in Phase B also `netbird status` |
| Gaps in Spark metrics (Phase A) | The laptop hub was asleep | Expected; fixed by moving the hub in Phase B |
| Claude Code works, but no model edges | Pass-through declined or failed | Expected: edges come from telemetry. `crucible init client --only claude` to retry. |
| DeepSeek answers but never uses tools | The harness or LiteLLM isn't sending tool definitions, or the model's tool output isn't being parsed | Check the request in the inspector; run the recipe's `tools/validate.py` |
| Model server refuses to start | Less than 112 GiB free on a Spark | Stop other software on the Spark; don't run agents there |
| Spark tokens/s much lower than before | NCCL using the wrong interface | Pin `NCCL_SOCKET_IFNAME` to the ConnectX interface |
| Agent hangs before a tool call | An approval is waiting | Approve or deny in the UI or the local prompt |
| Everything works but no remote view | Hub unreachable | Sessions keep running locally; the view returns when it reconnects |
