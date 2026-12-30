#!/usr/bin/env bash
# Explicit updater for Diablet (preserves .env, config/, workspace/, projects/, and overrides).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
cd "$ROOT_DIR"

TARGET_TAG=""
DO_PULL=1
DO_ROLLBACK=0
DO_DESKTOP=0
DESKTOP_OUT="./diablet-desktop"
RUN_VERIFY=1

usage() {
  cat <<'EOF'
Usage: ./update.sh [options]

Updates Diablet in place without touching .env, config/ (master key, models,
OAuth), workspace/ (sessions, .toolbox/, work/), projects/, or
docker-compose.override.yml. Saves a local :rollback Docker image before
rebuilding and runs ./scripts/verify_isolation.sh afterward.

Options:
  --tag <vX.Y.Z>      Fetch tags and switch to a specific release tag
  --no-pull           Skip git pull/checkout and rebuild the current checkout
  --desktop           Also rebuild the optional native Linux client (./diablet-desktop)
  --desktop-out PATH  Output path for --desktop (implies --desktop)
  --rollback          Restore the previous :rollback Docker image(s) and verify
  --skip-verify       Skip ./scripts/verify_isolation.sh after restart
  -h, --help          Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --tag|--version)
      if [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "Error: $1 requires a tag name (e.g. v2.2.0)." >&2
        exit 1
      fi
      TARGET_TAG="$2"
      shift 2
      ;;
    --no-pull)
      DO_PULL=0
      shift
      ;;
    --desktop)
      DO_DESKTOP=1
      shift
      ;;
    --desktop-out)
      if [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "Error: --desktop-out requires a file path." >&2
        exit 1
      fi
      DO_DESKTOP=1
      DESKTOP_OUT="$2"
      shift 2
      ;;
    --rollback)
      DO_ROLLBACK=1
      shift
      ;;
    --skip-verify)
      RUN_VERIFY=0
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

if [ "$DO_ROLLBACK" -eq 1 ] && { [ -n "$TARGET_TAG" ] || [ "$DO_PULL" -eq 0 ]; }; then
  echo "Error: --rollback cannot be combined with --tag or --no-pull." >&2
  exit 1
fi

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Error: required command '$1' was not found in PATH." >&2
    exit 1
  fi
}

read_env_key() {
  local file="$1" key="$2"
  awk -F= -v k="$key" '$1 == k { sub(/^[^=]*=/, ""); print; exit }' "$file" 2>/dev/null || true
}

image_repo() {
  local img="$1"
  # Strip any trailing :tag (preserving registry host:port if present).
  local last="${img##*/}"
  if [[ "$last" == *:* ]]; then
    echo "${img%:*}"
  else
    echo "$img"
  fi
}

wait_ready() {
  local port="$1"
  if ! command -v curl >/dev/null 2>&1; then
    return 0
  fi
  echo "[update] Waiting for http://127.0.0.1:${port}/api/auth/status..."
  local i
  for i in $(seq 1 60); do
    if curl -sf "http://127.0.0.1:${port}/api/auth/status" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  echo "[update] Error: Diablet did not respond within 30s. Check 'docker compose logs --tail 40'." >&2
  return 1
}

run_isolation_check() {
  if [ "$RUN_VERIFY" -eq 1 ] && [ -x ./scripts/verify_isolation.sh ]; then
    echo "[update] Running ./scripts/verify_isolation.sh..."
    ./scripts/verify_isolation.sh
  fi
}

need_cmd docker
if ! docker compose version >/dev/null 2>&1; then
  echo "Error: 'docker compose' plugin is required (Docker Compose v2)." >&2
  exit 1
fi

PORT_VAL="${DIABLET_PORT:-$(read_env_key .env DIABLET_PORT)}"
PORT_VAL="${PORT_VAL:-${PORT:-$(read_env_key .env PORT)}}"
PORT_VAL="${PORT_VAL:-8080}"

if [ "$DO_ROLLBACK" -eq 1 ]; then
  restored=0
  services=()
  for svc in diablet diablet-gate; do
    img="$(docker inspect --format '{{.Config.Image}}' "$svc" 2>/dev/null || true)"
    [ -n "$img" ] || continue
    repo="$(image_repo "$img")"
    rb="${repo}:rollback"
    if docker image inspect "$rb" >/dev/null 2>&1; then
      echo "[update] Restoring $svc image: $rb -> $img"
      docker tag "$rb" "$img"
      services+=("$svc")
      restored=1
    fi
  done
  if [ "$restored" -eq 0 ]; then
    echo "Error: no saved ':rollback' image found for diablet or diablet-gate." >&2
    exit 1
  fi
  docker compose up -d --no-build --force-recreate --no-deps "${services[@]}"
  wait_ready "$PORT_VAL"
  run_isolation_check
  echo "[update] Rollback complete."
  exit 0
fi

PREV_SHA=""
if [ "$DO_PULL" -eq 1 ]; then
  need_cmd git
  if [ ! -d .git ]; then
    echo "Error: $ROOT_DIR is not a Git repository. Pass --no-pull to rebuild local files." >&2
    exit 1
  fi
  if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
    echo "Error: tracked files have local modifications. Commit, stash, or pass --no-pull." >&2
    exit 1
  fi
  PREV_SHA="$(git rev-parse --short HEAD 2>/dev/null || true)"
  if [ -n "$TARGET_TAG" ]; then
    echo "[update] Fetching tags and checking out ${TARGET_TAG}..."
    git fetch --tags origin
    git checkout --detach "refs/tags/${TARGET_TAG}"
  else
    branch="$(git symbolic-ref --quiet --short HEAD || true)"
    if [ -z "$branch" ]; then
      echo "Error: detached HEAD. Run 'git checkout main' or pass --tag <vX.Y.Z>." >&2
      exit 1
    fi
    echo "[update] Pulling latest commits on branch '${branch}' (fast-forward only)..."
    git pull --ff-only
  fi
  NEW_SHA="$(git rev-parse --short HEAD 2>/dev/null || true)"
  echo "[update] Git revision: ${PREV_SHA:-unknown} -> ${NEW_SHA:-unknown}"
fi

# Tag current running images as :rollback before rebuilding.
for svc in diablet diablet-gate; do
  img="$(docker inspect --format '{{.Config.Image}}' "$svc" 2>/dev/null || true)"
  if [ -n "$img" ] && docker image inspect "$img" >/dev/null 2>&1; then
    rb="$(image_repo "$img"):rollback"
    docker tag "$img" "$rb"
    echo "[update] Saved rollback image: $rb"
  fi
done

echo "[update] Rebuilding and restarting diablet + diablet-gate..."
docker compose up -d --build diablet diablet-gate
wait_ready "$PORT_VAL"
run_isolation_check

if [ "$DO_DESKTOP" -eq 1 ]; then
  need_cmd go
  echo "[update] Building native Linux desktop client -> ${DESKTOP_OUT}..."
  go build -o "$DESKTOP_OUT" ./cmd/desktop
  echo "[update] Built ${DESKTOP_OUT}. Restart it if it is currently running."
elif [ -f ./diablet-desktop ]; then
  echo "[update] Note: ./diablet-desktop exists locally; rebuild it with './update.sh --no-pull --desktop' if you use the desktop client."
fi

echo "[update] Update complete! Roll back images anytime with './update.sh --rollback'."
if [ -n "$PREV_SHA" ]; then
  echo "[update] Previous Git revision was: $PREV_SHA"
fi
