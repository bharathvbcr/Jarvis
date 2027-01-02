# Operations

Every operation Jarvis serves, who may call it, and how the CLI reaches it. The full agent contract is in [agent-cli.md](agent-cli.md); background jobs are in [host-jobs.md](host-jobs.md).

## Operations by class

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
| `jarvis.task.run` | process-scoped | path params confined to the product root |
| `jarvis.task.get` | process-scoped | - |
| `jarvis.task.cancel` | process-scoped | - |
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

## CLI quickstart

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
- **Async jobs:** `jarvis.doctor`, `jarvis.evidence.verify`, `jarvis.frame.get` and `jarvis.anchor.create` (and `jarvis.evidence.export`) answer on a host connection with `job_id` and `status: "pending"`; poll `jarvis.job.get` until `succeeded`, `failed` or `cancelled` ([docs/host-jobs.md](host-jobs.md)). A one-shot `jarvis call jarvis.doctor` does that polling itself, bounded by `--timeout`.
- **Approvals:** by default an agent is refused approval, takeover, credential and sensitive-input operations, and the interactive CLI accepts `approve` only from a terminal. `replay --events` and `discover --events` stream NDJSON and cancel at the first human gate (exit 4).
- **Memory** is a local SQLite store at `.local/memory/jarvis-memory.sqlite`, owner-only (on Windows see [Private files on Windows](tasks.md#private-files-on-windows)) and separate from the evidence. Finished runs add redacted control names, selector hits, recoveries and run summaries, never screenshots or watched values. Discovery and assisted recovery receive a short, fenced excerpt as untrusted reference; it grants nothing. Writing a quirk, purging and exporting are human-only. Recording is best effort: a failure to record never changes a run.
- **Yolo mode** (`--yolo` or `JARVIS_AGENT_MODE=yolo`) lets an agent operate Jarvis end to end: it answers gates with NDJSON controls on `--events` stdin, acts, takes over, promotes, and stores inputs. Each agent-operated run is marked (an `operator.json` sidecar, journal actor `agent`, `"operator":"agent"` in the run view), never counts as a human approval, and is refused by `cmd/qualify`.
- **Interactive sessions** (`jarvis.session.open|mode|step|get|close`) let a client step a tenant's application by hand instead of asking a planner. A session holds the desktop like a run and its `session_id` is a `run_id`. It starts as a `dry_run`, and `background`, `guide` and `drive` are the other modes; an agent needs yolo mode for `drive`. Changing mode attaches again, moves the epoch on and drops planned steps. Each step is compiled and checked against the tenant's policy, and one that changes something waits for `jarvis.run.control`. Live voice is opt-in, billed to the campaign ledger, and cannot act.
