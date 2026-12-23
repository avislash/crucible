# crucible

A personal AI control center: one place to run, watch and steer coding
agents (Claude Code, Hermes, …) across your machines, with a live map of
model and tool traffic, a command feed, hardware monitoring, and shared
terminal sessions.

- **crucible**: the CLI, the local service on each machine, the harness
  adapters and the web UI.
- **the hub**: the server side (model gateway, MCP servers, telemetry
  and storage), installed with `crucible init server`.

Status: in development. Hosted sessions, hooks and events, and the hub core (event store with encrypted event
content, pairing, live stream, Anthropic pass-through with recording, encrypted payload store, setup commands) work today; see
[docs/setup.md](docs/setup.md) "What works today" and [docs/plan.md](docs/plan.md) for the milestones.

- [Architecture](docs/architecture.md)
- [First-time setup](docs/setup.md)
- [Build plan](docs/plan.md)
