#!/usr/bin/env bash
set -euo pipefail

AGENT_UID="${AGENT_UID:-1000}"
AGENT_GID="${AGENT_GID:-1000}"

# Fail closed on missing, non-numeric, root (0), or gate/nobody (65534) IDs
if ! [[ "$AGENT_UID" =~ ^[0-9]+$ ]] || ! [[ "$AGENT_GID" =~ ^[0-9]+$ ]] || \
   [ "$AGENT_UID" -eq 0 ] || [ "$AGENT_GID" -eq 0 ] || \
   [ "$AGENT_UID" -eq 65534 ] || [ "$AGENT_GID" -eq 65534 ]; then
  echo "[start.sh] ERROR: unsafe AGENT_UID/AGENT_GID (${AGENT_UID}:${AGENT_GID}); must be non-zero, non-65534 numeric IDs." >&2
  exit 1
fi

# Align agent user UID/GID with the host user
CUR_UID="$(id -u agent)"
CUR_GID="$(id -g agent)"
if [ "$CUR_GID" != "$AGENT_GID" ]; then
  groupmod -o -g "$AGENT_GID" agent
fi
if [ "$CUR_UID" != "$AGENT_UID" ] || [ "$CUR_GID" != "$AGENT_GID" ]; then
  usermod -o -u "$AGENT_UID" -g "$AGENT_GID" agent
fi
mkdir -p /home/agent
chown -R "$AGENT_UID:$AGENT_GID" /home/agent

# Restrict /config strictly to root (inaccessible to agent: bash and Chromium)
mkdir -p /config
chown root:root /config
chmod 700 /config
if [ -f /config/models.json ]; then
  chown root:root /config/models.json
  chmod 600 /config/models.json
fi

# Manage master key at /config/auth.token (0600 root:root) and remove DIABLET_AUTH_TOKEN from env
AUTH_TOKEN_FILE="${AUTH_TOKEN_FILE:-/config/auth.token}"
if [ -n "${DIABLET_AUTH_TOKEN:-}" ]; then
  umask 077
  printf '%s\n' "$DIABLET_AUTH_TOKEN" > "$AUTH_TOKEN_FILE"
  chown root:root "$AUTH_TOKEN_FILE"
  chmod 600 "$AUTH_TOKEN_FILE"
  echo "[start.sh] Master key initialized at $AUTH_TOKEN_FILE (0600 root:root)."
elif [ ! -s "$AUTH_TOKEN_FILE" ]; then
  umask 077
  python3 -c 'import secrets; print(secrets.token_hex(32))' > "$AUTH_TOKEN_FILE"
  chown root:root "$AUTH_TOKEN_FILE"
  chmod 600 "$AUTH_TOKEN_FILE"
  echo "[start.sh] Master key auto-generated at $AUTH_TOKEN_FILE (0600 root:root)."
else
  chown root:root "$AUTH_TOKEN_FILE"
  chmod 600 "$AUTH_TOKEN_FILE"
fi
unset DIABLET_AUTH_TOKEN
umask 022

# Prepare workspace with root-owned immutable parents and delegated agent leaf dirs
if [ -L /workspace ] || [ -L /workspace/.diablet ] || [ -L /workspace/.diablet/sessions ] || [ -L /workspace/.diablet/scouts ]; then
  echo "[start.sh] ERROR: symlink detected on protected workspace root/internal directory." >&2
  exit 1
fi
mkdir -p /workspace /workspace/work /workspace/uploads /workspace/.toolbox \
  /workspace/.diablet /workspace/.diablet/chromium /workspace/.diablet/media \
  /workspace/.diablet/memory /workspace/.diablet/outputs /workspace/.diablet/checkpoints \
  /workspace/.diablet/scouts /workspace/.diablet/sessions/archive /workspace/.diablet/sessions/state

# Root-owned parent hierarchy prevents agent from renaming/replacing .diablet, sessions, or scouts
chown root:root /workspace /workspace/.diablet /workspace/.diablet/sessions \
  /workspace/.diablet/sessions/archive /workspace/.diablet/sessions/state /workspace/.diablet/scouts
chmod 755 /workspace /workspace/.diablet /workspace/.diablet/sessions \
  /workspace/.diablet/sessions/archive /workspace/.diablet/scouts
chmod 700 /workspace/.diablet/sessions/state

# Delegate only explicit agent-writable leaf directories (never chown -R over mixed-trust /workspace)
for leaf in /workspace/work /workspace/uploads /workspace/.toolbox \
  /workspace/.diablet/chromium /workspace/.diablet/media \
  /workspace/.diablet/memory /workspace/.diablet/outputs /workspace/.diablet/checkpoints; do
  if [ -L "$leaf" ]; then
    echo "[start.sh] ERROR: symlink detected at delegated workspace leaf $leaf" >&2
    exit 1
  fi
  chown "$AGENT_UID:$AGENT_GID" "$leaf"
done

# Private per-boot agent logs
rm -rf /tmp/diablet-agent
mkdir -p /tmp/diablet-agent
chown "$AGENT_UID:$AGENT_GID" /tmp/diablet-agent
chmod 700 /tmp/diablet-agent

# Clean stale locks after restarts with a persistent /workspace volume
rm -f /tmp/diablet-scout.sock
rm -f /workspace/.diablet/chromium/SingletonLock \
      /workspace/.diablet/chromium/SingletonSocket \
      /workspace/.diablet/chromium/SingletonCookie

run_as_agent() {
  local log_file="$1"
  shift
  exec setpriv --reuid="$AGENT_UID" --regid="$AGENT_GID" --clear-groups -- \
    env -i HOME=/home/agent USER=agent LOGNAME=agent LANG=C.UTF-8 PATH="$PATH" \
      HTTP_PROXY="$CHROMIUM_PROXY" HTTPS_PROXY="${HTTPS_PROXY:-}" NO_PROXY="${NO_PROXY:-}" \
      http_proxy="${http_proxy:-}" https_proxy="${https_proxy:-}" no_proxy="${no_proxy:-}" \
      sh -c 'log="$1"; shift; exec "$@" >"$log" 2>&1' _ "$log_file" "$@"
}

PIDS=()
cleanup() {
  trap - SIGTERM SIGINT EXIT
  for ((idx=${#PIDS[@]}-1; idx>=0; idx--)); do
    kill "${PIDS[idx]}" 2>/dev/null || true
  done
  wait 2>/dev/null || true
}
trap cleanup SIGTERM SIGINT EXIT

CHROMIUM_PROXY="${HTTP_PROXY:-http://diablet-gate:3128}"
echo "[start.sh] 1/2 Starting headless Chromium (CDP 127.0.0.1:9222) as agent (${AGENT_UID}:${AGENT_GID})..."
run_as_agent /tmp/diablet-agent/chromium.log chromium \
  --headless=new \
  --no-sandbox \
  --disable-dev-shm-usage \
  --disable-gpu \
  --no-first-run \
  --no-default-browser-check \
  --disable-sync \
  --disable-background-networking \
  --disable-features=TranslateUI \
  --password-store=basic \
  --user-data-dir=/workspace/.diablet/chromium \
  --remote-debugging-address=127.0.0.1 \
  --remote-debugging-port=9222 \
  --proxy-server="$CHROMIUM_PROXY" \
  --proxy-bypass-list="localhost;127.0.0.1" \
  --window-size=1280,800 \
  about:blank &
PIDS+=($!)

for ((attempt=1; ; attempt++)); do
  if curl --noproxy '*' -sf --max-time 1 http://127.0.0.1:9222/json/version >/dev/null; then
    break
  fi
  if ((attempt >= 75)); then
    echo "[start.sh] ERROR: timeout waiting for Chromium CDP on 127.0.0.1:9222" >&2
    exit 1
  fi
  sleep 0.2
done

echo "[start.sh] 2/2 Starting Diablet v2.0 on ${HOST:-0.0.0.0}:${PORT:-8080} (bash with UID=${AGENT_UID} GID=${AGENT_GID})..."
/app/diablet &
DIABLET_PID=$!
PIDS+=("$DIABLET_PID")

wait "$DIABLET_PID"
