<p align="center">
  <img src="docs/assets/logo.png" alt="Jarvis Logo" width="128" height="128" />
</p>

# Jarvis

[![Website](https://img.shields.io/badge/website-jarvis.vbcr.dev-B91C1C?style=flat&logo=safari&logoColor=white)](https://jarvis.vbcr.dev/)
[![License: MIT OR Apache-2.0](https://img.shields.io/badge/license-MIT%20OR%20Apache--2.0-blue.svg)](LICENSE)

## What Jarvis is

Jarvis is the computer-use agent arm for Manvi and Vani, with more agents to follow. It is the computer-use capability that Manvi-based agents call: an agent decides what to do, and Jarvis observes and operates a native desktop on its behalf, under approval gates and with recorded evidence. This is the owner's direction as of 2026-11-22.

Jarvis discovers desktop capabilities with a vision model (Gemini unless you choose another), freezes them into typed artifacts, and executes those artifacts through Manvi with zero model decisions. DevCouncil evaluates an independent acceptance contract against the resulting evidence. The native bank has two tenant layouts; the native workbench exposes catalog, editing, execution, approvals, takeover, diagnostics, and evidence inspection.

## How an agent uses Jarvis

An agent reaches Jarvis through its CLI (`jarvis ops`, `jarvis call`, `jarvis replay`, `jarvis discover`, `jarvis verify`) or through the same operations on the Manvi host plane. The contract is in [docs/agent-cli.md](docs/agent-cli.md) (gate, envelopes, yolo mode, exit codes) and [docs/host-jobs.md](docs/host-jobs.md) (background jobs).

### Operations by class

Every `jarvis.*` op the host serves is classified in `internal/app/agent.go` (`agentOps`), default-deny. `agent` ops read, compile or diagnose from disk and run from a one-shot `jarvis call`. `process-scoped` ops address a run or job held in a live process, so a one-shot call is refused with `E_PROCESS_SCOPED`; `jarvis mcp` reaches such a process and can call them. `human-only` ops approve, act, take over, promote, set a credential, touch a sensitive input or export a run, and are refused with `E_AGENT_REFUSED` unless yolo mode admits them. `TestREADMEOpsTableMatchesAgentOps` fails when this table and `agentOps` disagree.

| Op | Class | Notes |
| --- | --- | --- |
| `jarvis.budget.get` | agent | params may be inline |
| `jarvis.catalog.list` | agent | params may be inline |
| `jarvis.catalog.history` | agent | params may be inline |
| `jarvis.capability.read` | agent | params may be inline; path params confined to the product root |
| `jarvis.capability.compile` | agent | params may be inline |
| `jarvis.codegen` | agent | params may be inline; path params confined to the product root |
| `jarvis.trace.load` | agent | params may be inline; path params confined to the product root |
| `jarvis.trace.replay` | agent | path params confined to the product root |
| `jarvis.inputs.list-keys` | agent | params may be inline |
| `jarvis.inputs.profiles` | agent | params may be inline |
| `jarvis.memory.query` | agent | params may be inline |
| `jarvis.memory.runs` | agent | params may be inline |
| `jarvis.memory.selectors` | agent | params may be inline |
| `jarvis.doctor` | agent | background job (`jarvis.job.get`); params may be inline |
| `jarvis.run.start` | process-scoped | path params confined to the product root |
| `jarvis.run.list` | process-scoped | - |
| `jarvis.run.get` | process-scoped | - |
| `jarvis.run.control` | process-scoped | - |
| `jarvis.intervention.list` | process-scoped | - |
| `jarvis.anchor.create` | process-scoped | background job (`jarvis.job.get`) |
| `jarvis.frame.get` | process-scoped | background job (`jarvis.job.get`) |
| `jarvis.evidence.verify` | process-scoped | background job (`jarvis.job.get`) |
| `jarvis.job.get` | process-scoped | - |
| `jarvis.job.cancel` | process-scoped | - |
| `jarvis.discovery.start` | process-scoped | path params confined to the product root |
| `jarvis.discovery.get` | process-scoped | - |
| `jarvis.decide` | process-scoped | background job (`jarvis.job.get`); read-only bounded decisions with calibration metadata |
| `jarvis.task.run` | process-scoped | path params confined to the product root |
| `jarvis.task.get` | process-scoped | - |
| `jarvis.task.cancel` | process-scoped | - |
| `jarvis.task.list` | process-scoped | lists active, queued, and finished tasks from single-task runs and queues |
| `jarvis.queue.start` | process-scoped | path params confined to the product root; sequential batch up to 20 items |
| `jarvis.queue.get` | process-scoped | - |
| `jarvis.queue.cancel` | process-scoped | - |
| `jarvis.session.open` | process-scoped | interactive session (default `dry_run`, voice off); `drive` and voice are human-only without `--yolo` |
| `jarvis.session.mode` | process-scoped | attaches again in another mode and drops planned steps; `drive` is human-only without `--yolo` |
| `jarvis.session.step` | process-scoped | observe, plan, deny, guide, barge_in; `approve` and `voice` are human-only without `--yolo` |
| `jarvis.session.get` | process-scoped | an agent reaches only sessions an agent opened |
| `jarvis.session.close` | process-scoped | - |
| `jarvis.catalog.promote` | human-only | admitted to `jarvis call` in yolo mode; params may be inline |
| `jarvis.inputs.put` | human-only | admitted to `jarvis call` in yolo mode |
| `jarvis.inputs.delete` | human-only | admitted to `jarvis call` in yolo mode |
| `jarvis.memory.quirk.put` | human-only | admitted to `jarvis call` in yolo mode |
| `jarvis.memory.purge` | human-only | admitted to `jarvis call` in yolo mode; params may be inline |
| `jarvis.memory.export-lessons` | human-only | admitted to `jarvis call` in yolo mode; params may be inline |
| `jarvis.inputs.insert-input` | human-only | admitted to `jarvis call` in yolo mode; types a stored value into a reviewed, sensitive editable field and never returns it |
| `jarvis.run.assist` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.run.assist.cancel` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.run.takeover` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.run.handback` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.run.act` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.key.set` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.evidence.export` | human-only | needs a live run or credential; yolo reaches it through `--events` |
| `jarvis.voice.start` | human-only | always refused over the host: it has no audio source. Use `jarvis voice --mode live` |
| `jarvis.voice.stop` | human-only | answers with the last transcript; never admitted to `jarvis call` |
| `jarvis.voice.status` | human-only | answers with the last transcript; never admitted to `jarvis call` |
| `jarvis.voice.transcribe` | human-only | loopback STT only, at most 10 seconds; never admitted to `jarvis call` |
| `jarvis.inputs.get` | human-only | refused in every mode: it would print a stored secret into the transcript |

### CLI quickstart

```sh
./build/jarvis ops                                   # every served op with its class
./build/jarvis call jarvis.catalog.list              # one op, one JSON envelope line
./build/jarvis call jarvis.doctor                    # background op: call polls it to the end
./build/jarvis replay --events --capability examples/balance.json --tenant north
./build/jarvis discover --events --live --provider fixture --tenant north --task '...'
./build/jarvis verify --contract CONTRACT --bundle BUNDLE --verifier-sha256 HASH ...
./build/jarvis browser-check --application ID --url URL # check a policy's DOM selectors against a page, read-only
./build/jarvis mcp                                   # MCP server on stdio (docs/agent-cli.md)
./build/jarvis logs --tail 50                        # the durable log of `jarvis serve` (docs/logs.md)
```

- **Exit codes:** 0 ok; 1 the operation or run failed or verification did not pass; 2 usage error; 3 refused by the agent gate; 4 a run reached an unanswered human gate under `--events` and was cancelled; 5 `--timeout` passed.
- **Async jobs:** `jarvis.doctor`, `jarvis.evidence.verify`, `jarvis.frame.get` and `jarvis.anchor.create` (and `jarvis.evidence.export`) answer on a host connection with `job_id` and `status: "pending"`; poll `jarvis.job.get` until `succeeded`, `failed` or `cancelled` ([docs/host-jobs.md](docs/host-jobs.md)). A one-shot `jarvis call jarvis.doctor` does that polling itself, bounded by `--timeout`.
- **Approvals:** by default an agent is refused approval, takeover, credential and sensitive-input operations, and the interactive CLI accepts `approve` only from a terminal. `replay --events` and `discover --events` stream NDJSON and cancel at the first human gate (exit 4).
- **Memory** is a local SQLite store at `.local/memory/jarvis-memory.sqlite`, owner-only (on Windows see [Private files on Windows](#private-files-on-windows)) and separate from the evidence. Finished runs add redacted control names, selector hits, recoveries and run summaries, never screenshots or watched values. Discovery and assisted recovery receive a short, fenced excerpt as untrusted reference; it grants nothing. Writing a quirk, purging and exporting are human-only. Recording is best effort: a failure to record never changes a run.
- **Yolo mode** (`--yolo` or `JARVIS_AGENT_MODE=yolo`) lets an agent operate Jarvis end to end: it answers gates with NDJSON controls on `--events` stdin, acts, takes over, promotes, and stores inputs. Each agent-operated run is marked (an `operator.json` sidecar, journal actor `agent`, `"operator":"agent"` in the run view), never counts as a human approval, and is refused by `cmd/qualify`.
- **Interactive sessions** (`jarvis.session.open|mode|step|get|close`) let a client step a tenant's application by hand instead of asking a planner. A session holds the desktop like a run and its `session_id` is a `run_id`. It starts as a `dry_run`, and `background`, `guide` and `drive` are the other modes; an agent needs yolo mode for `drive`. Changing mode attaches again, moves the epoch on and drops planned steps. Each step is compiled and checked against the tenant's policy, and one that changes something waits for `jarvis.run.control`. Live voice is opt-in, billed to the campaign ledger, and cannot act.

### Desktop applications beyond the bank

A desktop target is a `profiles/<tenant>.json` that names a reviewed `policies/<id>.json`. The profile may only narrow its policy: window matching is an exact `window_title` or a `window_matcher` (`title`, `title_prefix`, `process_name`), and every program is checked against the policy's targets, step kinds and effects. Jarvis launches only the synthetic bank; any other application is attached with `--pid`. Fault and variant switches exist only for the bank. No profile for another application ships.

A policy may declare a `sandbox`. The pinned native broker does not support sandbox manifests, so Jarvis refuses to attach under such a policy rather than run without the sandbox.

### Host-plane steps and tiers

A schema 2 capability may also run steps on the host instead of in a window: `http_request`, `exec_script`, `run_command`, `run_applescript` and `run_browser_script`. They are refused unless the policy (`schema_version: 2`) has a `script_policy` that names the programs, argument patterns, working directories, environment keys, HTTP hosts and script digests allowed. A profile or an overlay may only narrow it, and a policy may not have both a `script_policy` and a `sandbox`: host-plane steps run outside the broker's confinement. Every command also passes one gate, which refuses destructive commands whatever the policy lists. What a step does is judged by the gate, not by the effect its capability claims: a change stops for approval, and so does any script and any command the gate does not know to be read-only. The approval prompt shows the command, script or request itself. A run an agent operates is refused such a step before it starts unless the policy sets `unattended_change: true`, because the agent would answer its own prompt. A working folder or an argument that is, holds or leads to Jarvis's private state (`.local/`, `evidence/private/` and the like) is refused too, so name a folder outside the product root or a public one inside it. No shipped policy has a `script_policy`.

A schema 2 capability may declare several `tiers` that do the same task, such as an API call and the window. A replay tries them best first by what each did before for that tenant (`.local/task-memory/store.json`); a tier that failed goes last for a while, not for good. The next tier runs only if the failed one certainly changed nothing, and never after a person denied or cancelled. `replay --tier NAME` runs one tier only. The run view names the tier and why an earlier one was left, and each tier writes its own evidence bundle.

### Browser pages

`jarvis browser-check --application ID --url URL` opens one page in a fresh headless Chromium and reports how many elements each DOM selector of `policies/ID.json` matches, and which gate (final submit, MFA or CAPTCHA) the page would stop at. It types and clicks nothing, and prints no text or value from the page. The policy must list the page in `allowed_origins`, its path in `allowed_url_paths` when that is set, and `cdp` in `allowed_transports`; origin and path are checked again on each answer. Only the top frame is read. Chromium keeps its own sandbox on and therefore refuses to run as root.

Workflows do not drive browser pages. The code also has a client for an extension bridge and for WebDriver BiDi, but no released extension host exists and nothing in Jarvis starts either, so an interactive browser session is refused.

### What a run learns

Each replay leaves hints for later replays of the same program and tenant in `.local/run-hints/`: which reviewed selector resolved, how long a freshly opened window needed to settle, and which notice around the pressed control a person's or an assisted recovery's read-only press cleared. A run uses them only within the policy. They reorder or narrow reviewed selectors, wait at most 3 seconds, and may repeat a press on a button the policy lists as read-only while the same notice is showing. Selectors and recoveries are learned only from runs that passed verification, and no recovery from an agent-operated run. The hints a run was given are sealed in its bundle as `run-hints.json`. A seeded fault or variant neither uses nor leaves any.

Each file carries a plain SHA-256 that finds damage, not a deliberate forgery. With a damaged file, a run a person attends goes on without hints; an unattended or agent-operated one is refused. Delete the directory to start afresh. `jarvis memory export-overlay --capability PATH --tenant NAME --out FILE` writes what was learned as a tenant overlay to review; nothing uses it until a profile names it.

## Consumers

- **Manvi.** Jarvis imports Manvi's `serve` package and registers its `jarvis.*` ops as a `serve.Module` (`App.Configure` in `internal/app/module.go`). A Manvi agent loads Jarvis at runtime as an MCP server: Manvi's `mcp.Manager` finds the plugin manifest in `plugins/jarvis/`, refuses it until the operator trusts the server's fingerprint (`mcp-trust.json` or `MANVI_MCP_TRUST`), then runs `jarvis mcp`. `TestPluginManifestIsWhatManviLoads` holds the manifest to Manvi's own loader; no test here runs a Manvi agent end to end, and Manvi's `scripts/check-consumers.sh` still only build-checks Jarvis. The pinned Manvi has no `serve --module`, so Jarvis cannot yet be mounted inside a `manvi serve` host.
- **Other MCP clients.** `jarvis mcp` speaks MCP on stdio, or over HTTP and WebSocket on `127.0.0.1` behind a per-launch bearer token with `--http`. Every call passes the agent gate. See [docs/agent-cli.md](docs/agent-cli.md#mcp-server).
- **Vani.** What the code shows: `profiles/vani.json` and `policies/vani.json` define an inputs catalog of contact fields (given and family name, email, phone, city, country, LinkedIn, GitHub, website), served by `jarvis.inputs.profiles`, `jarvis.inputs.put`, `jarvis.inputs.list-keys`, `jarvis.inputs.delete`, `jarvis.inputs.insert-input` and `jarvis.inputs.get`. An inputs catalog accepts only sensitive parameters of type string, object, array or file. `insert-input` types a stored string, object or array into a field of a window you attach by process ID, after an approval, and does not return it. The field must be one the tenant's policy lists both as editable and in `sensitive_targets`, so that no later capture shows the value. Files can be stored but not inserted: the built-in injector refuses them. A Vani profile has `kind: "inputs"`; the desktop loader refuses that kind, so Vani profiles never drive a desktop window (`internal/app/profile.go`). `inputs.get` is served only on the stdio host plane: the agent socket and the MCP server refuse it in every mode.

## System Architecture

```mermaid
flowchart TD
    subgraph UI["User & Operator Layer"]
        CLI["Jarvis CLI\n(cmd/jarvis: replay, discover, verify, doctor)"]
        WB["Jarvis Workbench\n(Native egui GUI: catalog, approval, takeover)"]
    end

    subgraph Host["Manvi Orchestration & Workflow Engine"]
        HOST_MOD["Manvi Host Module\n(Session management, context cancellation)"]
        DISC["Gemini Discovery Loop\n(gemini-3.8-flash, jarvis-desktop-v3 prompt)"]
        LEDGER["Campaign Budget Ledger\n($25 hard spend cap, reserve-settle lifecycle)"]
        COMPILER["Canonical Compiler\n(Validates parameters, targets, step order)"]
        REDUCER["Pure Workflow Reducer\n(Deterministic state machine, zero model calls)"]
        
        HOST_MOD --> DISC & COMPILER
        DISC --> LEDGER
        COMPILER --> REDUCER
    end

    subgraph Policy["Safety, Fencing & Policy Evaluation"]
        POLICY_GO["Go Policy Evaluator\n(Pure Go fnmatch across all platforms)"]
        GUSSET["Gusset FFI Runtime\n(Go-Rust FFI hardening layer & self-test via cgo)"]
        GUARD["Admission & Input Guard\n(Pointer motion vs click/key partition)"]
        APPROVAL{"Human Approval Gate\n(Required for account-mutating actions)"}
    end

    subgraph Broker["Native Desktop Broker Layer"]
        DESK_BROKER["Desktop Broker\n(Window target acquisition & lifecycle)"]
        AX_MAC["macOS Native Adapter\n(Accessibility API / CoreGraphics)"]
        X11_LINUX["Linux Native Adapter\n(AT-SPI / X11 / XTest)"]
        BANK["Target Bank Window\n(Synthetic banking tenant: North / South)"]
        
        DESK_BROKER --> AX_MAC & X11_LINUX --> BANK
    end

    subgraph Evidence["Evidence & Independent Verification"]
        OBS["Scoped Masked Observation\n(Redacted PII, masked member inputs)"]
        JOURNAL["Immutable Journal & Artifacts\n(events.jsonl, bundle.json, screenshots, Perfetto trace)"]
        DEVC["DevCouncil Evaluator\n(dc-verify independent acceptance contract)"]
        REPORT["Verification Report\n(Cryptographic hash & acceptance gates)"]
        
        OBS --> JOURNAL --> DEVC --> REPORT
    end

    CLI & WB --> HOST_MOD
    REDUCER --> GUARD --> APPROVAL
    APPROVAL -->|Approved| POLICY_GO --> DESK_BROKER
    HOST_MOD -.->|Self-test| GUSSET
    BANK --> OBS
```

## Discovery, Replay & Verification Lifecycle

```mermaid
sequenceDiagram
    autonumber
    participant Op as Operator / CLI
    participant Host as Manvi Host & Reducer
    participant LLM as Gemini Discovery (gemini-3.8-flash)
    participant Desk as Native Desktop Broker
    participant Bank as Bank Window (North/South)
    participant Verif as DevCouncil Verifier

    Note over Op,Verif: Phase 1: Guided Discovery (Optional Model Turns)
    Op->>Host: jarvis discover --live --tenant north --task '...'
    Host->>Desk: Capture scoped observation
    Desk->>Bank: Read AX tree & masked screen
    Bank-->>Desk: Scoped state
    Desk-->>Host: Window observations
    Host->>LLM: Prompt with observations & capability tools (Budget reserved)
    LLM-->>Host: Propose typed action steps
    Host->>Op: Request human approval for mutation (if applicable)
    Op-->>Host: Approved
    Host->>Desk: Execute action
    Desk->>Bank: Synthetic event dispatch
    Host->>Host: Compile & freeze into capability.json

    Note over Op,Verif: Phase 2: Deterministic Offline Replay (Zero Model Turns)
    Op->>Host: jarvis replay --capability capability.json --tenant north
    loop Each Compiled Step
        Host->>Desk: Dispatch step via Pure Reducer
        Desk->>Bank: Native input event
        Bank-->>Desk: Scoped observation
        Desk-->>Host: State snapshot
    end
    Host->>Host: Record immutable run journal & masked frames

    Note over Op,Verif: Phase 3: Independent Evidence Verification
    Op->>Verif: jarvis verify --contract CONTRACT --bundle BUNDLE
    Verif->>Verif: Check contract SHA-256 & capability SHA-256
    Verif->>Verif: Evaluate acceptance predicates on recorded evidence
    Verif-->>Op: Independent Verdict (Passed / Failed / Incomplete)
```

## Ownership Boundaries

```mermaid
flowchart LR
    subgraph ManviScope["Manvi Ownership"]
        M1["Workflow Compiler & Catalog"]
        M2["Pure Reducer & Runner"]
        M3["Native Desktop Broker Adapters"]
        M4["Journal Privacy & Masking"]
        M5["Per-Attempt Budget Ledger"]
    end

    subgraph DevCouncilScope["DevCouncil Ownership"]
        D1["Evidence Validation Schemas"]
        D2["Independent Acceptance Predicates"]
        D3["dc-evidence / dc-verify Engine"]
    end

    subgraph JarvisScope["Jarvis Ownership"]
        J1["Workbench GUI (egui) & CLI"]
        J2["Tenant Profiles (North & South)"]
        J3["Scenario Contracts & Expectations"]
        J4["Qualification Campaigns & Packaging"]
    end

    JarvisScope --> ManviScope
    JarvisScope --> DevCouncilScope
    ManviScope --> DevCouncilScope
```

Manvi owns the workflow/compiler/catalog, native broker/client, provider integration, journal privacy, cancellation and per-attempt budget ledger. DevCouncil owns evidence validation and acceptance predicates. Jarvis owns bank/workbench composition, reviewed tenant profiles, independent scenario expectations, qualification and packaging. Generic components are developed in their upstream worktrees, not copied here.

## Evidence status

The build recorded in [`evidence/build-verification.json`](evidence/build-verification.json)
(2026-09-09, Manvi `4818dc2`, DevCouncil `4ccadc6`) passed its automated suites; that
run has not been re-recorded at the pins now in `upstream.lock.json`; only the manifest's
upstream revisions and lockfile digest follow the current pins. The campaigns
below record their own executables, not those pins. The fresh macOS campaign on that build completed
**23/40 read-only replays**, with **17 safe suspensions after input-counter changes**;
all 40 independent saved-state checks passed. Those suspensions were attributed to
bare pointer motion by a [controlled experiment](evidence/guard-partition/) and the
admission guard was narrowed to the input that can actually commit a change. The
campaign that followed completed **35/40**, again with all 40 saved-state checks
unchanged, and its four input refusals are attributed by input category — all
genuine human keyboard and pointer-button activity during the run, none of it
pointer motion; a fifth run stopped on an unsatisfied wait predicate. Neither is a
clean stability pass.
Earlier macOS and Linux X11 campaigns each passed 20/20 per tenant on their recorded
executables. First-attempt successes were zero on macOS and one on Linux; retries
are reported separately. The Linux refresh is blocked by a UTM startup crash.
Live Gemini and human-approved account changes remain unqualified; Windows
runtime qualification is deferred by the user. See the exact results in
[`evidence/`](evidence/README.md) and the remaining [acceptance gates](docs/requirements-evidence.md).

## Build, pins and run

Prerequisites: Rust and Cargo with the target platform toolchain, Go 1.27.5, platform accessibility and capture permissions, and the pinned Manvi/DevCouncil/gusset checkouts. Upstream revisions are pinned in `upstream.lock.json` (with `go.mod` for Manvi); this README copies no SHAs, so read the lock for the current pins and run `go run ./cmd/dev check-pins` to verify checkouts against it. `cmd/dev` uses Go/Rust only. Platform-specific prerequisites are in `docs/platforms.md`.

A packaged source archive includes `build/upstream/Manvi.bundle`,
`build/upstream/DevCouncil.bundle` and `build/upstream/gusset.bundle`. Restore the exact reviewed revisions without
depending on unpublished remote branches:

```sh
GOWORK=off go run ./cmd/dev bootstrap
go run ./cmd/dev check-pins
go run ./cmd/dev build
go run ./cmd/dev test
```

To reproduce CI release packaging locally (versioned archive, macOS `Info.plist` version stamping, fresh `build-verification-<os>-<arch>.json` manifest, and detached `.sha256` checksums for both the archive and manifest — written by `package --version` and `release-evidence --version`):

<!-- BEGIN GENERATED: jarvis-readme-release-commands -->
No GitHub Release is published for Jarvis yet (target release tag: `v0.2.0`).

```sh
go run ./cmd/dev build --release --version v0.2.0
go run ./cmd/dev bundle-sources
go run ./cmd/dev release-evidence --version v0.2.0
go run ./cmd/dev package --version v0.2.0
```
<!-- END GENERATED: jarvis-readme-release-commands -->

Tagged `v*` releases are built and published by `.github/workflows/release.yml`. Verify downloaded release archives and build verification manifests before use with `shasum -a 256 -c SHA256SUMS` (or `sha256sum -c SHA256SUMS`) and `gh attestation verify jarvis-vX.Y.Z-<os>-<arch>.zip --repo bharathvbcr/Jarvis` / `gh attestation verify build-verification-<os>-<arch>.json --repo bharathvbcr/Jarvis`.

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

<!-- BEGIN GENERATED: jarvis-readme-gomod-facts -->
The generated local `go.work` is ignored and wires the pinned sibling checkouts together: Manvi/manvi/go.mod uses pinned pseudo-versions with zero replace directives. DevCouncil/backend/go_orchestrator/go.mod has a local gusset replace directive (../../../gusset), so building the Go orchestrator requires a sibling gusset checkout. Current stack schemas require workbench schema 19, `MIN_READER_SCHEMA_VERSION` 30, and host contract 3.
<!-- END GENERATED: jarvis-readme-gomod-facts -->
Build outputs are under `build/`. They include DevCouncil's `dc-compat`, which `jarvis doctor` asks whether the broker, bank and verifier speak the schema versions this host was written against; `doctor` looks for it in `DC_COMPAT_BINARY`, then beside `dcverify`, then on `PATH`, and is not ready without it. `dev build` asks it the same question before the build counts, and `check-pins` refuses a host whose schema-manifest digest is not the pinned DevCouncil's. On Linux and macOS the Go host links the Gusset engine (see below); on Windows, or with `--engine=false`, it builds with `CGO_ENABLED=0`. Other platform FFI is confined to Manvi's Rust native adapters. Qualification builds disable egui inspection controls. Do not treat a Rust cross-check as proof of native execution on that OS.

```sh
./build/jarvis compile --capability examples/balance.json --register
./build/jarvis replay --capability examples/balance.json --tenant north
./build/jarvis replay --capability examples/balance.json --tenant south
./build/jarvis replay --capability examples/balance.json --tenant south --variant renamed-controls
./build/jarvis codegen --capability examples/balance.json --out examples/generated/balance/capability.go
go run ./cmd/qualify --n 20 --out evidence/platform-fresh-40.json
```

The default typed input is the synthetic member M-1001. Use `--inputs scenarios/m1002.inputs.json --contract scenarios/balance-m1002.contract.json` for the second independent expectation. `--pid` attaches an existing bank process; absent `--pid`, Jarvis starts and owns a new bank process (and `--variant renamed-controls` runs the renamed-control build variant on `--tenant south`). Each interactive desktop has one input owner, including cooperating broker processes. Profiles may declare application-specific sensitive parameters; non-bank `kind: "inputs"` profiles (such as `profiles/vani.json`, exposed via `jarvis.inputs.*` stdio operations) supply reusable sensitive inputs without admitting a desktop target or window.

Account-changing replay:

```sh
./build/jarvis replay --capability examples/create-subaccount.json --inputs scenarios/subaccount.inputs.json --contract scenarios/subaccount.contract.json
```

The workflow pauses for a human approval of the exact action, revision, input binding and observed form. In yolo mode an agent may answer instead, but only where the reviewed policy sets `unattended_change: true` (the shipped bank policy does not, so an agent-operated run with a change step is refused at admission); that run is recorded as agent-operated and is not a human approval. In the CLI, type `approve` or `deny`; the workbench provides the corresponding reviewed action controls. Approval is consumed once. After uncertain delivery the engine fences input, attempts one bounded same-session observation, and retains `outcome_unknown`. The reconciliation report records observed UI facts without asserting a durable account change. Automatic mutation retry and terminal-run resume remain prohibited.

## Running a task

`jarvis run` takes a task in words. It replays a registered capability that fits, with no model call, or discovers the task if none does.

```sh
./build/jarvis run --tenant north --task 'Get the member balance' --inputs scenarios/m1001.inputs.json
```

- **Matching:** the same wording (ignoring case and spacing), `--capability-id`, or a token similarity of at least `--threshold` (0.55). If the wording fits two capabilities exactly, name one. The similarity is word overlap with a small synonym table, not a language model, so check the reported `capability_id`. Only registered, unrevoked capabilities that the tenant's policy accepts are candidates. While a revision a person promoted still fits and has not drifted, no draft of the same capability runs in its place, whatever its number.
- **Changes:** a capability that changes an account runs only with `--capability-id`, and still stops for approval of the exact action.
- **Verification:** each replay needs an acceptance contract. Jarvis knows the contracts of the bundled bank scenarios; for anything else pass `--contract`.
- **Drift:** if a read-only replay cannot find one of its controls, it is stopped, the drift is counted against that revision, and the task is discovered again. The new draft revision is preferred from then on. Any other failure is returned and nothing is discovered.
- **Acting:** a matching capability is replayed on the desktop. A discovery only plans unless you pass `--live`, and the result then says `"mode": "dry_run"`.
- **A capability you name:** `--capability PATH` runs that artifact and needs no `--task`. With `--task` and `--allow-discovery`, a read-only one that fails in every tier is discovered anew. `--tier NAME` runs one of its tiers only.
- **`--unattended`:** never discovers. The revision must be promoted by a person; a revision that an agent promoted, or that has no promotion record, is refused. A good replay record ranks a revision higher but does not replace that approval.

Task wording, control names and step traces are kept in `.local/task-memory/store.json` (owner-only, except [on Windows](#private-files-on-windows)), with input values removed unless the profile declares them non-sensitive. It is bounded: past 16 MiB the oldest traces go first. Processes that share a checkout take turns writing it.

In the host, `jarvis.task.run` returns a `task_id` at once; poll `jarvis.task.get` for the run in progress and the result. It accepts no approval token. Its runs belong to whoever asked: a yolo agent's task on a person's host is marked agent-operated and held to `unattended_change`.

### Private files on Windows

On macOS and Linux the files under `.local/` and the journals of a run are created for their owner only. On Windows Jarvis sets no access list, so they, and a gateway token written with `--token-file`, can be read by every account that can read their folder. Keep the product root inside your user folder there, not in a shared place such as `C:\Jarvis` or `C:\Users\Public`.

## Voice input

Voice is off unless you run `jarvis voice`. It turns speech into text; it does not start, approve or cancel a desktop run. Jarvis opens no microphone and captures no screen for it, so you supply mono PCM16LE audio as a file or on stdin.

```sh
./build/jarvis voice --audio-in say.pcm --stt-url http://127.0.0.1:8000
./build/jarvis voice --audio-in say.pcm --stt-worker /path/to/worker
./build/jarvis voice --mode live --audio-in - --timeout 2m < say.pcm
```

- **Local STT (the default mode):** `--stt-url` must be a literal `127.0.0.1` or `::1` address of an OpenAI-compatible transcription server; redirects and proxies are refused. `--stt-worker` runs a program you name, with provider credentials removed from its environment. Input is limited to 16 MiB.
- **Live mode** sends the audio to Google through Gemini Live and prints each transcript as a JSON line, then the session status. The model's spoken reply is not played; only its transcript is printed. No tool is offered to the model. It needs a Gemini credential, which goes only to Google's Live host over TLS, or to a loopback address you pass with `--live-endpoint`.
- **Cost:** a live session holds $0.10 of the campaign ledger before it connects and again after each usage report. It does not start without a usable ledger, and it ends when the cap is reached. If it ends with usage the server never reported, the last hold stays charged.
- **Not verified:** live mode has been tested only against local fakes, not against the Gemini service. The default model name and the live rates are assumptions to check first.

Transcripts have known credentials removed, but not other sensitive speech such as a member's details.

## Discovery and assisted mode

Enter a Gemini credential in the workbench, or set `GEMINI_API_KEY` in the process environment yourself. Do not put credentials in capabilities, repository configuration or command arguments. Workbench credentials remain in memory. `discover` registers only scoped desktop observation, typed steps, and capability publication; the model receives no shell, filesystem, oracle, or unrelated network tools.

Discovered steps are not reviewed by anyone, so a discovery acts only when you say so. The mode is `--mode` on the command line and `mode` in `jarvis.discovery.start` and `jarvis.task.run`:

- **`dry_run`** (the default): observes, checks every step against the policy and records the plan as `planned-capability.json` beside the evidence. It sends no input and publishes nothing.
- **`drive`** (`--live`): carries the steps out and can publish a capability. A change still waits for approval.
- **`background`**: acts through accessibility only and never takes the focus. It needs a native broker that supports modes.
- **`guide`** (`--guide`): draws click-through highlights for the person operating the application. Steps that act are refused by Jarvis and by the broker.

`jarvis replay --mode` takes the same four values and defaults to `drive`, because a replay runs a reviewed capability under an acceptance contract. A run that sent no input carries `mode.json` in its evidence and is not counted in stability, drift or memory.

```sh
./build/jarvis discover --live --tenant north --task 'Look up the member balance, extract USD money, and publish bank.balance.'
./build/jarvis discover --live --provider fixture --tenant north --task 'Look up the member balance and publish bank.balance.'
./build/jarvis discover --guide --tenant north --task 'Highlight the balance controls without clicking or typing.'
./build/jarvis discover --live --tenant north --resume-session .local/discovery/RUN_ID/session.json --task 'Continue from a fresh scoped observation.'
```

Use `--provider fixture` (optionally `--fixture PATH`, defaulting to the bundled transcript) for offline mock-wire rehearsals labelled `not live`. With no other configuration the model is `gemini-3.8-flash`, prompt revision `jarvis-desktop-v3`. A durable $25 campaign ledger reserves the maximum configured input/output charge before every actual HTTP attempt, including transport retries. Unknown/rejected attempts retain reservations; validated usage settles the successful attempt. For the default model the conservative rates are $1.50/M input and $7.50/M output including thinking, above the September 2026 promotional rates. This governs this campaign's admission, not unrelated account spending. [Google pricing](https://ai.google.dev/gemini-api/docs/pricing)

A discovery whose task is a plain order to run one approved capability (`run bank.balance`), or repeats its description, replays that capability from the catalog. It asks no model, needs no key, and is recorded with provider `catalog` and `"live":false`. If a read-only one cannot find a control, the run stops and the next such task goes to the planner. Any other task goes to the planner too, which is shown the approved capabilities and may reuse their steps.

### Other models

`.local/model-profile.json` chooses the model for each role: the `planner` runs discovery and the `decider` makes the assisted-recovery choice and answers the short checks during a discovery (see below). Without the file both are Gemini.

```json
{
  "planner": {"provider": "anthropic", "model": "claude-sonnet-5", "daily_cap_usd": 2},
  "decider": {
    "backends": [
      {"name": "desk", "provider": "ollama", "model": "qwen2.5-vl:7b"},
      {"name": "cloud", "provider": "gemini", "model": "gemini-3.8-flash"}
    ]
  }
}
```

`gemini`, `anthropic`, `bedrock`, `openai`, `xai` and `openrouter` are hosted; `local`, `ollama`, `lmstudio` and `vllm` are servers on this computer and need no key; `openaicompat` is any other server with that API. Backends are asked in order until one answers. For one run, use `discover --provider --model --base-url` (`run` takes the same flags for the discovery it may fall back to), or `replay --assisted --assist-provider --assist-model --assist-base-url`. A provider can carry its model, as in `ollama:qwen2.5-vl:7b`. An assist choice replaces the whole chain, so the screen goes to that model only. The workbench still asks for a Gemini key before it starts a discovery; start one with another planner from the CLI.

Vendor key variables such as `ANTHROPIC_API_KEY` are sent only to that vendor's own host. For any other host, name the variable in the profile's `key_env`, or call `jarvis.key.set` with `provider`, `endpoint` and `key`. Plain HTTP works only on loopback. `doctor` reports the key of each provider the profile names; `doctor --require-provider` fails when one is missing, and `--provider NAME` checks that provider instead.

Every charge from both roles lands in one $25 campaign ledger, `.local/gemini-campaign.json`. `daily_cap_usd` adds a second limit in `.local/spend/ROLE-BACKEND.json`. A model Jarvis has no price for is charged at a high ceiling, and so are a loopback `openaicompat` server with a `key_env` (it may be a gateway to a billed vendor) and an OpenRouter variant such as `:online`; set `input_usd_per_mtok` and `output_usd_per_mtok` to use its real rates. No live provider has been qualified from this checkout.

The planner may answer with tool calls or with one command per line (`observe`, `step {json}`, `publish {json}`, `click X Y`, `wait MS`, `done`). A complete line runs while the rest of the answer is still streaming, through the same compiled run as a tool call, so a change still waits for a human. A line that names a raw point is resolved to the enabled button that was there on the last screen the model was shown, and pressed by name; a last line that was cut off is not run; raw typing, keys and drags are refused. If the model connection drops before any step ran, the request is retried. After a step ran it is never sent again: the run ends `unknown` with one reconciliation capture. `--provider stream-fixture` rehearses this offline from a recorded line transcript, also labelled `not live`.

Live runs also ask the profile's decider whether a planned read-only step is risky and, after each step or plan, whether it took effect and whether to plan again. Only its chat models are asked, and one without a key is skipped. When a run names its own `provider` or `base_url`, these questions go to that model too, so the screen reaches no other host. `done_model` and `risk_model` in the discovery request replace the decider's model for the first question and for the others. The charges land on the same campaign ledger. A risk answer can only refuse a step. None of these answers approves anything, and a missing answer changes nothing. `discovery.json` records every answer. The line protocol and these checks have been tested against recorded and fake models only, not against live Gemini.

A task that is a single plain command, such as `press Search`, `fill Member ID with member_id` or `scroll down 4 in Member ID`, runs without a model when the policy allows its target, exactly one matching control is enabled and no `--contract` was given. It needs no model key, and waits a few seconds for a reviewed control that is still on its way. `again`, `a little more` and `another page` repeat a scroll of the last 15 seconds in the same window. Key chords (`press ctrl+k`, `undo`, `next tab`, `zoom in`) reach the whole application, so each one waits for a person's approval and none runs unattended; `find`, `back`, `forward`, `reload` and `new tab` are chords in a browser only. It is recorded with provider `fast-path` and `"live":false`. Anything else goes to the planner. An unchanged screenshot is not sent to the model again; the accessibility tree always is. The host can use pushed accessibility updates to shorten its waits, but the pinned native client does not push any, so today it uses the capture that ends each step or plan.

Enable `--assisted` or the workbench checkbox for one explicitly requested safe recovery while paused. The choices are the unique enabled buttons that the policy lists as read-only. When exactly one Back or Dismiss button is among them it is pressed without a model call and without a Gemini credential; otherwise the decider chooses. `--assist-provider fixture` (optionally `--assist-fixture PATH`) rehearses that choice from a recorded transcript, labelled `not live`. The run's `assistance.json` records what was offered, asked and answered, and the cost. Recovery stays paused, records actor `model_recovery`, and requires canonical checkpoint resume. Matching scores never grant approval.

## Evidence and offline replay

Run bundles live in `evidence/private/RUN_ID/`: exact capability and contract bytes, tenant binding, sanitized screenshots and accessibility trees, action/event journal, deterministic trace, Perfetto-compatible trace and the independent verification report. The workbench exports an explicit completed run as a ZIP. Provider-private signed continuation is kept separately under `.local/discovery/`; public journals remove opaque continuation and signatures.

Discovery uses the same recorder as replay and leaves the same `events.jsonl` and `bundle.json`. A capability is published only after the verifier passes that bundle under the held-out lock, but without `--contract` it is asked only for a declared success. That does not show the answer was right: `discovery.json` marks such an outcome `"outcome_basis":"declared"`, because the capability was never run as a whole. Replay it against an independent acceptance contract for that. An unsuccessful executed discovery step cancels the outer model loop. Run history and program generations keep controls bound to the selected invocation even when discovery advances between microprograms.

The structured editor edits parameters, targets, ordered steps, references and limits through the canonical compiler. Bounded visual anchors can be cropped from the current trusted masked frame for controls without accessibility semantics. Their templates are immutable inline PNGs; protected search regions, ambiguous matches and changed frame geometry are refused. Every visual click requires fresh approval, and visual matches cannot supply extracted text.

```sh
./build/jarvis trace replay --capability evidence/private/RUN_ID/capability.json --trace evidence/private/RUN_ID/trace.json
./build/jarvis verify --contract CONTRACT --bundle BUNDLE --contract-sha256 EXPECTED_CONTRACT_HASH --capability-sha256 EXPECTED_CAPABILITY_HASH --run-id EXPECTED_RUN --session-id EXPECTED_SESSION --epoch 1 --verifier-sha256 EXPECTED_VERIFIER_HASH [--policy-sha256 EXPECTED_POLICY_HASH] [--artifacts-root DIR]
```

`trace replay` uses the exported pure workflow reducer and has no desktop backend. `verify` runs out-of-band without initializing the broker or bank and requires independent expected identities, including the SHA-256 of the verifier binary: `VerifyAgainstHeldOutLock` enforces the verifier, contract, capability and optional policy digests and verdict soundness. `--allow-unlocked` skips that lock for local debugging; it does not read a runner's `passed` flag. Missing prerequisites produce `incomplete`. Hashes identify exact bytes and detect inconsistency, not truthful observation by an untrusted coordinator. A separate qualification-only oracle checks saved bank state and is unavailable to discovery.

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

Read-only qualification never approves a business change. The denial scenario records denied approval and checks that saved state stayed unchanged. Successful account-changing qualification requires real human approval on every OS/tenant combination. All-success 20/20 results have an approximately 86.1% one-sided 95% exact-binomial lower bound under independence; repeated desktop runs are regression evidence, not proof of independent reliability. [Exact-binomial method](https://itl.nist.gov/div898/software/dataplot/refman2/auxillar/exacbino.htm)

See `REPORT.md` for the design notes and `docs/requirements-evidence.md` for the acceptance matrix.

## License

Dual-licensed under either the [MIT License](LICENSE-MIT) or the [Apache License, Version 2.0](LICENSE-APACHE) (`MIT OR Apache-2.0`), at your option. See [NOTICE](NOTICE) and [CONTRIBUTING.md](CONTRIBUTING.md).
