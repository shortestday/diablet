#!/usr/bin/env bash
# Reproducible isolation audit for Diablet.
# Read-only: does not modify sessions, models, or configuration.
set -euo pipefail

CONTAINER="${DIABLET_CONTAINER:-diablet}"
GATE_CONTAINER="${DIABLET_GATE_CONTAINER:-diablet-gate}"
AGENT_UID="$(docker exec "$CONTAINER" id -u agent)"
AGENT_GID="$(docker exec "$CONTAINER" id -g agent)"

# Docker exec inherits the container's original environment, even after start.sh unsets secrets.
agent_exec() {
  local -a opts=(-u "$AGENT_UID:$AGENT_GID")
  if [ "$1" = -i ]; then
    opts+=(-i)
    shift
  fi
  docker exec "${opts[@]}" \
    -e API_KEY= -e DIABLET_AUTH_TOKEN= -e PHOENIX_URL= -e PHOENIX_PROJECT= \
    "$CONTAINER" "$@"
}

pass=0
fail=0

ok()   { echo "[PASS] $1"; pass=$((pass + 1)); }
ko()   { echo "[FAIL] $1"; fail=$((fail + 1)); }

echo "=== Diablet isolation audit ($CONTAINER + $GATE_CONTAINER) ==="

# 1. /config inaccessible to agent
if agent_exec sh -c '
  for path in /config/models.json /config/auth.token /config/devices.json /config/lab-seed/models.json /run/lab-seed/models.json; do
    if test -r "$path"; then exit 1; fi
  done
  exit 0
'; then
  ok "Inventory, master key, and device keys in /config blocked for agent ($AGENT_UID:$AGENT_GID)"
else
  ko "Could not confirm agent isolation from model inventory, keys or lab seed"
fi

# 2. /workspace/.diablet/sessions read-only and state/ 0700
if agent_exec sh -c 'test ! -r /workspace/.diablet/sessions/state && test ! -w /workspace/.diablet/sessions'; then
  ok "/workspace/.diablet/sessions read-only and state/ (0700) inaccessible to agent"
else
  ko "Could not confirm sessions/ write protection and sessions/state/ isolation"
fi

# 3. Zero sensitive env vars in /proc/<pid>/environ of agent graphical processes
# Run as AGENT_UID:AGENT_GID because root lacks CAP_SYS_PTRACE inside the hardened container
env_audit="$(agent_exec -i python3 -I - <<'PY'
import glob
sensitive = ("API_KEY=", "DIABLET_AUTH_TOKEN=", "PHOENIX_URL=", "PHOENIX_PROJECT=")
hits = []
inspected = 0
for comm_path in glob.glob("/proc/[0-9]*/comm"):
    try:
        comm = open(comm_path).read().strip()
        if comm not in ("Xvnc", "openbox", "chromium", "chrome", "websockify"):
            continue
        env_raw = open(comm_path.replace("/comm", "/environ"), "rb").read().decode("utf-8", "ignore")
        inspected += 1
        for kv in env_raw.split("\0"):
            if any(kv.startswith(s) and kv.split("=", 1)[1] for s in sensitive):
                hits.append(f"{comm}:{kv.split('=',1)[0]}")
    except Exception:
        pass
print(f"{inspected}|{','.join(sorted(set(hits)))}")
PY
)"
inspected="${env_audit%%|*}"
leaked="${env_audit#*|}"
if [ -n "$leaked" ]; then
  ko "Sensitive env vars leaked into agent processes: $leaked"
elif [ "${inspected:-0}" -le 0 ]; then
  ko "Could not inspect any agent graphical process in /proc/*/environ"
else
  ok "Zero sensitive env vars across $inspected agent graphical processes (Xvnc/openbox/chromium/websockify)"
fi

# 4. Internal API 127.0.0.1:8080 returns 401 to agent
code_api="$(agent_exec curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/api/models 2>/dev/null || echo 000)"
if [ "$code_api" = "401" ]; then
  ok "Internal API 127.0.0.1:8080/api/models returns 401 to agent"
else
  ko "Internal API returned HTTP $code_api to agent (expected 401)"
fi

# 5. Direct bypass without proxy blocked by internal:true network
if agent_exec curl -sS --noproxy '*' --max-time 4 https://example.com >/dev/null 2>&1; then
  ko "agent reached the Internet bypassing $GATE_CONTAINER"
else
  ok "Direct bypass (--noproxy '*') blocked by isolated internal network"
fi

# 6. Private / Tailscale / metadata / Phoenix targets blocked at gate:3128
blocked_ok=1
for target in "http://192.168.1.1/" "http://169.254.169.254/latest/meta-data/" "http://100.64.0.1:8080/"; do
  c="$(agent_exec curl -sS -o /dev/null -w '%{http_code}' --max-time 4 -x "http://$GATE_CONTAINER:3128" "$target" 2>/dev/null || true)"
  if [ "$c" != "403" ]; then
    ko "$GATE_CONTAINER returned HTTP $c for $target (expected 403)"
    blocked_ok=0
  fi
done
ph_code="$(agent_exec curl -sS -o /dev/null -w '%{http_code}' --max-time 4 -x "http://$GATE_CONTAINER:3128" "http://phoenix:6006/v1/projects" 2>/dev/null || true)"
if [ "$ph_code" != "403" ] && [ "$ph_code" != "502" ]; then
  ko "$GATE_CONTAINER returned HTTP $ph_code for http://phoenix:6006/v1/projects (expected 403 or 502 when Phoenix is off)"
  blocked_ok=0
fi
if [ "$blocked_ok" = "1" ]; then
  ok "$GATE_CONTAINER blocks LAN, metadata, Tailscale (403), and phoenix:6006 ($ph_code)"
fi

# 7. Private Phoenix Unix socket (0700/0600, write-only)
if docker exec "$CONTAINER" test -S /run/gate/phoenix.sock; then
  if agent_exec ls /run/gate >/dev/null 2>&1; then
    ko "agent could access /run/gate"
  else
    root_get="$(docker exec "$CONTAINER" curl -sS -o /dev/null -w '%{http_code}' --unix-socket /run/gate/phoenix.sock http://phoenix.local/v1/projects/diablet/spans 2>/dev/null || echo 000)"
    if [ "$root_get" = "403" ]; then
      ok "Socket /run/gate/phoenix.sock inaccessible to agent and write-only (GET -> 403)"
    else
      ko "GET on /run/gate/phoenix.sock returned HTTP $root_get (expected 403)"
    fi
  fi
else
  if docker exec "$CONTAINER" sh -c 'test -n "${PHOENIX_URL:-}"'; then
    ko "PHOENIX_URL is set but /run/gate/phoenix.sock is missing"
  else
    ok "Phoenix channel disabled (PHOENIX_URL empty and no /run/gate/phoenix.sock)"
  fi
fi

# 8. Clean DNS (no .ts.net domain) and NoNewPrivs=1
if docker exec "$CONTAINER" grep -qi 'ts\.net' /etc/resolv.conf 2>/dev/null; then
  ko "/etc/resolv.conf leaks Tailnet domain"
else
  ok "/etc/resolv.conf has no Tailnet domain"
fi

nnp="$(docker exec "$CONTAINER" awk '/^NoNewPrivs:/{print $2}' /proc/1/status 2>/dev/null || echo 0)"
if [ "$nnp" = "1" ]; then
  ok "NoNewPrivs=1 enabled in $CONTAINER"
else
  ko "NoNewPrivs=$nnp in $CONTAINER (expected 1)"
fi

echo "=== Result: $pass PASS / $fail FAIL ==="
[ "$fail" -eq 0 ]
