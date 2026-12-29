# Changelog

All notable changes to Diablet are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and [Semantic Versioning](https://semver.org/).

## [2.1.0] - 2026-12-29

### Added
- Optional native Linux desktop client (`cmd/desktop`, `diablet-desktop`) built with Go + OS-native GTK3, WebKitGTK 4.1, and VTE 2.91 (zero Electron, zero `require` entries in `go.mod`; build instructions documented for Debian/Ubuntu/Pop!_OS, Fedora, Arch, and openSUSE):
  - Single fused Obsidian & Ember `GtkHeaderBar` (mirroring `(N) Diablet` unread count) with collapsible **Browser** (`Ctrl+B`) and **Terminal** (`Ctrl+J`) panes, isolated `chat/` and `browser/` WebKit profiles, and dark Obsidian & Ember `about:blank` portal (switching back to a white canvas on `http(s)` pages so unstyled HTML and WebKit error pages stay legible).
  - Browser **bookmarks** (`☆`/`★` toggle + `▾` popover with middle-click new tab and instant `×` removal) persisted atomically (`0600`) in `~/.config/diablet-desktop/config.json`, tab-bar `+` new-tab button, **`Ctrl+scroll`** zoom, and **WebKit DevTools** (`F12` / `Ctrl+Shift+I` / *Inspect Element*, browser pane only).
  - Native background chat **desktop notifications** (chat origin only, mirroring `GtkWindow:is-active` into `document.hidden` so Wayland/COSMIC minimize and unfocus trigger turn alerts cleanly).
  - Direct clipboard image paste (**`Ctrl+V`**) into the chat composer via native `GtkClipboard` PNG encoding (working around WebKitGTK's `<textarea>` image-paste limitation without touching `index.html` or the server).
  - Multi-tab local **VTE 2.91 terminal drawer** with literal-argv presets (no `sh -c`), live GTK `⚙` preset manager dialog without restarting, `VTE < 0.78` compatibility fallback (`vte_terminal_get_window_title`), and distinct preset launcher pills vs active Ember-dot tabs.
- Strictly **read-only, opt-in desktop bridge** (`bridge.go`, `internal/desktop/`, `/api/desktop/{events,reply,status}`, and static CLIs `/usr/local/bin/desktop-tab` and `/usr/local/bin/desktop-term` over `/tmp/diablet-scout.sock`):
  - Independent `Share tab` and `Share term` toggles defaulting to `OFF` (`503` when off or disconnected, mid-flight revocation, single-client `replaced` disconnect).
  - Reads only the single active browser tab (isolated `"diablet-read"` script world or visible PNG snapshot) or active terminal's plain text buffer (~500 scrollback lines, 128 KiB UTF-8 tail cap); zero remote keystrokes, stdin injection, or preset launching.
- Added `python-is-python3` and `file` to the default runtime Docker image based on real Arize Phoenix trace auditing.

### Changed
- **Removed the entire VNC/X11 stack** (`tigervnc-standalone-server`, `openbox`, `novnc`, `websockify`, `/vnc/` reverse proxy, and X11 startup steps), shrinking the runtime image by ~340 MB. The agent now drives headless Chromium (`--headless=new`, CDP on `127.0.0.1:9222` only) and Canvas starts closed by default, reserved for sandboxed `/preview/<port>/` mini-app previews.
- Updated GitHub Actions CI (`.github/workflows/ci.yml`) and `AGENTS.md` to verify `./cmd/desktop-tab`, `./cmd/desktop-term`, and `CGO_ENABLED=0` `./cmd/desktop` alongside the core packages.

## [2.0.4] - 2026-12-28

### Added
- Per-session **No trace** mode (`no_trace` on `SessionMeta`, `POST /api/sessions`, `PATCH /api/sessions/{id}`, `/api/chat`, inherited on `/fork`, and propagated to child `scout` runs via `SO_PEERCRED`) so sensitive sessions skip Arize Phoenix spans and `.diablet/scouts/` disk logs, plus a discrete toggle and sidebar badge in `index.html`.
- Per-session **deep purge** (`DELETE /api/sessions/{id}?purge=1`) and a native delete/purge confirmation dialog in `index.html` that immediately removes a session's exclusive local artifacts (compaction/rescue backups in `archive/`, `outputs/bash-*.log`, `media/*`, `uploads/*`, and `scouts/*.jsonl` linked via `session_id`), bypassing the 30-day storage retention window while protecting any file referenced by other sessions or `/fork`s (and refusing with `409` while any run is active).

### Fixed
- Scoped manual `/compact` UI state per session (`compactingSessions` map instead of a global `isCompacting` boolean) so users can freely switch sessions, create new chats, or jump via `Ctrl+K` while another session compacts in the background without overwriting the active view on completion.

## [2.0.3] - 2026-12-26

### Added
- `scout --models` (and `--models --all`) over `/tmp/diablet-scout.sock` (`GET /models`) so the main agent can inspect currently available models, context windows, vision, and discovered thinking levels without exposing URLs, IPs, or secrets. Local/private inference servers are probed live (`600 ms` timeout) so offline local models are automatically omitted.
- Updated `prompt.txt` and `prompt-b.txt` with `--thinking <level>` and `--models` flags for `scout` (+4 words, zero routing recipes).

## [2.0.2] - 2026-12-26

### Added
- Optional per-provider **Default thinking for new sessions** (`default_thinking_level`, default `Auto`) in Model Inventory (`models.json` + UI) so operators can set a preferred reasoning effort per provider without breaking non-thinking models.
- Optional **Scout thinking level** (`scout_thinking_level`, default `Auto`) next to **Scout Model** in Model Inventory, with automatic reset to `Auto` on incompatible model switches, plus `--thinking` / `-t` flag in `/usr/local/bin/scout` (and fixed short flags `-m`/`-p`/`-t`).

### Changed
- Raised default container `pids_limit` from `256` to `512` (configurable via `PIDS_LIMIT`) in `docker-compose.yml` and `docker-compose.lab.yml` so Chromium + parallel builds/tests (e.g. `go test -race`) do not exhaust thread limits.

## [2.0.1] - 2026-12-26

### Added
- Optional `EXTRA_APT_PACKAGES` build argument in `Dockerfile` (empty by default, zero overhead on standard builds) so operators can install local toolchains such as `golang-go gcc libc6-dev` via `docker-compose.override.yml` without freezing container rebuilds.
- Bilingual `EN / ES` UI toggle in `index.html`, Spanish [README.es.md](./README.es.md), live demo GIF, Linux-host requirement note, and usage disclaimer.

### Fixed
- Enable Z.ai (`https://api.z.ai`) `tool_stream: true` on Chat Completions tool calls so long tool argument writes stream incrementally and keep resetting the `LLM_IDLE_SECONDS` timer, with a decoupled fallback that retries without `tool_stream` while preserving `stream_options` (and skipping extra retries on context overflow).

## [2.0.0] - 2026-12-23

### Added
- Initial public release of Diablet v2.0.0 with zero external backend (`go.mod`) and frontend (`index.html`) code dependencies.
- Single universal `bash` tool with strict env allowlist, unprivileged `AGENT_UID:AGENT_GID` execution, process-group `STOP` (`SIGKILL`), bounded output logs, and editable JSONL working memory (`$DIABLET_MEMORY`) with `/compact` and automatic emergency context-overflow rescue.
- Shared live browser canvas (`Xvnc` + Openbox + Chromium CDP `:9222` + noVNC) behind an auth-stripping `/vnc/` reverse proxy, `/preview/<port>/` sandboxed mini-app viewer, and `DIABLET_IMAGE:` multimodal vision injection.
- Ephemeral Unix-native subagent (`scout`) over `/tmp/diablet-scout.sock` and `/api/scout` with `SO_PEERCRED` depth-1 recursion guard, dedicated worker model selection, and live viewer modal.
- OpenAI Chat Completions and native Responses API transports (KV-cache optimized), official **Sign in with ChatGPT** OAuth 2.0 PKCE, and dynamic thinking level discovery (`/props`, `/api/show`, `/models`) with automatic reset to `Auto`.
- Defense-in-depth `diablet-gate` sidecar (`scratch`, read-only, anti-SSRF/anti-DNS-rebinding egress proxy, `internal: true` isolated network), scoped device keys (`/api/devices`), async `/api/tasks`, Git checkpoints/undo/worktrees, `.toolbox/INDEX.md` + `/commands`, and optional Arize Phoenix tracing over a private write-only Unix socket.

[2.1.0]: https://github.com/shortestday/diablet/compare/v2.0.4...v2.1.0
[2.0.4]: https://github.com/shortestday/diablet/compare/v2.0.3...v2.0.4
[2.0.3]: https://github.com/shortestday/diablet/compare/v2.0.2...v2.0.3
[2.0.2]: https://github.com/shortestday/diablet/compare/v2.0.1...v2.0.2
[2.0.1]: https://github.com/shortestday/diablet/compare/v2.0.0...v2.0.1
[2.0.0]: https://github.com/shortestday/diablet/releases/tag/v2.0.0
