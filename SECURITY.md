# Security Policy & Threat Model

Diablet is designed around **deterministic, non-interactive isolation**: instead of relying on brittle per-command confirmation modals, the agent runs freely inside a hardened container while OS and network boundaries protect the host, your private LAN/Tailnet, and your provider credentials.

Read this threat model carefully before deploying Diablet.

---

## What Diablet Protects Against

1. **Credential exfiltration from `bash` or Chromium:**
   - `/config` (`auth.token`, `models.json`, `devices.json`) is `root:root 0700` (`0600` files) and lives outside `/workspace`.
   - `bash` and headless Chromium run as unprivileged `AGENT_UID:AGENT_GID` (`setpriv --clear-groups` + `env -i` / explicit allowlist). They never inherit `API_KEY`, OAuth tokens, `DIABLET_AUTH_TOKEN`, or `PHOENIX_URL`.
   - `start.sh` defaults unset `AGENT_UID`/`AGENT_GID` to `1000` and fails closed on `0`, `65534`, or non-numeric IDs; `diablet` also fails closed if started directly as `root` without valid non-zero/non-65534 IDs.
   - Chromium CDP listens only on `127.0.0.1:9222` inside the container. `/preview/<port>/` blocks that port, `8080`, and Diablet’s configured port. It does not forward credentials or accept cookies from mini-apps.
2. **SSRF, DNS rebinding, and lateral movement to LAN / Tailnet / cloud metadata:**
   - `diablet` runs on an `internal: true` Docker network (`diablet_isolated`) with no direct Internet route and `dns_search: ["."]` (no host/Tailnet search domain leak). *(Note: Docker `internal: true` bridges still have a host bridge gateway interface—bind host services to `127.0.0.1` or firewall Docker bridge interfaces so they do not listen on the bridge IP.)*
   - All outbound HTTP/HTTPS traffic goes through `diablet-gate` (`scratch`, `USER 65534:65534`, `read_only: true`, `cap_drop: [ALL]`), which resolves DNS before dialing, blocks all non-public IP ranges (RFC 1918, `100.64.0.0/10` CGNAT/Tailscale, loopback, link-local/metadata `169.254.0.0/16`, ULA, IPv4-mapped IPv6, IETF reserved), and connects directly to the validated IP.
   - `ALLOWED_PRIVATE_UPSTREAMS` is empty by default; only exact `host:port` entries explicitly listed by the operator are permitted.
3. **Unauthorized access to the web UI, API, and local previews:**
   - Bound strictly to `127.0.0.1` (never `0.0.0.0`).
   - Master key (`/config/auth.token`, 32 random bytes) authenticates 90-day HMAC-SHA256 `HttpOnly` / `SameSite=Strict` cookies with constant-time verification and 400ms failure delay.
   - `/` sends `Content-Security-Policy: frame-ancestors 'none'` and `X-Content-Type-Options: nosniff`.
   - Public routes are strictly limited to the static UI/PWA shell (`/`, `/icon.svg`, `/icon-192.png`, `/icon-512.png`, `/manifest.json`, `/sw.js`), the stateless `/share-target` redirect fallback, and `/api/auth/{status,login,logout}`. Every protected `/api/*` or `/preview/*` route returns `HTTP 401` to unauthenticated callers, including `agent` curling `http://127.0.0.1:8080/api/models` inside the container. Optional BYO-STT configuration and transcription (`/api/models/stt`, `/api/audio/transcriptions`) require operator auth (forbidden to device keys and `bash`) and pin credentials to the configured origin in `/config/models.json`.
4. **Symlink / TOCTOU escapes & container privilege escalation:**
   - Protected parents (`/workspace`, `.diablet`, `sessions/`, `sessions/state/` `0700`, `scouts/`) are `root:root`; only explicit leaf directories are delegated to `agent`.
   - Reads of `AGENTS.md`, `DIABLET.md`, `.toolbox/INDEX.md`, `.toolbox/commands/*.md`, and `.diablet/media/*` use component-wise `openat` with `O_NOFOLLOW|O_NONBLOCK` and regular-file/readability checks.
   - `cap_drop: [ALL]` (with minimal `cap_add` for privilege drop), `no-new-privileges:true`, `init: true`, `pids_limit: 512`, memory and CPU caps.
   - Optional Arize Phoenix observability uses a private write-only Unix socket (`/run/gate/phoenix.sock`, `0700`/`0600` owned by `65534:65534`) that accepts only `POST /v1/projects/<name>/spans`.

Verify all 9 isolation invariants on any running instance with:

```bash
./scripts/verify_isolation.sh
```

---

## What Diablet Does NOT Protect Against (Operator Responsibilities)

Be explicit about these boundaries:

- **Autonomous `bash` with public Internet egress:** the LLM executes arbitrary shell commands inside the container without asking for confirmation and can reach public Internet endpoints through `diablet-gate`. Prompt injection from untrusted webpages, repos, or documents can cause the agent to read/modify anything mounted into `/workspace` or `/projects`, or exfiltrate mounted data to a public server.
- **Do NOT mount `$HOME`, `~/.ssh`, `~/.aws`, or secret-bearing folders into `PROJECTS_HOST_DIR` (`/projects`):** mount only dedicated repositories/directories you intentionally want the agent to read and edit.
- **Do NOT sign into personal accounts in the agent’s Chromium browser:** its profile lives in `/workspace/.diablet/chromium` and is accessible to `agent` (`bash`).
- **Single-operator trust domain (not multi-tenant):** scoped device keys (`chat` / `tasks`) restrict HTTP API endpoints, **not** the underlying Linux execution domain—all `bash` commands share the same `AGENT_UID`. Run separate Diablet instances and volumes for mutually untrusted trust domains.
- **Container sandbox, not a malware analysis VM:** Docker shares the host Linux kernel (and Chromium inside the container uses `--no-sandbox` inside the unprivileged container boundary). Do not use Diablet to detonate untrusted binaries or analyze active malware; use a dedicated VM (e.g., KVM) for that.
- **Local `ALLOWED_PRIVATE_UPSTREAMS`:** any `host:port` you explicitly allowlist (such as a local LLM server) becomes reachable from `bash` and Chromium inside the container. Only allowlist endpoints you intend the container to talk to.
- **Optional Arize Phoenix observability stores sensitive traces locally:** when `--profile observability` is enabled, `diablet-phoenix` binds to `127.0.0.1:6006` with `PHOENIX_ENABLE_AUTH=false` and persists full prompts, `bash` commands, and tool outputs in `./phoenix-data`. Treat `./phoenix-data` as sensitive and never expose port `6006` publicly. Use per-session **No trace** (`no_trace: true`) when you want a session (and its `scout` children) to skip Phoenix spans and `.diablet/scouts/` logs; note that `DELETE /api/sessions/{id}?purge=1` clears only exclusive Diablet session artifacts on disk, not previously sent Phoenix spans, Chromium cache, or files written in `/projects`/`work/`.
- **Local non-Docker development (`go run ./cmd/diablet`):** runs `bash` directly as your host user with zero container or network isolation, and `DIABLET_DEV_NO_AUTH=1` disables authentication. Never use this mode on shared machines or against untrusted repositories.
- **Best-effort `scout` recursion guard:** depth-1 blocking uses `SO_PEERCRED` + `/proc/<pid>/stat` lineage; detached/reparented background processes lose PPID lineage, though the hard `2`-concurrent cap still applies.
- **Optional `diablet-desktop` bridge:** all switches start **OFF**. `Share tab` grants active-tab text, screenshots and `desktop-tab snapshot` (password values redacted); `Share term` grants read-only terminal text including ~500 lines of prior scrollback. **Hiding a pane or switching tabs does not stop reads.** Presets run on the host as the operator without `DIABLET_AUTH_TOKEN`.
- **`Control tab: OFF`** is a separate grant to **all processes with scout socket access**. Enabling it reveals and shares the browser. Typed actions can navigate, submit forms and act as the signed-in user, with the **desktop's network access**, not the container gate's restrictions. No arbitrary JS evaluation, password fills, file-input fills/clicks, chat or terminal control. Switching tabs (including popups), closing the active tab, hiding the browser or disabling tab sharing revokes control; same-tab navigation does not. Stream replacement resets all grants. Revocation cannot undo dispatched actions.

---

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities.

Instead, report vulnerabilities privately via **GitHub Security Advisories** (*Security → Report a vulnerability* on this repository) with:
- A clear description of the issue and affected component (`diablet`, `diablet-gate`, `scout`, `start.sh`, or `index.html`).
- Minimal reproduction steps or proof of concept.
- Any relevant output from `./scripts/verify_isolation.sh` or `go test -race`.

We aim to acknowledge reports promptly and coordinate a fix before public disclosure.
