# Diablet

**English** · [Español](./README.es.md)

**A self-hosted AI coding workspace with zero external code dependencies.** Pure Go stdlib + one native `index.html`, packaged in Docker with headless Chromium. Give any frontier or local LLM **one universal tool (`bash`)**, **transparent editable JSONL memory**, **local mini-app previews** on desktop or phone, and a **hardened egress ring**—inspired by **[The Bitter Lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html)** (Rich Sutton) and **[Microsoft Research's FreeHand](https://github.com/microsoft/FreeHand)**.

<p align="center">
  <img src="./docs/hero-v2.1.png" alt="Diablet v2.1.0: zero-dependency self-hosted AI coding workspace with optional native Linux GTK3, WebKitGTK, and VTE desktop client" width="100%">
</p>

- **0 backend dependencies:** pure Go standard library (`go.mod` has zero `require` entries); all 5 server and CLI binaries compile statically with `CGO_ENABLED=0`. *(The optional Linux desktop wrapper in `cmd/desktop` links only signed OS-native GTK3, WebKitGTK 4.1, and VTE 2.91 libraries.)*
- **0 frontend dependencies:** one self-contained `index.html` with native HTML, CSS, JS, SSE, `<dialog>`, and PWA support.
- **1 universal tool (`bash`):** configurable timeouts (`timeout_seconds`), strict env allowlist (never inherits API keys or master tokens), running as unprivileged `AGENT_UID:AGENT_GID`.
- **Browsing, local previews & optional desktop client:** the agent controls headless Chromium via CDP (`127.0.0.1:9222`). Open Canvas to preview a local app at `/preview/<port>/` on desktop or mobile. For interactive browsing and local/SSH VTE terminal tabs alongside the chat, use the optional [diablet-desktop](./cmd/desktop/README.md) Linux client (with bookmarks, `Ctrl+V` screenshot paste, and live `⚙` terminal presets); `desktop-tab` and `desktop-term` can read only the single active tab when you explicitly toggle sharing ON (strictly read-only).
- **Real vision from `bash` (`DIABLET_IMAGE:`):** printing `DIABLET_IMAGE:/path/to/shot.png` saves the image to `$WORKSPACE/.diablet/media/`, displays a thumbnail + lightbox in the chat, and injects it visually into multimodal models.
- **Editable working memory & resilient context:** visible chat lives in `$WORKSPACE/.diablet/sessions/<id>.jsonl`; the model's editable working copy lives in `$DIABLET_MEMORY`. Includes `/compact`, automatic emergency rescue on context overflow, and a live Context / Usage / Files / Git / Keys inspector.
- **Ephemeral subagent (`scout`):** Unix-native subagent CLI (`/usr/local/bin/scout` over `/tmp/diablet-scout.sock`) and HTTP API (`/api/scout`) with best-effort depth-1 recursion guard (`SO_PEERCRED` + `/proc/<pid>/stat`), hard 2-concurrent ceiling, live viewer modal, and dedicated worker model selection.
- **Any provider, dynamic thinking discovery:** works with OpenAI (Chat Completions, Responses API, and official **Sign in with ChatGPT** OAuth), OpenRouter, Z.ai, `llama-server`, [Tintero](https://github.com/GodGMN/tintero), Ollama, vLLM, SGLang, LM Studio, and any OpenAI-compatible server. Automatically discovers reasoning effort levels from `/props`, `/api/show`, and `/models` with automatic reset to `Auto` on incompatible model switches.
- **Hardened by default (`diablet-gate`):** two-network isolation (`internal: true` for `diablet`), scratch-based anti-SSRF/anti-DNS-rebinding egress proxy blocking LAN/Tailnet/metadata ranges (`ALLOWED_PRIVATE_UPSTREAMS` empty by default), `cap_drop: [ALL]`, `no-new-privileges`, `0700 root:root` `/config` (`0600` secret files), and HMAC-SHA256 cookie auth.
- **Optional zero-overhead observability:** plug in [Arize Phoenix](https://github.com/Arize-ai/phoenix) over a private, write-only `0700`/`0600` Unix socket (`/run/gate/phoenix.sock`) with zero overhead when disabled, plus a per-session **No trace** toggle (skips Phoenix spans when enabled and skips `.diablet/scouts/` disk logs) and per-session **deep purge** (`?purge=1`).

See [ARCHITECTURE.md](./ARCHITECTURE.md) for the technical specification, [SECURITY.md](./SECURITY.md) for the full threat model, [BENCHMARKS.md](./BENCHMARKS.md) for measured SOTA, KV-cache, context-rescue, and subagent results, and [CHANGELOG.md](./CHANGELOG.md) for release history.

---

## Quick Start (Local, Linux host, no `sudo`)

- **Supported host:** **Linux only** (Docker Engine + Docker Compose v2, plus Python 3 or `realpath -m` to validate mount paths; seeding `/help` requires Python 3). macOS/Windows Docker Desktop and WSL2 hosts are currently unsupported due to bind-mount UID/permission semantics.
- **Supported clients:** any browser or PWA device (Linux, macOS, Windows, Android, iOS), or the optional native Linux client [diablet-desktop](./cmd/desktop/README.md) *(recommended on Linux desktop; works identically against local `http://127.0.0.1:8080` or a remote Tailscale server)*.

> [!WARNING]
> **Use at your own risk.** Diablet gives an LLM autonomous `bash` execution inside a container with public Internet egress and **no per-command confirmation prompts**. Review the [Security & Threat Model](#security--threat-model) and [SECURITY.md](./SECURITY.md) before mounting real repositories, allowlisting local endpoints, or spending API budget. Provided *as-is* under the [MIT License](./LICENSE) without warranty; you are solely responsible for what you mount, allowlist, and run.

```bash
git clone https://github.com/shortestday/diablet.git
cd diablet
./install.sh
```

`./install.sh` automatically:
1. Creates `.env` from `.env.example` with your `UID:GID` and a loopback port (default `8080`). Flags (`--port`, `--workspace`, `--config`, `--projects`) override exported settings, which override `.env`. The installer passes the validated, non-overlapping absolute paths to Compose. Only explicit flags persist overrides in `.env`.
2. Creates your host workspace, config (`0700`), and projects directories, and on a fresh workspace seeds an optional `/help` command (0 fixed tokens in the system prompt) backed by read-only `/app/docs/`.
3. Builds and starts `diablet` + `diablet-gate` bound strictly to `127.0.0.1`.
4. Prints the exact local URL and your auto-generated master key.

Open the **Local URL** printed by `./install.sh` (typically `http://127.0.0.1:8080`), unlock with the master key, and click the gear icon (**Models**) to configure your provider(s) or connect **Sign in with ChatGPT (OAuth)**. You can also type `/help <question>` to ask your model about Diablet using the container's local `/app/docs/`.

> **Re-reading or rotating the master key**
>
> The master key (`/config/auth.token`) **never expires**; browser sessions use a **90-day** `HttpOnly` HMAC cookie (`diablet_session`). When a browser cookie expires, simply re-unlock with your existing master key. Rotate the master key anytime to immediately revoke all active browser cookies and device keys (your chats, workspace, models, and ChatGPT OAuth stay intact):
>
> ```bash
> # Read current master key (no sudo required)
> docker exec diablet cat /config/auth.token
>
> # Rotate master key (invalidates existing cookies and device keys)
> # Clear DIABLET_AUTH_TOKEN in .env and remove any shell override first.
> unset DIABLET_AUTH_TOKEN
> docker exec diablet python3 -c 'import secrets, pathlib; pathlib.Path("/config/auth.token").write_text(secrets.token_hex(32) + "\n")' &&
>   docker compose up -d --force-recreate diablet &&
>   docker exec diablet cat /config/auth.token
> ```

### Updating & Host CLI

`./install.sh` symlinks `~/.local/bin/diablet` (pointing to `./scripts/diablet`, no `sudo`) so you can manage Diablet from any directory. Updates are always explicit (no background auto-updater) and preserve `.env`, `config/` (master key, models, OAuth), `workspace/` (sessions, `.toolbox/`, `work/`), `projects/`, and `docker-compose.override.yml`:

```bash
# Pull latest main, save :rollback images, rebuild, and verify isolation (9/9)
diablet update          # equivalent to ./update.sh

# Pin a specific release tag, or rebuild the optional Linux desktop client too
diablet update --tag v2.3.0
diablet update --desktop

# Restore the previous Docker image(s) if anything goes wrong
diablet rollback        # equivalent to ./update.sh --rollback

# Day-to-day helpers
diablet key             # print master key
diablet verify          # run 9-check isolation audit
diablet status          # docker compose ps
diablet logs            # follow container logs
```

---

## Server Deployment (Tailscale HTTPS + Mobile PWA)

Diablet always binds to `127.0.0.1` (never `0.0.0.0`) with `restart: unless-stopped`. To access it securely from your laptop and phone with automatic TLS certificates and zero open public ports:

```bash
# Standard HTTPS (:443 on your Tailnet)
tailscale serve --bg http://127.0.0.1:8080

# Or on a dedicated HTTPS port if :443 is already in use
tailscale serve --bg --https=8445 http://127.0.0.1:8080
```

### Connecting Local LLM Servers (llama-server, Tintero, Ollama, vLLM, LM Studio)

Because `diablet` runs on an isolated `internal: true` Docker network, private LAN and Tailscale IPs are blocked with `HTTP 403` by default. To allow a specific local inference server, add its exact `host:port` to `ALLOWED_PRIVATE_UPSTREAMS` in `.env` and recreate `diablet-gate`:

```bash
# Example: Ollama on the Docker host or llama-server/vLLM over Tailscale
ALLOWED_PRIVATE_UPSTREAMS=host.docker.internal:11434,100.64.0.10:8001
docker compose up -d diablet-gate
```

### Optional Local Toolchains (`EXTRA_APT_PACKAGES`)

The default image stays lean (`bash`, `python3`, `git`, `jq`, `curl`, Chromium). If you regularly build or test projects in another language inside Diablet (e.g., Go with `-race`, Node, or C/C++), pass Debian packages via the optional `EXTRA_APT_PACKAGES` build arg in a git-ignored `docker-compose.override.yml` so rebuilds stay automatic:

```yaml
services:
  diablet:
    build:
      context: .
      args:
        EXTRA_APT_PACKAGES: "golang-go gcc libc6-dev"
```

Then rebuild only `diablet` with `docker compose up -d --build diablet`. Leaving `EXTRA_APT_PACKAGES` empty adds zero packages to the image.

### Native Linux Desktop Client (Optional, Recommended on Linux)

You do **not** need the desktop client to use Diablet—a browser or PWA already gives you the full core workspace. If you work on a Linux desktop, compiling the optional native GTK3 + WebKitGTK 4.1 + VTE 2.91 client (`0` Electron, `0` Go module deps) gives you an isolated side-by-side browser (bookmarks, DevTools `F12`, `Ctrl+scroll` zoom, `Share tab` read-only text/screenshot/`snapshot` bridge, plus opt-in `Control tab: OFF` typed actions on `@eN` refs that auto-reset on tab switch/close/hide), local/SSH VTE terminal tabs with live `⚙` presets (`Share term` read-only bridge), `Ctrl+V` chat screenshot paste, and native desktop turn alerts. It connects identically to a local instance (`http://127.0.0.1:8080`) or a remote server (`https://…`).

See [cmd/desktop/README.md](./cmd/desktop/README.md) for OS library install commands on **Debian / Ubuntu / Pop!_OS / Mint**, **Fedora**, **Arch / CachyOS / Manjaro**, and **openSUSE**, then install or update the desktop client standalone (no Docker or `sudo` required) with:

```bash
./install-desktop.sh      # installs ~/.local/bin/diablet-desktop + desktop launcher
```

### Install as a Desktop / Mobile App (PWA)

Open your Tailscale HTTPS URL (or `http://127.0.0.1:8080`):
- **Chrome / Brave / Edge:** click the install icon in the address bar.
- **Safari (iOS / macOS):** *Share → Add to Home Screen / Add to Dock*.

On screens `<= 860px`, Diablet starts directly in chat view with full-screen Chat ↔ Canvas switching, optional browser notifications while connected, **Android Web Share Target** support (install the PWA via **Google Chrome** on Android to share photos, text, or URLs straight from Android's Share sheet into the composer), optional **BYO Speech-to-Text** dictation (configure any OpenAI-compatible `/v1/audio/transcriptions` endpoint—cloud or local over `ALLOWED_PRIVATE_UPSTREAMS`—in **Models**; the mic button stays hidden until configured; *on Linux desktop, Bluetooth headsets in A2DP audio mode do not expose a mic, so a dedicated USB/USB-C mic or USB-C wireless dongle works much more reliably than switching Bluetooth to Handsfree/HFP*), and server-side turn persistence even if you lock your phone or close the tab.

<p align="center">
  <img src="./docs/screenshot-mobile.png" alt="Diablet mobile PWA view" width="300">
</p>

---

## Security & Threat Model

Diablet uses **deterministic OS and network isolation** instead of per-command confirmation prompts:

- **What it protects:** `/config` (`auth.token`, `models.json`, `devices.json`) is `root:root 0700` (`0600` files) and unreachable from `bash` or Chromium; `/preview/` keeps operator credentials out of mini-apps; `diablet` runs on an `internal: true` Docker network behind `diablet-gate` (`scratch`, `read_only`, `65534:65534`), blocking RFC 1918 LAN, Tailscale/CGNAT (`100.64.0.0/10`), loopback, cloud metadata (`169.254.0.0/16`), and DNS rebinding with `HTTP 403`. *(Bind host services to `127.0.0.1` so they do not listen on Docker bridge gateway IPs.)* Verify anytime with `./scripts/verify_isolation.sh`.
- **What it does NOT protect against (know the boundaries):**
  - The agent runs **autonomous `bash` with public Internet egress**—prompt injection from untrusted repos or websites can read/modify anything mounted in `/workspace` or `/projects` or send it to a public server.
  - **Never mount `$HOME`, `~/.ssh`, `~/.aws`, or secret folders** into `PROJECTS_HOST_DIR` (`/projects`), and always use dedicated directories for `WORKSPACE_HOST_DIR` and `CONFIG_HOST_DIR` (if placed inside this repo under custom names, ensure they are excluded from Git and `.dockerignore`).
  - **Do not sign into personal accounts** in the agent’s Chromium browser (`/workspace/.diablet/chromium` is readable by `bash`).
  - **Single-operator sandbox, not multi-tenant or a malware VM:** all `bash` commands share one `AGENT_UID` inside a Docker container sharing the host kernel.

Read [SECURITY.md](./SECURITY.md) for the complete threat model and private vulnerability reporting instructions.

---

## Core Concepts & Workflows

### Projects, Parallel Sessions, Queue & Live Intervention
- **Real project repos without clutter:** mount your repositories via `PROJECTS_HOST_DIR` → `/projects`. `bash` runs in `$PROJECT_DIR`, automatically injects project `AGENTS.md` / `DIABLET.md` (up to 16 KiB each), and never writes Diablet metadata into your repos.
- **Up to 3 concurrent sessions:** run independent turns in parallel with per-session `STOP` (`SIGKILL` to the process group), FIFO message queuing, and live **Intervene** (inject a steering message before the next step without stopping the current command).
- **Normal vs Intense mode & Thinking dial:** toggle `Normal` (`prompt.txt`, fast and economical for everyday work) or `Intense` (`prompt-b.txt`, adds 2 lines of deeper adaptive exploration for hard bugs or audits at higher step/token cost) per session, and choose reasoning effort dynamically discovered from the active model (`Auto` omits the field so opaque endpoints like vLLM, SGLang, or Z.ai always work cleanly).
- **Fork, Move, Search (`Ctrl+K`), Export/Import & Git Checkpoints:** fork at any message (optionally into a fresh Git worktree), move sessions between projects from the sidebar, click `/preview/<port>/` links straight into Canvas, search active and archived sessions, export/import portable JSON bundles, and save/undo per-file Git checkpoints in **Ctx → Git**.

### Emergent `.toolbox/` & Markdown `/commands`
- Reusable scripts built by the agent live in `$WORKSPACE/.toolbox/` (e.g., a zero-dependency CDP helper). If `$WORKSPACE/.toolbox/INDEX.md` exists, Diablet safely injects up to 4 KiB (`O_NOFOLLOW`) into the system prompt so every model immediately knows what tools already exist.
- Operator shortcuts live in `$WORKSPACE/.toolbox/commands/<name>.md` (0 fixed tokens in the system prompt). Typing `/name [args]` expands the template into your user message; a discreet `/` menu lists available commands.
- **Shape Diablet without UI plugins:** Diablet intentionally avoids frontend plugins or third-party JS inside `index.html` to keep the authenticated chat origin free of supply-chain and XSS risk. Instead, extend it on the Unix side—add OS packages via `EXTRA_APT_PACKAGES` (e.g. `graphviz`), drop scripts or slash `/commands` in `.toolbox/`, or ask Diablet to render diagrams via `DIABLET_IMAGE:` or build sandboxed interactive mini-apps in Canvas (`/preview/<port>/`).
- **Tip for smaller or local models:** if a smaller local model struggles with open-ended autonomous turns, drop a lightweight step-by-step command in `$WORKSPACE/.toolbox/commands/` (e.g., `/step` or `/plan` asking the model to outline a brief plan before running `bash`, adding 0 fixed tokens when unused), keep `Thinking` on `Low` (if supported), and raise `SCOUT_MAX_TIMEOUT_SEC` if local inference is slower.

### Ephemeral Subagent (`scout`)
Delegate heavy log triage, multi-file reading, or focused analysis without polluting main session context:

```bash
# Inside Diablet's bash tool:
scout --models
cat app.log | scout "summarize the root cause of all 5xx errors"
scout --model glm-5.3-flash --thinking low --project /projects/myapp --max-steps 8 "map all HTTP routes"
```

- Prints **only** the synthesized answer to `stdout` (errors to `stderr`).
- Hard limits: max 2 concurrent runs (`429`), max 15 steps, 300s default / 900s max timeout (configurable via `SCOUT_MAX_TIMEOUT_SEC` up to 3600s for slower local models), best-effort depth-1 recursion guard (`SO_PEERCRED`), and live **Subagents** viewer modal with `STOP`.
- Configure a dedicated cheaper worker model in **Models → Scout Model** (see [BENCHMARKS.md](./BENCHMARKS.md) for measured `-30%` to `-55%` cost savings).

### Scoped Device Keys, Task Bridge & Optional Cron
In **Ctx → Keys**, mint revocable per-project keys without exposing model inventory or admin endpoints (note: Diablet is a single-operator sandbox—all `bash` commands share the same unprivileged `AGENT_UID` execution domain; use separate instances/volumes for mutually untrusted trust domains):
- **`chat` scope:** create/read own sessions, upload files, chat, and stop own runs (supports lightweight hardware/CLI clients).
- **`tasks` scope:** async `POST /api/tasks` over `scout` via the zero-dependency Python CLI:

```bash
printf '%s\n' 'Summarize recent git changes' | python3 scripts/diablet_task.py --url http://127.0.0.1:8080
```

See [scripts/diablet.crontab.example](./scripts/diablet.crontab.example) for an `flock`-guarded cron template.

### Optional Arize Phoenix Observability (Recommended)
We use and strongly recommend **[Arize Phoenix](https://github.com/Arize-ai/phoenix)** to audit real agent spans, token counts, KV-cache hit rates, and `.toolbox/` curation—**huge kudos to the Arize Phoenix developers for building such a clean self-hosted observability tool**. When `PHOENIX_URL` is empty, `tracer.go` is a pure no-op; to enable it:

```bash
# Enable (UI at http://127.0.0.1:6006, private write-only Unix socket for Diablet)
PHOENIX_URL=unix:///run/gate/phoenix.sock PHOENIX_PROJECT=diablet \
  docker compose --profile observability up -d

# Disable and return to zero overhead
docker compose --profile observability stop phoenix
PHOENIX_URL= docker compose up -d diablet
```

> **Privacy note:** when enabled, Phoenix persists full prompts, `bash` commands, and tool outputs in `./phoenix-data` and serves its UI on `127.0.0.1:6006` with `PHOENIX_ENABLE_AUTH=false`. Keep port `6006` loopback-only and treat `./phoenix-data` as sensitive.
>
> **Per-session `No trace` & Purge:** if you run Diablet with Arize Phoenix enabled and need a confidential session, enable **No trace** (`no_trace`) in the composer footer—it skips Phoenix spans for that session and any child `scout` runs (and also skips writing `.diablet/scouts/*.jsonl` on disk, even when Phoenix is disabled). When deleting a session, check **Purge exclusive local artifacts** (`DELETE /api/sessions/{id}?purge=1`) to immediately delete that session's exclusive compaction backups, bash logs, images, uploads, and scout logs without touching shared `/fork` files. Neither option deletes files created by `bash` in `/projects`/`work/`, Chromium cache, cloud-provider requests, or spans already sent to Phoenix before enabling **No trace**.

---

## Local Development (without Docker)

> **Warning:** running `go run ./cmd/diablet` directly on the host provides **no container, UID, or network isolation**—`bash` executes with your host user's permissions, and `DIABLET_DEV_NO_AUTH=1` disables authentication. Use this only for local development on trusted test directories.

Requires Go 1.22+.

```bash
export API_BASE_URL="https://api.openai.com/v1"
export API_KEY="sk-..."
export MODEL="gpt-4o-mini"
export WORKSPACE_DIR="/tmp/diablet-dev/workspace"
export MODELS_FILE="/tmp/diablet-dev/models.json"
export SCOUT_SOCK="/tmp/diablet-dev/scout.sock"
export DIABLET_DEV_NO_AUTH=1   # local dev only, when no auth.token exists

go run ./cmd/diablet
```

---

## Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `DIABLET_PORT` | `8080` | Loopback port on `127.0.0.1` exposed by `diablet-gate` |
| `DIABLET_AUTH_TOKEN` | *(auto-generated)* | Optional initial master key (stored in `/config/auth.token` `0600`) |
| `ALLOWED_PRIVATE_UPSTREAMS` | *(empty)* | Comma-separated `host:port` allowlist through `diablet-gate:3128` for local LLMs |
| `WORKSPACE_HOST_DIR` | `./workspace` | Host directory mounted at `/workspace` inside Docker |
| `CONFIG_HOST_DIR` | `./config` | Host directory (`0700`) mounted at `/config` for secrets & inventory |
| `PROJECTS_HOST_DIR` | `./projects` | Host directory mounted at `/projects` inside Docker (never mount `$HOME`) |
| `AGENT_UID` / `AGENT_GID` | `1000` / `1000` | UID/GID for `bash` and headless Chromium |
| `MEM_LIMIT` / `CPU_LIMIT` / `PIDS_LIMIT` | `4g` / `2.0` / `512` | Docker container memory, CPU, and process/thread limits |
| `API_BASE_URL` / `API_KEY` / `MODEL` | OpenAI / *(empty)* / `gpt-4o-mini` | Initial seed profile if `/config/models.json` does not exist yet |
| `CHAT_MAX_STEPS` | `100` | Max steps per turn or continuation (`1..10000`) |
| `CHAT_MAX_SECONDS` | `0` | Optional wall-clock limit per turn (`0` disables) |
| `CHAT_MAX_TOKENS` | `0` | Optional token budget per turn (`0` disables) |
| `CHAT_MAX_COST_USD` | `0` | Optional estimated USD cost cap per turn (`0` disables) |
| `LLM_IDLE_SECONDS` | `120` | Stream idle timeout per LLM call |
| `SCOUT_MAX_TIMEOUT_SEC` | `900` | Max timeout in seconds for `scout` runs (hard cap `3600`, useful for local models) |
| `PROMPT_HOST_FILE` | `./prompt.txt` | Optional custom Normal-mode prompt mounted read-only at `/app/prompt.txt` |
| `PHOENIX_URL` / `PHOENIX_PROJECT` | *(empty)* / `diablet` | Optional Arize Phoenix ingest (`unix:///run/gate/phoenix.sock`) |
| `DIABLET_DEV_NO_AUTH` | *(empty)* | Local non-Docker dev only: `1` disables auth when no `auth.token` exists |

---

## Testing, Isolation Audit & Benchmarks

```bash
# Go unit + E2E suite with race detector (0 dependencies)
go vet ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go vet ./cmd/desktop
go test -count=1 -shuffle=on -race ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go test -count=1 -shuffle=on ./cmd/desktop

# Python stdlib tests for scripts and isolation
python3 -m unittest scripts.test_diablet_task scripts.test_workspace_snapshot scripts.test_isolation

# Live container isolation audit (9 checks, read-only)
./scripts/verify_isolation.sh
```

### Benchmark Highlights

| Evaluation | Result |
| :--- | :--- |
| **6-task blind SOTA suite (`eval/suite_sota.py`)** | **6/6 PASS** · `306k` prompt tokens vs `654k–1.14M` in multi-tool harnesses (`-18%` to `-43%` cost) |
| **OpenAI Responses API KV-cache affinity (`gpt-6.3-astra`)** | **91.9–93.1% hit rate** per follow-up step (`4/4` hits, `0` misses; up from `3.5%`) |
| **Context overflow emergency rescue (14k hard cap)** | **24/24 facts retained** vs `0/24` deadlock baseline (`-91%` tokens per rescue) |
| **`scout` delegation to cheap model (`168.6 KB` semantic corpus)** | **16/16 PASS** · `-53.6%` to `-81.0%` parent peak context · `-29.7%` to `-55.5%` total cost |

Full methodology and reproducible commands: [BENCHMARKS.md](./BENCHMARKS.md).

---

## Contributing, Credits & License

> **Active development — help & feedback welcome!** Diablet is an actively developed independent project. Bug reports, security reviews, benchmark runs on other local/cloud models, docs fixes, and pull requests are very welcome—feel free to open an Issue anytime to share feedback, report friction, or propose ideas.

- **Contributing:** bug fixes and security hardening PRs are welcome directly; please open an Issue before proposing new features so we keep all changes aligned with our 4 hard invariants and *The Bitter Lesson*. See [CONTRIBUTING.md](./CONTRIBUTING.md), [CODE_OF_CONDUCT.md](./CODE_OF_CONDUCT.md), and [SECURITY.md](./SECURITY.md).
- **Architectural inspiration:** **[The Bitter Lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html)** by Rich Sutton and **[FreeHand](https://github.com/microsoft/FreeHand)** by Microsoft Research.
- **Observability kudos:** big thanks to the **[Arize Phoenix](https://github.com/Arize-ai/phoenix)** team and contributors—Diablet's empirical benchmarks, KV-cache debugging, and `.toolbox/` curation rely heavily on Phoenix, and we wholeheartedly recommend it.
- **Local inference & open-weights kudos:** huge thanks to **[Tintero](https://github.com/GodGMN/tintero)** and **[Qwen4-35B-A3B-Cyber-GGUF](https://huggingface.co/sergiogmn/Qwen4-35B-A3B-Cyber-GGUF)** (by **sergiogmn / GodGMN**) and to **[llama.cpp](https://github.com/ggml-org/llama.cpp)**—the open-source local inference stack we run daily with Diablet for fast, private sessions on consumer hardware.
- **Open-source foundations:** powered by Go, Docker, and Chromium, with the optional native Linux desktop client built on GTK3, **[WebKitGTK](https://webkitgtk.org/)**, and **[VTE](https://gitlab.gnome.org/GNOME/vte)**.
- **License:** [MIT License](./LICENSE).
