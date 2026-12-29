# Diablet — Architecture & Technical Specification

## 1. Philosophy & Design Principles

**Diablet** is a zero-dependency, "mutant software" agent development environment guided by **[The Bitter Lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html)** (Rich Sutton) and **[FreeHand](https://github.com/microsoft/FreeHand)** (Microsoft Research):

- **Zero agent frameworks:** no LangChain, no multi-agent orchestrators, no 25-tool schemas bloating every prompt.
- **One universal tool (`bash`):** configurable `timeout_seconds` (default 60s, max 3600s). If the model needs a parser, scraper, dashboard, or process monitor, it writes and runs one.
- **Transparent, editable JSONL memory:** visible chat history lives in `/workspace/.diablet/sessions/<id>.jsonl`; the model's editable working copy lives in `$DIABLET_MEMORY` (`/workspace/.diablet/memory/<id>.jsonl`), re-read between steps.
- **Minimal physics prompt (~170 words):** `prompt.txt` describes only the physical laws of the container (`bash`, `$WORKSPACE`, Chromium CDP `:9222`, `DIABLET_IMAGE:`, `scout`). No behavioral sermons or rigid recipes.
- **Mutant software & `.toolbox/`:** Canvas displays local mini-apps via `/preview/<port>/`; genuinely reusable environment plumbing persists in `/workspace/.toolbox/` and is curated via real observability traces rather than silent auto-promotion.
- **Deterministic, non-interactive security:** zero per-command confirmation modals. Freedom inside the sandbox; hard OS/network isolation outside it.

---

## 2. Non-Negotiable Technical Rules

1. **0 external backend dependencies:** pure Go stdlib (`go.mod` contains zero `require` lines).
2. **0 external frontend dependencies:** single `index.html` using native HTML, CSS, JS, SSE, `<dialog>`, and PWA APIs.
3. **Secret isolation:** `bash` and headless Chromium run as unprivileged `AGENT_UID:AGENT_GID` with a clean env allowlist (`env -i` / `isolatedBashEnv`). They can never read `/config` (`root:root 0700/0600`) or parent secrets (`API_KEY`, `DIABLET_AUTH_TOKEN`, `PHOENIX_URL`).
4. **BYOK + open protocols:** supports OpenAI-compatible `/v1/chat/completions` and OpenAI `/v1/responses` (with API keys or official *Sign in with ChatGPT* OAuth PKCE).

---

## 3. Repository & Runtime Layout

```text
diablet/
├── README.md                    # Quick start, threat model, server setup, workflows
├── README.es.md                 # Spanish README
├── CHANGELOG.md                 # Release history (Keep a Changelog)
├── ARCHITECTURE.md              # This specification
├── BENCHMARKS.md                # Empirical SOTA, cache, rescue, and scout results
├── SECURITY.md                  # Threat model, isolation boundaries, vulnerability reporting
├── CONTRIBUTING.md              # Contribution policy and Bitter Lesson invariants
├── AGENTS.md                    # Contributor & Bitter Lesson governance rules
├── LICENSE                      # MIT License
├── .github/workflows/ci.yml     # Zero-dependency Go/Python/Compose CI verification
├── install.sh                   # Local no-sudo installer (127.0.0.1)
├── .env.example                 # Environment template (no secrets or personal IPs)
├── go.mod                       # Pure Go stdlib (0 dependencies)
├── main.go                      # HTTP server, chat loop, Chat Completions SSE, bash runner, /preview/ proxy
├── responses.go                 # Native OpenAI Responses API transport (KV-cache optimized)
├── oauth.go                     # Official Sign in with ChatGPT OAuth 2.0 PKCE + token rotation
├── auth.go                      # Master key, 90d HMAC-SHA256 cookie, PWA
├── devices.go                   # Revocable scoped device keys (chat / tasks)
├── tasks.go                     # Async /api/tasks engine over scout
├── models.go                    # Provider inventory, /props + /api/show + /models discovery, thinking caps
├── sessions.go                  # Projects, JSONL sessions, Ctrl+K search, /compact, emergency rescue, Fork
├── git.go                       # Read-only Git diff viewer, manual checkpoints, per-file Undo, worktrees
├── transfer.go                  # Portable session JSON export/import with deduplicated images
├── media.go                     # DIABLET_IMAGE: protocol, /api/media/, multimodal injection, /api/upload
├── turns.go                     # Decoupled turn execution, SSE replay cursor, budgets, live intervention
├── memory.go                    # Editable $DIABLET_MEMORY JSONL, validation, last-good recovery
├── resources.go                 # Step resource meter, context inspector, usage stats, .toolbox/ & /commands
├── output.go                    # Bounded bash output logging (64 KiB inline preview, 8 MiB on disk)
├── storage.go                   # Safe unreferenced file review & cleanup
├── scout.go                     # Ephemeral /api/scout engine, Unix socket, SO_PEERCRED guard, SSE viewer
├── bridge.go                    # Opt-in read-only desktop SSE/POST bridge (/api/desktop/* + /desktop-tab)
├── tracer.go                    # Optional fire-and-forget Arize Phoenix REST tracer (no-op when disabled)
├── internal/desktop/            # Shared bridge protocol & AF_UNIX socket transport
├── cmd/
│   ├── gate/main.go             # Scratch ingress/egress sidecar (anti-SSRF, anti-DNS-rebinding, Phoenix sock)
│   ├── scout/main.go            # /usr/local/bin/scout CLI over AF_UNIX (0 deps)
│   ├── desktop-tab/main.go      # /usr/local/bin/desktop-tab read-only browser tab CLI over AF_UNIX (0 deps)
│   ├── desktop-term/main.go     # /usr/local/bin/desktop-term read-only terminal CLI over AF_UNIX (0 deps)
│   └── desktop/                 # Optional Linux GTK3 + WebKitGTK 4.1 + VTE 2.91 native desktop client
├── index.html                   # Complete native UI (Obsidian & Ember theme, split canvas, modals, PWA)
├── prompt.txt                   # Normal mode physical environment prompt
├── prompt-b.txt                 # Intense mode prompt (+2 lines of adaptive exploration)
├── Dockerfile                   # Debian slim + headless Chromium + Go binaries
├── Dockerfile.gate              # Scratch container for diablet-gate (UID/GID 65534, read-only)
├── docker-compose.yml           # Production stack (diablet_isolated internal + diablet_egress + optional phoenix)
├── docker-compose.lab.yml       # Ephemeral benchmark/test stack (strips OAuth refresh_token from seed)
├── start.sh                     # Container entrypoint (UID alignment, auth.token, env -i headless Chromium)
├── scripts/
│   ├── verify_isolation.sh      # 9-check read-only isolation audit for live containers
│   ├── workspace_snapshot.py    # Offline tar.gz workspace backup & CRC-verified restore
│   ├── diablet_task.py          # Stdlib CLI client for /api/tasks (stdin/stdout, cron-friendly)
│   ├── diablet.crontab.example  # flock-guarded cron example
│   └── migrate_v2_workspace.py  # Idempotent v1 -> v2 workspace & models.json migrator
├── eval/                        # Reproducible 6-task SOTA suite, Phoenix runner, and lab.sh harness
├── config/                      # Runtime secrets (root:root 0700, git-ignored, outside /workspace)
│   ├── auth.token               # 32-byte hex master key (0600)
│   ├── models.json              # Provider inventory, API keys, OAuth tokens, favorites, scout model (0600)
│   └── devices.json             # HMAC-verified scoped device registry (0600)
├── projects/                    # Default host mount for /projects (git-ignored)
└── workspace/                   # Persistent agent workspace (AGENT_UID:AGENT_GID, git-ignored)
    ├── work/                    # Default scratch & project workspace
    ├── uploads/                 # Raw user uploads (+ button and Ctrl+V)
    ├── .toolbox/                # Persistent user/agent tools, INDEX.md, and commands/*.md
    └── .diablet/
        ├── chromium/            # Persistent Chromium user profile
        ├── media/               # Saved DIABLET_IMAGE: captures
        ├── memory/              # Editable per-session working memory ($DIABLET_MEMORY)
        ├── outputs/             # Full bash outputs (>64 KiB, capped at 8 MiB each)
        ├── checkpoints/         # Per-project auxiliary Git checkpoint repos
        ├── scouts/              # Rotated JSONL traces of last 20 scout runs
        └── sessions/
            ├── index.json       # Session metadata & active turn state
            ├── <session_id>.jsonl # Server-owned visible chat log
            ├── archive/         # Full backups written before /compact
            └── state/           # 0700 root:root: last-good memory, last payload, usage ledger
```

---

## 4. Security Architecture (Defense in Depth)

### 4.1 Network Isolation (`diablet-gate`)
- **`diablet_isolated` (`internal: true`):** `diablet` has no published ports and no direct default route. `dns_search: ["."]` prevents leaking host/Tailnet search domains into `/etc/resolv.conf`.
- **`diablet-gate` (`scratch`, `USER 65534:65534`, `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`):**
  - **Ingress (`127.0.0.1:${DIABLET_PORT}:8080` → `http://diablet:8080`):** unbuffered SSE (`FlushInterval: -1`), preserving `Host`, `Origin`, and `X-Forwarded-Proto`.
  - **Egress (`:3128`, HTTP & HTTPS `CONNECT`):** resolves DNS before connecting, rejects **all** non-public IP ranges (`0.0.0.0/8`, `10/8`, `100.64/10` CGNAT/Tailscale, `127/8`, `169.254/16` metadata, `172.16/12`, `192.168/16`, multicast, `::1`, `fc00::/7`, `fe80::/10`, and IPv4-mapped IPv6 equivalents), dials the validated IP directly (anti-DNS-rebinding), and logs `[BLOCKED]`.
  - **`ALLOWED_PRIVATE_UPSTREAMS`:** empty by default; exact comma-separated `host:port` allowlist for explicitly authorized local LLM servers.

### 4.2 Process, Filesystem & HTTP Isolation
- **Privilege drop in `diablet`:** `cap_drop: [ALL]`, `cap_add: [SETUID, SETGID, CHOWN, FOWNER, DAC_OVERRIDE, KILL]`, `no-new-privileges:true`, `init: true`, `pids_limit: 512`, `mem_limit`, `cpus`. Fails closed on startup if running as `root` with missing, zero, or reserved (`65534`) `AGENT_UID`/`AGENT_GID`.
- **`start.sh`:** aligns user `agent` to `AGENT_UID:AGENT_GID`, locks `/config` (`0700 root:root`), keeps `/workspace`, `/workspace/.diablet`, `sessions/`, and `scouts/` owned by `root:root` while delegating only explicit agent leaf dirs (`work/`, `uploads/`, `.toolbox/`, `memory/`, `outputs/`, `media/`, `chromium/`, `checkpoints/`), unsets `DIABLET_AUTH_TOKEN`, and starts headless Chromium (CDP on `127.0.0.1:9222` only, using `HTTP_PROXY`) via `env -i` + `setpriv --clear-groups` with logs opened after privilege drop. Avoid signing into personal accounts in the agent’s Chromium profile.
- **Anchored file reads & descriptor ownership:** `AGENTS.md`, `DIABLET.md`, `.toolbox/INDEX.md`, `.toolbox/commands/*.md`, and `.diablet/media/*` are opened via component-wise `syscall.Openat` + `O_NOFOLLOW|O_NONBLOCK` with regular-file and agent-readability checks; created files bind ownership on open FDs (`f.Chown`) before closing.
- **`bash` runner:** executes under `syscall.Credential{Uid, Gid, Groups: [Gid]}` with `Setpgid: true` so `STOP` kills the entire process group (`syscall.Kill(-pid, SIGKILL)`). Uses an explicit env allowlist (`PATH`, `HOME`, `PWD`, `WORKSPACE`, `PROJECT_DIR`, `DIABLET_MEMORY`, `HTTP_PROXY`/`HTTPS_PROXY`, etc.).
- **Authentication (`auth.go`):** 32-byte master key in `/config/auth.token` (`0600`), 90-day HMAC-SHA256 `diablet_session` cookie (`HttpOnly`, `SameSite=Strict`, `Secure` on HTTPS), and constant-time comparison + 400ms failure delay. Even `agent` curling `127.0.0.1:8080/api/*` receives `401`.
- **Credential origin pinning (`models.go`):** saved API keys are reused during probe/edit only when scheme, host, and effective port match; provider HTTP redirects across origins are rejected.

---

## 5. Inference Transports, KV-Cache & Dynamic Thinking Discovery

### 5.1 OpenAI Chat Completions & Responses API
- **`chat_completions` (`main.go`):** streams SSE (`delta.content`, `delta.reasoning_content`, `delta.reasoning`, `delta.tool_calls`), tracks `cached_tokens` / `cache_read_input_tokens`, and retries transient `408/429/502/503/504` errors before partial output.
- **`responses` (`responses.go` + `oauth.go`):** native `POST /v1/responses` (`stream: true`, `store: false`) supporting both API keys and official **Sign in with ChatGPT** OAuth 2.0 PKCE (`dynamic_agent_client`, automatic token rotation under mutex, `401` single retry, `/oauth/revoke`).
  - **KV-cache affinity design:** deterministic Go `struct` payload placing `model`, `stream`, `store`, and `prompt_cache_key` (<=64 chars) first; `session-id` / `thread-id` headers + passive per-turn `x-codex-turn-state` echo; static system prompt sent in `input[0]` (`role: "developer"`); ephemeral step resource meter sent in `instructions` so `input` stays 100% append-only (`91.9–93.1%` follow-up hit rate on `gpt-6.3-astra`).

### 5.2 Dynamic Thinking Discovery (Zero Model Tables)
`models.go` discovers real server reasoning capabilities with zero hardcoded model tables:
- **`llama-server` (`GET /props`):** reads `chat_template_caps` (`supports_reasoning_effort`, `reasoning_effort_levels`, `reasoning_effort_rejected`) alongside `n_ctx` and `modalities.vision`.
- **`OpenAI` / `OpenRouter` / `LM Studio` (`GET /models`):** reads `supported_reasoning_levels`, `supported_parameters` (`reasoning`/`reasoning_effort`/`include_reasoning`), and `reasoning.allowed_options`.
- **`Ollama` (`POST /api/show`):** local/private fallback for the active model only (1 request max), reading `capabilities` (`vision`, `thinking`), `thinking.values` (tiered strings or `[false, true]`), and `*.context_length`.
- **Opaque servers (`vLLM`, `SGLang`, `Z.ai`, etc.):** when no metadata is declared, Diablet defaults to `Auto` (omitting `reasoning_effort` on the wire) and exposes standard `reasoning_effort` levels (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`).
- **Auto-reset on switch:** switching a session to a model that does not support its current `thinking_level` automatically resets the session to `Auto` (`""`) on both server (`PATCH /api/sessions/{id}`) and UI, avoiding silent wire clamping while preventing stale `HTTP 400` errors.

---

## 6. Turn Continuity, Memory, Vision & Subagents

### 6.1 Decoupled Turns & Recovery (`turns.go`, `memory.go`, `sessions.go`)
- Up to **3 concurrent sessions** run in background goroutines decoupled from browser tabs (`activeRuns map[string]*ActiveRun`).
- Each run keeps a bounded SSE replay window (32,768 events / 4 MiB) served via `GET /api/sessions/{id}/stream?run_id=…&after=N` (`Last-Event-ID` supported).
- Per-session `RWMutex` + incremental visible JSONL byte-offset cursor (`sessions.go`) prevents lock contention while always content-checking `$DIABLET_MEMORY`.
- **Budgets & Pauses:** `CHAT_MAX_STEPS`, `CHAT_MAX_SECONDS`, `CHAT_MAX_TOKENS`, `CHAT_MAX_COST_USD`. Exhaustion or server restart puts the session in `paused`/`interrupted` state resumable once via `continue_from`.
- **Live Intervention:** `POST`/`DELETE /api/sessions/{id}/intervention` queues one literal steering message injected before the next model step without interrupting running commands.
- **Compaction & Emergency Rescue:** `/compact` archives the full history to `.diablet/sessions/archive/` and synthesizes a dense handoff while keeping recent `assistant+tool` pairs intact. If an LLM call returns a context-overflow error, Diablet runs a guarded emergency compaction on `$DIABLET_MEMORY` while leaving the visible chat and Undo intact.
- **Per-session `no_trace` & Deep Purge (`DELETE /api/sessions/{id}?purge=1`):** sessions can toggle `no_trace` (inherited on `/fork` and propagated to child `scout` runs via `SO_PEERCRED`) to skip Arize Phoenix spans and `.diablet/scouts/` disk logs; deleting with `?purge=1` while idle removes that session's exclusive backups, bash logs, images, uploads, and scout logs immediately (bypassing the 30-day storage retention window) while preserving any artifact referenced by another session or fork.

### 6.2 Real Vision (`media.go`)
- Scans `bash` output for `DIABLET_IMAGE:<path>` **before** applying the 64 KiB inline preview cap (max 4 images/command, 5 MiB/file).
- Resolves symlinks (`filepath.EvalSymlinks`), blocks sensitive roots (`/config`, `/etc`, `/root`, `/proc`), checks agent read permissions and real MIME magic bytes (`png`/`jpeg`/`webp`/`gif`), copies into `.diablet/media/`, and injects base64 only for the current and previous user turns. Explicit provider vision rejections retry text-only with a `vision_warning`.

### 6.3 Browsing and local previews
- The agent drives headless Chromium over loopback CDP. The user can browse interactively in [diablet-desktop](./cmd/desktop/README.md); `desktop-tab` provides read-only access to the active tab only while sharing is enabled.
- Canvas starts closed. Desktop users can open a resizable split pane (Chat + local preview); mobile (`<= 860px`) toggles full-screen Chat ↔ Canvas without unmounting the iframe.
- `/preview/{port}/…` proxies authenticated `GET`/`HEAD`/`POST` requests to container loopback mini-apps (`1024..65535`, excluding the configured server port, `8080`, and `9222`) inside a `sandbox="allow-scripts"` opaque-origin iframe so Diablet's auth cookie never enters mini-app JS.

### 6.4 Ephemeral Subagent (`scout.go`, `cmd/scout/main.go`)
- Runs the same `prompt.txt` + `bash` loop (max 15 steps, 300s default / 900s max timeout, optional `SCOUT_MAX_TIMEOUT_SEC` up to 3600s, max 2 concurrent runs) without modifying main sessions.
- Exposed over HTTP (`/api/scout`, `/api/scout/runs`, `/api/scout/runs/{id}/stream`, `/api/scout/runs/{id}/stop`) and Unix socket (`/tmp/diablet-scout.sock` `0660 root:AGENT_GID`) for `/usr/local/bin/scout`.
- **Best-effort depth-1 recursion guard:** reads client `PID` via `SO_PEERCRED` and walks `/proc/<pid>/stat` `PPID` chain up to PID 1, blocking direct descendants of an active `scout` worker even if environment variables are cleared (note: detached/reparented background processes lose PPID lineage; the hard `scoutMaxConcurrent = 2` ceiling still applies).

### 6.5 Scoped Access & Tasks (`devices.go`, `tasks.go`, `git.go`, `transfer.go`)
- **Device keys (`/api/devices`):** HMAC-SHA256-bound to the master key, scoped at the API layer to `chat` or `tasks` and a single project, revocable individually (canceling active runs). Because `bash` runs in a single shared `AGENT_UID` execution domain, device keys are intended for a single operator's tools/clients—not multi-tenant isolation.
- **Tasks (`/api/tasks`):** async queue over `scout` for external scripts and cron (`scripts/diablet_task.py`).
- **Git & Recovery (`/api/git`, `/api/git/checkpoint`, `/api/sessions/{id}/export`, `/api/sessions/import`):** read-only diff viewer, isolated auxiliary checkpoint repos in `.diablet/checkpoints/`, conflict-checked per-file Undo, fork-to-worktree, portable session JSON export/import, and offline host snapshots (`scripts/workspace_snapshot.py`).

### 6.6 Optional Arize Phoenix Observability (`tracer.go`)
- Zero-dependency REST span exporter (`POST /v1/projects/{project}/spans`, 3s fire-and-forget timeout, pure no-op if `PHOENIX_URL=""`).
- Emits `diablet.turn`, `llm.call` (tokens + `cache_read` + thinking), `bash`, and linked child `diablet.scout` trees (parent `trace_id`/`span_id` correlated via `SO_PEERCRED` without exposing trace vars to `agent`).
- In Docker, `diablet-gate` exposes `/run/gate/phoenix.sock` (`0600` in `0700 65534:65534` `gate_ipc` volume) forwarding **only** `POST /v1/projects/<name>/spans` to `phoenix:6006` (`GET`/`DELETE`/traversal return `403`), keeping Phoenix safely isolated even when always-on.
