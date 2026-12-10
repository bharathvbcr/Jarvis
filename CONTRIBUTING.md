# Contributing to Jarvis

Thank you for your interest in contributing to Jarvis!

## Development Workflow

- Read [AGENTS.md](AGENTS.md) and [README.md](README.md) for architecture and
  qualification invariants.
- Run the full `cmd/dev` verification sequence before opening a PR (this matches
  the GitHub Actions `gate` job):
  - `go run ./cmd/dev bootstrap` — restore pinned upstreams, generate `go.work`,
    and verify pins (`check-pins`).
  - `go run ./cmd/dev test` — run Go and Cargo test suites, `dc-verify`, strict
    spec validation against the compiled `devcouncil` host, dependency-boundary
    checks, and (on Unix) cgo Gusset `-race` and `gusset-check` checks.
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
