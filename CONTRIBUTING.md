# Contributing to Jarvis

Thank you for your interest in contributing to Jarvis!

## Development Workflow

- Read [AGENTS.md](AGENTS.md) and [README.md](README.md) for architecture and
  qualification invariants.
- Run the Go tests (`go test ./...`) and desktop Rust checks
  (`cargo test --manifest-path desktop/Cargo.toml`) before opening a PR.
- Reproduce the CI `lint` job locally before pushing (after `go run ./cmd/dev bootstrap` has materialized `go.work`):

  ```bash
  # Go formatting (must produce no output)
  gofmt -l cmd internal

  # Go static analysis
  go vet ./...
  golangci-lint run

  # Desktop Rust formatting and Clippy lints
  cargo fmt --manifest-path desktop/Cargo.toml --check
  cargo clippy --manifest-path desktop/Cargo.toml --locked --workspace --all-targets -- -D warnings
  ```

- Repository branch protection on `main` should include the `lint` status check alongside `gate`.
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
