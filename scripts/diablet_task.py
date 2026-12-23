#!/usr/bin/env python3
"""Task bridge for an orchestrator or cron. Reads the prompt from stdin."""
import argparse
import http.client
import json
import os
from pathlib import Path
import re
import stat
import sys
import time
from urllib.parse import urlsplit


def read_token(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as src:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
            raise ValueError("A private key file (0600) is required")
        key = src.read(256).strip()
    if not re.fullmatch(rb'dbt_[a-f0-9]{64}', key):
        raise ValueError("A Diablet tasks key is required")
    return key.decode("ascii")


def endpoint(url):
    dest = urlsplit(url)
    if not dest.hostname or dest.username is not None or dest.path.strip('/') or dest.query or dest.fragment:
        raise ValueError("Provide the Diablet origin without credentials or path")
    if dest.scheme == "https":
        return http.client.HTTPSConnection(dest.hostname, dest.port, timeout=30)
    if dest.scheme == "http" and dest.hostname in ("127.0.0.1", "::1", "localhost"):
        return http.client.HTTPConnection(dest.hostname, dest.port, timeout=30)
    raise ValueError("Use HTTPS or local HTTP")


def request(args, method, suffix="", payload=None):
    connection = endpoint(args.url)
    try:
        # Each request rereads the key file. Never follow redirects or retry POST.
        headers = {"Authorization": "Bearer " + read_token(args.token_file),
                   "Content-Type": "application/json"}
        body = json.dumps(payload, ensure_ascii=False).encode() if payload is not None else None
        if body and len(body) > 1 << 20:
            raise ValueError("Task payload exceeds 1 MiB JSON")
        connection.request(method, "/api/tasks" + suffix, body, headers)
        res = connection.getresponse()
        if res.status not in (200, 202):
            raise ValueError(f"Diablet returned HTTP {res.status}")
        return json.load(res)
    finally:
        connection.close()


def task_path(task_id):
    if not re.fullmatch(r'sc_[a-zA-Z0-9_]{1,61}', task_id):
        raise ValueError("Invalid task ID")
    return "/" + task_id


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True, help="Diablet HTTPS origin or local HTTP")
    parser.add_argument("--token-file", type=Path, default=Path.home()/".config/diablet/tasks.token")
    parser.add_argument("--max-steps", type=int, default=8, help="Max 15")
    parser.add_argument("--timeout", type=int, default=120, help="Seconds, max 300")
    parser.add_argument("--json", action="store_true", help="Return result with metadata as JSON")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--submit", action="store_true", help="Submit and return the task ID")
    mode.add_argument("--get", metavar="ID", help="Fetch task status and response as JSON")
    mode.add_argument("--list", action="store_true", help="List own tasks as JSON")
    mode.add_argument("--stop", metavar="ID", help="Stop an active task")
    args = parser.parse_args()
    if args.list:
        result = request(args, "GET")
    elif args.get:
        result = request(args, "GET", task_path(args.get))
    elif args.stop:
        result = request(args, "POST", task_path(args.stop) + "/stop")
    else:
        text = sys.stdin.read((1 << 20) + 1)
        if len(text) > 1 << 20:
            parser.error("Task prompt exceeds 1 MiB")
        text = text.strip()
        if not text:
            parser.error("Task prompt is empty")
        result = request(args, "POST", payload={"prompt": text, "max_steps": args.max_steps,
                                                 "timeout_sec": args.timeout})
        path = task_path(result["id"])
        if args.submit:
            print(json.dumps(result) if args.json else result["id"])
            return 0
        print("Task " + result["id"], file=sys.stderr)
        end = time.monotonic() + args.timeout + 30
        while result["status"] == "running":
            if time.monotonic() > end:
                raise ValueError("Timed out waiting. Check the task with --get")
            time.sleep(1)
            result = request(args, "GET", path)
        if args.json:
            print(json.dumps(result, ensure_ascii=False))
        if result["status"] != "completed":
            raise ValueError("Task finished without a response. Check Diablet's scout viewer")
        if not args.json:
            print(result.get("response", ""))
        return 0
    print(json.dumps(result, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, http.client.HTTPException, KeyError) as error:
        sys.exit(str(error))
