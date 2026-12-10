# Contributing to Jarvis

Thank you for your interest in contributing to Jarvis!

## Development Workflow

- Read [AGENTS.md](AGENTS.md) and [README.md](README.md) for architecture and
  qualification invariants.
- Bootstrap pinned upstreams once (`go run ./cmd/dev bootstrap`), then run the
  local verification commands that mirror the four parallel CI jobs in
  `.github/workflows/ci.yml`:
  - `go run ./cmd/dev test` (`test-core` — Go/Cargo unit suites, `dc-verify`, and boundary checks)
  - `go run ./cmd/dev gusset` (`gusset-race` — cgo Gusset engine linking and `-race` tests)
  - `go run ./cmd/dev build` (`build-and-bundle` — native binaries, `gusset-check`, and macOS app bundle)
  - `go run ./cmd/dev check-specs --build-host` (`check-specs` — strict spec validation; omit `--build-host` if `devcouncil` is already on `PATH`)
- CI aggregates the blocking `macos-latest` legs in `ci-gate` while `ubuntu-latest` runs advisory.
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
