# crucible

A personal AI control center: one place to run, watch and steer coding
agents (Claude Code, Hermes, …) across your machines, with a live map of
model and tool traffic, a command feed, hardware monitoring, and shared
terminal sessions.

- **crucible**: the CLI, the local service on each machine, the harness
  adapters and the web UI.
- **smithy**: the hub server stack (model gateway, MCP servers, telemetry
  and storage), installed with `crucible init server`.

Status: design phase, no code yet.

- [Architecture](docs/architecture.md)
- [First-time setup](docs/setup.md)
- [Build plan](docs/plan.md)
