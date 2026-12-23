# First-time setup

Status: draft design · last updated 2026-12-20

This describes setting up crucible: first **what works today** (the hub core and one work machine, M3),
then the full target design for later milestones. For how the pieces fit together, see
[architecture.md](architecture.md).

## What works today (2026-12-20)

Phase A only, hub and client on the same laptop, Claude Code only.

**1. Hub: `crucible init server`** (`--hub <folder>`, `--build <source dir>`, `--no-start`, `--yes`)
checks the `--build` folder is a crucible checkout before asking anything, then asks for the hub folder (default `~/.crucible/hub`), the address clients use (default `localhost`), the
address to publish on (default `127.0.0.1`; all-interface addresses are refused), how long to keep
full inputs/outputs and events (30 days) and the UI admin login (password at least 12 characters). It writes `.env`, `init-server.json` and
`secrets/payload.key` (private, 0600) and `compose.yaml`, builds the hub image with `--build`, starts
Postgres, `crucible server api` (port 8800) and `crucible server gw` (port 8801), sets the admin login,
creates the gateway's internal token, and waits until both are healthy. It never prints a secret.
Back up `secrets/payload.key`: without it stored payloads and stored event content can't be read, and the
API refuses event ingest and the live stream. Running it again changes nothing unless you change an
answer. If a step fails after files were written, it says the hub is only partly set up; rerunning
finishes it and keeps the answers, key and database password. `crucible server status` shows the hub's state.

**2. This machine: `crucible init client`** (`--hub`, `--gw`, `--relay-port`, `--dry-run`, `--yes`)
walks through 5 steps: the hub address; pairing (approve on the hub with
`crucible server pair approve <code>`, from Compose
`docker compose -f ~/.crucible/hub/compose.yaml exec api crucible server pair approve <code>`, or in the
UI's Machines page; `pair` prints the code's expiry time); Claude Code (its hooks, and on bash an offer
to install `alias claude='crucible run claude'`); routing Claude Code's model calls through the local
HTTPS proxy relay (`127.0.0.1:8803`), turned on only after the CONNECT + TLS relay probe passes; and
the crucible service as a
systemd user unit (socket activated, restarts on failure). It writes `~/.config/crucible/client.json`
and `answers.json`, the unit files, Claude Code's `settings.json` (hooks and, if routing is on, the
env keys `HTTPS_PROXY`, `NO_PROXY` and `NODE_EXTRA_CA_CERTS`), and, if routing is on, the relay CA
under `~/.config/crucible/ca/` (or `$XDG_CONFIG_HOME/crucible/ca/` when set), and, if you said yes, the
alias block in `~/.bash_aliases` (when `~/.bashrc` sources it) or else
`~/.bashrc`, each after a preview and with backups. The machine token goes to the system keychain, or
to `~/.config/crucible/machine-token` (0600) where there is none. `crucible pair` / `crucible unpair`
do the pairing step alone; `crucible pair --force` pairs again (for example after the hub revoked the
token), changes only `hub`, `name` and `token_store` in `client.json`, and the running service picks up
the new token without a restart.

**Checking:** `crucible doctor` (client checks: `unit`, `ca` (files, modes, owner, pairing, exact
constraints, `MaxPathLen` and expiry with a 30-day warning), `node ca` (`NODE_EXTRA_CA_CERTS` is an
absolute, readable path), `relay`, `proxy` (CONNECT + TLS leaf chaining to the exact CA file Claude
Code uses), `route` (with an old base URL flagged), `proxy conflicts`, `remote control`, `note`
(running sessions keep their old route), `hub path`, `pairing`, `recording` (through the local relay
asks whether this machine's model calls would be recorded, and reports the cause and fix when not;
informational when routing is off), `direct`), `crucible events
[--follow]`, `crucible server status` on the hub.

**Escape hatch:** `crucible route claude off` removes the three proxy route keys from Claude Code's
settings (restoring the bytes from before crucible when the file hasn't changed since), and new
sessions talk to Anthropic directly again; it works even if the service is broken. `route claude on`
turns routing back on and replaces an old crucible base URL. `route claude off --remove-ca` also
removes the CA files; restart running sessions first.

**Remote Control:** it works with routing on, through the proxy, because Claude Code still talks to
`api.anthropic.com`. After `route claude on` or `off`, start a new Claude Code session; running
sessions keep their old environment.

**Scripts that call the Anthropic API from inside Claude Code:** Claude Code's tools inherit
`HTTPS_PROXY`, so their HTTPS goes through the relay as blind tunnels; loopback stays direct because
of `NO_PROXY`. A script that calls `api.anthropic.com` directly and isn't Node-based won't trust
crucible's leaf certificate. Give it the CA with `--cacert <CA path>` (usually
`~/.config/crucible/ca/ca.crt`), or set `SSL_CERT_FILE` or `REQUESTS_CA_BUNDLE` to it, or run it with
`env -u HTTPS_PROXY` to go direct. Crucible's own HTTP clients avoid the proxy environment
(`Proxy: nil`).

**Terminal access from the browser** is off for each machine until you allow it:
`crucible server machine allow-terminal <name>` on the hub, or the Machines page. A revoked machine can
be deleted with `crucible server machine remove <id>`; its past events are kept.

| Port | What | Bound to |
|---|---|---|
| 8800 | hub API (events, pairing, login, stream, terminal relay) | the published address (127.0.0.1) |
| 8801 | hub Anthropic pass-through | the published address (127.0.0.1) |
| 8803 | local HTTPS proxy relay on each client | 127.0.0.1 only |

Not yet: the node role and the Sparks (M6), Hermes and other harnesses (M7), MCP and approvals (M8),
resume (M9), `uninstall`, `config`, `doctor --fix` and server checks, Phase B. The rest of this document
describes them as designed.

## Target design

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
       c. Model traffic through the local proxy relay (subscription pass-through)
          Testing one small request through the relay… ✓ works: usage recorded
          Route Claude Code through the local proxy? [Y/n]
          (If the test fails, this step is skipped and Claude Code calls Anthropic
           directly; the map still works from hooks + telemetry.)
       d. Delegation to the Sparks → install `claude-spark` and add one line to
          ~/.claude/CLAUDE.md so "delegate to the Spark" uses it? [Y/n]
       e. Install the claude alias (alias claude='crucible run claude')
          in ~/.bash_aliases? [Y/n]   (bash only; ~/.bashrc if it doesn't source ~/.bash_aliases)

  5/7  Hermes        (only if selected)
       Point Hermes's model endpoint at the hub (key: hermes@laptop)? [Y/n]   ✓
       Tool events: using Hermes's event output   (or: gateway-only, see docs)

  6/7  Service
       Install the crucible service (starts at login, launchd/systemd)? [Y/n]
       Report this machine's hardware to the hub? [Y/n]

  7/7  Check
       Starting a 5-second test session…
       ✓ terminal stream reached the hub
       ✓ hook event received
       ✓ telemetry received
       ✓ "laptop" is on the map

  Done. Run `claude` (with the alias) or `crucible run claude` for a hosted session.
  Watch it live at http://localhost:8800
```

What it changes, for reference:

| File or setting | Change | Undo |
|---|---|---|
| `~/.claude/settings.json` | Hooks; telemetry env; proxy route env `HTTPS_PROXY`, `NO_PROXY`, `NODE_EXTRA_CA_CERTS` (if 4c accepted) | Restored from backup |
| `~/.config/crucible/ca/` | Relay CA `ca.crt` and 0600 `ca.key` (if routing is on) | Removed with `crucible route claude off --remove-ca` |
| `~/.claude/CLAUDE.md` | One delegation line (if 4d accepted) | Line removed |
| `~/.bash_aliases` or `~/.bashrc` | crucible's marked `claude` alias block (if 4e accepted) | Block removed; file restored byte for byte if unchanged since |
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
- **Claude Code falls back to direct calls** when the hub is down, through
  the local HTTPS proxy relay in the crucible service (architecture.md, "The
  local relay"). You keep working, just without the map. If the local service
  itself is broken, `crucible route claude off` removes the proxy route keys
  so new Claude Code sessions go straight to Anthropic again until it's fixed.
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
  ✓ updated hub address, Hermes endpoint, OTLP endpoint, claude-spark
  ✓ reconnected · "laptop" is on the map
```

Then, on the laptop, remove the old hub's containers and data:
`crucible server uninstall`.

Remote access now works from anything on NetBird, your phone included:
`https://<vps-name>.<your-netbird-domain>`.

---

## Adding another machine later

Install crucible, run `crucible init client`, and approve the pairing code
on the hub (`crucible server pair approve <code>`) or in the UI's Machines page.

## Adding or removing a harness

#### Running `crucible init client` again (owner decision, 2026-11-29)

`init client` is the one command a user needs to remember. Run it again at
any time to add a harness, change a setting or check what is set up:

- **It remembers your answers.** Each choice is saved in
  `~/.config/crucible/` (the machine token stays in the keychain). A rerun
  keeps them and asks only whether to keep what is set up: "Keep Claude
  Code set up?" and "Keep the crucible service installed?", each
  defaulting to yes.
- **Done steps aren't redone.** The hub address, pairing, routing and the
  shell alias show ✓ with their current value and aren't asked again. The
  alias question is asked once if you have never answered it (for example
  after upgrading from a version without it). To change the hub, pass
  `--hub` (or set `CRUCIBLE_HUB`); to change routing, use
  `crucible route claude on/off`; to change the alias, pass `--alias` or
  `--no-alias`. If the hub no longer accepts this
  machine's token, the run says so and offers only to pair again
  (`crucible pair --force`).
- **Harnesses:** answering no to "Keep Claude Code set up?" removes it,
  the same as `crucible harness remove`, including the shell alias, after
  showing exactly what will be undone and asking again.
- **Nothing changes without a preview.** Before applying, it lists every
  change the run will make, including removals, with a final yes/no. A run
  where nothing would change prints `✓ Nothing changed.` and stops.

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
gateway key. Removing one never affects another. The only shell file
change is the `claude` alias block that `init client` and
`harness add claude` offer on bash (section "What works today" above);
`harness remove claude` takes it out again.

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
| client | Background service running; hub reachable; pairing valid; recording check through the local relay (informational when routing is off); per harness: hooks installed, telemetry flowing, model traffic going through the gateway (or falling back); Claude sign-in close to expiring; supported harnesses installed but not set up (with the command: `crucible init client` or `crucible harness add <name>`) |
| server | Every container up; both gateway routes answering; MCP servers responding; each Spark being scraped; disk space; retention purge running; payload and event encryption on (both need the payload key) |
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
