#!/usr/bin/env python3
"""SOTA benchmark runner for Diablet + Arize Phoenix Experiments integration (0 deps).

Typical usage:
  ./eval/lab.sh up --build --toolbox empty
  python3 eval/run_sota.py --mode normal --model glm-5.4 --label baseline-normal
  python3 eval/run_sota.py --mode intense --model glm-5.4 --label baseline-intense
  python3 eval/run_sota.py --compare eval/results/A.json eval/results/B.json
  ./eval/lab.sh down
"""
import argparse
import datetime as dt
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

from suite_sota import SOTA_TASKS, get_tasks


ROOT_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
DEFAULT_LAB_WS = os.path.join(ROOT_DIR, "eval", ".lab", "workspace")
DEFAULT_LAB_TOKEN = os.path.join(ROOT_DIR, "eval", ".lab", "auth.token")
RESULTS_DIR = os.path.join(ROOT_DIR, "eval", "results")
PHOENIX_DATASET_NAME = "diablet-sota-v1"


# ---------------------------------------------------------------------------
# Utilidades HTTP (Diablet + Phoenix, Python stdlib)
# ---------------------------------------------------------------------------

def http_json(url: str, method: str = "GET", body=None, headers=None, timeout: int = 30):
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read().decode("utf-8", errors="replace")
            return r.status, (json.loads(raw) if raw.strip() else {})
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        raise RuntimeError(f"HTTP {e.code} {method} {url}: {raw[:400]}") from e


def login_cookie(base_url: str, token: str) -> str:
    if not token:
        return ""
    req = urllib.request.Request(
        base_url + "/api/auth/login",
        data=json.dumps({"token": token}).encode("utf-8"),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=10) as r:
        sc = r.headers.get("Set-Cookie", "")
        return sc.split(";")[0] if sc else ""


def diablet_json(base_url: str, cookie: str, method: str, path: str, body=None, timeout: int = 30):
    hdrs = {"Cookie": cookie} if cookie else {}
    _, data = http_json(base_url + path, method=method, body=body, headers=hdrs, timeout=timeout)
    return data


def resolve_model_selection(base_url: str, cookie: str, want_provider: str, want_model: str):
    inv = diablet_json(base_url, cookie, "GET", "/api/models")
    models = inv.get("models") or []
    active_id = inv.get("active_id", "")
    scout_model = inv.get("scout_model", "")

    chosen_provider = want_provider
    chosen_model = want_model

    if chosen_provider:
        match = next((m for m in models if m.get("id") == chosen_provider or m.get("name") == chosen_provider), None)
        if not match:
            raise RuntimeError(f"Provider not found: {chosen_provider}")
        chosen_provider = match["id"]
        if not chosen_model:
            chosen_model = match.get("model", "")
    elif chosen_model:
        # Buscar primero el activo si contiene ese modelo o ya lo tiene configurado
        def has_model(prof):
            if prof.get("model") == chosen_model:
                return True
            for am in prof.get("available_models") or []:
                if am.get("id") == chosen_model:
                    return True
            return False

        active_prof = next((m for m in models if m.get("id") == active_id), None)
        if active_prof and has_model(active_prof):
            chosen_provider = active_prof["id"]
        else:
            found = next((m for m in models if has_model(m)), None)
            if found:
                chosen_provider = found["id"]
            elif active_prof:
                chosen_provider = active_prof["id"]
            elif models:
                chosen_provider = models[0]["id"]
    else:
        active_prof = next((m for m in models if m.get("id") == active_id), None) or (models[0] if models else {})
        chosen_provider = active_prof.get("id", "")
        chosen_model = active_prof.get("model", "")

    return {
        "provider_id": chosen_provider,
        "model": chosen_model,
        "scout_model": scout_model or "(inherited)",
    }


def list_scout_ids(base_url: str, cookie: str) -> set:
    try:
        res = diablet_json(base_url, cookie, "GET", "/api/scout/runs", timeout=10)
        runs = res.get("runs") if isinstance(res, dict) else res
        if isinstance(runs, list):
            return {r.get("id") for r in runs if isinstance(r, dict) and r.get("id")}
    except Exception:
        pass
    return set()


def run_chat_sse(base_url: str, cookie: str, payload: dict, timeout: int = 360):
    headers = {"Content-Type": "application/json", "Accept": "text/event-stream"}
    if cookie:
        headers["Cookie"] = cookie
    req = urllib.request.Request(
        base_url + "/api/chat",
        data=json.dumps(payload).encode("utf-8"),
        headers=headers,
        method="POST",
    )
    deltas = []
    turn_done = {}
    errors = []
    paused_reason = ""
    peak_ctx = 0
    bash_commands = []
    bash_errors = 0
    bash_timeouts = 0
    truncated_outputs = 0
    images_captured = 0
    used_toolbox = False
    edited_memory = False
    invoked_scout_cmd = 0

    mem_write_re = re.compile(r"(DIABLET_MEMORY|\.diablet/memory)")
    toolbox_re = re.compile(r"(\.toolbox|cdp\.py)")
    scout_re = re.compile(r"(^|[;&|\s(])scout(\s|$)")

    with urllib.request.urlopen(req, timeout=timeout) as r:
        event_name = "message"
        data_lines = []
        for raw in r:
            line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
            if line == "":
                if data_lines:
                    try:
                        obj = json.loads("\n".join(data_lines))
                    except json.JSONDecodeError:
                        obj = {}
                    if event_name == "delta":
                        deltas.append(obj.get("text", ""))
                    elif event_name == "usage":
                        ctx = obj.get("context_tokens", 0) or 0
                        if ctx > peak_ctx:
                            peak_ctx = ctx
                    elif event_name == "tool_start":
                        cmd = obj.get("command", "") or ""
                        bash_commands.append(cmd)
                        if toolbox_re.search(cmd):
                            used_toolbox = True
                        if mem_write_re.search(cmd):
                            edited_memory = True
                        if scout_re.search(cmd):
                            invoked_scout_cmd += 1
                    elif event_name == "tool_end":
                        if (obj.get("exit_code", 0) or 0) != 0:
                            bash_errors += 1
                        if obj.get("timed_out"):
                            bash_timeouts += 1
                        if (obj.get("truncated_bytes", 0) or 0) > 0:
                            truncated_outputs += 1
                        imgs = obj.get("images") or []
                        images_captured += len(imgs)
                    elif event_name == "paused":
                        paused_reason = obj.get("pause_reason") or obj.get("reason") or "paused"
                        turn_done = obj
                    elif event_name == "turn_done":
                        turn_done = obj
                        ctx = obj.get("context_tokens", 0) or 0
                        if ctx > peak_ctx:
                            peak_ctx = ctx
                    elif event_name == "error":
                        errors.append(obj.get("message", "error"))
                event_name = "message"
                data_lines = []
                continue
            if line.startswith("event:"):
                event_name = line[6:].strip()
            elif line.startswith("data:"):
                data_lines.append(line[5:].strip())

    return {
        "text": "".join(deltas),
        "turn_done": turn_done,
        "errors": errors,
        "paused_reason": paused_reason,
        "peak_context_tokens": peak_ctx,
        "bash_errors": bash_errors,
        "bash_timeouts": bash_timeouts,
        "truncated_outputs": truncated_outputs,
        "images_captured": images_captured,
        "used_toolbox": used_toolbox,
        "edited_memory": edited_memory,
        "invoked_scout_cmd": invoked_scout_cmd,
        "bash_commands_count": len(bash_commands),
    }


# ---------------------------------------------------------------------------
# Arize Phoenix Datasets & Experiments (REST API pura, 0 deps)
# ---------------------------------------------------------------------------

def phoenix_ensure_dataset(phoenix_url: str, dataset_name: str):
    base = phoenix_url.rstrip("/")
    _, listing = http_json(f"{base}/v1/datasets")
    existing = next((d for d in (listing.get("data") or []) if d.get("name") == dataset_name), None)
    if existing:
        dataset_id = existing["id"]
    else:
        payload = {
            "action": "create",
            "name": dataset_name,
            "description": "Lightweight 6-task blind SOTA suite with hidden verifiers for Diablet.",
            "inputs": [{"task_id": t["id"], "category": t["category"], "prompt": t["prompt"]} for t in SOTA_TASKS],
            "outputs": [{"expected": t["title"]} for t in SOTA_TASKS],
            "metadata": [{"category": t["category"], "title": t["title"]} for t in SOTA_TASKS],
        }
        _, created = http_json(f"{base}/v1/datasets/upload?sync=true", method="POST", body=payload)
        dataset_id = created["data"]["dataset_id"]

    _, ex_resp = http_json(f"{base}/v1/datasets/{urllib.parse.quote(dataset_id, safe='')}/examples")
    examples = (ex_resp.get("data") or {}).get("examples") or []
    task_to_example_id = {}
    for ex in examples:
        tid = (ex.get("input") or {}).get("task_id")
        if tid:
            task_to_example_id[tid] = ex["id"]
    return dataset_id, task_to_example_id


def phoenix_publish_experiment(phoenix_url: str, report: dict) -> dict:
    base = phoenix_url.rstrip("/")
    dataset_id, ex_map = phoenix_ensure_dataset(base, PHOENIX_DATASET_NAME)
    meta = report["meta"]

    exp_payload = {
        "name": meta["label"],
        "description": (
            f"commit={meta['git_commit']} branch={meta['git_branch']} mode={meta['mode']} "
            f"model={meta['model']} scout={meta['scout_model']} toolbox={meta['toolbox_before']}"
        ),
        "metadata": meta,
    }
    _, exp_resp = http_json(
        f"{base}/v1/datasets/{urllib.parse.quote(dataset_id, safe='')}/experiments",
        method="POST",
        body=exp_payload,
    )
    exp_id = exp_resp["data"]["id"]

    uploaded_runs = 0
    for row in report["tasks"]:
        ex_id = ex_map.get(row["id"])
        if not ex_id:
            continue
        run_payload = {
            "dataset_example_id": ex_id,
            "output": {
                "passed": row["passed"],
                "score": row["score"],
                "details": row["verify_details"],
                "checks": row["checks"],
                "metrics": row["metrics"],
                "response_preview": (row["response_text"] or "")[:1500],
            },
            "repetition_number": 1,
            "start_time": row["start_time"],
            "end_time": row["end_time"],
            "error": "; ".join(row["errors"]) if row["errors"] else None,
        }
        _, run_resp = http_json(
            f"{base}/v1/experiments/{urllib.parse.quote(exp_id, safe='')}/runs",
            method="POST",
            body=run_payload,
        )
        run_id = run_resp["data"]["id"]
        uploaded_runs += 1

        m = row["metrics"]
        evals = [
            ("pass", 1.0 if row["passed"] else 0.0, "PASS" if row["passed"] else "FAIL", row["verify_details"]),
            ("check_score", float(row["score"]), f"{row['score']*100:.0f}%", row["verify_details"]),
            ("prompt_tokens", float(m["prompt_tokens"]), None, None),
            ("cache_hit_pct", float(m["cache_pct"]), f"{m['cache_pct']:.1f}%", None),
            ("peak_context_tokens", float(m["peak_context_tokens"]), None, None),
            ("duration_sec", float(m["duration_sec"]), None, None),
            ("steps", float(m["steps"]), None, None),
            ("bash_calls", float(m["bash_calls"]), None, None),
            ("bash_errors", float(m["bash_errors"]), None, None),
            ("scout_calls", float(m["scout_calls"]), None, None),
            ("used_toolbox", 1.0 if m["used_toolbox"] else 0.0, "yes" if m["used_toolbox"] else "no", None),
            ("edited_memory", 1.0 if m["edited_memory"] else 0.0, "yes" if m["edited_memory"] else "no", None),
            ("cost_usd", float(m["cost_usd"]), None, None),
        ]
        now_iso = dt.datetime.now(dt.timezone.utc).isoformat()
        for name, score, label, expl in evals:
            ev_payload = {
                "experiment_run_id": run_id,
                "name": name,
                "annotator_kind": "CODE",
                "start_time": row["end_time"],
                "end_time": now_iso,
                "result": {"score": score, "label": label, "explanation": expl},
            }
            http_json(f"{base}/v1/experiment_evaluations", method="POST", body=ev_payload)

    return {
        "dataset_id": dataset_id,
        "experiment_id": exp_id,
        "uploaded_runs": uploaded_runs,
        "ui_url": f"{base}/datasets/{dataset_id}/experiments",
    }


# ---------------------------------------------------------------------------
# Helpers de entorno, tabla Markdown y comparador
# ---------------------------------------------------------------------------

def git_info():
    def _g(*args):
        try:
            r = subprocess.run(["git", *args], cwd=ROOT_DIR, capture_output=True, text=True, timeout=5)
            return r.stdout.strip() if r.returncode == 0 else "unknown"
        except Exception:
            return "unknown"
    return _g("rev-parse", "--short", "HEAD"), _g("rev-parse", "--abbrev-ref", "HEAD")


def list_toolbox(ws_host: str) -> list:
    rec = os.path.join(ws_host, ".toolbox")
    if not os.path.isdir(rec):
        return []
    return sorted(x for x in os.listdir(rec) if x != "__pycache__")


def prompt_sha8(mode: str) -> str:
    fname = "prompt-b.txt" if mode == "intense" else "prompt.txt"
    path = os.path.join(ROOT_DIR, fname)
    if not os.path.exists(path):
        return ""
    return hashlib.sha256(open(path, "rb").read()).hexdigest()[:8]


def format_markdown(report: dict) -> str:
    meta = report["meta"]
    lines = [
        f"## Benchmark SOTA — `{meta['label']}`",
        "",
        f"- **Commit / Branch:** `{meta['git_commit']}` (`{meta['git_branch']}`) · **Mode:** `{meta['mode']}` (prompt `{meta['prompt_sha8']}`)",
        f"- **Main model:** `{meta['model']}` (`{meta['provider_id']}`) · **Scout:** `{meta['scout_model']}`",
        f"- **Initial `.toolbox/`:** `{meta['toolbox_before']}` · **UTC:** `{meta['started_at']}`",
        "",
        "| Task | Cat | PASS | Score | Time | Steps | Bash (err) | Prompt tok | Cache % | Peak ctx | Scout | Toolbox | Mem | Cost |",
        "| :--- | :--- | :---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :---: | :---: | :---: | ---: |",
    ]
    for r in report["tasks"]:
        m = r["metrics"]
        lines.append(
            f"| `{r['id']}` | {r['category']} | {'PASS' if r['passed'] else 'FAIL'} | "
            f"{r['score']*100:.0f}% | {m['duration_sec']:.1f}s | {m['steps']} | "
            f"{m['bash_calls']} ({m['bash_errors']}) | {m['prompt_tokens']:,} | "
            f"{m['cache_pct']:.1f}% | {m['peak_context_tokens']:,} | {m['scout_calls']} | "
            f"{'yes' if m['used_toolbox'] else 'no'} | {'yes' if m['edited_memory'] else 'no'} | "
            f"${m['cost_usd']:.4f} |"
        )
    s = report["summary"]
    lines.extend([
        "",
        f"**Summary:** `{s['passed']}/{s['total']}` PASS (avg score `{s['avg_score']*100:.1f}%`) · "
        f"Time `{s['total_duration_sec']:.1f}s` · Steps `{s['total_steps']}` · "
        f"Bash `{s['total_bash_calls']}` (err `{s['total_bash_errors']}`) · "
        f"Prompt tok `{s['total_prompt_tokens']:,}` (global cache `{s['global_cache_pct']:.1f}%`) · "
        f"Output tok `{s['total_completion_tokens']:,}` · Max peak ctx `{s['max_peak_context_tokens']:,}` · "
        f"Scout `{s['total_scout_calls']}` · Cost `${s['total_cost_usd']:.4f}`",
    ])
    if report.get("phoenix"):
        lines.append(f"- **Phoenix Experiments:** {report['phoenix']['ui_url']} (`exp_id={report['phoenix']['experiment_id']}`)")
    return "\n".join(lines)


def compare_reports(path_a: str, path_b: str):
    a = json.load(open(path_a, encoding="utf-8"))
    b = json.load(open(path_b, encoding="utf-8"))
    la, lb = a["meta"]["label"], b["meta"]["label"]
    map_a = {t["id"]: t for t in a["tasks"]}
    map_b = {t["id"]: t for t in b["tasks"]}
    ids = list(dict.fromkeys([t["id"] for t in a["tasks"]] + [t["id"] for t in b["tasks"]]))

    print(f"## Comparison `{la}` vs `{lb}`\n")
    print(f"| Task | {la} | {lb} | Δ Time | Δ Prompt tok | Δ Cache % | Δ Peak ctx | Δ Steps |")
    print("| :--- | :---: | :---: | ---: | ---: | ---: | ---: | ---: |")
    for tid in ids:
        ta, tb = map_a.get(tid), map_b.get(tid)
        if not ta or not tb:
            continue
        ma, mb = ta["metrics"], tb["metrics"]
        dt_s = mb["duration_sec"] - ma["duration_sec"]
        dtok = mb["prompt_tokens"] - ma["prompt_tokens"]
        dc = mb["cache_pct"] - ma["cache_pct"]
        dpk = mb["peak_context_tokens"] - ma["peak_context_tokens"]
        dst = mb["steps"] - ma["steps"]
        pa = f"{'PASS' if ta['passed'] else 'FAIL'} ({ta['score']*100:.0f}%)"
        pb = f"{'PASS' if tb['passed'] else 'FAIL'} ({tb['score']*100:.0f}%)"
        print(f"| `{tid}` | {pa} | {pb} | {dt_s:+.1f}s | {dtok:+,} | {dc:+.1f}pp | {dpk:+,} | {dst:+d} |")

    sa, sb = a["summary"], b["summary"]
    print(
        f"\n**Totals:** PASS `{sa['passed']}/{sa['total']}` → `{sb['passed']}/{sb['total']}` · "
        f"Time `{sa['total_duration_sec']:.1f}s` → `{sb['total_duration_sec']:.1f}s` ({sb['total_duration_sec']-sa['total_duration_sec']:+.1f}s) · "
        f"Prompt tok `{sa['total_prompt_tokens']:,}` → `{sb['total_prompt_tokens']:,}` ({sb['total_prompt_tokens']-sa['total_prompt_tokens']:+,}) · "
        f"Cache `{sa['global_cache_pct']:.1f}%` → `{sb['global_cache_pct']:.1f}%` ({sb['global_cache_pct']-sa['global_cache_pct']:+.1f}pp) · "
        f"Cost `${sa['total_cost_usd']:.4f}` → `${sb['total_cost_usd']:.4f}`"
    )


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def main():
    p = argparse.ArgumentParser(description="Diablet SOTA Benchmark + Arize Phoenix Experiments")
    p.add_argument("--url", default=os.environ.get("DIABLET_LAB_URL", "http://127.0.0.1:8091"))
    p.add_argument("--token", default=os.environ.get("DIABLET_LAB_AUTH_TOKEN", ""))
    p.add_argument("--token-file", default=DEFAULT_LAB_TOKEN)
    p.add_argument("--workspace-host", default=DEFAULT_LAB_WS, help="Host path mounted at /workspace in the container")
    p.add_argument("--container", default=os.environ.get("DIABLET_EVAL_CONTAINER", "diablet-lab"), help="Isolated lab container used to execute untrusted task verifiers")
    p.add_argument("--provider", default="", help="Provider ID or name in models.json")
    p.add_argument("--model", default="", help="Exact main model ID (e.g. glm-5.4)")
    p.add_argument("--mode", choices=["normal", "intense"], default="normal")
    p.add_argument("--thinking", choices=["auto", "low", "high", "max"], default="auto")
    p.add_argument("--only", default="", help="Comma-separated list of task IDs")
    p.add_argument("--label", default="", help="Experiment label (for Phoenix and eval/results/)")
    p.add_argument("--phoenix-url", default=os.environ.get("PHOENIX_HOST_URL", "http://127.0.0.1:6006"))
    p.add_argument("--no-phoenix", action="store_true")
    p.add_argument("--keep-fixtures", action="store_true")
    p.add_argument("--keep-sessions", action="store_true")
    p.add_argument("--timeout", type=int, default=360, help="HTTP SSE timeout per task (seconds)")
    p.add_argument("--compare", nargs=2, metavar=("A_JSON", "B_JSON"), help="Compare two JSON result files")
    args = p.parse_args()

    if args.compare:
        compare_reports(args.compare[0], args.compare[1])
        return

    os.environ["DIABLET_EVAL_CONTAINER"] = args.container.strip()

    token = args.token.strip()
    if not token and args.token_file and os.path.exists(args.token_file):
        token = open(args.token_file, encoding="utf-8").read().strip()

    base_url = args.url.rstrip("/")
    cookie = login_cookie(base_url, token)
    sel = resolve_model_selection(base_url, cookie, args.provider, args.model)
    commit, branch = git_info()
    tb_before = list_toolbox(args.workspace_host)
    tasks = get_tasks(args.only)

    ts_slug = dt.datetime.now(dt.timezone.utc).strftime("%Y%m%d-%H%M%S")
    label = args.label or f"{branch}-{commit}-{args.mode}-{sel['model']}"

    report = {
        "meta": {
            "label": label,
            "git_commit": commit,
            "git_branch": branch,
            "mode": args.mode,
            "thinking_level": args.thinking,
            "prompt_sha8": prompt_sha8(args.mode),
            "provider_id": sel["provider_id"],
            "model": sel["model"],
            "scout_model": sel["scout_model"],
            "toolbox_before": tb_before,
            "target_url": base_url,
            "started_at": dt.datetime.now(dt.timezone.utc).isoformat(),
        },
        "tasks": [],
    }

    eval_root = os.path.join(args.workspace_host, "work", "_eval")
    os.makedirs(eval_root, exist_ok=True)

    print(
        f"[eval] Starting '{label}' | commit={commit} ({branch}) | mode={args.mode} | "
        f"model={sel['model']} | scout={sel['scout_model']} | toolbox={tb_before}",
        file=sys.stderr,
        flush=True,
    )

    for idx, task in enumerate(tasks, 1):
        tid = task["id"]
        tdir = os.path.join(eval_root, tid)
        gt = task["setup"](tdir)
        scout_before = list_scout_ids(base_url, cookie)
        tb_task_before = set(list_toolbox(args.workspace_host))

        sess = diablet_json(base_url, cookie, "POST", "/api/sessions", {
            "project_id": "workspace",
            "title": f"[sota:{label}] {tid}",
            "provider_id": sel["provider_id"],
            "model": sel["model"],
            "prompt_mode": args.mode,
            "thinking_level": args.thinking,
        })
        sid = sess["session"]["id"]

        print(f"[eval] ({idx}/{len(tasks)}) {tid}...", file=sys.stderr, flush=True)
        t_start = dt.datetime.now(dt.timezone.utc)
        sse = None
        run_err = None
        try:
            sse = run_chat_sse(base_url, cookie, {
                "session_id": sid,
                "project_id": "workspace",
                "provider_id": sel["provider_id"],
                "model": sel["model"],
                "prompt_mode": args.mode,
                "thinking_level": args.thinking,
                "message": task["prompt"],
            }, timeout=args.timeout)
        except Exception as exc:
            run_err = str(exc)
        t_end = dt.datetime.now(dt.timezone.utc)

        scout_after = list_scout_ids(base_url, cookie)
        scout_calls = len(scout_after - scout_before)
        tb_task_after = set(list_toolbox(args.workspace_host))
        tb_delta = sorted(tb_task_after - tb_task_before)

        resp_text = sse["text"] if sse else ""
        ver = task["verify"](tdir, gt, resp_text)

        td = (sse or {}).get("turn_done") or {}
        pin = td.get("prompt_tokens", 0) or 0
        pout = td.get("completion_tokens", 0) or 0
        cin = td.get("cache_input_tokens", 0) or 0
        cread = td.get("cache_read_tokens", 0) or 0
        cache_pct = (100.0 * cread / cin) if cin > 0 else 0.0
        dur_sec = (td.get("duration_ms", 0) or int((t_end - t_start).total_seconds() * 1000)) / 1000.0
        errors = list((sse or {}).get("errors") or [])
        if run_err:
            errors.append(run_err)
        if (sse or {}).get("paused_reason"):
            errors.append(f"paused:{sse['paused_reason']}")

        row = {
            "id": tid,
            "category": task["category"],
            "title": task["title"],
            "passed": bool(ver["passed"]) and not errors,
            "score": ver["score"],
            "checks": ver["checks"],
            "verify_details": ver["details"],
            "start_time": t_start.isoformat(),
            "end_time": t_end.isoformat(),
            "errors": errors,
            "toolbox_added": tb_delta,
            "response_text": resp_text,
            "metrics": {
                "duration_sec": round(dur_sec, 2),
                "steps": td.get("steps", 0) or 0,
                "bash_calls": td.get("bash_calls", 0) or (sse or {}).get("bash_commands_count", 0),
                "bash_errors": (sse or {}).get("bash_errors", 0),
                "bash_timeouts": (sse or {}).get("bash_timeouts", 0),
                "truncated_outputs": (sse or {}).get("truncated_outputs", 0),
                "images_captured": (sse or {}).get("images_captured", 0),
                "prompt_tokens": pin,
                "completion_tokens": pout,
                "cache_input_tokens": cin,
                "cache_read_tokens": cread,
                "cache_pct": round(cache_pct, 2),
                "peak_context_tokens": (sse or {}).get("peak_context_tokens", 0),
                "cost_usd": round(float(td.get("cost_usd", 0.0) or 0.0), 6),
                "scout_calls": max(scout_calls, (sse or {}).get("invoked_scout_cmd", 0)),
                "used_toolbox": bool((sse or {}).get("used_toolbox", False)),
                "edited_memory": bool((sse or {}).get("edited_memory", False)),
            },
        }
        report["tasks"].append(row)
        print(
            f"[eval]   -> {'PASS' if row['passed'] else 'FAIL'} ({row['score']*100:.0f}%) "
            f"| {row['metrics']['duration_sec']:.1f}s | steps={row['metrics']['steps']} "
            f"| bash={row['metrics']['bash_calls']} (err={row['metrics']['bash_errors']}) "
            f"| tok={pin:,} (cache={cache_pct:.1f}%) | toolbox={row['metrics']['used_toolbox']} "
            f"| scout={row['metrics']['scout_calls']} | {ver['details']}",
            file=sys.stderr,
            flush=True,
        )

        if not args.keep_sessions:
            try:
                diablet_json(base_url, cookie, "DELETE", f"/api/sessions/{sid}", timeout=10)
            except Exception:
                pass
        if not args.keep_fixtures and os.path.exists(tdir):
            shutil.rmtree(tdir, ignore_errors=True)

    # Resumen agregado
    ts = report["tasks"]
    tot_cin = sum(r["metrics"]["cache_input_tokens"] for r in ts)
    tot_cread = sum(r["metrics"]["cache_read_tokens"] for r in ts)
    report["summary"] = {
        "total": len(ts),
        "passed": sum(1 for r in ts if r["passed"]),
        "avg_score": round(sum(r["score"] for r in ts) / len(ts), 4) if ts else 0.0,
        "total_duration_sec": round(sum(r["metrics"]["duration_sec"] for r in ts), 2),
        "total_steps": sum(r["metrics"]["steps"] for r in ts),
        "total_bash_calls": sum(r["metrics"]["bash_calls"] for r in ts),
        "total_bash_errors": sum(r["metrics"]["bash_errors"] for r in ts),
        "total_prompt_tokens": sum(r["metrics"]["prompt_tokens"] for r in ts),
        "total_completion_tokens": sum(r["metrics"]["completion_tokens"] for r in ts),
        "global_cache_pct": round((100.0 * tot_cread / tot_cin) if tot_cin > 0 else 0.0, 2),
        "max_peak_context_tokens": max((r["metrics"]["peak_context_tokens"] for r in ts), default=0),
        "total_scout_calls": sum(r["metrics"]["scout_calls"] for r in ts),
        "total_cost_usd": round(sum(r["metrics"]["cost_usd"] for r in ts), 6),
    }

    if not args.no_phoenix and args.phoenix_url:
        try:
            ph = phoenix_publish_experiment(args.phoenix_url, report)
            report["phoenix"] = ph
            print(f"[eval] Published to Phoenix Experiments: {ph['ui_url']}", file=sys.stderr, flush=True)
        except Exception as exc:
            print(f"[eval] WARN: could not publish to Phoenix ({exc})", file=sys.stderr, flush=True)

    os.makedirs(RESULTS_DIR, exist_ok=True)
    safe_label = re.sub(r"[^A-Za-z0-9._-]+", "_", label).strip("_")
    base_out = os.path.join(RESULTS_DIR, f"{ts_slug}-{safe_label}")
    with open(base_out + ".json", "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2, ensure_ascii=False)
    md = format_markdown(report)
    with open(base_out + ".md", "w", encoding="utf-8") as f:
        f.write(md + "\n")

    print(md)
    print(f"\nSaved to: {base_out}.json", file=sys.stderr)
    if report["summary"]["passed"] < report["summary"]["total"]:
        sys.exit(1)


if __name__ == "__main__":
    main()
