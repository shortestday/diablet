# Reproducible Evaluation Suite (`eval/`)

Zero-dependency Python stdlib harness to compare prompt modes (`normal` vs `intense`), models, and architectural changes under controlled blind tasks.

## Quick 3-Task Sanity Eval (`run_eval.py`)

```bash
TOKEN="$(docker exec diablet cat /config/auth.token)"
python3 eval/run_eval.py --url http://127.0.0.1:8080 --token "$TOKEN" --mode normal
python3 eval/run_eval.py --url http://127.0.0.1:8080 --token "$TOKEN" --mode intense --only t2_large_log_triage
```

By default temporary `[eval] ...` sessions are cleaned up on completion (pass `--keep-sessions` to inspect them in the UI or Arize Phoenix).

## Full 6-Task Blind SOTA Suite (`suite_sota.py` + `run_sota.py`)

Use the ephemeral lab container (`./eval/lab.sh`) so production `./workspace` and `./config` are never touched. The lab runs on its own isolated networks and executes all untrusted task verifiers inside `diablet-lab` (never executing agent-modified code on the host).

On a fresh clone, pass your provider credentials via env vars (or configure them in the lab UI at `http://127.0.0.1:8091`, or place a `models.json` seed in `eval/.lab/seed/models.json`):

```bash
API_BASE_URL="https://api.openai.com/v1" API_KEY="sk-..." MODEL="gpt-4o-mini" \
  ./eval/lab.sh up --build --toolbox empty

python3 eval/run_sota.py --url http://127.0.0.1:8091 \
  --token "$(cat eval/.lab/auth.token)" \
  --mode normal

./eval/lab.sh down
```

The optional seed directory is mounted read-only under `/config/lab-seed` behind the root-only `/config` directory. On first startup, the lab copies the inventory without OAuth refresh tokens. Keep the original seed private on the host.

If Arize Phoenix (`diablet-phoenix`) is already running via `docker compose --profile observability up -d`, `lab.sh` automatically connects `diablet-lab-gate` to it for span tracing.

See [BENCHMARKS.md](../BENCHMARKS.md) for published baseline results.
