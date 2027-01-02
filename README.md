<p align="center">
  <img src="docs/assets/logo.png" alt="Jarvis Logo" width="128" height="128" />
</p>

# Jarvis

[![Website](https://img.shields.io/badge/website-jarvis.vbcr.dev-B91C1C?style=flat&logo=safari&logoColor=white)](https://jarvis.vbcr.dev/)
[![License: MIT OR Apache-2.0](https://img.shields.io/badge/license-MIT%20OR%20Apache--2.0-blue.svg)](LICENSE)

## What Jarvis is

Jarvis is the computer-use agent arm for Manvi and Vani, with more agents to follow. It is the computer-use capability that Manvi-based agents call: an agent decides what to do, and Jarvis observes and operates a native desktop on its behalf, under approval gates and with recorded evidence. This is the owner's direction as of 2026-11-22.

Jarvis discovers desktop capabilities with a vision model (Gemini unless you choose another), freezes them into typed artifacts, and executes those artifacts through Manvi with zero model decisions. DevCouncil evaluates an independent acceptance contract against the resulting evidence. The native bank has two tenant layouts; the native workbench exposes catalog, editing, execution, approvals, takeover, diagnostics, and evidence inspection.

## Build and run

You need Rust and Cargo with your platform's toolchain, Go 1.27.5, and accessibility and screen-capture permission. Upstream revisions are pinned in `upstream.lock.json`.

```sh
GOWORK=off go run ./cmd/dev bootstrap   # restore Manvi, DevCouncil and gusset at their pins
go run ./cmd/dev check-pins
go run ./cmd/dev build
./build/jarvis doctor                   # is this machine ready?
```

Replay a bundled capability against the synthetic bank, or open the workbench:

```sh
./build/jarvis replay --capability examples/balance.json --tenant north
./build/jarvis-workbench --backend ./build/jarvis --root .
```

Existing checkouts, build options and tests are in [docs/development.md](docs/development.md); per-platform setup is in [docs/platforms.md](docs/platforms.md).

## Use it

```sh
./build/jarvis run --tenant north --task 'Get the member balance' --inputs scenarios/m1001.inputs.json
./build/jarvis discover --live --tenant north --task 'Look up the member balance and publish bank.balance.'
./build/jarvis ops                         # every operation and who may call it
./build/jarvis call jarvis.catalog.list    # one operation, one JSON line
./build/jarvis mcp                         # MCP server on stdio
```

- **`run`** replays a registered capability that fits the task, with no model call, or discovers the task if none does.
- **`discover`** needs a model key (`GEMINI_API_KEY` by default) and only plans unless you pass `--live`. Use `--provider fixture` to rehearse offline.
- **Account changes** pause for a human to approve the exact action.
- **Agents** are refused approvals, takeover, credentials and sensitive input by default. Yolo mode lifts most of those refusals, and its runs are marked as agent-operated.

Manvi agents load Jarvis as an MCP server through `plugins/jarvis/`; other MCP clients can use `jarvis mcp` directly.

## Status

- **Read-only replays:** macOS and Linux X11 campaigns each passed 20/20 per tenant on their recorded executables. Later macOS campaigns completed 23/40 and then 35/40, so neither was a clean stability pass; every saved-state check was unchanged.
- **Not qualified:** live Gemini, human-approved account changes, and the Windows runtime.
- **Current pins:** the recorded build verification has not been re-run at the pins now in `upstream.lock.json`.

Details are in [docs/evidence.md](docs/evidence.md#evidence-status) and the [acceptance gates](docs/requirements-evidence.md).

## Documentation

| Topic | Where |
| --- | --- |
| Tasks, replays, approvals and private files | [docs/tasks.md](docs/tasks.md) |
| Discovery, models, costs and assisted recovery | [docs/discovery.md](docs/discovery.md) |
| Operations by class, and the CLI quickstart | [docs/operations.md](docs/operations.md) |
| Agent gate, yolo mode, exit codes and MCP | [docs/agent-cli.md](docs/agent-cli.md) |
| Background jobs | [docs/host-jobs.md](docs/host-jobs.md) |
| Other applications, host-plane steps and browser pages | [docs/applications.md](docs/applications.md) |
| Voice input | [docs/voice.md](docs/voice.md) |
| Evidence bundles and verification | [docs/evidence.md](docs/evidence.md) |
| Architecture, ownership and consumers | [docs/architecture.md](docs/architecture.md) |
| Building, testing, releasing and gusset | [docs/development.md](docs/development.md) |
| Logs | [docs/logs.md](docs/logs.md) |
| Design notes | [REPORT.md](REPORT.md) |

## Releases

<!-- BEGIN GENERATED: jarvis-readme-release-commands -->
No GitHub Release is published for Jarvis yet (target release tag: `v0.2.0`).

```sh
go run ./cmd/dev build --release --version v0.2.0
go run ./cmd/dev bundle-sources
go run ./cmd/dev release-evidence --version v0.2.0
go run ./cmd/dev package --version v0.2.0
```
<!-- END GENERATED: jarvis-readme-release-commands -->

Checking a downloaded release is covered in [docs/development.md](docs/development.md#releases).

<!-- BEGIN GENERATED: jarvis-readme-gomod-facts -->
The generated local `go.work` is ignored and wires the pinned sibling checkouts together: Manvi/manvi/go.mod uses pinned pseudo-versions with zero replace directives. DevCouncil/backend/go_orchestrator/go.mod has a local gusset replace directive (../../../gusset), so building the Go orchestrator requires a sibling gusset checkout. Current stack schemas require workbench schema 19, `MIN_READER_SCHEMA_VERSION` 30, and host contract 3.
<!-- END GENERATED: jarvis-readme-gomod-facts -->

## License

Dual-licensed under either the [MIT License](LICENSE-MIT) or the [Apache License, Version 2.0](LICENSE-APACHE) (`MIT OR Apache-2.0`), at your option. See [NOTICE](NOTICE) and [CONTRIBUTING.md](CONTRIBUTING.md).
