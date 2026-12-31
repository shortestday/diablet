# Working on Diablet (Agent & Contributor Guide)

Read [ARCHITECTURE.md](./ARCHITECTURE.md) for the technical specification and [BENCHMARKS.md](./BENCHMARKS.md) for empirical baselines before proposing changes.

## Hard Invariants

1. **Zero external backend dependencies:** `go.mod` must remain pure Go standard library (no `require` entries).
2. **Zero external frontend dependencies:** `index.html` must remain a single self-contained native HTML/CSS/JS file (no npm, bundlers, or external CDN links).
3. **One universal tool (`bash`):** do not add hardcoded specialist tools (file editors, grep tools, browser tools) to the LLM tool schema. Expose physical capabilities cleanly through the container, filesystem, or Unix CLI primitives.
4. **Strict secret & network isolation:** never leak `API_KEY`, OAuth tokens, `DIABLET_AUTH_TOKEN`, or `PHOENIX_URL` into `bash` or graphical agent processes. Keep `diablet` inside `diablet_isolated` (`internal: true`) behind `diablet-gate`.

## Guardian of *The Bitter Lesson* & `.toolbox/` Curation

- **Always push back under *The Bitter Lesson*:** before accepting or implementing any proposal, explicitly flag if it introduces manual cognitive scaffolding, rigid behavioral recipes in `prompt.txt`/`prompt-b.txt`, automatic per-turn hooks, hardcoded model capability tables, or framework-style complexity—and propose the minimal physical alternative or reject it.
- **`.toolbox/` curation with Arize Phoenix:** Diablet never auto-promotes agent-written scripts silently. In periodic reviews, audit real Arize Phoenix traces to propose:
  1. **Promoting** to `.toolbox/INDEX.md` only painful environment plumbing that models repeatedly reinvent (≥2–3 times).
  2. **Pruning** unused, obsolete, or superseded entries as models and the environment improve.

## Verification Checklist

Run these checks before committing any change:

```bash
# Go lint, race detector, and static binary checks
go vet ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go vet ./cmd/desktop
go test -count=1 -shuffle=on -race ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go test -count=1 -shuffle=on ./cmd/desktop
CGO_ENABLED=0 go build -o /dev/null ./cmd/diablet
CGO_ENABLED=0 go build -o /dev/null ./cmd/gate
CGO_ENABLED=0 go build -o /dev/null ./cmd/scout
CGO_ENABLED=0 go build -o /dev/null ./cmd/desktop-tab
CGO_ENABLED=0 go build -o /dev/null ./cmd/desktop-term

# Python stdlib script tests
python3 -m unittest scripts.test_diablet_task scripts.test_workspace_snapshot scripts.test_isolation

# Live container isolation audit (when running Docker)
./scripts/verify_isolation.sh
```
