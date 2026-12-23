// Crucible project status. The lead updates this file; docs/status/index.html shows it.
// Open index.html in a browser (file:// works). No secrets, tokens or personal details here.
window.CRUCIBLE_STATUS = {
  updated: "2026-12-15 09:39 EST",
  headline: "M3 (the hub) and the first part of M4 (hub login and the terminal relay) are built, reviewed and checked, and are waiting for your hands-on test. All review fixes, the M1/M2 backlog fixes, fuzz/coverage/flake/end-to-end tests and the docs audit are done too. None of it is committed yet (143 changed paths on dev). Your decision (15 Dec): event content gets retention, pseudonyms and encryption at rest before the commit. That changes what gets committed, so your hands-on test should wait for that job and a fresh test copy (or re-test the event parts afterwards). Meanwhile the Sparks do only backlog and polish, in a separate copy.",

  // Things only the owner can do or decide. kind: decision | task | approval | test
  waiting: [
    { kind: "test", title: "Hands-on test of M3 + M4 login + terminal relay",
      detail: "Testing now on test-src/m3-m4b with plan v3, while the Sparks are down for the 1214 upgrade. After the event-encryption job lands, a short re-test covers only the event parts (init server rerun, Claude through the hub, feed). UI preview at http://127.0.0.1:4174.",
      since: "2026-12-12" },
    { kind: "task", title: "Commit M3 + M4 login + terminal relay after your test",
      detail: "The lead pauses the queue, reruns full checks and a Mythos review of the settled tree, then gives you the commit message.",
      since: "2026-12-12" },
    { kind: "task", title: "Push dev and open the PR for M1 and M2; tag v0.1.0 after the merge",
      detail: "dev has the M1 commit (97618c9), the docs commit and the M2 commit (278d5b0), none on main yet.",
      since: "2026-11-29" }
  ],

  // What is running right now.
  now: [
    { state: "active", title: "Your hands-on test (plan v3)", who: "Sparks down for the 1214 upgrade; event-encryption brief written and waiting", since: "2026-12-15" },
    { state: "next", title: "Backlog/polish job in a separate copy", who: "Lead picks it from the follow-ups list", since: "2026-12-15" }
  ],

  // Next tasks in order.
  next: [
    "Event retention, pseudonyms and encryption (before the commit); then a fresh test copy and test plan v4",
    "Your hands-on test on the fresh copy; the lead fixes what you find",
    "Pause the queue, full checks and a Mythos review of the settled tree; then you commit",
    "Rest of M4: the hub serves the UI, feed and inspector on real data"
  ],

  // state: done | active | next | later
  milestones: [
    {"id": "M0", "title": "Repository and pipeline", "state": "done", "note": "v0.0.0", "items": [
      {"text": "A tag produces downloadable binaries for Linux x86-64/ARM64 and macOS (v0.0.0: 4 archives plus checksums.txt; Linux x86-64 binary checksum-verified and run).", "state": "done"},
      {"text": "The Linux ARM64 binary runs on a Spark (crucible version; checked by the owner).", "state": "done"},
      {"text": "CI fails on a failing test (accepted without a GitHub run by the owner's decision; CI's test step fails when go test exits non-zero, and a failing test was shown to exit 1 locally).", "state": "done"}
    ]},
    {"id": "M1", "title": "Hosted sessions, local only", "state": "done", "note": "Committed 97618c9; v0.1.0 after the merge", "items": [
      {"text": "claude (aliased) looks and behaves the same as the real binary in Ghostty, GNOME Terminal and inside tmux: colors, mouse, scrollback, copy and paste, resizing. (Owner's manual test, 2026-11-25. Like plain claude, it draws inline: no screen clear on start or detach, by the owner's choice.)", "state": "done"},
      {"text": "Closing the window leaves Claude running; crucible attach restores the screen with recent output. (Owner's manual test; also Ctrl+] detaches without closing the window.)", "state": "done"},
      {"text": "Two terminals attached to one session can both type; the session takes the size of the last one used. (Owner's manual test, after a fix: terminals' automatic answers to queries no longer count as typing.)", "state": "done"},
      {"text": "crucible run with no terminal (piped, or claude -p) behaves byte-for-byte like the real binary, including the exit code. (Automated: the process is replaced by the harness via exec; tested with a shell command's stdout, stderr and exit code. Real claude -p not run by hand.)", "state": "done"},
      {"text": "Claude Code's Bash tool still sees no aliases (alias prints nothing), confirming the block doesn't leak. (The generated block, sourced from a temp file: no aliases non-interactively, the alias interactively; the Bash tool's shell has none. Not installed in ~/.bashrc, by the owner's choice.)", "state": "done"},
      {"text": "command claude bypasses crucible. (Checked in an interactive bash with the alias set.)", "state": "done"},
      {"text": "Killing the service doesn't kill running harnesses, or, if that can't be guaranteed, the limitation is documented. (Automated: SIGKILL of the service, sessions keep running and can be attached. Under the systemd unit: deferred to crucible init client, which installs it. Logout without lingering ends sessions: documented.)", "state": "done"}
    ]},
    {"id": "M2", "title": "Hooks and local events", "state": "done", "note": "Committed 10 Dec (278d5b0). Latency PASSED: hook p50 2.85 ms, p99 8.5 ms (median of 3 ten-minute runs). Hub-down: 6 overnight one-hour runs lost 3 events silently in 10.8M; the confirmation run on the fixed build lost none silently. Your hands-on test (5 Dec) passed: prompts, turns, tools, failures, subagents, child claude -p sessions, service restart, Claude fine with the service down. It found 3 labelling issues, fixed in M2-T9. Mythos review of M2-T6..T9: nothing blocking; 3 important fixes (shutdown drop, two meanings of 'rejected', a test that couldn't catch its bug) done in M2-T10. Lead checks after T10: lint 0, all race tests pass. Remaining minors are in the plan.md backlog (by M10). Next (you): commit with commits/m2-v3.txt, then crucible harness add claude pointed at an installed binary.", "items": [
      {"text": "Every tool call shows up as tool.start and tool.end with input, output and duration", "state": "done", "note": "Verified in your real Claude Code test. Tool calls made inside subagents need to say which agent made them; fix queued (Claude Code fixes job)."},
      {"text": "A claude -p started from a hosted session is reported as its child", "state": "done", "note": "Verified in your test: every event of the child carries parent_session = your hosted session."},
      {"text": "Service stopped: the hook exits 0 within 50 ms and Claude Code is unaffected", "state": "done", "note": "Load tool: 12,000 hook runs with no service, p99 3.6 ms, all exit 0. Your step 7: Claude kept working, events resumed."},
      {"text": "Hook overhead with the service running: median under 10 ms", "state": "done", "note": "Median 2.9-3.0 ms in every run."},
      {"text": "Load test: 200 agents, 500 events/s for 10 min, nothing lost, p99 under 25 ms", "state": "running", "note": "Nothing lost in any steady run (300,000 of 300,000 delivered, in order); p99 18-21 ms. Hook start-up measured: 2.4 of ~2.8 ms is process start; trimming it in M2-T5. Formal measurement (median of 3 runs) after M2-T5."},
      {"text": "Hub down for an hour: delivered in order afterwards, a gap recorded past the cap, agents unaffected", "state": "running", "note": "Order kept and the cap drop recorded. Fix round 3 (accepted): a hook cut off mid-send is now recorded as an incomplete gap. A hook stalled past its 25 ms limit before it connects is still lost silently; option for you to decide. Full-length rerun next."},
      {"text": "harness add then remove restores settings exactly and touches no shell file", "state": "done", "note": "Lead's end-to-end tests plus your step 8: file restored exactly, rc files unchanged."},
      {"text": "Restart under load: clean stop loses nothing outside the down window; a hard kill loses at most the last batch", "state": "running", "note": "Clean stop passed. Fair hard-kill rule in (fix round 3, accepted): losses must be the most recent run, oldest within 100 ms; short run lost 3 events, 58 ms. Full-length rerun next."},
      {"text": "Claude Code fixes from your test: helper stops, agent reports as prompts, subagent tool calls, prompt_id, tail -F style events --follow", "state": "done", "note": "Done in M2-T5 + fix (lead-reviewed; race tests, vet and lint clean): subagent tool calls tagged, helper stops hidden, agent reports marked, prompt_id kept, events --follow reconnects. Documented in architecture.md."},
      {"text": "Mythos independent re-check of the load tool and fixes", "state": "open", "note": "After the fixes land."},
      {"text": "Global hook install into ~/.claude/settings.json", "state": "open", "note": "Needs your OK once everything above is done."}
    ]},
    {"id": "M3", "title": "Hub core: event API and Anthropic pass-through", "state": "active", "note": "All build tasks done (T1-T7b) and the Mythos review fixed (1 blocking, 8 important, all fixed or documented). Lead checks on the commit copy: lint 0, all packages race-clean with Postgres, in-process end-to-end tests twice, and a real scratch hub (init server, login, a real claude -p through the gateway, events streamed, no secret in output). Waiting for your hands-on test.", "items": [
      {"text": "Claude Code through the gateway works exactly as direct, interactive and -p, including streaming.", "state": "done", "note": "-p checked by the lead, interactive by you (11 Dec): streaming word by word, all calls 200."},
      {"text": "Each request is stored with its class (turn, title, quota, other), session ID, token breakdown, context size, time to first token and tokens/s.", "state": "done", "note": "Events (T5) and encrypted payloads (T6), checked on real traffic."},
      {"text": "Replay tests: sanitized SSE fixtures from the mitmproxy capture produce the expected usage and tool.intent events.", "state": "done", "note": "New neutral capture, sanitized by the lead; replay tests in T5."},
      {"text": "A test asserts that no stored file, log line or error message contains an Authorization header value or an sk-ant- token.", "state": "done", "note": "T6 test decrypts every stored block and scans tables, logs and errors; also checked by hand on T5."},
      {"text": "The system prompt and tool list are stored once across many turns (storage grows by the conversation, not by the whole request).", "state": "done", "note": "T6 20-turn test: system blocks and tools stored once; +4 blocks a turn."},
      {"text": "Re-running crucible init client starts every question at the last answer, skips finished steps, changes nothing when nothing is changed (files byte-compared), and can add or remove a harness and change a setting, each after a preview. harness add/remove and init client give the same result from the same answers.", "state": "open"},
      {"text": "If the hub is down, the client buffers events and Claude Code falls back to calling Anthropic directly.", "state": "open"}
    ]},
    {"id": "M4", "title": "UI, first version: feed, inspector and terminals", "state": "active", "note": "Done for your test: hub login and admin API (M4-T1) and the terminal relay (M4-T2), with the UI sign-in, Machines/pairing, browser terminals, accessibility/size work and phone parity (UI-T9b, T10b-d). Rest of M4 (the hub serving the UI) waits on your commit. UI track in its own worktree (branch ui), built ahead of M4. Done: UI-T1 to T4, plus the live map (UI-T6), hardware panel (UI-T5), phone screens (UI-T7) and the real hub connection (UI-T9a, reads the hub's live stream). Done also: UI-T8 approvals. Done also: UI-T10a Sessions page and empty/offline states. Not yet checked in a browser by the lead (extension not connected).", "items": [
      {"text": "UI foundation: web/ scaffold, design tokens, desktop and phone shells, stand-in hub data, CI job (UI-T1)", "state": "done", "note": "Reviewer found 8 problems (stricter event checks, session state, chip styling, store speed, weak tests); all fixed. 81 UI tests and every Go and UI check pass, rerun by the reviewer. Not yet compared visually with the design."},
      {"text": "Command feed with stand-in data (UI-T2)", "state": "done", "note": "Accepted after 1 fix round (repeated mock IDs merged rows; turn status for rows without prompt_id). 160 web tests pass (lead reran). Visual check pending: no headless browser in the sandbox."},
      {"text": "Selection model and Inspector (UI-T3)", "state": "done", "note": "Accepted after 1 fix round (stale drop counters, a test that could not fail, tile overflow). 226 web tests pass (lead reran)."},
      {"text": "Terminals with stand-in sessions (UI-T4)", "state": "done", "note": "Accepted after three fix rounds: output replay now waits for the terminal; terminals fill the window height (400 px minimum); the endless-scroll bug from round 2 is fixed. 278 tests pass. Adds @xterm/xterm 6.0.0 and @xterm/addon-fit 0.11.0. Owner checked it in a real browser on 1 Dec; from now on the lead checks UI in a browser first."},
      {"text": "Live map from events (UI-T6)", "state": "done", "note": "Exact design values; 1-3 agents plus child sessions; reduced motion. 311 tests at the time; lead checks pass; browser check pending."},
      {"text": "Hardware panel from metric events (UI-T5)", "state": "done", "note": "Design colours (amber 70 \u00b0C, red 80 \u00b0C); offline after 10 s; selection both ways. Mock data until M6."},
      {"text": "Phone screens: Home, Session, Sessions, Machines, offline and first run (UI-T7)", "state": "done", "note": "392 tests; lead checks pass. Resume greyed out until M9."},
      {"text": "Real hub connection (UI-T9a)", "state": "done", "note": "Reads /v1/stream; resumes without gaps; dev proxy checked against the running hub (16/16 events); foreign origin refused."},
      {"text": "Approvals on phone and desktop (UI-T8)", "state": "done", "note": "Mock decides; the real hub says not supported until M8. Never approves by default. 423 tests; lead checks pass."},
      {"text": "Desktop Sessions page and empty/offline states (UI-T10a)", "state": "done", "note": "451 tests; lead checks pass. Resume greyed out until M9; pairing/login nav waits for M4."},
      {"text": "Starting claude in a terminal makes it appear as a tab within a second; typing in either place works.", "state": "open"},
      {"text": "The feed shows every tool call live; clicking one shows its input and output.", "state": "open"},
      {"text": "Clicking a model call shows the request and response, with secrets masked and the email address pseudonymized.", "state": "open"},
      {"text": "The UI is reachable from another device on the home network only after login.", "state": "open"}
    ]},
    {"id": "M5", "title": "Live map", "state": "later", "note": "Estimate 5-7 days. Also: terminal emulator in the holder; attached-views status row", "items": [
      {"text": "A real Claude Code session animates the map as in the mockup.", "state": "open"},
      {"text": "Context ring values match input + cache write + cache read from the gateway.", "state": "open"},
      {"text": "Title and quota requests don't animate the agent's main spoke.", "state": "open"},
      {"text": "A delegated claude -p appears as a tethered child and fades when it exits.", "state": "open"},
      {"text": "Smooth with 3 agents and 20 events per second on the laptop.", "state": "open"},
      {"text": "Attaching from a different-size terminal shows a clean screen with no Ctrl+L, and two views of different sizes (including a short split pane, and while resizing or snapping either window) never show ghost frames.", "state": "open"},
      {"text": "Every view of a session shows the current number of attached views, and it updates within a second when one attaches or leaves.", "state": "open"},
      {"text": "When a new view attaches, the views already attached are told so visibly (not only by the number changing).", "state": "open"},
      {"text": "The web UI shows the same count for each session.", "state": "open"},
      {"text": "The row never overlaps the harness's output, at any view size.", "state": "open"}
    ]},
    {"id": "M6", "title": "Hardware and Sparks", "state": "later", "note": "Estimate 3-4 days", "items": [
      {"text": "Both Sparks and the laptop show CPU, memory, GPU, power and temperature, updated every few seconds.", "state": "open"},
      {"text": "init node reports its real memory use on a Spark (target: under 100 MB) and leaves nothing of crucible running.", "state": "open"},
      {"text": "init node detects the TensorFold recipe and reports, without changing anything, its port, model, key status, context setting and which interface NCCL and RDMA use.", "state": "open"},
      {"text": "The DeepSeek model is registered with its state and memory needs, and added to LiteLLM automatically.", "state": "open"},
      {"text": "Machines register as one identity with a set of capabilities, not as role-specific installs.", "state": "open"}
    ]},
    {"id": "M7", "title": "DeepSeek route, Hermes and claude-spark", "state": "later", "note": "Estimate 3-4 days", "items": [
      {"text": "Hermes runs hosted, its model calls go through LiteLLM to the Sparks, and they show on the map with tokens/s.", "state": "open"},
      {"text": "Asking Claude Code to delegate runs claude-spark; the child's calls reach DeepSeek through the hub and show as a tethered child.", "state": "open"},
      {"text": "Adding or removing Hermes doesn't change any Claude Code configuration (byte-compare).", "state": "open"},
      {"text": "The model server only accepts requests with the crucible-managed key; LiteLLM holds it, agents never see it.", "state": "open"},
      {"text": "Clients can't reach the Sparks' model-server port directly once the access rules apply (checked again in M10).", "state": "open"}
    ]},
    {"id": "M8", "title": "MCP servers and approvals", "state": "later", "note": "Estimate 4-5 days", "items": [
      {"text": "Hermes can search the web, fetch pages and read GitHub through the hub, and each call appears on the map.", "state": "open"},
      {"text": "A git push or GitHub write by either agent is held until approved, and a deny reaches the agent as a refusal.", "state": "open"},
      {"text": "With crucible down, approval rules marked fail-closed deny, and all other hooks fail open.", "state": "open"}
    ]},
    {"id": "M9", "title": "Resume and chat view", "state": "later", "note": "Estimate 3 days", "items": [
      {"text": "Past Claude Code sessions are listed per machine and resume in the UI and in a terminal.", "state": "open"},
      {"text": "A new session can be started from the UI on a chosen machine, harness and folder; it runs with no window, opens in the browser, and crucible attach brings it into a terminal. Needs a login and the machine's permission.", "state": "open"},
      {"text": "The chat view shows the conversation with collapsible tool calls, and its input box types into the live session.", "state": "open"}
    ]},
    {"id": "M10", "title": "Setup polish, doctor and Phase B", "state": "later", "note": "Estimate 4-5 days. Configurable detach key, phone layout, security review, known-issue backlog", "items": [
      {"text": "Following setup.md from scratch on a clean laptop and both Sparks works without improvising.", "state": "open"},
      {"text": "crucible uninstall restores every changed file byte-for-byte.", "state": "open"},
      {"text": "After the move, every service is bound to NetBird only, clients can't reach the Sparks directly, and the UI works from a phone.", "state": "open"},
      {"text": "crucible doctor passes on every machine.", "state": "open"},
      {"text": "The Mythos 5.2 security review is done before the hub leaves the home network, and every finding is fixed or explicitly accepted.", "state": "open"}
    ]}
  ],

  // severity: high | medium | low. Source of truth: plan.md "Known issues backlog".
  issues: [
    { severity: "high", area: "Hub", title: "Event content is stored in plain text and never deleted",
      detail: "Prompts and tool output in the events table; the design promises encryption at rest and about 30-day retention. Fixing before the commit (your decision, 15 Dec).", where: "Next job" },
    { severity: "low", area: "Hub", title: "Payload storage adds about 3.6 ms median / 17 ms p99 on 200 KB requests under a burst",
      detail: "CPU in redaction and splitting. Later improvement.", where: "reports/bench-2026-12-12.md" },
    { severity: "low", area: "Hub", title: "init server in a second folder reuses the same Docker project and volume",
      detail: "Password mismatch; add detection.", where: "lead follow-ups" },
    { severity: "low", area: "Terminal", title: "Check scrollback under a scroll region in each terminal you use",
      detail: "Windows Terminal in particular. The other terminal backlog items are fixed (uncommitted).", where: "plan.md backlog" }
  ],

  // Known limits that are documented and accepted, not bugs to fix now.
  limits: [
    "Model calls made while the relay falls back to calling Anthropic directly (hub down) are not recorded: no token counts, timings or payloads. Hook events are buffered and delivered later.",
    "Logging out of the last session ends hosted sessions unless lingering is enabled.",
    "Any process running as you can use the session sockets (M10 security review).",
    "macOS builds and vets but has never been run (includes the hook's peer check).",
    "If the attach client is killed outright, the shell keeps the short scroll region until you run reset.",
    "Normal exit discards anything typed while the harness is exiting.",
    "Not yet checked: systemctl --user stop/restart under the real unit (in crucible init client)."
  ],

  // Owner decisions, newest first.
  decisions: [
    { date: "2026-12-15", text: "Starting a new session from the UI goes in M9, next to Resume, guarded like terminal access." },
    { date: "2026-12-15", text: "Install the claude alias after all (the 29 Nov note was a misunderstanding): a plain alias, no special-casing for harness shells, in ~/.bash_aliases if .bashrc sources it, otherwise at the bottom of ~/.bashrc. init client asks first; uninstall removes it." },
    { date: "2026-12-15", text: "Before the M3/M4 commit: event retention, pseudonymization and encryption at rest of event content, all three." },
    { date: "2026-12-15", text: "While you test, the Sparks do backlog and polish only, in a separate copy of the repo; no M4 features before the commit." },
    { date: "2026-12-15", text: "Passkey sign-in goes in M4 (after the commit)." },
    { date: "2026-12-15", text: "Browser terminal access stays off on each machine until you allow it." },
    { date: "2026-12-11", text: "Test and commit M3 together with M4 login and the terminal relay (option A). Stop at each milestone for your test and commit before next-milestone features." },
    { date: "2026-12-11", text: "Spark pool 1M: two DeepSeek jobs at a time (about 1.3x wall clock); never zero jobs, no hardware harm." },
    { date: "2026-11-29", text: "Test M2 once, at the end, after all four tasks and reviews." },
    { date: "2026-11-29", text: "Test M2 hooks locally first (--file into a test project), then install into ~/.claude/settings.json. Record events from every Claude Code session, not only hosted ones." },
    { date: "2026-11-29", text: "crucible init client can be run again: it remembers your answers, skips finished steps, and adds, removes or changes harnesses and settings after a preview. harness add/remove do the same for one harness." },
    { date: "2026-11-29", text: "crucible never installs, edits or removes aliases or shell files. Harnesses work as they already do; crucible run (or your own alias) is your choice." },
    { date: "2026-11-29", text: "Defer the F14/F15 review findings to a known issues backlog, fixed by M10 at the latest." },
    { date: "2026-11-29", text: "Status row showing how many views are attached, with a join notice and a web UI count (M5, after the emulator)." },
    { date: "2026-11-29", text: "Start M2 right away; M1 fixes, if any, go in a later commit." },
    { date: "2026-11-29", text: "Accept the remaining resize ghost until the M5 terminal emulator." },
    { date: "2026-11-27", text: "Scroll region for taller views." },
    { date: "2026-11-27", text: "Terminal emulator in the holder goes in M5, after the web UI." },
    { date: "2026-11-26", text: "Smallest size wins across attached views; a width-based redraw nudge." },
    { date: "2026-11-25", text: "First release v0.0.0; M1 is v0.1.0. Keep the platform targets and internal/." },
    { date: "2026-11-25", text: "Detach with Ctrl+] (configurable in M10). Keep inline drawing, no screen clear. No daemon yet." },
    { date: "2026-11-25", text: "Hub database is PostgreSQL. Phoenix after Phase B." }
  ]
};
