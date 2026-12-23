#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LAB_DIR="$ROOT_DIR/eval/.lab"
LAB_WS="$LAB_DIR/workspace"
LAB_PROJECTS="$LAB_DIR/projects"
LAB_TOKEN_FILE="$LAB_DIR/auth.token"
LAB_PORT="${DIABLET_LAB_PORT:-8091}"
COMPOSE=(docker compose -p diablet-lab -f "$ROOT_DIR/docker-compose.lab.yml")

usage() {
  cat <<'EOF'
Usage: ./eval/lab.sh <command> [options]

Commands:
  up [--build] [--toolbox cdp|empty|keep]   Start diablet-lab on 127.0.0.1:8091
  down                                      Stop diablet-lab and remove ephemeral volumes
  reset-toolbox [cdp|empty]                 Reset lab .toolbox/ to the requested state
  status                                    Show status of lab containers
EOF
}

seed_toolbox() {
  local mode="${1:-cdp}"
  if [ "$mode" = "keep" ]; then
    mkdir -p "$LAB_WS/.toolbox"
    return
  fi
  mkdir -p "$LAB_WS/.toolbox"
  find "$LAB_WS/.toolbox" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  if [ "$mode" = "cdp" ]; then
    if [ -f "$ROOT_DIR/workspace/.toolbox/cdp.py" ]; then
      cp "$ROOT_DIR/workspace/.toolbox/cdp.py" "$LAB_WS/.toolbox/cdp.py"
    elif [ -f "$ROOT_DIR/workspace/.recamara/cdp.py" ]; then
      cp "$ROOT_DIR/workspace/.recamara/cdp.py" "$LAB_WS/.toolbox/cdp.py"
    else
      echo "[lab] Note: no local workspace/.toolbox/cdp.py found; starting with empty .toolbox/" >&2
    fi
  elif [ "$mode" != "empty" ]; then
    echo "Invalid .toolbox mode: $mode (use cdp, empty, or keep)" >&2
    exit 1
  fi
}

cmd="${1:-}"
shift || true

case "$cmd" in
  up)
    build_flag=()
    toolbox_mode="cdp"
    while [ $# -gt 0 ]; do
      case "$1" in
        --build) build_flag=(--build); shift ;;
        --toolbox) toolbox_mode="${2:-cdp}"; shift 2 ;;
        *) echo "Unknown option: $1" >&2; usage; exit 1 ;;
      esac
    done

    mkdir -p "$LAB_WS/work" "$LAB_WS/uploads" "$LAB_WS/.toolbox" "$LAB_PROJECTS" "$LAB_DIR/seed"
    seed_toolbox "$toolbox_mode"

    if [ ! -s "$LAB_TOKEN_FILE" ]; then
      umask 077
      python3 -c 'import secrets; print(secrets.token_hex(24))' > "$LAB_TOKEN_FILE"
      chmod 600 "$LAB_TOKEN_FILE"
      umask 022
    fi

    export DIABLET_LAB_AUTH_TOKEN
    DIABLET_LAB_AUTH_TOKEN="$(cat "$LAB_TOKEN_FILE")"
    export DIABLET_LAB_PORT="$LAB_PORT"

    phoenix_running=0
    if [ "$(docker inspect -f '{{.State.Running}}' diablet-phoenix 2>/dev/null || true)" = "true" ]; then
      phoenix_running=1
      export PHOENIX_LAB_URL="${PHOENIX_LAB_URL:-unix:///run/gate/phoenix.sock}"
    fi

    "${COMPOSE[@]}" up -d "${build_flag[@]}"

    # Attach lab gate to existing Phoenix network only when diablet-phoenix is already running
    if [ "$phoenix_running" -eq 1 ]; then
      phoenix_net="$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' diablet-phoenix 2>/dev/null | awk '{print $1}')"
      if [ -n "$phoenix_net" ]; then
        docker network connect "$phoenix_net" diablet-lab-gate 2>/dev/null || true
      fi
    fi

    echo "[lab] Waiting for http://127.0.0.1:${LAB_PORT}/api/auth/status..."
    for _ in $(seq 1 60); do
      if curl -sf "http://127.0.0.1:${LAB_PORT}/api/auth/status" >/dev/null 2>&1; then
        echo "[lab] diablet-lab ready at http://127.0.0.1:${LAB_PORT} (toolbox=${toolbox_mode})"
        exit 0
      fi
      sleep 0.5
    done
    echo "[lab] ERROR: timeout waiting for diablet-lab" >&2
    "${COMPOSE[@]}" logs --tail 40 >&2 || true
    exit 1
    ;;

  down)
    "${COMPOSE[@]}" down -v --remove-orphans
    rm -rf "$LAB_WS/work/_eval"
    echo "[lab] diablet-lab stopped and ephemeral volumes removed."
    ;;

  reset-toolbox)
    seed_toolbox "${1:-cdp}"
    echo "[lab] .toolbox reset (mode=${1:-cdp})."
    ;;

  status)
    "${COMPOSE[@]}" ps
    ;;

  *)
    usage
    exit 1
    ;;
esac
