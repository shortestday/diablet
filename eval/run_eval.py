#!/usr/bin/env python3
"""Reproducible quick evaluation harness for Diablet (0 external dependencies).

Runs tasks from eval/tasks.json against a Diablet instance over HTTP SSE and
prints a Markdown summary table with latency, steps, bash calls, tokens, cache,
and pass/fail status.
"""
import argparse
import json
import os
import sys
import urllib.error
import urllib.request


def login_cookie(base_url: str, token: str) -> str:
    if not token:
        return ""
    req = urllib.request.Request(
        base_url + "/api/auth/login",
        data=json.dumps({"token": token}).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=10) as r:
        sc = r.headers.get("Set-Cookie", "")
        return sc.split(";")[0] if sc else ""


def api_json(base_url: str, cookie: str, method: str, path: str, body=None, timeout=30):
    data = json.dumps(body).encode() if body is not None else None
    headers = {}
    if cookie:
        headers["Cookie"] = cookie
    if data is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(base_url + path, data=data, method=method, headers=headers)
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return json.loads(r.read().decode("utf-8"))


def run_chat_sse(base_url: str, cookie: str, payload: dict, timeout: int = 300):
    headers = {"Content-Type": "application/json", "Accept": "text/event-stream"}
    if cookie:
        headers["Cookie"] = cookie
    req = urllib.request.Request(
        base_url + "/api/chat",
        data=json.dumps(payload).encode(),
        headers=headers,
        method="POST",
    )
    deltas = []
    turn_done = {}
    errors = []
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
                    elif event_name == "turn_done":
                        turn_done = obj
                    elif event_name == "error":
                        errors.append(obj.get("message", "error"))
                event_name = "message"
                data_lines = []
                continue
            if line.startswith("event:"):
                event_name = line[6:].strip()
            elif line.startswith("data:"):
                data_lines.append(line[5:].strip())
    return "".join(deltas), turn_done, errors


def main():
    p = argparse.ArgumentParser(description="Run reproducible quick evaluation tasks against Diablet")
    p.add_argument("--url", default=os.environ.get("DIABLET_URL", "http://127.0.0.1:8080"))
    p.add_argument("--token", default=os.environ.get("DIABLET_AUTH_TOKEN", ""))
    p.add_argument("--token-file", default="")
    p.add_argument("--tasks", default=os.path.join(os.path.dirname(__file__), "tasks.json"))
    p.add_argument("--only", default="", help="Specific task ID (empty = all)")
    p.add_argument("--mode", choices=["normal", "intense"], default="normal")
    p.add_argument("--keep-sessions", action="store_true", help="Do not delete temporary evaluation sessions")
    args = p.parse_args()

    token = args.token.strip()
    if not token and args.token_file:
        with open(args.token_file, encoding="utf-8") as f:
            token = f.read().strip()

    base_url = args.url.rstrip("/")
    cookie = login_cookie(base_url, token)

    with open(args.tasks, encoding="utf-8") as f:
        tasks = json.load(f)
    if args.only:
        tasks = [t for t in tasks if t["id"] == args.only]
        if not tasks:
            sys.exit(f"Task not found: {args.only}")

    print(f"| Task | Mode | OK | Time | Steps | Bash | Prompt tok | Cache % | Output tok | Cost |")
    print(f"| :--- | :--- | :---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")

    failed = 0
    for task in tasks:
        sess = api_json(base_url, cookie, "POST", "/api/sessions", {
            "project_id": "workspace",
            "title": f"[eval] {task['id']} ({args.mode})",
            "prompt_mode": args.mode,
        })
        sid = sess["session"]["id"]
        try:
            text, meta, errs = run_chat_sse(base_url, cookie, {
                "session_id": sid,
                "project_id": "workspace",
                "prompt_mode": args.mode,
                "message": task["prompt"],
            })
            expected = task.get("expected_substrings", [])
            ok = (not errs) and all(sub in text for sub in expected)
            if not ok:
                failed += 1
            pin = meta.get("prompt_tokens", 0) or 0
            pout = meta.get("completion_tokens", 0) or 0
            cin = meta.get("cache_input_tokens", 0) or 0
            cread = meta.get("cache_read_tokens", 0) or 0
            cache_pct = f"{(100.0 * cread / cin):.1f}%" if cin > 0 else "—"
            dur = f"{(meta.get('duration_ms', 0) or 0) / 1000.0:.1f}s"
            cost = f"${meta.get('cost_usd', 0.0):.4f}"
            print(f"| `{task['id']}` | {args.mode} | {'PASS' if ok else 'FAIL'} | {dur} | {meta.get('steps', 0)} | {meta.get('bash_calls', 0)} | {pin} | {cache_pct} | {pout} | {cost} |")
            if errs:
                print(f"  - errors: {errs}", file=sys.stderr)
        finally:
            if not args.keep_sessions:
                try:
                    api_json(base_url, cookie, "DELETE", f"/api/sessions/{sid}")
                except Exception:
                    pass

    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
