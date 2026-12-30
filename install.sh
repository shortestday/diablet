#!/usr/bin/env bash
# Local installer for Diablet (Docker + diablet-gate, bound to 127.0.0.1, no sudo required).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
cd "$ROOT_DIR"

PORT_OVERRIDE=""
WORKSPACE_OVERRIDE=""
CONFIG_OVERRIDE=""
PROJECTS_OVERRIDE=""
START_STACK=1

usage() {
  cat <<'EOF'
Usage: ./install.sh [options]

Prepares .env and local directories, builds Diablet + diablet-gate, and starts
the stack bound strictly to 127.0.0.1 (no sudo required).

Options:
  --port <N>          Local port on 127.0.0.1 (default: 8080, or first free port)
  --workspace <path>  Host directory mounted at /workspace (default: ./workspace)
  --config <path>     Host directory mounted at /config (default: ./config)
  --projects <path>   Host directory mounted at /projects (default: ./projects)
  --no-start          Prepare .env and directories without starting Docker
  -h, --help          Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --port)
      PORT_OVERRIDE="${2:-}"
      shift 2
      ;;
    --workspace)
      WORKSPACE_OVERRIDE="${2:-}"
      shift 2
      ;;
    --config)
      CONFIG_OVERRIDE="${2:-}"
      shift 2
      ;;
    --projects)
      PROJECTS_OVERRIDE="${2:-}"
      shift 2
      ;;
    --no-start)
      START_STACK=0
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Error: required command '$1' was not found in PATH." >&2
    exit 1
  fi
}

port_in_use() {
  local p="$1"
  if command -v ss >/dev/null 2>&1; then
    ss -tlnH "sport = :$p" 2>/dev/null | grep -q .
    return $?
  fi
  if command -v lsof >/dev/null 2>&1; then
    lsof -iTCP:"$p" -sTCP:LISTEN -Pn >/dev/null 2>&1
    return $?
  fi
  return 1
}

pick_free_port() {
  local candidate
  for candidate in 8080 8090 8092 8095 8180; do
    if ! port_in_use "$candidate"; then
      echo "$candidate"
      return 0
    fi
  done
  echo "8080"
}

set_env_key() {
  local file="$1" key="$2" val="$3"
  local tmp
  tmp="$(mktemp "${file}.XXXXXX")"
  awk -v k="$key" -v v="$val" '
    BEGIN { done = 0 }
    $0 ~ ("^" k "=") { print k "=" v; done = 1; next }
    { print }
    END { if (!done) print k "=" v }
  ' "$file" > "$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$file"
}

read_env_key() {
  local file="$1" key="$2"
  awk -F= -v k="$key" '$1 == k { sub(/^[^=]*=/, ""); print; exit }' "$file" 2>/dev/null || true
}

need_cmd docker
if ! docker compose version >/dev/null 2>&1; then
  echo "Error: 'docker compose' plugin is required (Docker Compose v2)." >&2
  exit 1
fi

if [ ! -f .env ]; then
  if [ ! -f .env.example ]; then
    echo "Error: .env.example not found in $ROOT_DIR." >&2
    exit 1
  fi
  umask 077
  cp .env.example .env
  chmod 600 .env
  umask 022

  detected_uid="$(id -u)"
  detected_gid="$(id -g)"
  if [ "$detected_uid" -eq 0 ] || [ "$detected_gid" -eq 0 ] || [ "$detected_uid" -eq 65534 ] || [ "$detected_gid" -eq 65534 ]; then
    echo "Error: run ./install.sh as a regular non-root user (detected uid:gid=${detected_uid}:${detected_gid})." >&2
    exit 1
  fi
  chosen_port="${PORT_OVERRIDE:-$(pick_free_port)}"
  set_env_key .env "DIABLET_PORT" "$chosen_port"
  set_env_key .env "AGENT_UID" "$detected_uid"
  set_env_key .env "AGENT_GID" "$detected_gid"
  echo "[install] Created .env (port=$chosen_port, uid:gid=$detected_uid:$detected_gid)"
else
  echo "[install] Keeping existing .env"
  if [ -n "$PORT_OVERRIDE" ]; then
    set_env_key .env "DIABLET_PORT" "$PORT_OVERRIDE"
  fi
fi

# Explicit installer flags take priority over exported values, then .env.
PORT_VAL="${PORT_OVERRIDE:-${DIABLET_PORT-$(read_env_key .env DIABLET_PORT)}}"
PORT_VAL="${PORT_VAL:-8080}"
WORKSPACE_VAL="${WORKSPACE_OVERRIDE:-${WORKSPACE_HOST_DIR-$(read_env_key .env WORKSPACE_HOST_DIR)}}"
CONFIG_VAL="${CONFIG_OVERRIDE:-${CONFIG_HOST_DIR-$(read_env_key .env CONFIG_HOST_DIR)}}"
PROJECTS_VAL="${PROJECTS_OVERRIDE:-${PROJECTS_HOST_DIR-$(read_env_key .env PROJECTS_HOST_DIR)}}"
WORKSPACE_VAL="${WORKSPACE_VAL:-./workspace}"
CONFIG_VAL="${CONFIG_VAL:-./config}"
PROJECTS_VAL="${PROJECTS_VAL:-./projects}"

resolve_canon_path() {
  local raw="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 -I -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$raw"
  elif command -v realpath >/dev/null 2>&1; then
    realpath -m -- "$raw"
  else
    echo "Error: validating mount paths requires python3 or realpath -m." >&2
    return 1
  fi
}

validate_host_dir() {
  local label="$1" raw="$2" canon="$3"
  if [[ -z "$raw" || "$canon" != /* || "$raw" == *$'\n'* || "$raw" == *$'\r'* || "$canon" == *:* ]]; then
    echo "Error: invalid bind mount path for $label." >&2
    exit 1
  fi
  if [ -L "$raw" ]; then
    echo "Error: $label ($raw) cannot be a symlink." >&2
    exit 1
  fi
  local home_canon=""
  if [ -n "${HOME:-}" ]; then
    home_canon="$(resolve_canon_path "$HOME")"
  fi
  case "$canon" in
    /|/etc|/root|/var|/usr|/bin|/sbin|/lib|/lib64|/proc|/sys|/dev|/tmp|"$ROOT_DIR")
      echo "Error: refusing unsafe $label directory: $canon (use a dedicated subdirectory)." >&2
      exit 1
      ;;
  esac
  if [[ "$ROOT_DIR" == "$canon"/* || "$home_canon" == "$canon" || "$home_canon" == "$canon"/* ]]; then
    echo "Error: refusing to mount the repository, home directory or their ancestors as $label." >&2
    exit 1
  fi
  case "$canon" in
    "$ROOT_DIR"/*)
      if [ "$canon" != "$ROOT_DIR/workspace" ] && [ "$canon" != "$ROOT_DIR/config" ] && [ "$canon" != "$ROOT_DIR/projects" ]; then
        echo "[install] Warning: custom $label ($canon) is inside the repo; make sure it stays excluded from Git and .dockerignore." >&2
      fi
      ;;
  esac
}

paths_overlap() {
  local a="$1" b="$2"
  [ "$a" = "$b" ] || [[ "$a" == "$b"/* ]] || [[ "$b" == "$a"/* ]]
}

WORKSPACE_CANON="$(resolve_canon_path "$WORKSPACE_VAL")"
CONFIG_CANON="$(resolve_canon_path "$CONFIG_VAL")"
PROJECTS_CANON="$(resolve_canon_path "$PROJECTS_VAL")"

validate_host_dir "WORKSPACE_HOST_DIR" "$WORKSPACE_VAL" "$WORKSPACE_CANON"
validate_host_dir "CONFIG_HOST_DIR" "$CONFIG_VAL" "$CONFIG_CANON"
validate_host_dir "PROJECTS_HOST_DIR" "$PROJECTS_VAL" "$PROJECTS_CANON"

if paths_overlap "$WORKSPACE_CANON" "$CONFIG_CANON" || \
   paths_overlap "$WORKSPACE_CANON" "$PROJECTS_CANON" || \
   paths_overlap "$CONFIG_CANON" "$PROJECTS_CANON"; then
  echo "Error: WORKSPACE_HOST_DIR, CONFIG_HOST_DIR, and PROJECTS_HOST_DIR must be distinct non-overlapping directories." >&2
  exit 1
fi

# Pin the exact paths validated above for both host operations and Compose.
export WORKSPACE_HOST_DIR="$WORKSPACE_CANON" CONFIG_HOST_DIR="$CONFIG_CANON" PROJECTS_HOST_DIR="$PROJECTS_CANON"
export DIABLET_PORT="$PORT_VAL"
if [ -n "$WORKSPACE_OVERRIDE" ]; then set_env_key .env WORKSPACE_HOST_DIR "$WORKSPACE_CANON"; fi
if [ -n "$CONFIG_OVERRIDE" ]; then set_env_key .env CONFIG_HOST_DIR "$CONFIG_CANON"; fi
if [ -n "$PROJECTS_OVERRIDE" ]; then set_env_key .env PROJECTS_HOST_DIR "$PROJECTS_CANON"; fi

WORKSPACE_WAS_NEW=0
if [ ! -e "$WORKSPACE_CANON" ]; then
  WORKSPACE_WAS_NEW=1
fi

mkdir -p "$WORKSPACE_CANON" "$CONFIG_CANON" "$PROJECTS_CANON"
chmod 700 "$CONFIG_CANON" 2>/dev/null || true

# Seed an optional, editable /help command ONLY on a freshly created workspace using O_NOFOLLOW|O_EXCL
if [ "$WORKSPACE_WAS_NEW" -eq 1 ] && command -v python3 >/dev/null 2>&1; then
  python3 - "$WORKSPACE_CANON" <<'PY'
import errno, os, sys

root = sys.argv[1]
dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
fd = os.open(root, dir_flags)
try:
    for part in (".toolbox", "commands"):
        try:
            os.mkdir(part, 0o755, dir_fd=fd)
        except FileExistsError:
            pass
        nxt = os.open(part, dir_flags, dir_fd=fd)
        os.close(fd)
        fd = nxt
    file_flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
    try:
        hfd = os.open("help.md", file_flags, 0o644, dir_fd=fd)
    except FileExistsError:
        hfd = -1
    if hfd >= 0:
        try:
            os.write(
                hfd,
                (
                    "# Answer questions about Diablet\n\n"
                    "Read `/app/docs/` (`README.md`, `ARCHITECTURE.md`, `BENCHMARKS.md`, `SECURITY.md`) "
                    "using `bash` as needed and answer accurately in the user's language.\n"
                ).encode("utf-8"),
            )
        finally:
            os.close(hfd)
finally:
    os.close(fd)
PY
fi

CLI_LINK_NOTE=""
if [ -n "${HOME:-}" ] && [ -x "$ROOT_DIR/scripts/diablet" ]; then
  if mkdir -p "$HOME/.local/bin" 2>/dev/null; then
    CLI_LINK="$HOME/.local/bin/diablet"
    if [ ! -e "$CLI_LINK" ] && [ ! -L "$CLI_LINK" ]; then
      ln -s "$ROOT_DIR/scripts/diablet" "$CLI_LINK"
      CLI_LINK_NOTE="$CLI_LINK"
    elif [ -L "$CLI_LINK" ] && [ "$(readlink "$CLI_LINK" 2>/dev/null || true)" = "$ROOT_DIR/scripts/diablet" ]; then
      CLI_LINK_NOTE="$CLI_LINK"
    fi
  fi
fi

if [ "$START_STACK" -eq 0 ]; then
  echo "[install] Preparation complete (--no-start). Run 'docker compose up --build -d' when ready."
  exit 0
fi

echo "[install] Building and starting Diablet + diablet-gate..."
docker compose up --build -d

if command -v curl >/dev/null 2>&1; then
  echo "[install] Waiting for http://127.0.0.1:${PORT_VAL}/api/auth/status..."
  ready=0
  for _ in $(seq 1 60); do
    if curl -sf "http://127.0.0.1:${PORT_VAL}/api/auth/status" >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 0.5
  done
  if [ "$ready" -ne 1 ]; then
    echo "[install] Warning: Diablet did not respond within 30s. Check 'docker compose logs --tail 40'." >&2
    exit 1
  fi
fi

MASTER_KEY="$(docker exec diablet cat /config/auth.token 2>/dev/null || true)"
CLI_CMD="diablet"
CLI_HINT=""
if [ -n "$CLI_LINK_NOTE" ]; then
  case ":${PATH:-}:" in
    *":$HOME/.local/bin:"*) CLI_HINT="  CLI:        ${CLI_LINK_NOTE} (update | rollback | key | verify | status | logs)" ;;
    *)
      CLI_CMD="./scripts/diablet"
      CLI_HINT="  CLI:        ${CLI_LINK_NOTE} (add ~/.local/bin to PATH to run 'diablet' from anywhere)"
      ;;
  esac
else
  CLI_CMD="./scripts/diablet"
  CLI_HINT="  CLI:        ./scripts/diablet (update | rollback | key | verify | status | logs)"
fi

cat <<EOF

Diablet is running!

  Local URL:  http://127.0.0.1:${PORT_VAL}
  Master key: ${MASTER_KEY:-"(read with: ${CLI_CMD} key)"}
              (never expires; unlocks the web UI & optional diablet-desktop client;
               re-read anytime with: ${CLI_CMD} key)
${CLI_HINT}

Next steps:
  1. Open http://127.0.0.1:${PORT_VAL} and unlock with the master key above
     (browser sessions stay unlocked for 90 days).
  2. Click the gear icon (Models) to add your API provider (OpenAI, OpenRouter,
     Z.ai, Ollama, llama-server, Tintero, vLLM, etc.) or connect Sign in with ChatGPT.
  3. Optional Linux desktop client:  see cmd/desktop/README.md
  4. Update anytime:                 ${CLI_CMD} update
  5. Optional isolation audit:       ${CLI_CMD} verify
  6. Optional Tailscale HTTPS:       tailscale serve --bg http://127.0.0.1:${PORT_VAL}
EOF
