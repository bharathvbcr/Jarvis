# Running tasks and replays

## Replaying a capability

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
