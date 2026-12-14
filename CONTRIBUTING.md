# Contributing to Jarvis

Thank you for your interest in contributing to Jarvis!

## Development Workflow

- Read [AGENTS.md](AGENTS.md) and [README.md](README.md) for architecture and
  qualification invariants.
- Enable the tracked pre-commit hook once after cloning (it delegates to
  `go run ./cmd/dev pre-commit`, which can also be run directly without
  bootstrapping upstreams):
  ```bash
  git config core.hooksPath .githooks
  go run ./cmd/dev pre-commit
  ```
- Run the local security and hygiene checks matching `.github/workflows/security.yml`:
  ```bash
  git ls-files -i --exclude-standard -c   # must output nothing
  gitleaks git --log-opts="--full-history --diff-filter=tuxdb HEAD" --redact --verbose .  # staged diff: gitleaks protect --staged --redact
  go run ./cmd/dev bootstrap && govulncheck ./...
  cargo audit --file desktop/Cargo.lock
  actionlint
  ```
- Run `go run ./cmd/dev lint` for fast full-repository Go (`gofmt` across every
  tracked or untracked-but-not-ignored `.go` file, taken from `git ls-files`,
  plus `go vet`) and desktop
  Rust (`cargo fmt --check`, `cargo clippy -- -D warnings`) formatting and
  static analysis checks.
- Run the full `cmd/dev` verification sequence before opening a PR (this matches
  the GitHub Actions `gate` job):
  - `go run ./cmd/dev bootstrap` — restore pinned upstreams, generate `go.work`,
    and verify pins (`check-pins`).
  - `go run ./cmd/dev test` — run the lint checks, Go and Cargo test suites,
    `dc-verify`, strict spec validation against the compiled `devcouncil` host,
    dependency-boundary checks, and (on Unix) cgo Gusset `-race` and
    `gusset-check` checks.
  - `go run ./cmd/dev build` — build native Cargo binaries, link `build/jarvis`
    with cgo, run `gusset-check`, and bundle `JarvisWorkbench.app` on macOS.
  - `go run ./cmd/dev check-specs` — standalone strict spec validation when
    `devcouncil` is already installed on `PATH`.
- Keep commits scoped and describe the verification you ran in your PR description.

## Licensing & Developer Certificate of Origin (DCO 1.1)

Jarvis is dual-licensed under the [MIT License](LICENSE-MIT) or the
[Apache License, Version 2.0](LICENSE-APACHE) (`MIT OR Apache-2.0`), at your option.

### Inbound = Outbound Contribution Terms

Unless you explicitly state otherwise, any contribution intentionally submitted
for inclusion in this work by you, as defined in the Apache-2.0 license, shall
be dual-licensed as above (`MIT OR Apache-2.0`), without any additional terms
or conditions.

### Developer Certificate of Origin (DCO 1.1)

We use the [Developer Certificate of Origin 1.1](DCO.txt)
([developercertificate.org](https://developercertificate.org/)) rather than a
separate Contributor License Agreement (CLA). Every commit must carry a
`Signed-off-by:` trailer using your real name and email address:

```bash
git commit -s -m "feat: your change"
```

To add a sign-off to existing commits on your branch:

```bash
git commit --amend -s --no-edit          # single commit
git rebase --signoff main                # multiple commits
```

#### Local Git Hook & Verification

Activate the repository's tracked `commit-msg` hook once per clone to catch
missing sign-offs before commits land locally:

```bash
git config core.hooksPath .githooks
```

To verify all non-merge commits on your branch against `main` locally (matching
the `.github/workflows/dco.yml` CI check):

```bash
git log --no-merges --format='%H %s%n%(trailers:key=Signed-off-by,unfold)' main..HEAD
```

