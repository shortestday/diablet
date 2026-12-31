## Summary

<!-- Briefly describe what this PR changes and why. -->

Closes #

## Hard Invariants Checklist

- [ ] **Zero external Go dependencies:** `go.mod` still has zero `require` entries.
- [ ] **Zero external frontend dependencies:** `index.html` has no npm/CDN/bundler dependencies.
- [ ] **One universal tool (`bash`):** no specialist tools added to the LLM tool schema.
- [ ] **Strict secret & network isolation:** no secrets exposed to `bash`/Chromium and `diablet-gate` / `diablet_isolated` boundaries remain intact.
- [ ] **The Bitter Lesson:** change adds a minimal physical primitive or bug fix (no rigid prompt recipes, framework scaffolding, or hardcoded model tables).

## Verification

Run the checks from [CONTRIBUTING.md](./CONTRIBUTING.md) and check what you verified:

- [ ] `go vet` + `go test -count=1 -shuffle=on -race` (core + `cmd/*` + `internal/desktop`) and `CGO_ENABLED=0` `cmd/desktop`
- [ ] Static `CGO_ENABLED=0` builds pass
- [ ] Python stdlib script tests pass (`scripts.test_diablet_task`, `scripts.test_workspace_snapshot`, `scripts.test_isolation`)
- [ ] Shell syntax (`bash -n`), `docker compose config -q`, and `index.html` JS syntax check pass
- [ ] `./scripts/verify_isolation.sh` (`9/9 PASS`, if touching Docker, `start.sh`, auth, media, or gate)
