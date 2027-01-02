# Building, testing and releasing

The short version is in the [README](../README.md#build-and-run).

## Build and pins

Prerequisites: Rust and Cargo with the target platform toolchain, Go 1.27.5, platform accessibility and capture permissions, and the pinned Manvi/DevCouncil/gusset checkouts. Upstream revisions are pinned in `upstream.lock.json` (with `go.mod` for Manvi); these docs copy no SHAs, so read the lock for the current pins and run `go run ./cmd/dev check-pins` to verify checkouts against it. `cmd/dev` uses Go/Rust only. Platform-specific prerequisites are in [platforms.md](platforms.md).

A packaged source archive includes `build/upstream/Manvi.bundle`,
`build/upstream/DevCouncil.bundle` and `build/upstream/gusset.bundle`. Restore the exact reviewed revisions without
depending on unpublished remote branches:

```sh
GOWORK=off go run ./cmd/dev bootstrap
go run ./cmd/dev check-pins
go run ./cmd/dev build
go run ./cmd/dev test
```

Bootstrap creates `.local/upstream/` and the ignored Go workspace. An existing
upstream checkout is moved forward to its pin when it is clean, detached and
contained in the pin; one that is dirty, on a branch, or not contained in the
pin is refused and left where it is.

Manvi's CI builds this repository's main against every Manvi change, so an
export Jarvis calls is removed in two pin bumps: Manvi adds the replacement,
Jarvis pins it and migrates, then Manvi removes the old one and Jarvis pins
again. The steps are in Manvi's `docs/COMPUTER_USE_FOUNDATIONS.md`, "Removing or
renaming an export Jarvis calls". Go 1.27.5 must already be installed
for a fully offline bootstrap; automatic Go toolchain acquisition needs network
access. Rust/Go dependency downloads are separate from restoring source bundles.

For existing checkouts at the exact revisions in `upstream.lock.json`:

```sh
go run ./cmd/dev workspace --manvi /path/to/Manvi --devcouncil /path/to/DevCouncil
go run ./cmd/dev build --manvi /path/to/Manvi --devcouncil /path/to/DevCouncil
./build/jarvis doctor
./build/jarvis-workbench --backend ./build/jarvis --root .
```

Build outputs are under `build/`. They include DevCouncil's `dc-compat`, which `jarvis doctor` asks whether the broker, bank and verifier speak the schema versions this host was written against; `doctor` looks for it in `DC_COMPAT_BINARY`, then beside `dcverify`, then on `PATH`, and is not ready without it. `dev build` asks it the same question before the build counts, and `check-pins` refuses a host whose schema-manifest digest is not the pinned DevCouncil's. On Linux and macOS the Go host links the Gusset engine (see below); on Windows, or with `--engine=false`, it builds with `CGO_ENABLED=0`. Other platform FFI is confined to Manvi's Rust native adapters. Qualification builds disable egui inspection controls. Do not treat a Rust cross-check as proof of native execution on that OS.

## Releases

The release commands, with the current tag, are in the [README](../README.md#releases). They reproduce CI release packaging locally: a versioned archive, macOS `Info.plist` version stamping, a fresh `build-verification-<os>-<arch>.json` manifest, and detached `.sha256` checksums for both the archive and manifest (written by `package --version` and `release-evidence --version`).

Tagged `v*` releases are built and published by `.github/workflows/release.yml`. Verify downloaded release archives and build verification manifests before use with `shasum -a 256 -c SHA256SUMS` (or `sha256sum -c SHA256SUMS`) and `gh attestation verify jarvis-vX.Y.Z-<os>-<arch>.zip --repo bharathvbcr/Jarvis` / `gh attestation verify build-verification-<os>-<arch>.json --repo bharathvbcr/Jarvis`.

## Validation

```sh
go run ./cmd/dev test --manvi /path/to/Manvi --devcouncil /path/to/DevCouncil
DEVC_COUNCIL_EVIDENCE_ROOT=/path/to/DevCouncil go test github.com/bharathvbcr/Manvi/manvi/devcouncil -run TestEvidenceRustCompatibility -count=1
go run ./cmd/qualify --check-boundaries
```

`dev test` executes the complete multi-repo test plan: Jarvis Go suites, Manvi Go packages (`workflow`, `computer`, `budget`, `session`, `tools`, `replay`, `gemini`, `transport`, `agent`, `serve`, `gussetcheck`, `internal/treefile`, `internal/winpath`), DevCouncil's `safefile`, desktop and native Cargo workspaces, builds DevCouncil's `./cmd/devcouncil` Go host in a temporary directory outside the checkout (under `GOWORK=off` and the gusset cgo environment) to pass as `DEVCOUNCIL_BIN` for DevCouncil's `dc-verify` suite (`tests/json_contract.rs`), DevCouncil's `dc-evidence` and `dc-compat` suites, and runs `qualify --check-boundaries`. It runs one Go step and one Cargo step at a time (the intent is to overlap light Go work with a Cargo build, which parallelizes itself; the saving has not been measured), starts nothing new after the first failure and cancels the steps still running, with everything they started (each step runs in its own process group on unix, which a program that makes a group of its own leaves, and in its own job object on Windows). `cargo-desktop` waits for the Jarvis Go suite, which builds Rust fixtures itself. SIGINT, SIGTERM and SIGHUP cancel the plan. A step that exits 0 but leaves a process holding its output passes, is reported, and has the leftover stopped. All step output goes to stderr. Each output line carries its step's id, and a table of per-step wall time closes the run, pass or fail. `--serial` runs the steps one at a time in plan order, which is the baseline for timing comparisons. The steps no longer read stdin.

Manvi's Go tests report as they go: `dev` reads `go test -json`, prints the usual line
for each package as it ends and the output of what fails, and after two quiet minutes
says which packages and tests are running. The step is stopped after 45 minutes, half of
the CI job's limit. When it fails, is stopped or is cancelled, it names every package and
test that started and never finished and every package that never started; when it is
stopped or cancelled, also the processes that were still there. The three Rust binaries
those tests execute (`dcstore`, `dcverify`, `dcgrep`) are built first, in a step of their
own.

Manvi's Go tests (in `dev test` and `dev gusset`) do not run in the Manvi checkout.
Jarvis's `go.work` encloses `.local/upstream`, and Manvi's own tests build throwaway
modules beside their sources that Go would then resolve against that file. They run
from a temporary copy of the checkout's HEAD under the user cache directory
(`jarvis/manvi-test/`), with `GOWORK=off`, and the copy is removed when the run ends,
fails or is cancelled. Two consequences: a Manvi checkout with uncommitted changes is
refused, because the copy would not contain them; and DevCouncil and gusset Go code
comes from Manvi's `go.mod`, not from the sibling checkouts, which the run says when
the two differ.

### Gusset FFI runtime

Live policy pattern decisions run in pure Go `fnmatch` on every platform (both
cgo and `CGO_ENABLED=0` builds). [Gusset](https://github.com/bharathvbcr/gusset)
is the Go-Rust FFI runtime hardening layer linked with DevCouncil's `dc-glob`
for its own self-test (`gusset-check` and `doctor`); Manvi's serve plane only drains and
shuts it down. On Linux and macOS
`dev build` links it into `build/jarvis` and runs `build/jarvis gusset-check`
(parity, the panic firewall and the `jarvis.safety` engine below) before the build
counts. A Windows build, or `--engine=false`, is cgo-off: `gusset-check` exits non-zero with "engine is not
linked", and `doctor` reports `"gusset": "not_linked"`. That fails readiness on
Linux and macOS, where the engine can be linked, and is a warning on Windows,
where it cannot.

The same archive carries Jarvis's own `jarvis-safety` crate
(`desktop/crates/jarvis-safety`) under the opcode `jarvis.safety`; DevCouncil's
engine does not contain it. `jarvis.run.act` scans text a person asks Jarvis to
type and refuses destructive shell and PowerShell commands. Without the engine it
cannot scan, so a cgo-off build, which includes every Windows build, refuses
`set_value` and `type_text` human acts; `press` and `click` still work. The scan
covers human acts only: workflow steps and model-assisted actions keep their own
policy and approval gates. The crate's capture masking and typing chunker are
library code with no caller in a capture or input path yet.

To run the FFI runtime self-tests with the race detector:

```sh
go run ./cmd/dev gusset --manvi /path/to/Manvi --devcouncil /path/to/DevCouncil
```

`DevCouncil/backend/go_orchestrator/go.mod` replaces gusset with a sibling
checkout (`Manvi/manvi/go.mod` uses pinned pseudo-versions with zero `replace`
directives), so gusset must sit next to DevCouncil (`--gusset` defaults there, and
`bootstrap` restores it from `upstream.lock.json`). The leg prints each
source's revision against its pin first; on working checkouts the proof covers
those checkouts, not the pins. The leg builds the umbrella
archive from `desktop/gusset-umbrella` (DevCouncil's engine plus `jarvis-safety`,
at the versions in its checked-in `Cargo.lock`) into `build/gusset-umbrella`, and
keys Go's caches on the archive's hash — Go otherwise relinks a stale archive after a Rust
rebuild — then race-tests `cmd/jarvis`, `internal/app` and `internal/safety`, runs Manvi's
`gussetcheck` and `serve` suites, and runs `jarvis gusset-check`: CPython
fnmatch parity across the boundary, the batched match-any path, a real Rust
panic caught at the boundary, and the `jarvis.safety` opcode. The panic line on stderr is that proof running.

### Reading qualification results

Read-only qualification never approves a business change. The denial scenario records denied approval and checks that saved state stayed unchanged. Successful account-changing qualification requires real human approval on every OS/tenant combination. All-success 20/20 results have an approximately 86.1% one-sided 95% exact-binomial lower bound under independence; repeated desktop runs are regression evidence, not proof of independent reliability. [Exact-binomial method](https://itl.nist.gov/div898/software/dataplot/refman2/auxillar/exacbino.htm)
