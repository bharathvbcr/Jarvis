# Contributing to Jarvis

Thank you for your interest in contributing to Jarvis!

## Development Workflow

- Read [AGENTS.md](AGENTS.md) and [README.md](README.md) for architecture and
  qualification invariants.
- Enable the tracked pre-commit hook once after cloning:
  ```bash
  git config core.hooksPath .githooks
  ```
- Run the local security and hygiene checks matching `.github/workflows/security.yml`:
  ```bash
  git ls-files -i --exclude-standard -c   # must output nothing
  gitleaks git --log-opts="--full-history --diff-filter=tuxdb HEAD" --redact --verbose .  # staged diff: gitleaks protect --staged --redact
  go run ./cmd/dev bootstrap && govulncheck ./...
  cargo audit --file desktop/Cargo.lock
  actionlint
  ```
- Run `go run ./cmd/dev lint` for fast Go (`gofmt`, `go vet`) and desktop Rust
  (`cargo fmt --check`, `cargo clippy -- -D warnings`) formatting and static
  analysis checks.
- Run `go run ./cmd/dev test` (the same shared check plan CI runs in
  `.github/workflows/ci.yml`, including all lint steps alongside the Go and
  Rust test suites) before opening a PR.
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
