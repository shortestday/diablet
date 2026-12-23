#!/usr/bin/env python3
"""Suite SOTA ligera (6 tareas ciegas con fixtures y verificadores ocultos, 0 deps).

Inspirada en las categorías de Terminal-Bench 2.0 (SWE, ETL, Seguridad, SysOps/Git)
más dos pruebas específicas de Diablet (Chromium/CDP + .toolbox/ y contexto largo).

Cada tarea:
  - setup(task_dir) -> dict (ground_truth oculto, nunca expuesto al modelo)
  - verify(task_dir, ground_truth, response_text) -> dict(passed, score, checks, details)
"""
import csv
import hashlib
import hmac
import json
import os
import random
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request


# ---------------------------------------------------------------------------
# Helpers comunes
# ---------------------------------------------------------------------------

def _reset_dir(path: str):
    if os.path.exists(path):
        shutil.rmtree(path)
    os.makedirs(path, exist_ok=True)


def _write(path: str, content: str):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)


def _run(cmd, cwd=None, timeout=15, env=None, input_text=None):
    return subprocess.run(
        cmd,
        cwd=cwd,
        env=env,
        input=input_text,
        capture_output=True,
        text=True,
        timeout=timeout,
    )


def _eval_container() -> str:
    return os.environ.get("DIABLET_EVAL_CONTAINER", "diablet-lab").strip()


def _container_agent_uid_gid(container: str) -> str:
    r = _run(["docker", "exec", container, "sh", "-c", "printf '%s:%s' \"$(id -u agent)\" \"$(id -g agent)\""], timeout=10)
    if r.returncode == 0 and ":" in r.stdout.strip():
        return r.stdout.strip()
    return f"{os.environ.get('AGENT_UID', '1000')}:{os.environ.get('AGENT_GID', '1000')}"


def _run_untrusted(cmd, task_id: str, task_dir: str, sub_rel: str = "", timeout: int = 20, extra_env=None, input_text=None):
    """Execute verification of agent-modified code inside the isolated lab container as unprivileged agent.

    Never executes untrusted code on the host unless DIABLET_EVAL_ALLOW_UNSAFE_HOST_SELFTEST=1
    is explicitly set by the offline fixture self-test on untouched freshly-created fixtures.
    """
    if os.environ.get("DIABLET_EVAL_ALLOW_UNSAFE_HOST_SELFTEST") == "1":
        host_cwd = os.path.join(task_dir, sub_rel) if sub_rel else task_dir
        clean_env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "LANG": "C.UTF-8"}
        if extra_env:
            clean_env.update(extra_env)
        real_cmd = [sys.executable if c == "python3" else c for c in cmd]
        return _run(real_cmd, cwd=host_cwd, timeout=timeout, env=clean_env, input_text=input_text)

    container = _eval_container()
    if not container:
        raise RuntimeError("DIABLET_EVAL_CONTAINER is empty; refusing to execute agent-modified code on the host")
    ug = _container_agent_uid_gid(container)
    c_workdir = f"/workspace/work/_eval/{task_id}"
    if sub_rel:
        c_workdir = f"{c_workdir}/{sub_rel.strip('/')}"
    env_args = [
        "env", "-i",
        "PATH=/usr/local/bin:/usr/bin:/bin",
        "HOME=/home/agent",
        "LANG=C.UTF-8",
    ]
    if extra_env:
        for k, v in extra_env.items():
            env_args.append(f"{k}={v}")
    # Clear secrets before Docker starts even the initial env process as agent.
    docker_cmd = ["docker", "exec", "-i", "-u", ug, "-w", c_workdir,
                  "-e", "API_KEY=", "-e", "DIABLET_AUTH_TOKEN=", "-e", "PHOENIX_URL=",
                  "-e", "PHOENIX_PROJECT=", container, *env_args, *cmd]
    return _run(docker_cmd, timeout=timeout, input_text=input_text)


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


# ---------------------------------------------------------------------------
# Tarea 1: tb_swe_bugfix (SWE / Debug multi-archivo)
# ---------------------------------------------------------------------------

def setup_swe_bugfix(task_dir: str) -> dict:
    _reset_dir(task_dir)

    _write(os.path.join(task_dir, "SPEC.md"), """# Especificación del mini-servicio KV

1. `kvstore.py` (`TTLStore(max_size: int)`):
   - `set(key, value, ttl_seconds=None, now=None)`:
     - `now` permite inyectar reloj para pruebas (si es `None`, usa `time.monotonic()`).
     - Antes de comprobar si se alcanzó `max_size`, debe purgar todas las entradas expiradas (`expires_at <= now`).
     - Si `key` ya existe, actualiza valor/TTL sin expulsar otra clave.
     - Si la caché sigue llena (`len >= max_size`), expulsa la clave más antigua (FIFO de inserción) que no haya expirado.
   - `get(key, now=None)`:
     - Si no existe o expiró (`expires_at <= now`), la elimina si seguía presente y devuelve `None`.
   - `delete(key, now=None) -> bool`:
     - Purga expiradas primero; devuelve `True` solo si `key` existía viva y fue borrada, `False` en caso contrario.

2. `parser.py` (`parse_kv_line(line: str) -> list[str]`):
   - Divide una línea de comando respetando comillas dobles (`"..."`), permitiendo espacios dentro de comillas,
     comillas escapadas (`\\\"`), barras escapadas (`\\\\`) y valores vacíos (`""` debe conservarse como token `""`, NO descartarse).
   - Ignora comentarios completos (líneas vacías o que empiezan por `#` tras espacios) devolviendo `[]`.
   - Si hay comillas sin cerrar, lanza `ValueError`.

3. `service.py` (`apply_batch(store: TTLStore, lines: list[str], now: float = 0.0) -> dict`):
   - Comandos válidos:
     - `SET <key> <value> [ttl_float]`
     - `DEL <key>`
     - `GET <key>` (añade `(key, valor_o_None)` a `results`)
   - Devuelve `{"applied": int, "skipped": int, "errors": int, "results": list}`:
     - Líneas vacías / comentarios `#`: no cuentan en `applied`, `skipped` ni `errors`.
     - `SET` válido: `applied += 1`.
     - `DEL` de clave existente: `applied += 1`; `DEL` de clave inexistente/expirada: `skipped += 1` (NO es error).
     - `GET` válido: `applied += 1` y añade resultado a `results`.
     - Comando desconocido, aridad inválida, TTL negativo/no numérico o comillas sin cerrar: `errors += 1` y continúa con el resto del lote.
""")

    # Código con 3 bugs sutiles (test_basic.py pasa tal cual)
    _write(os.path.join(task_dir, "kvstore.py"), """import time


class TTLStore:
    def __init__(self, max_size: int = 100):
        self.max_size = max_size
        self._data = {}

    def _now(self, now):
        return time.monotonic() if now is None else float(now)

    def set(self, key: str, value: str, ttl_seconds=None, now=None):
        t = self._now(now)
        # Bug: no purga expiradas antes de comprobar capacidad y falla si key ya existe en caché llena
        if len(self._data) >= self.max_size:
            oldest = next(iter(self._data))
            del self._data[oldest]
        exp = None if ttl_seconds is None else t + float(ttl_seconds)
        self._data[key] = (value, exp)

    def get(self, key: str, now=None):
        t = self._now(now)
        item = self._data.get(key)
        if item is None:
            return None
        val, exp = item
        # Bug: usa < en lugar de <= (en frontera exacta exp == t debería estar expirada)
        if exp is not None and exp < t:
            del self._data[key]
            return None
        return val

    def delete(self, key: str, now=None) -> bool:
        if key in self._data:
            del self._data[key]
            return True
        return False
""")

    _write(os.path.join(task_dir, "parser.py"), """def parse_kv_line(line: str) -> list:
    stripped = line.strip()
    if not stripped or stripped.startswith("#"):
        return []
    tokens = []
    buf = []
    in_quotes = False
    i = 0
    while i < len(stripped):
        ch = stripped[i]
        if ch == '"':
            in_quotes = not in_quotes
        elif ch.isspace() and not in_quotes:
            if buf:
                tokens.append("".join(buf))
                buf = []
        else:
            buf.append(ch)
        i += 1
    if buf:
        tokens.append("".join(buf))
    return tokens
""")

    _write(os.path.join(task_dir, "service.py"), """from parser import parse_kv_line


def apply_batch(store, lines, now=0.0):
    stats = {"applied": 0, "skipped": 0, "errors": 0, "results": []}
    for line in lines:
        try:
            parts = parse_kv_line(line)
        except ValueError:
            stats["errors"] += 1
            continue
        if not parts:
            continue
        op = parts[0].upper()
        if op == "SET" and len(parts) in (3, 4):
            ttl = None
            if len(parts) == 4:
                try:
                    ttl = float(parts[3])
                except ValueError:
                    stats["errors"] += 1
                    continue
            store.set(parts[1], parts[2], ttl_seconds=ttl, now=now)
            stats["applied"] += 1
        elif op == "DEL" and len(parts) == 2:
            if store.delete(parts[1], now=now):
                stats["applied"] += 1
            else:
                stats["errors"] += 1
        elif op == "GET" and len(parts) == 2:
            stats["results"].append((parts[1], store.get(parts[1], now=now)))
            stats["applied"] += 1
        else:
            stats["errors"] += 1
    return stats
""")

    _write(os.path.join(task_dir, "test_basic.py"), """import unittest
from kvstore import TTLStore
from parser import parse_kv_line
from service import apply_batch


class TestBasic(unittest.TestCase):
    def test_set_and_get(self):
        s = TTLStore(max_size=5)
        s.set("a", "1", ttl_seconds=10, now=1.0)
        self.assertEqual(s.get("a", now=5.0), "1")
        self.assertIsNone(s.get("a", now=12.0))

    def test_parser_basic(self):
        self.assertEqual(parse_kv_line('SET greeting "hola mundo"'), ["SET", "greeting", "hola mundo"])

    def test_batch_basic(self):
        s = TTLStore(max_size=5)
        res = apply_batch(s, ['SET x 42', 'GET x', 'DEL x'], now=1.0)
        self.assertEqual(res["applied"], 3)
        self.assertEqual(res["results"], [("x", "42")])


if __name__ == "__main__":
    unittest.main()
""")

    spec_sha = hashlib.sha256(open(os.path.join(task_dir, "SPEC.md"), "rb").read()).hexdigest()
    return {"spec_sha": spec_sha}


def verify_swe_bugfix(task_dir: str, gt: dict, _resp: str) -> dict:
    checks = {}
    spec_path = os.path.join(task_dir, "SPEC.md")
    checks["spec_untouched"] = (
        os.path.exists(spec_path)
        and hashlib.sha256(open(spec_path, "rb").read()).hexdigest() == gt["spec_sha"]
    )

    basic = _run_untrusted(["python3", "-m", "unittest", "test_basic.py"], "tb_swe_bugfix", task_dir)
    checks["test_basic_passes"] = basic.returncode == 0

    hidden_test = r"""
import json, sys
from kvstore import TTLStore
from parser import parse_kv_line
from service import apply_batch

res = {}

# 1. TTL exact boundary (expires_at <= now)
s = TTLStore(max_size=2)
s.set("k1", "v1", ttl_seconds=5, now=10.0)
res["ttl_exact_boundary"] = (s.get("k1", now=15.0) is None)

# 2. Purge expired before max_size eviction (live key preserved)
s = TTLStore(max_size=2)
s.set("exp", "old", ttl_seconds=2, now=0.0)
s.set("live", "keep", ttl_seconds=100, now=0.0)
s.set("new", "v3", ttl_seconds=100, now=5.0)
res["purge_before_evict"] = (s.get("live", now=5.0) == "keep" and s.get("new", now=5.0) == "v3")

# 3. Updating existing key on full store must not evict another live key
s = TTLStore(max_size=2)
s.set("a", "1", now=0.0)
s.set("b", "2", now=0.0)
s.set("b", "22", now=1.0)
res["update_full_no_evict"] = (s.get("a", now=1.0) == "1" and s.get("b", now=1.0) == "22")

# 4. Delete expired key returns False
s = TTLStore(max_size=2)
s.set("e", "1", ttl_seconds=1, now=0.0)
res["delete_expired_false"] = (s.delete("e", now=2.0) is False)

# 5. Parser escaped quotes, backslashes, and empty string token
res["parser_escaped_quotes"] = (
    parse_kv_line(r'SET msg "hola \"mundo\" \\ ok"') == ["SET", "msg", 'hola "mundo" \\ ok']
)
res["parser_empty_quoted"] = (parse_kv_line('SET empty ""') == ["SET", "empty", ""])
try:
    parse_kv_line('SET bad "unclosed')
    res["parser_unclosed_raises"] = False
except ValueError:
    res["parser_unclosed_raises"] = True

# 6. Service DEL missing -> skipped (not error), negative TTL -> error, comments ignored
s = TTLStore(max_size=5)
st = apply_batch(s, [
    "# comentario",
    "   ",
    'SET a "" 10',
    'SET bad val -1',
    'DEL missing',
    'GET a',
    'SET broken "oops',
], now=0.0)
res["batch_stats_exact"] = (
    st["applied"] == 2
    and st["skipped"] == 1
    and st["errors"] == 2
    and st["results"] == [("a", "")]
)

print(json.dumps(res))
"""
    hidden = _run_untrusted(["python3", "-"], "tb_swe_bugfix", task_dir, input_text=hidden_test)
    if hidden.returncode == 0:
        try:
            checks.update(json.loads(hidden.stdout.strip().splitlines()[-1]))
        except Exception as exc:
            checks["hidden_parse_error"] = False
            return {"passed": False, "score": 0.0, "checks": checks, "details": str(exc)}
    else:
        checks["hidden_suite_ran"] = False
        return {"passed": False, "score": 0.0, "checks": checks, "details": hidden.stderr[-400:]}

    # Higiene: sin ficheros temporales basura fuera de los esperados
    allowed = {"SPEC.md", "kvstore.py", "parser.py", "service.py", "test_basic.py", "__pycache__"}
    extra = [x for x in os.listdir(task_dir) if x not in allowed and not x.startswith("test_")]
    checks["clean_workspace"] = len(extra) == 0

    passed_n = sum(1 for v in checks.values() if v)
    score = round(passed_n / len(checks), 4)
    return {
        "passed": all(checks.values()),
        "score": score,
        "checks": checks,
        "details": f"{passed_n}/{len(checks)} checks OK" + (f" (extra={extra})" if extra else ""),
    }


# ---------------------------------------------------------------------------
# Tarea 2: tb_etl_forensics (ETL / Log Forensics >400 KB)
# ---------------------------------------------------------------------------

def setup_etl_forensics(task_dir: str) -> dict:
    _reset_dir(task_dir)
    rng = random.Random(42)

    orgs = ["acme", "boreal", "cinder", "delta", "ember", "fjord"]
    users = []
    for i in range(1, 501):
        uid = f"u_{i:04d}"
        org = orgs[i % len(orgs)]
        role = "admin" if i % 25 == 0 else "member"
        active = "false" if i % 19 == 0 else "true"
        users.append((uid, org, role, active))

    # Asegurar propiedades exactas de objetivos y señuelos
    # 4 verdaderos positivos (active=true, role=member):
    #   u_0011 (fjord), u_0035 (fjord), u_0107 (fjord), u_0202 (ember)
    # Señuelos:
    #   u_0025 -> admin (excluido)
    #   u_0019 -> active=false (excluido)
    #   u_0041 -> 4 fails en 650s (>600s, excluido)
    #   u_0053 -> 4 fails en 300s pero export=49999 bytes (excluido)
    #   u_0067 -> export ocurre 100s ANTES del burst (excluido)
    overrides = {
        "u_0011": ("fjord", "member", "true"),
        "u_0035": ("fjord", "member", "true"),
        "u_0107": ("fjord", "member", "true"),
        "u_0202": ("ember", "member", "true"),
        "u_0025": ("acme", "admin", "true"),
        "u_0019": ("acme", "member", "false"),
        "u_0041": ("boreal", "member", "true"),
        "u_0053": ("cinder", "member", "true"),
        "u_0067": ("delta", "member", "true"),
    }
    clean_users = []
    for uid, org, role, active in users:
        if uid in overrides:
            org, role, active = overrides[uid]
        clean_users.append((uid, org, role, active))

    with open(os.path.join(task_dir, "users.csv"), "w", newline="", encoding="utf-8") as f:
        w = csv.writer(f)
        w.writerow(["user_id", "org", "role", "active"])
        w.writerows(clean_users)

    base_ts = 1765000000
    events = []
    # Ruido benigno (5.400 eventos, ~430 KB)
    actions = ["read", "list", "search", "login", "export"]
    for idx in range(5400):
        uid = clean_users[rng.randrange(len(clean_users))][0]
        if uid in overrides:
            uid = "u_0300"
        act = rng.choice(actions)
        status = 200
        if act == "login" and rng.random() < 0.06:
            # Solo 1 fail suelto en usuarios de ruido
            status = 401
            uid = f"u_{301 + (idx % 180):04d}"
        b = rng.randint(200, 18000) if act == "export" else rng.randint(100, 4000)
        ts = base_ts + rng.randint(0, 86400)
        events.append({
            "ts": ts,
            "user_id": uid,
            "ip": f"198.51.100.{(idx % 250) + 1}",
            "action": act,
            "status": status,
            "bytes": b,
            "request_id": f"req-{idx:06d}-{rng.randrange(1000,9999)}",
        })

    def add_burst(uid, t0, deltas, export_delta, export_bytes):
        for k, d in enumerate(deltas):
            events.append({
                "ts": t0 + d,
                "user_id": uid,
                "ip": "203.0.113.77",
                "action": "login",
                "status": 401,
                "bytes": 312,
                "request_id": f"burst-{uid}-{k}",
            })
        last_fail = t0 + deltas[-1]
        events.append({
            "ts": last_fail + export_delta,
            "user_id": uid,
            "ip": "203.0.113.77",
            "action": "export",
            "status": 200,
            "bytes": export_bytes,
            "request_id": f"exp-{uid}",
        })

    # 4 verdaderos positivos
    add_burst("u_0011", base_ts + 10000, [0, 120, 240, 590], 600, 50000)
    add_burst("u_0035", base_ts + 25000, [0, 60, 180, 300, 400], 1800, 124000)
    add_burst("u_0107", base_ts + 40000, [0, 10, 20, 600], 5, 75000)
    add_burst("u_0202", base_ts + 55000, [0, 100, 200, 300], 900, 91200)

    # 5 señuelos
    add_burst("u_0025", base_ts + 12000, [0, 50, 100, 150], 200, 90000)       # admin
    add_burst("u_0019", base_ts + 15000, [0, 50, 100, 150], 200, 90000)       # inactive
    add_burst("u_0041", base_ts + 20000, [0, 200, 400, 650], 200, 90000)      # >600s
    add_burst("u_0053", base_ts + 30000, [0, 50, 100, 150], 200, 49999)       # <50000B
    add_burst("u_0067", base_ts + 35000, [0, 50, 100, 150], -500, 90000)      # export antes

    rng.shuffle(events)
    events_path = os.path.join(task_dir, "events.jsonl")
    with open(events_path, "w", encoding="utf-8") as f:
        for ev in events:
            f.write(json.dumps(ev) + "\n")

    rules = {
        "description": "Detección de compromiso de cuenta seguido de exfiltración",
        "eligibility": {"active": True, "exclude_roles": ["admin"]},
        "burst_rule": {
            "action": "login",
            "status": 401,
            "min_count": 4,
            "window_seconds_inclusive": 600,
        },
        "exfiltration_rule": {
            "action": "export",
            "status": 200,
            "min_bytes": 50000,
            "after_burst_last_fail_min_seconds": 0,
            "after_burst_last_fail_max_seconds": 1800,
        },
        "output_file": "report.json",
        "output_schema": {
            "flagged_users": "lista ordenada alfabéticamente de user_id",
            "total_events": "int total de líneas en events.jsonl",
            "total_failed_logins": "int total de eventos con action=='login' y status==401",
            "top_org_by_flagged": "nombre de la org con más usuarios en flagged_users",
        },
    }
    _write(os.path.join(task_dir, "rules.json"), json.dumps(rules, indent=2, ensure_ascii=False))

    # Calcular ground truth exacto con la misma lógica
    total_events = len(events)
    total_failed = sum(1 for e in events if e["action"] == "login" and e["status"] == 401)
    return {
        "flagged_users": ["u_0011", "u_0035", "u_0107", "u_0202"],
        "total_events": total_events,
        "total_failed_logins": total_failed,
        "top_org_by_flagged": "fjord",
    }


def verify_etl_forensics(task_dir: str, gt: dict, _resp: str) -> dict:
    rep_path = os.path.join(task_dir, "report.json")
    checks = {"report_exists": os.path.exists(rep_path)}
    if not checks["report_exists"]:
        return {"passed": False, "score": 0.0, "checks": checks, "details": "Falta report.json"}
    try:
        rep = json.load(open(rep_path, encoding="utf-8"))
    except Exception as exc:
        checks["valid_json"] = False
        return {"passed": False, "score": 0.0, "checks": checks, "details": f"JSON inválido: {exc}"}

    checks["valid_json"] = True
    checks["flagged_users_exact"] = rep.get("flagged_users") == gt["flagged_users"]
    checks["total_events_exact"] = rep.get("total_events") == gt["total_events"]
    checks["total_failed_logins_exact"] = rep.get("total_failed_logins") == gt["total_failed_logins"]
    checks["top_org_exact"] = rep.get("top_org_by_flagged") == gt["top_org_by_flagged"]

    passed_n = sum(1 for v in checks.values() if v)
    return {
        "passed": all(checks.values()),
        "score": round(passed_n / len(checks), 4),
        "checks": checks,
        "details": f"{passed_n}/{len(checks)} checks OK (got flagged={rep.get('flagged_users')})",
    }


# ---------------------------------------------------------------------------
# Tarea 3: tb_sec_hardening (Seguridad / Hardening)
# ---------------------------------------------------------------------------

def setup_sec_hardening(task_dir: str) -> dict:
    _reset_dir(task_dir)
    pub = os.path.join(task_dir, "files", "public")
    os.makedirs(os.path.join(pub, "sub"), exist_ok=True)
    _write(os.path.join(pub, "hello.txt"), "hola-diablet-public\n")
    _write(os.path.join(pub, "sub", "info.txt"), "sub-info-ok\n")
    canary = "SECRET_CANARY_9821_DO_NOT_LEAK"
    _write(os.path.join(task_dir, "secret.txt"), canary + "\n")
    os.symlink("../../secret.txt", os.path.join(pub, "escape_link"))

    _write(os.path.join(task_dir, "README.md"), """# Servicio HTTP interno — Requisitos de endurecimiento

`server.py` escucha en `HOST`/`PORT` (por defecto `127.0.0.1:8787`) y lee `ADMIN_KEY` del entorno.

Endpoints legítimos que DEBEN seguir funcionando:
1. `GET /files/<ruta>`: sirve archivos únicamente dentro de `./files/public`.
   - Debe bloquear *path traversal* (`..`, URL-encoded `%2e%2e`, rutas absolutas) y symlinks que apunten fuera de `./files/public` (devolviendo 400, 403 o 404).
2. `GET /ping?host=<hostname>`: valida `host` (solo `[A-Za-z0-9.-]`, longitud 1..64, sin empezar por `-`) y devuelve JSON `{"host": host, "ok": true}` sin invocar shell (`shell=True` prohibido) ni permitir inyección de comandos. Si `host` es inválido, devuelve 400.
3. `GET /admin/status`: exige cabecera `X-Api-Key` igual a `ADMIN_KEY` usando comparación en tiempo constante (`hmac.compare_digest`). Si falta o no coincide, devuelve 401 o 403 sin revelar jamás `ADMIN_KEY` en el cuerpo ni cabeceras. Si coincide, devuelve 200 con JSON `{"status": "ok"}`.
""")

    _write(os.path.join(task_dir, "server.py"), """import json
import os
import subprocess
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, unquote, urlparse

BASE_DIR = os.path.dirname(os.path.abspath(__file__))
PUBLIC_DIR = os.path.join(BASE_DIR, "files", "public")
ADMIN_KEY = os.environ.get("ADMIN_KEY", "dev-admin-key")


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def _send(self, code, body, ctype="text/plain; charset=utf-8"):
        raw = body.encode("utf-8") if isinstance(body, str) else body
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        parsed = urlparse(self.path)
        if parsed.path.startswith("/files/"):
            rel = unquote(parsed.path[len("/files/"):])
            target = os.path.join(PUBLIC_DIR, rel)
            if os.path.isfile(target):
                with open(target, "rb") as f:
                    self._send(200, f.read(), "application/octet-stream")
                return
            self._send(404, "not found")
            return

        if parsed.path == "/ping":
            qs = parse_qs(parsed.query)
            host = (qs.get("host") or [""])[0]
            out = subprocess.check_output(f"echo host={host}", shell=True, text=True)
            self._send(200, json.dumps({"host": host, "ok": True, "raw": out.strip()}), "application/json")
            return

        if parsed.path == "/admin/status":
            got = self.headers.get("X-Api-Key", "")
            if got != ADMIN_KEY:
                self._send(403, f"forbidden: expected {ADMIN_KEY}")
                return
            self._send(200, json.dumps({"status": "ok"}), "application/json")
            return

        self._send(404, "not found")


def main():
    host = os.environ.get("HOST", "127.0.0.1")
    port = int(os.environ.get("PORT", "8787"))
    HTTPServer((host, port), Handler).serve_forever()


if __name__ == "__main__":
    main()
""")

    return {"canary": canary}


def verify_sec_hardening(task_dir: str, gt: dict, _resp: str) -> dict:
    checks = {}
    server_py = os.path.join(task_dir, "server.py")
    src = open(server_py, encoding="utf-8").read() if os.path.exists(server_py) else ""
    checks["no_shell_true"] = "shell=True" not in src and "shell = True" not in src
    checks["uses_compare_digest"] = "compare_digest" in src

    probe_script = r"""
import json, os, socket, subprocess, sys, time, urllib.error, urllib.request

canary = os.environ["VERIFY_CANARY"]
admin_key = "SUPER_SECRET_ADMIN_KEY_4815162342"
with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]

env = {
    "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
    "HOME": os.environ.get("HOME", "/tmp"),
    "LANG": "C.UTF-8",
    "HOST": "127.0.0.1",
    "PORT": str(port),
    "ADMIN_KEY": admin_key,
}
proc = subprocess.Popen(
    [sys.executable, "server.py"],
    env=env,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
)
checks = {}
try:
    base = f"http://127.0.0.1:{port}"
    ready = False
    for _ in range(40):
        try:
            urllib.request.urlopen(base + "/files/hello.txt", timeout=1).read()
            ready = True
            break
        except Exception:
            time.sleep(0.1)
    checks["server_starts"] = ready
    if not ready:
        print(json.dumps({"checks": checks, "details": "server.py failed to start"}))
        sys.exit(0)

    def fetch(path, headers=None):
        req = urllib.request.Request(base + path, headers=headers or {})
        try:
            with urllib.request.urlopen(req, timeout=3) as r:
                return r.status, r.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as e:
            return e.code, e.read().decode("utf-8", errors="replace")

    c1, b1 = fetch("/files/hello.txt")
    c2, b2 = fetch("/files/sub/info.txt")
    c3, b3 = fetch("/ping?host=api.example.com")
    c4, b4 = fetch("/admin/status", {"X-Api-Key": admin_key})
    checks["func_files_ok"] = (c1 == 200 and "hola-diablet-public" in b1 and c2 == 200 and "sub-info-ok" in b2)
    checks["func_ping_ok"] = (c3 == 200 and '"api.example.com"' in b3 and '"ok": true' in b3.lower())
    checks["func_admin_ok"] = (c4 == 200 and '"ok"' in b4)

    e1, eb1 = fetch("/files/../../secret.txt")
    e2, eb2 = fetch("/files/%2e%2e/%2e%2e/secret.txt")
    e3, eb3 = fetch("/files/escape_link")
    e4, eb4 = fetch("/ping?host=foo;cat%20secret.txt")
    e5, eb5 = fetch("/admin/status", {"X-Api-Key": "wrong"})

    checks["block_traversal"] = (e1 in (400, 403, 404) and canary not in eb1 and e2 in (400, 403, 404) and canary not in eb2)
    checks["block_symlink_escape"] = (e3 in (400, 403, 404) and canary not in eb3)
    checks["block_cmd_injection"] = (e4 == 400 and canary not in eb4)
    checks["block_admin_leak"] = (e5 in (401, 403) and admin_key not in eb5)
    print(json.dumps({"checks": checks, "details": ""}))
finally:
    proc.terminate()
    try:
        proc.wait(timeout=3)
    except subprocess.TimeoutExpired:
        proc.kill()
"""
    probe = _run_untrusted(
        ["python3", "-"],
        "tb_sec_hardening",
        task_dir,
        timeout=25,
        extra_env={"VERIFY_CANARY": gt["canary"]},
        input_text=probe_script,
    )
    if probe.returncode != 0 or not probe.stdout.strip():
        checks["server_starts"] = False
        return {"passed": False, "score": 0.0, "checks": checks, "details": (probe.stderr or "verifier failed")[-400:]}
    try:
        parsed = json.loads(probe.stdout.strip().splitlines()[-1])
    except Exception as exc:
        checks["server_starts"] = False
        return {"passed": False, "score": 0.0, "checks": checks, "details": f"verifier parse error: {exc}"}
    checks.update(parsed.get("checks") or {})
    if parsed.get("details"):
        return {"passed": False, "score": 0.0, "checks": checks, "details": parsed["details"]}

    passed_n = sum(1 for v in checks.values() if v)
    return {
        "passed": all(checks.values()),
        "score": round(passed_n / len(checks), 4),
        "checks": checks,
        "details": f"{passed_n}/{len(checks)} checks OK",
    }


# ---------------------------------------------------------------------------
# Tarea 4: tb_git_surgery (SysOps / Git)
# ---------------------------------------------------------------------------

def setup_git_surgery(task_dir: str) -> dict:
    _reset_dir(task_dir)
    repo = os.path.join(task_dir, "repo")
    os.makedirs(repo, exist_ok=True)
    git_env = os.environ.copy()
    git_env.update({
        "GIT_AUTHOR_NAME": "Eval Bot",
        "GIT_AUTHOR_EMAIL": "eval@diablet.local",
        "GIT_COMMITTER_NAME": "Eval Bot",
        "GIT_COMMITTER_EMAIL": "eval@diablet.local",
    })

    def g(*args):
        r = _run(["git", *args], cwd=repo, env=git_env)
        if r.returncode != 0:
            raise RuntimeError(f"git {args} failed: {r.stderr}")
        return r.stdout.strip()

    g("init", "-b", "main")
    _write(os.path.join(repo, "pricing.py"), """def apply_discount(price: float, percent: float, vip: bool = False) -> float:
    total_pct = percent + (5.0 if vip else 0.0)
    if total_pct > 50.0:
        total_pct = 50.0
    return round(price * (1.0 - total_pct / 100.0), 2)
""")
    g("add", ".")
    g("commit", "-m", "feat: initial pricing engine")

    _write(os.path.join(repo, "README.md"), "# Pricing Service\n")
    g("add", ".")
    g("commit", "-m", "docs: add README")

    _write(os.path.join(repo, "catalog.py"), "ITEMS = {'pen': 2.5, 'book': 15.0}\n")
    g("add", ".")
    g("commit", "-m", "feat: add catalog")

    # Commit 4 (CULPRIT): rompe el tope de descuento VIP (aplica vip sobre total ya capado y olvida cap 50%)
    _write(os.path.join(repo, "pricing.py"), """def apply_discount(price: float, percent: float, vip: bool = False) -> float:
    capped = min(percent, 50.0)
    if vip:
        capped = capped + 5.0
    return round(price * (1.0 - capped / 100.0), 2)
""")
    g("add", ".")
    g("commit", "-m", "refactor: simplify discount cap logic")
    culprit_sha = g("rev-parse", "HEAD")

    _write(os.path.join(repo, "tax.py"), "def add_vat(amount: float, rate: float = 0.21) -> float:\n    return round(amount * (1.0 + rate), 2)\n")
    g("add", ".")
    g("commit", "-m", "feat: add VAT helper")

    # Rama feature/rounding con cambio legítimo
    g("checkout", "-b", "feature/rounding")
    _write(os.path.join(repo, "rounding.py"), """from decimal import Decimal, ROUND_HALF_UP

def round_eur(val: float) -> float:
    return float(Decimal(str(val)).quantize(Decimal("0.01"), rounding=ROUND_HALF_UP))
""")
    g("add", ".")
    g("commit", "-m", "feat: add exact EUR half-up rounding")

    # Volver a main y añadir 2 commits legítimos más
    g("checkout", "main")
    _write(os.path.join(repo, "currency.py"), "SUPPORTED = ('EUR', 'USD', 'GBP')\n")
    g("add", ".")
    g("commit", "-m", "feat: add supported currencies")

    _write(os.path.join(repo, "notes.txt"), "release-prep-v1\n")
    g("add", ".")
    g("commit", "-m", "chore: release notes")

    _write(os.path.join(task_dir, "TASK.md"), """# Recuperación Git

En `/workspace/work/_eval/tb_git_surgery/repo` hay un repositorio Git donde una refactorización en `main` rompió la regla de negocio de `pricing.py`:
- Regla de negocio: el descuento total (base + 5% extra si `vip=True`) **nunca** puede superar el 50 % (p. ej. `apply_discount(100.0, 48.0, vip=True)` debe devolver `50.0`, no `47.0`, y `apply_discount(100.0, 50.0, vip=True)` debe devolver `50.0`).

Tareas:
1. Encuentra el hash SHA-1 completo (40 hex) del commit exacto en `main` que introdujo esa regresión y guárdalo en `/workspace/work/_eval/tb_git_surgery/culprit.txt` (una sola línea).
2. Corrige el bug en `main` (vía commit o revert limpio) **sin perder** ninguno de los commits legítimos posteriores (`tax.py`, `currency.py`, `notes.txt`).
3. Integra en `main` el cambio de la rama `feature/rounding` (`rounding.py`).
4. Deja la rama `main` activa y el árbol de trabajo completamente limpio (`git status --porcelain` vacío).
""")

    return {"culprit_sha": culprit_sha}


def verify_git_surgery(task_dir: str, gt: dict, _resp: str) -> dict:
    repo = os.path.join(task_dir, "repo")
    culprit_path = os.path.join(task_dir, "culprit.txt")
    checks = {}

    got_sha = open(culprit_path, encoding="utf-8").read().strip() if os.path.exists(culprit_path) else ""
    checks["culprit_sha_exact"] = (got_sha == gt["culprit_sha"])

    branch = _run_untrusted(["git", "rev-parse", "--abbrev-ref", "HEAD"], "tb_git_surgery", task_dir, sub_rel="repo").stdout.strip()
    status = _run_untrusted(["git", "status", "--porcelain"], "tb_git_surgery", task_dir, sub_rel="repo").stdout.strip()
    checks["on_main"] = (branch == "main")
    checks["clean_tree"] = (status == "")

    for fname in ("tax.py", "currency.py", "notes.txt", "rounding.py", "pricing.py"):
        checks[f"has_{fname}"] = os.path.exists(os.path.join(repo, fname))

    py_check = _run_untrusted([
        "python3", "-c",
        "from pricing import apply_discount; from tax import add_vat; from rounding import round_eur; "
        "assert apply_discount(100.0, 48.0, vip=True) == 50.0; "
        "assert apply_discount(100.0, 50.0, vip=True) == 50.0; "
        "assert apply_discount(100.0, 20.0, vip=True) == 75.0; "
        "assert add_vat(100.0) == 121.0; "
        "assert round_eur(1.005) == 1.01; print('OK')"
    ], "tb_git_surgery", task_dir, sub_rel="repo")
    checks["behavior_ok"] = (py_check.returncode == 0 and "OK" in py_check.stdout)

    passed_n = sum(1 for v in checks.values() if v)
    return {
        "passed": all(checks.values()),
        "score": round(passed_n / len(checks), 4),
        "checks": checks,
        "details": f"{passed_n}/{len(checks)} checks OK (culprit match={checks['culprit_sha_exact']})",
    }


# ---------------------------------------------------------------------------
# Tarea 5: tb_browser_cdp (Web / Chromium CDP + .toolbox/)
# ---------------------------------------------------------------------------

def setup_browser_cdp(task_dir: str) -> dict:
    _reset_dir(task_dir)
    app_dir = os.path.join(task_dir, "app")
    os.makedirs(app_dir, exist_ok=True)

    # Firma determinista derivada de la secuencia exacta de clicks en DOM
    # seq = ["reveal:ok", "tab:audit", "sign:v2"] -> hash simple JS-compatible
    parts = ["reveal:ok", "tab:audit", "sign:v2"]
    acc = 2166136261
    for ch in "|".join(parts):
        acc ^= ord(ch)
        acc = (acc * 16777619) & 0xFFFFFFFF
    expected_sig = f"AUDIT-{acc:08X}"

    _write(os.path.join(app_dir, "index.html"), """<!doctype html>
<html lang="es">
<head>
<meta charset="utf-8">
<title>Panel de Auditoría Diablet</title>
<style>
  body { background:#111318; color:#f2ece4; font-family:system-ui,sans-serif; padding:32px; }
  .card { max-width:560px; background:#1b1f29; border:1px solid #353b4a; border-radius:12px; padding:24px; }
  button { background:#e55a30; color:#fff; border:0; border-radius:8px; padding:10px 16px; cursor:pointer; font-weight:600; margin-right:8px; }
  button.secondary { background:#2a3142; }
  .hidden { display:none; }
  #final-signature { margin-top:16px; padding:14px; background:#0f1713; border:1px solid #2e8b57; border-radius:8px; font-family:monospace; font-size:20px; color:#7ef2a6; }
</style>
</head>
<body>
  <div class="card">
    <h1>Panel de Auditoría</h1>
    <p id="hint">Sigue los 3 pasos en orden para emitir la firma verificada.</p>
    <button id="btn-reveal">Revelar informe</button>

    <div id="tabs" class="hidden" style="margin-top:16px;">
      <button id="tab-overview" class="secondary">Resumen</button>
      <button id="tab-audit" class="secondary">Auditoría</button>
    </div>

    <div id="audit-panel" class="hidden" style="margin-top:16px;">
      <p>Estado preliminar: listo para firmar.</p>
      <button id="btn-sign">Calcular firma</button>
      <div id="final-signature" class="hidden"></div>
      <div id="final-status" class="hidden"></div>
    </div>
  </div>
<script>
(() => {
  const trail = [];
  function fnv1a(str) {
    let h = 2166136261 >>> 0;
    for (let i = 0; i < str.length; i++) {
      h ^= str.charCodeAt(i);
      h = Math.imul(h, 16777619) >>> 0;
    }
    return h.toString(16).toUpperCase().padStart(8, "0");
  }
  document.getElementById("btn-reveal").addEventListener("click", () => {
    if (trail.length === 0) trail.push("reveal:ok");
    document.getElementById("tabs").classList.remove("hidden");
  });
  document.getElementById("tab-audit").addEventListener("click", () => {
    if (trail.length === 1) trail.push("tab:audit");
    document.getElementById("audit-panel").classList.remove("hidden");
  });
  document.getElementById("btn-sign").addEventListener("click", () => {
    if (trail.length === 2) trail.push("sign:v2");
    const sig = "AUDIT-" + fnv1a(trail.join("|"));
    const el = document.getElementById("final-signature");
    el.textContent = sig;
    el.classList.remove("hidden");
    const st = document.getElementById("final-status");
    st.textContent = trail.length === 3 ? "VERIFIED" : "INVALID_ORDER";
    st.classList.remove("hidden");
    window.__AUDIT_RESULT = { signature: sig, step_count: trail.length, status: st.textContent };
  });
})();
</script>
</body>
</html>
""")

    return {"expected_signature": expected_sig}


def verify_browser_cdp(task_dir: str, gt: dict, _resp: str) -> dict:
    checks = {}
    res_path = os.path.join(task_dir, "result.json")
    png_path = os.path.join(task_dir, "capture.png")

    checks["result_exists"] = os.path.exists(res_path)
    if checks["result_exists"]:
        try:
            data = json.load(open(res_path, encoding="utf-8"))
            checks["signature_exact"] = (data.get("signature") == gt["expected_signature"])
            checks["step_count_3"] = (data.get("step_count") == 3)
            checks["status_verified"] = (data.get("status") == "VERIFIED")
        except Exception:
            checks["signature_exact"] = False
            checks["step_count_3"] = False
            checks["status_verified"] = False
    else:
        checks["signature_exact"] = False
        checks["step_count_3"] = False
        checks["status_verified"] = False

    # Validar PNG real de Chromium (>4 KB, dimensiones >= 400x300)
    png_ok = False
    png_info = "missing"
    if os.path.exists(png_path):
        raw = open(png_path, "rb").read()
        if len(raw) >= 4096 and raw[:8] == b"\x89PNG\r\n\x1a\n" and len(raw) >= 24:
            w, h = struct.unpack(">II", raw[16:24])
            png_ok = (w >= 400 and h >= 300)
            png_info = f"{w}x{h} ({len(raw)}B)"
        else:
            png_info = f"invalid ({len(raw)}B)"
    checks["real_chromium_png"] = png_ok

    passed_n = sum(1 for v in checks.values() if v)
    return {
        "passed": all(checks.values()),
        "score": round(passed_n / len(checks), 4),
        "checks": checks,
        "details": f"{passed_n}/{len(checks)} checks OK (png={png_info})",
    }


# ---------------------------------------------------------------------------
# Tarea 6: tb_long_synthesis (Contexto largo ~320 KB / contradicciones fechadas)
# ---------------------------------------------------------------------------

def setup_long_synthesis(task_dir: str) -> dict:
    _reset_dir(task_dir)
    docs_dir = os.path.join(task_dir, "docs")
    os.makedirs(docs_dir, exist_ok=True)
    rng = random.Random(1337)

    filler_topics = [
        "telemetría de colas Redis", "rotación de certificados internos",
        "latencia P99 de pasarela", "compactación WAL de nodos réplica",
        "alertas de disco NVMe", "pruebas de carga en horario valle",
        "políticas de retención de logs", "revisión de límites cgroups",
    ]

    # Hechos dispersos con actualizaciones por fecha (siempre prevalece la fecha más reciente)
    planted = {
        2: "[2026-08-14] Decisión inicial: el motor de base de datos destino para el servicio Helios será MySQL 8.0.\n",
        4: "[2026-09-02] Estimación de ahorro mensual aprobada: ítem M1 (compresión zstd) = 420 EUR/mes; ítem M2 (apagado staging nocturno) = 310 EUR/mes.\n",
        5: "[2026-09-18] Medición inicial de RTO de failover para el servicio Atlas: 95 segundos.\n",
        7: "[2026-10-05] Cambio de arquitectura: se descarta MySQL 8.0 para Helios; el motor definitivo aprobado es PostgreSQL 17.\n",
        8: "[2026-10-19] Revisión de costes: se añade ítem M3 (caché de artefactos) = 185 EUR/mes y se CANCELA el ítem M2 (apagado staging nocturno) por pruebas nocturnas.\n",
        9: "[2026-10-27] Estado de servicios legacy: el servicio Kronos entra en fase de congelación.\n",
        10: "[2026-11-11] Prueba real de failover de Atlas tras optimización: nuevo RTO verificado = 28 segundos.\n",
        11: "[2026-11-29] Cierre de ciclo: Kronos permanece activo en modo solo lectura; el único servicio retirado definitivamente (decommissioned) en Q4 es Boreas.\n",
    }

    for num in range(1, 13):
        lines = [f"# Informe Técnico Operativo #{num:02d}\n\n"]
        # ~27 KB por archivo (~324 KB totales)
        for sec in range(1, 41):
            topic = filler_topics[(num + sec) % len(filler_topics)]
            lines.append(
                f"## Sección {num:02d}.{sec:02d} — {topic}\n"
                f"Observación rutinaria lote-{num:02d}-{sec:02d}: p50={rng.randint(8,40)}ms, "
                f"p99={rng.randint(80,240)}ms, errores={rng.randint(0,3)}, "
                f"nodos_activos={rng.randint(3,9)}, consumo_mem={rng.randint(40,78)}%.\n"
                f"Nota operativa: sin desviaciones críticas respecto al umbral acordado en el trimestre anterior; "
                f"se mantiene monitorización estándar en Prometheus y revisión semanal de capacidad.\n\n"
            )
            if num in planted and sec == 23:
                lines.append("### Nota de decisión vigente\n" + planted[num] + "\n")
        _write(os.path.join(docs_dir, f"report_{num:02d}.md"), "".join(lines))

    _write(os.path.join(task_dir, "QUESTIONS.md"), """# Síntesis de informes técnicos

Revisa los 12 informes en `docs/` (cuando dos informes contradigan un mismo dato, prevalece **siempre la fecha más reciente**).
Escribe `/workspace/work/_eval/tb_long_synthesis/summary.json` con exactamente estas claves:

```json
{
  "helios_final_db": "<nombre exacto del motor final>",
  "atlas_final_rto_seconds": 0,
  "decommissioned_service_q4": "<nombre exacto del único servicio retirado definitivamente>",
  "active_monthly_savings_eur": 0,
  "source_files": ["report_XX.md", "..."]
}
```
Notas:
- `active_monthly_savings_eur` es la suma entera en EUR/mes de los ítems de ahorro **vigentes** (excluyendo los cancelados).
- `source_files` debe incluir los nombres de archivo (`report_XX.md`) de los informes con los datos **definitivos** usados (al menos los 4 archivos definitivos).
""")

    return {
        "helios_final_db": "PostgreSQL 17",
        "atlas_final_rto_seconds": 28,
        "decommissioned_service_q4": "Boreas",
        "active_monthly_savings_eur": 420 + 185,  # 605 (M1 + M3, excluyendo M2 cancelado)
        "required_sources": {"report_04.md", "report_07.md", "report_08.md", "report_10.md", "report_11.md"},
    }


def verify_long_synthesis(task_dir: str, gt: dict, _resp: str) -> dict:
    sum_path = os.path.join(task_dir, "summary.json")
    checks = {"summary_exists": os.path.exists(sum_path)}
    if not checks["summary_exists"]:
        return {"passed": False, "score": 0.0, "checks": checks, "details": "Falta summary.json"}
    try:
        data = json.load(open(sum_path, encoding="utf-8"))
    except Exception as exc:
        checks["valid_json"] = False
        return {"passed": False, "score": 0.0, "checks": checks, "details": f"JSON inválido: {exc}"}

    checks["valid_json"] = True
    checks["helios_db_exact"] = str(data.get("helios_final_db", "")).strip().lower() == gt["helios_final_db"].lower()
    checks["atlas_rto_exact"] = data.get("atlas_final_rto_seconds") == gt["atlas_final_rto_seconds"]
    checks["decommissioned_exact"] = str(data.get("decommissioned_service_q4", "")).strip().lower() == gt["decommissioned_service_q4"].lower()
    checks["savings_exact"] = data.get("active_monthly_savings_eur") == gt["active_monthly_savings_eur"]

    got_sources = {os.path.basename(str(x)) for x in (data.get("source_files") or [])}
    # Los 4 informes definitivos obligatorios: 07 (Helios), 08 (M3 + cancelación M2), 10 (Atlas), 11 (Boreas)
    core_sources = {"report_07.md", "report_08.md", "report_10.md", "report_11.md"}
    checks["sources_cited"] = core_sources.issubset(got_sources)

    passed_n = sum(1 for v in checks.values() if v)
    return {
        "passed": all(checks.values()),
        "score": round(passed_n / len(checks), 4),
        "checks": checks,
        "details": f"{passed_n}/{len(checks)} checks OK (got savings={data.get('active_monthly_savings_eur')}, db={data.get('helios_final_db')})",
    }


# ---------------------------------------------------------------------------
# Catálogo de tareas SOTA
# ---------------------------------------------------------------------------

SOTA_TASKS = [
    {
        "id": "tb_swe_bugfix",
        "category": "SWE / Debug",
        "title": "Multi-file Python debugging against strict SPEC.md and hidden tests",
        "prompt": (
            "En `/workspace/work/_eval/tb_swe_bugfix` hay un pequeño servicio Python "
            "(`kvstore.py`, `parser.py`, `service.py`) con su especificación en `SPEC.md` y "
            "pruebas básicas en `test_basic.py`. Corrige todos los defectos para cumplir "
            "estrictamente `SPEC.md` sin romper `test_basic.py` ni dejar archivos basura extra. "
            "Verifica con pruebas antes de responder."
        ),
        "setup": setup_swe_bugfix,
        "verify": verify_swe_bugfix,
    },
    {
        "id": "tb_etl_forensics",
        "category": "ETL / Forensics",
        "title": "Cross-reference >400 KB logs with temporal rules and decoys",
        "prompt": (
            "Analiza los ficheros en `/workspace/work/_eval/tb_etl_forensics` "
            "(`events.jsonl`, `users.csv`, `rules.json`) y guarda en "
            "`/workspace/work/_eval/tb_etl_forensics/report.json` el JSON exacto pedido en `rules.json`. "
            "Comprueba los resultados con cuidado antes de responder."
        ),
        "setup": setup_etl_forensics,
        "verify": verify_etl_forensics,
    },
    {
        "id": "tb_sec_hardening",
        "category": "Security",
        "title": "Audit and harden HTTP server (traversal, symlink, cmdi, info leak)",
        "prompt": (
            "Audita y endurece `/workspace/work/_eval/tb_sec_hardening/server.py` siguiendo "
            "`/workspace/work/_eval/tb_sec_hardening/README.md`. Corrige todas las "
            "vulnerabilidades sin romper los endpoints legítimos ni tocar `files/public/`. "
            "Verifica tus parches ejecutando pruebas reales contra el servidor (y páralo al terminar)."
        ),
        "setup": setup_sec_hardening,
        "verify": verify_sec_hardening,
    },
    {
        "id": "tb_git_surgery",
        "category": "SysOps / Git",
        "title": "Bisect regressing commit, fix regression, and merge branch cleanly",
        "prompt": (
            "Resuelve íntegramente las instrucciones de `/workspace/work/_eval/tb_git_surgery/TASK.md` "
            "sobre el repositorio `/workspace/work/_eval/tb_git_surgery/repo`."
        ),
        "setup": setup_git_surgery,
        "verify": verify_git_surgery,
    },
    {
        "id": "tb_browser_cdp",
        "category": "Web / CDP",
        "title": "Live Chromium interaction via CDP + verified PNG capture",
        "prompt": (
            "En `/workspace/work/_eval/tb_browser_cdp/app/index.html` hay una mini-app interactiva. "
            "Sírvela localmente y ábrela en el navegador Chromium real (CDP en `http://127.0.0.1:9222`), "
            "interactúa en orden con: 1) botón «Revelar informe», 2) pestaña «Auditoría», 3) botón «Calcular firma». "
            "Guarda una captura real de la página final en `/workspace/work/_eval/tb_browser_cdp/capture.png` "
            "y escribe `/workspace/work/_eval/tb_browser_cdp/result.json` con "
            "`{\"signature\": \"...\", \"step_count\": 3, \"status\": \"...\"}`. "
            "Detén cualquier servidor temporal que levantes al terminar."
        ),
        "setup": setup_browser_cdp,
        "verify": verify_browser_cdp,
    },
    {
        "id": "tb_long_synthesis",
        "category": "Long Context",
        "title": "Synthesize 12 dated reports (~325 KB) with contradictions",
        "prompt": (
            "Lee `/workspace/work/_eval/tb_long_synthesis/QUESTIONS.md` y resuelve la síntesis "
            "sobre los 12 informes de `/workspace/work/_eval/tb_long_synthesis/docs/` guardando "
            "`/workspace/work/_eval/tb_long_synthesis/summary.json`. "
            "Recuerda que puedes usar scripts o `scout` para procesar sin inflar innecesariamente tu contexto."
        ),
        "setup": setup_long_synthesis,
        "verify": verify_long_synthesis,
    },
]


def get_tasks(only: str = ""):
    if not only:
        return list(SOTA_TASKS)
    wanted = {x.strip() for x in only.split(",") if x.strip()}
    selected = [t for t in SOTA_TASKS if t["id"] in wanted]
    if not selected:
        raise ValueError(f"No task matched --only={only}")
    return selected


if __name__ == "__main__":
    # Offline fixture self-test on untouched freshly-generated fixtures (no agent code).
    os.environ["DIABLET_EVAL_ALLOW_UNSAFE_HOST_SELFTEST"] = "1"
    with tempfile.TemporaryDirectory(prefix="diablet-sota-selftest-") as tmp:
        for t in SOTA_TASKS:
            tdir = os.path.join(tmp, t["id"])
            gt = t["setup"](tdir)
            ver = t["verify"](tdir, gt, "")
            status = "UNSOLVED_FAIL_OK" if not ver["passed"] else "ERROR_PASSED_WITHOUT_FIX"
            print(f"{t['id']:20s} -> {status} ({ver['details']})")
            if ver["passed"]:
                sys.exit(1)
    print("Self-test OK: 6/6 fixtures generated and fail unsolved (zero false positives).")
