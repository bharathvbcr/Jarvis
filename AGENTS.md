<!-- Managed by devmap: keep this file in sync with the repo map. -->

# Agent Workspace Guide

Use `.devmap/repo_map.json` as the primary file index for this workspace.
Repo map: `.devmap/repo_map.json`
Code graph: `.devmap/graph/code_graph.json` (symbol-level; query with `devmap`).

Before you change anything, ask Waylode Insights what else is live in this repository. `waylode_insights` names the other worktrees, the running agent sessions, uncommitted work, contended files and index health in one call. Then `waylode_collision_risk` before touching a file another worktree may hold, `waylode_active_changes` for what is in flight, `waylode_change_context` / `waylode_provenance` for what changed and why, and `waylode_ledger_events` for the recorded history. Its facets fail independently — check each `ok`, because a facet that could not scan is not a facet that came back clean.

Workflow for agents:
1. Run `devmap paths --json` and `devmap status --json` first. Generated state is per-worktree and is not copied by Git. Read `.devmap/repo_map.json` when present; if its location differs in this checkout, use the resolved `repo_map` path. If the store or map is missing, run `devmap build --manifest` from this worktree's root, then check status again. Never copy a sibling worktree's database.
2. Use the `files` list to resolve module ownership and nearby siblings.
3. Use `subsystems` for subsystem-level navigation.
4. In `subsystems`, use `entry_points` + `critical_files` for entry points and starting context.
5. Use `role_files` in `subsystems` for subsystem role buckets (tests, entry, api, models, services, config, docs, other). Each bucket is a capped **sample** for orientation, not an inventory — `role_file_counts` carries the real per-role total, and `files` is the complete list.
6. Use `neighbors` and `handoff_paths` in `subsystems` to follow cross-subsystem flow. `handoff_paths` names the ordered file pairs a subsystem reaches other subsystems through; both are capped, and `liveness_meta.subsystems` reports what was cut.
7. For dead code, run `devmap dead --json` and read each row's own `confidence` before acting — a high-confidence row is a parsed fact (no inbound evidence), a low one is unconfirmed (`only_ambiguous_callers`, unresolved namesake, or coverage-capped), and the command returns both rather than pre-filtering. `NoNamesake` sites are explained gaps in the unresolved ledger, not dead findings. Every answer also carries `walk_incomplete` when unattributed calls mean the list is a lower bound. Prefer `unwired_candidates` / `dead_symbol_candidates` in the map over `unreachable_files` (static BFS is noisy for routers, dynamic imports and JSX). If `entry_roots` is empty or `liveness_unreachable_unreliable` is set, ignore `unreachable_files` entirely. Check `unwired_candidates` before creating a new module — wire what you create into a real caller. Neither list can ever name prose, data, a lockfile, an environment file, a Terraform file, a package marker, a fixture tree, a shebang script or a tool config; how many were left out, and why, is in `liveness_meta.unwired.excluded_*`, so an empty list means nothing is unwired rather than that the filter swallowed the repository.
8. Prefer DevMap MCP tools (`devmap_explore`, `devmap_search`, `devmap_ask_evidence`, `devmap_impact`, `devmap_trace`, `devmap_neighbors`, `devmap_dead_symbols`, `devmap_affected_tests`, `devmap_blast`, `devmap_suspects`) or the matching `devmap` CLI commands: `devmap explore <name>`, `devmap search`, `devmap ask --evidence "<question>"`, `devmap impact`, `devmap trace <a> <b>`, `devmap dead`, `devmap affected <target>`, `devmap blast --since <rev>`, `devmap suspects <symptom> --since <rev>`. `ask_evidence` is for a behaviour whose name you do not know: it returns the ranked files with their source, the call edges between the hits, and the tests that reach them, in one answer. `blast` and `suspects` are mirror images: `blast` runs forward from a change to what depends on it (inbound edges), `suspects` runs backward from a symptom to the commits that could have caused it (outbound edges, because a symptom is caused by what it calls and never by its callers). On a `blast` report read `unattributed` before `impacted`: changed lines inside no symbol — imports, top-level constants, attributes — have no inbound edges to walk, so the impact is a lower bound. On an `impact` answer read `unresolved_namesakes` before trusting the caller list: call sites that name the target but were never bound to it — an untyped receiver, a module loaded by file path — are listed there as candidates to verify, and pass `layers: true` to separate the direct callers (band 1) from the rest of the walk. Always pass `repo_path` (the absolute repository path) on every `devmap_*` call, and check `repository.root` in the envelope before trusting the answer — Cursor shares one MCP process across workspace tabs. Read `truncated` and `total` on every envelope before treating a list as complete. When DevMap cannot answer, record a gap with `devmap gap-record --tool <tool> --gap-id <id> --reason <why>` — do not switch indexes. Give `--reason` what you asked, what came back, and why that is a gap. It appends to `.devcouncil/codeintel/sessions/gaps.jsonl`, which `devmap session-report` reads; go through the command rather than writing that file, because the state directory is protected and a redirect at it is refused.
9. The store (`.devmap/codeintel/devmap.sqlite`) is canonical — prefer `devmap` commands when `.devmap/graph/code_graph.json` is missing or a size-capped stub. `devmap preview` asks what an unsaved edit would break before it is written.
10. Run `devmap build --manifest` after large refactors to refresh the database and exported maps, or `devmap serve` to keep the index warm; `devmap status` reports generation, counts and freshness.

This binds every agent working here, not only the one reading this file. When you delegate — a subagent, a worktree lane, a handoff plan — name DevMap and Waylode Insights in the prompt with the same precedence, rather than leaving that agent to grep its way in. When either tool cannot answer (truncated, `walk_incomplete`, empty on a built index, or a capability it does not have), record the gap and say so; do not silently fall back to grep and report the result as if the graph had confirmed it.

Important surfaces:
1. `internal/app/` — internal/app: 39 files, go (1 entry, 19 tests)
2. `cmd/jarvis/` — cmd/jarvis: 5 files, go (2 entry, 3 tests)
3. `cmd/qualify/` — cmd/qualify: 9 files, mostly go, markdown (5 entry, 4 tests)
4. `desktop/crates/desktop-ui/src/` — desktop/crates/desktop-ui/src: 1 file, rust
5. `cmd/dev/` — cmd/dev: 5 files, go (3 entry, 2 tests)
6. `desktop/crates/bank-demo/src/` — desktop/crates/bank-demo/src: 4 files, rust (1 entry)

## Local verification

Run the same `cmd/dev` commands that the GitHub Actions `gate` job runs before opening a PR:

```bash
go run ./cmd/dev pre-commit    # run staged commit guardrails (tracked-ignored, gitleaks, gofmt, rustfmt, actionlint) without requiring bootstrap
go run ./cmd/dev bootstrap     # clone pinned upstreams, write go.work, and run check-pins
go run ./cmd/dev lint          # full-repo gofmt (every tracked or non-ignored untracked .go file, via git ls-files), go vet, desktop cargo fmt --check, and desktop cargo clippy -D warnings
go run ./cmd/dev test          # lint checks, Go & Cargo suites, dc-verify, strict spec validation, boundary check, and cgo Gusset race/check steps on unix
go run ./cmd/dev build         # compile native Cargo binaries, link build/jarvis with cgo, run gusset-check, and bundle JarvisWorkbench.app on macOS
go run ./cmd/dev audit         # audit desktop and pinned upstream Rust Cargo.lock files with cargo audit
go run ./cmd/dev check-specs   # standalone spec validation when devcouncil is already on PATH
```

On Ubuntu/Debian Linux hosts, install the native X11, OpenGL, XKB, and TLS development packages required by the desktop Rust workspace and cgo builds (matching `.github/workflows/ci.yml` and `tests/native-platform/prepare.go`) before running `go run ./cmd/dev test`:

```sh
sudo apt-get -o Acquire::Retries=3 update
sudo apt-get -o Acquire::Retries=3 install -y --no-install-recommends \
  build-essential \
  pkg-config \
  libssl-dev \
  libx11-dev \
  libxi-dev \
  libxcursor-dev \
  libxrandr-dev \
  libxinerama-dev \
  libxkbcommon-dev \
  libwayland-dev \
  libegl1-mesa-dev
```

## Repository hygiene

- Keep generated output in ignored, producer-owned directories. Use per-workspace Cargo targets and the native Go build cache; reuse valid caches instead of clearing them after every build.
- Before cleanup, measure the exact paths and check producer markers, the Git index, ignore rules, nested repositories, symlinks, active tasks, open files and retention. An unavailable or partial check is a refusal, not approval.
- Preserve source, uncommitted work, secrets, environments, dependencies, models, datasets, agent state and Git history. Never use home-wide rm sweeps or git clean -X as routine hygiene.
- Prefer Cargo automatic GC, Go automatic expiry, npm cache verify, uv cache prune and pnpm store prune for shared caches. Explain download and rebuild costs; never silently change global target/cache configuration.
- Agents must not enable or widen cleanup schedules. Only execute a user's saved scope and limits, with fresh checks immediately before mutation; stop when files, policy or activity change.
- Record what was measured, removed, skipped and failed, including incomplete scans and logical versus physical bytes. Cancellation does not restore entries already removed.
- Enable the tracked hooks once per clone with `git config core.hooksPath .githooks`: `pre-commit` delegates to `go run ./cmd/dev pre-commit` (which validates staged index blobs for tracked ignored files, `gitleaks`, `gofmt`, `rustfmt`, and `actionlint` without requiring `dev bootstrap`), and `commit-msg` enforces the DCO `Signed-off-by` trailer. Sign every commit with `git commit -s` (per `CONTRIBUTING.md`). Before opening or updating a pull request, verify local DCO compliance across non-merge commits with `git log --no-merges --format='%H %s%n%(trailers:key=Signed-off-by,unfold)' main..HEAD` to match `.github/workflows/dco.yml`.
- Local security and hygiene checks (matching `.github/workflows/security.yml`):
  - Tracked ignored files (must return zero lines): `git ls-files -i --exclude-standard -c`
  - Secret scan: `gitleaks git --log-opts="--full-history --diff-filter=tuxdb HEAD" --redact --verbose .` (staged diff: `gitleaks protect --staged --redact`)
  - Go vulnerability scan (after `go run ./cmd/dev bootstrap`): `govulncheck ./...`
  - Rust advisory scan (after `go run ./cmd/dev bootstrap`): `go run ./cmd/dev audit`
  - Workflow validation: `actionlint`

If the map and source disagree, trust the source and re-run `devmap build --manifest`.
