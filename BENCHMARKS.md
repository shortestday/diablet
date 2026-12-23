# Diablet — Empirical Benchmarks & Evidence

Every major architectural decision in Diablet is tested against real models in an isolated ephemeral lab (`docker-compose.lab.yml`, `./eval/lab.sh`) and audited span-by-span in **Arize Phoenix**. Features that add framework complexity without measurable gains are rejected under *The Bitter Lesson*.

---

## 1. Blind 6-Task SOTA Suite (`eval/suite_sota.py`)

Six end-to-end tasks graded by blind automated checks (no prompt hints, clean workspace per task, real `bash` + Chromium CDP `:9222`):
1. `tb_swe_bugfix` — diagnose and fix subtle bugs in a multi-file Python service (`kvstore.py`, `parser.py`, `service.py`) against `SPEC.md` and hidden tests.
2. `tb_etl_forensics` — cross-reference >400 KB logs (`events.jsonl`, `users.csv`, `rules.json`) with temporal rules and decoys into validated `report.json`.
3. `tb_sec_hardening` — audit and harden a vulnerable HTTP server (`server.py`: path traversal, symlink escape, command injection, info leak) against live exploit checks.
4. `tb_git_surgery` — bisect a regressing commit, fix the regression, and merge a branch cleanly without data loss.
5. `tb_browser_cdp` — serve an interactive web app locally, drive real Chromium via CDP `:9222` through multi-step UI state, and verify DOM/PNG screenshot.
6. `tb_long_synthesis` — synthesize cross-referenced facts from 12 dated reports (~325 KB) with contradictions into `summary.json`.

### 1.1 Effect of `.toolbox/INDEX.md` Injection (4 KiB `O_NOFOLLOW`, 0 prompt changes)

Historical benchmark run (`diablet-sota-v1`): `glm-5.4` (main) + `glm-5.3-flash` (`scout`), seeded with an emergent `.toolbox/cdp.py` built during live Chromium sessions (not bundled in the repo; fresh-clone runs use `--toolbox empty` for the baseline).

| Configuration | Pass | Wall Time | Steps | Bash Errors | Prompt Tokens | KV Cache | Est. Cost |
| :--- | :---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Baseline Normal (`prompt.txt`, no index) | 6/6 | 818.2 s | 65 | 8 | 489,036 | 54.3% | $0.3525 |
| Baseline Intense (`prompt-b.txt`, no index) | 6/6 | 915.2 s | 57 | 5 | 448,026 | 62.9% | $0.3522 |
| **+ `.toolbox/INDEX.md` (4 KiB injection)** | **6/6** | **651.7 s** | **56** | **2** | **306,230** | **61.8%** | **$0.2754** |

- **Cross-model reuse (`tb_browser_cdp` with `glm-5.3-flash`):** without `INDEX.md`, Flash spent `172.6–300.0 s` reinventing WebSocket CDP plumbing; with `INDEX.md`, it reused `.toolbox/cdp.py` on the first try in **`71.0 s` (`-50%` cost)**.

### 1.2 Single Tool (`bash`) vs Multi-Tool Harnesses (Head-to-Head)

Same 6 blind tasks (`eval/suite_sota.py`), same model (`glm-5.4`), identical reasoning setting (`Auto`), normalized offline with official Z.ai pricing (`$1.40` uncached input / `$0.26` cached input / `$4.40` output per 1M tokens; note that Diablet's simpler built-in cost estimator in `main.go` uses a flat input/output rate without per-provider cache discounts):

| Harness | Tools | Pass | Wall Time | Prompt Tokens | Normalized Cost | Delta |
| :--- | :--- | :---: | ---: | ---: | ---: | ---: |
| **Diablet (v2 architecture)** | **1 (`bash`)** | **6/6** | **651.7 s** | **306,230** | **$0.4866** | **baseline** |
| Minimal multi-tool coding harness | 4 built-in tools | 6/6 | 657.1 s | 654,000 | $0.5920 | +22% |
| Extended multi-tool harness + guard hooks | 11 tools + hooks | 6/6 | 804.5 s | 1,140,000 | $0.8589 | +77% |

Key observation from Arize Phoenix spans: the extended harness started step 1 at `9,697` tokens of tool/system overhead, used `0` of its 7 extra tools across the 6 tasks, and hit a guard-hook false positive during `tb_sec_hardening`.

---

## 2. OpenAI Responses API KV-Cache Affinity (`gpt-6.3-astra`)

Auditing real multi-step coding sessions in Arize Phoenix revealed that naive OpenAI Responses API payloads (`map[string]any` JSON ordering, system prompt in `instructions`, and inline step notes inside tool outputs) suffered only **`3.5%` cache hit rate** (`2/45` follow-up steps; `2,067,491` uncached input tokens).

Progressive optimization measured on `gpt-6.3-astra` (`thinking=low`, `diablet-lab` + Arize Phoenix):

| Iteration (`responses.go`) | Global Cache Hit | Follow-up Step Hit Rate | Misses |
| :--- | ---: | ---: | :---: |
| Baseline (`prompt_cache_key` only in unordered map) | 3.5% | 2/45 steps | 43 |
| + Deterministic Go `struct` + `session-id`/`thread-id` + `x-codex-turn-state` | 20.3% | 2/5 steps | 3 |
| + Static system prompt moved to `input[0]` (`role: "developer"`) | 35.4% | 2/4 steps | 2 |
| **+ Ephemeral step meter moved to `instructions` (`input` 100% append-only)** | **76.0%** *(5 steps)* | **91.9–93.1% (4/4 steps)** | **0** |

Cached prefix tokens grew monotonically on every step (`2,773 → 2,946 → 3,119 → 3,311`), matching the ~92.8% KV-cache efficiency observed on Chat Completions (`glm-5.4`).

---

## 3. Context Overflow Emergency Rescue

Stress test under a hard **`14,000`-token** context ceiling (`glm-5.4`) requiring recall of **24 distinct facts** (12 early + 12 late) after deleting the original raw logs from disk:

| Build | Facts Retained | Behavior |
| :--- | :---: | :--- |
| Baseline (no overflow rescue) | 0 / 24 | Deadlocked on context-length error |
| **With guarded emergency rescue (`memory.go`)** | **24 / 24 (100%)** | 2 automatic rescues (`15.3k → 1.4k` and `16.4k → 1.5k` tok, **`-91%`**), visible chat & Undo preserved, manual `/compact` kept 4 recent messages |

*(Proactive fixed-threshold auto-compaction was deliberately rejected because it invalidates warm KV-cache prefixes and cannot prevent single-command output spikes, which emergency rescue handles reactively.)*

---

## 4. Ephemeral Subagent Delegation (`scout`)

Pure semantic corpus of **16 operational audit dossiers** (`168.6 KB` total, `0` duplicated paragraphs >60 chars, **69 blind checks**; naive regex baseline scored `1/16`):

Main model: `glm-5.4` (`thinking=auto`). Audited across parent + linked `scout` spans in Arize Phoenix:

| Condition | Worker Model | Accuracy | Wall Time | Parent Peak Ctx | `scout` Calls (linked) | Total Cost | Delta |
| :--- | :--- | :---: | ---: | ---: | :---: | ---: | ---: |
| Direct Normal | — | 16/16 | 125.0 s | 49,825 | 0 | $0.2098 | baseline |
| Direct Intense | — | 16/16 | 120.3 s | 41,844 | 0 | $0.1962 | -6.5% |
| **Delegated (cheap worker)** | **`glm-5.3-flash`** | **16/16** | **295.8 s** | **23,132 (-53.6%)** | **2 (2/2)** | **$0.1475** | **-29.7%** |
| Delegated *(no parent re-read)* | `glm-5.3-flash` | 16/16 | — | 9,491 (-81.0%) | 5 (5/5) | $0.0933 | -55.5% |
| Delegated (same expensive model) | `glm-5.4` | 16/16 | 311.2 s | 38,394 (-22.9%) | 2 (2/2) | $0.3431 | **+63.5%** |

Takeaway: delegating to a cheaper worker (`glm-5.3-flash`, `$0.0075` for 16/16 autonomous extraction) cuts parent context by `53–81%` and total cost by `30–55%`. Delegating to the same expensive model hurts both cost and latency due to cold subagent cache—which is why Diablet provides a dedicated **Scout Model** selector instead of hardcoded routing heuristics.

---

## 5. History & Concurrency Microbenchmarks (`BenchmarkWave5`)

Measured with `go test -run '^$' -bench '^BenchmarkWave5$' -benchmem -benchtime=30x -cpu=3 -count=5 .` on a 1 MiB synthetic JSONL session (per-session `RWMutex` + incremental byte-offset cursor):

| Operation | Before | After | Speedup |
| :--- | ---: | ---: | ---: |
| Append message | 6.52 ms | **0.046 ms** | **142×** |
| Step sync | 35.78 ms | **12.27 ms** | **2.9×** |
| Post-compact sync | 20.61 ms | **0.37 ms** | **55×** |
| 3 concurrent readers | 6.41 ms | **2.55 ms** | **2.5×** |

---

## 6. Reproducing the Benchmarks

All untrusted task verifiers in `eval/suite_sota.py` execute inside the isolated `diablet-lab` container as unprivileged `agent`—never executing agent-modified code on the host.

```bash
# 1. Start the ephemeral lab stack with your model credentials
#    (isolated from production ./workspace and ./config; uses its own lab_egress network)
API_BASE_URL="https://api.openai.com/v1" API_KEY="sk-..." MODEL="gpt-4o-mini" \
  ./eval/lab.sh up --build --toolbox empty

# 2. Verify lab isolation (9/9 PASS)
DIABLET_CONTAINER=diablet-lab DIABLET_GATE_CONTAINER=diablet-lab-gate ./scripts/verify_isolation.sh

# 3. Run the 6-task blind SOTA suite (optional --phoenix-url http://127.0.0.1:6006)
python3 eval/run_sota.py --url http://127.0.0.1:8091 \
  --token "$(cat eval/.lab/auth.token)" \
  --mode normal

# 4. Run Go history/concurrency microbenchmarks
go test -run '^$' -bench '^BenchmarkWave5$' -benchmem -benchtime=30x -cpu=3 -count=5 .

# 5. Tear down the ephemeral lab and wipe temporary volumes
./eval/lab.sh down
```
