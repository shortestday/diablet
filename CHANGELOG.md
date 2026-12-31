# Changelog

All notable changes to Diablet are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and [Semantic Versioning](https://semver.org/).

## [2.3.0] - 2026-12-31

### Added
- **Opt-in BYO Speech-to-Text dictation (`audio.go`, `models.go`, `main.go`, `index.html`, `cmd/desktop/window_linux.c`):**
  - Configure any OpenAI-compatible `POST /v1/audio/transcriptions` endpoint (cloud or local over `ALLOWED_PRIVATE_UPSTREAMS`, e.g., self-hosted `tinyasr` or Whisper) in **Models** (`POST /api/models/stt`, `POST /api/audio/transcriptions`). STT credentials stay isolated in `/config/models.json` (`0600`) with origin pinning and are inaccessible to device keys and `bash`.
  - The composer microphone button stays hidden until STT is configured, inserts transcribed text at the cursor without auto-sending, flushes `MediaRecorder` chunks every `250 ms` with a Web Audio WAV fallback when `MediaRecorder` is unavailable, and grants audio-only microphone permission in `diablet-desktop`'s chat pane.
- **Android PWA Web Share Target and raster PNG icons (`auth.go`, `index.html`, `icons/icon-{192,512}.png`, `pwa_test.go`):**
  - Fixed the horizontal underscore gradient in `diabletIconSVG`, embedded `192×192` and `512×512` raster PNG icons (`//go:embed`), and added `share_target` (`POST multipart/form-data`) to `manifest.json`.
  - Implemented same-origin-checked `/sw.js` → IndexedDB (`diablet-share-v1`, 10-minute TTL) → `303 /?share=<id>` delivery (plus stateless `/share-target` fallback) that loads shared text, URLs, and files into the composer via `/api/upload` after authentication without auto-sending. *(On Android, install the PWA via Google Chrome so Android generates a WebAPK registered in the Share sheet.)*
- **UX polish and native desktop icon (`index.html`, `cmd/desktop/`, `install-desktop.sh`):**
  - Markdown links and bare `/preview/<port>/...` paths in chat messages open Canvas in one click while preserving inline and fenced code blocks.
  - Added a native move-session `<dialog>` in the sidebar to move sessions between projects via `PATCH /api/sessions/{id}` (refused with `409` while running and `403` for device keys).
  - Embedded `cmd/desktop/icon.png` directly into `diablet-desktop` (`gdk_pixbuf_loader` + `g_set_prgname("diablet-desktop")`) and installed `192×192` / `512×512` desktop icons via `./install-desktop.sh`.
- **GitHub Community Standards:** added `CODE_OF_CONDUCT.md` (Contributor Covenant v2.1), `.github/ISSUE_TEMPLATE/` forms (`bug_report.yml`, `feature_request.yml`, `config.yml` linking to private Security Advisories), and `.github/pull_request_template.md`.

### Fixed
- `sessions.go`: metadata-only `PATCH /api/sessions/{id}` updates (such as moving a session between projects) now preserve `UpdatedAt` instead of bumping old sessions to `"now"`.
- `index.html` (`loadMiniapp`): replace the preview `<iframe>` and assign `srcdoc` once before mounting to avoid a WebKitGTK race that could leave Canvas stuck on `"Loading miniapp…"`.

## [2.2.0] - 2026-12-30

### Added
- **Semantic browser snapshots (`@e1…@eN`) and opt-in typed tab control (`Control tab`)** across `diablet-desktop`, `bridge.go`, `internal/desktop/`, and `cmd/desktop-tab`:
  - `desktop-tab snapshot [--interactive] [--selector CSS] [--json]` works under read-only **Share tab: ON**, walking visible DOM + open Shadow DOM in WebKitGTK's isolated `"diablet-read"` script world (with an anchor script keeping the world alive across calls) and emitting compact semantic lines with sequential `[ref=eN]` identifiers and UTF-8-safe truncation.
  - New independent **`Control tab: OFF`** toggle in `GtkHeaderBar` (ember highlight on header button and `.diablet-nav` when active) enabling typed physical browser actions over `POST /desktop-tab/act` on `/tmp/diablet-scout.sock`: `click`, `fill` (supports `--stdin` and native prototype setters for React/controlled inputs), `select`, `check`/`uncheck` (including ARIA toggles with `::before` overlays), `press`, `scroll`, `goto` (`http(s)://` only), `back`, `reload`, and `wait`, with `pagehide` settlement for navigating clicks.
  - Strict safety boundaries: **zero arbitrary JS `eval`**, `<input type="password">` redacted as `[REDACTED]` in snapshots and refused (`403 password_refused`) on `fill`, `<input type="file">` (and labels targeting file inputs) refused (`422`), `stale_ref` (`409`) after DOM removal/navigation, server-generated request IDs, dual-sided `desktop.Validate` + `DisallowUnknownFields()`, immediate mid-flight cancellation via `GCancellable`, and automatic **Control tab → OFF** on tab switch (including popups), closing the active tab, hiding the browser panel, disabling `Share tab`, or SSE stream replacement.
  - Self-contained Chromium CDP regression suite (`cmd/desktop/test_dom_engine.py`) and embedded `cmd/desktop/dom_engine.js` (`//go:embed`, zero external dependencies).
- **Failed-turn retry without re-running completed commands (`main.go`, `sessions.go`, `memory.go`, `turns.go`, `index.html`):**
  - `POST /api/chat` `continue_from` now resumes either an active pause or a failed last turn (`last_turn.state == "error"`), reusing `#pauseBar` in `index.html` as **Try again / Reintentar** without duplicating the user message or re-executing completed `bash` calls (including across reloads and model/provider switches).
  - Protected by a SHA-256 `ResumeHash` over the session JSONL and `$DIABLET_MEMORY` (`O_NOFOLLOW|O_NONBLOCK`, catching same-size replacements) and `completeHistoryLen`, automatically invalidating stale continuations on Undo (`/memory/restore`), manual memory edits/pruning, or `/compact` while keeping `continue_from` forbidden (`403`) for device keys.
- **Explicit host lifecycle tooling (zero auto-updaters, zero dependencies):**
  - `./update.sh`: explicit updater preserving `.env`, `config/`, `workspace/`, `projects/`, and `docker-compose.override.yml`, saving `:rollback` Docker images (`--rollback` to restore), supporting `--tag <vX.Y.Z>`, `--no-pull`, and `--desktop`, waiting on `/api/auth/status`, and running `./scripts/verify_isolation.sh`.
  - `./install-desktop.sh`: standalone Linux desktop client installer/updater (no Docker or `sudo` required, atomic install to `~/.local/bin/diablet-desktop`, freedesktop `.desktop` launcher, and automatic distro header install hints for Debian/Ubuntu/Pop!_OS, Fedora, Arch, and openSUSE).
  - `./scripts/diablet`: host CLI wrapper automatically symlinked at `~/.local/bin/diablet` by `./install.sh` (`diablet install`, `install-desktop`, `update`, `rollback`, `key`, `verify`, `status`, `logs`).

### Fixed
- **Non-retryable provider errors (`turns.go`, `media.go`):** `isContextOverflowErr` now recognizes explicit context-overflow bodies on HTTP `500`/`502` (leaving generic `500`/`502` gateway errors retryable), and `retryDelay` stops automatic retries immediately—even when `Retry-After` is present—on context-overflow `502`/`503` responses and permanent billing/quota errors (`credit_balance_exhausted`, `insufficient_quota`, `insufficient_balance`, `billing_hard_limit_reached`, `subscription_sharing_usage_limit_exceeded`).
- Updated `cmd/desktop` SSE scanner buffer to `512 KiB` (`MaxRequest`) for large escaped `fill` payloads and serialized DOM dispatch off the SSE read loop so long `wait` calls never delay stream replacement or permission revocation.
- Updated CI (`.github/workflows/ci.yml`) and `AGENTS.md` to test `./internal/desktop` and syntax-check `update.sh`, `install-desktop.sh`, and `scripts/diablet`.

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

[2.3.0]: https://github.com/shortestday/diablet/compare/v2.2.0...v2.3.0
[2.2.0]: https://github.com/shortestday/diablet/compare/v2.1.0...v2.2.0
[2.1.0]: https://github.com/shortestday/diablet/compare/v2.0.4...v2.1.0
[2.0.4]: https://github.com/shortestday/diablet/compare/v2.0.3...v2.0.4
[2.0.3]: https://github.com/shortestday/diablet/compare/v2.0.2...v2.0.3
[2.0.2]: https://github.com/shortestday/diablet/compare/v2.0.1...v2.0.2
[2.0.1]: https://github.com/shortestday/diablet/compare/v2.0.0...v2.0.1
[2.0.0]: https://github.com/shortestday/diablet/releases/tag/v2.0.0
