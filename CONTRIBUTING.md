# Contributing to Diablet

Thank you for your interest in Diablet!

Diablet is intentionally minimal. Every line of code is weighed against **[The Bitter Lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html)** and four hard architectural invariants. Please read this guide, our [Code of Conduct](./CODE_OF_CONDUCT.md), and [ARCHITECTURE.md](./ARCHITECTURE.md) before opening a pull request.

---

## Hard Invariants (Non-Negotiable)

Pull requests that violate any of these will not be merged:

1. **Zero external backend dependencies:** `go.mod` must remain pure Go standard library (zero `require` entries).
2. **Zero external frontend dependencies:** `index.html` must remain a single self-contained native HTML/CSS/JS file (no npm, no bundlers, no external CDN URLs).
3. **One universal tool (`bash`):** do not add specialist tools (file editor, grep tool, browser tool, planner tool) to the LLM tool schema. Expose capabilities physically via the container, filesystem, or Unix CLI primitives.
4. **Strict secret & network isolation:** never leak `API_KEY`, OAuth tokens, `DIABLET_AUTH_TOKEN`, or `PHOENIX_URL` to `bash` or graphical agent processes, and never weaken `diablet_isolated` (`internal: true`) or `diablet-gate`.

---

## Contribution Policy

- **Bug fixes & security hardening:** pull requests are welcome directly—include regression tests whenever possible.
- **New features or architectural changes:** **please open an Issue first** before writing code. Explain the physical problem you observed, why it cannot be solved cleanly via `.toolbox/` or existing primitives, and how it fits *The Bitter Lesson*.
- **What we deliberately say no to:**
  - Agent framework scaffolding (mandatory planners, multi-agent role orchestrators, automatic per-turn hooks, built-in RAG/vector databases).
  - Hardcoded model capability tables (prefer dynamic server discovery, e.g. `/props`, `/models`, `/api/show`).
  - Rigid behavioral recipes or prompt bloat in `prompt.txt` / `prompt-b.txt`.
  - Per-command interactive confirmation modals (isolation is deterministic at the OS/network boundary).

---

## Verification Checklist

Run all checks locally before submitting a PR:

```bash
# 1. Verify zero external Go dependencies
grep -E '^[[:space:]]*require\b' go.mod && echo "ERROR: external deps found" || echo "OK: 0 deps"

# 2. Go lint, race detector, and static binary builds
go vet ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go vet ./cmd/desktop
go test -count=1 -shuffle=on -race ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go test -count=1 -shuffle=on ./cmd/desktop
CGO_ENABLED=0 go build -o /dev/null ./cmd/diablet
CGO_ENABLED=0 go build -o /dev/null ./cmd/gate
CGO_ENABLED=0 go build -o /dev/null ./cmd/scout
CGO_ENABLED=0 go build -o /dev/null ./cmd/desktop-tab
CGO_ENABLED=0 go build -o /dev/null ./cmd/desktop-term
CGO_ENABLED=0 go build -o /dev/null ./cmd/desktop

# 3. Python stdlib script tests
python3 -m unittest scripts.test_diablet_task scripts.test_workspace_snapshot scripts.test_isolation

# 4. Shell & Compose validation
for f in install.sh install-desktop.sh update.sh start.sh scripts/diablet scripts/verify_isolation.sh eval/lab.sh; do bash -n "$f"; done
docker compose config -q
docker compose -f docker-compose.lab.yml config -q

# 5. Live isolation audit (when changing Docker, start.sh, auth, media, or gate)
./scripts/verify_isolation.sh
```

For performance, prompt, or context-management changes, include reproducible measurements from `eval/` (see [BENCHMARKS.md](./BENCHMARKS.md)).
