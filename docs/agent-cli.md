# Agent CLI and MCP server

Agents drive Jarvis from a shell or through MCP:

- **`jarvis ops` and `jarvis call`** run one host-plane operation per process.
  They use the same `serve` server and handlers the workbench reaches over
  stdio, so no behaviour is implemented twice.
- **`jarvis replay --events` and `jarvis discover --events`** run a workflow
  unattended. They stream NDJSON and stop at the first human gate.
- **`jarvis mcp`** is an MCP server. Its runs live in a `jarvis serve` host, so
  an agent can start a run, watch it and look at its frames across calls. See
  [MCP server](#mcp-server).
- **Yolo mode** (`--yolo`, or `JARVIS_AGENT_MODE=yolo` in the agent's
  environment) lets an agent operate Jarvis as a person would. It answers gates
  on stdin, acts, takes over, promotes, and stores inputs. Every run and
  promotion it makes is recorded as the agent's. See [Yolo mode](#yolo-mode).

Code: `cmd/jarvis/agent.go`, `cmd/jarvis/watch.go`, `cmd/jarvis/mcp.go`,
`internal/mcpserver/` (the MCP protocol and its transports),
`internal/app/agent.go` (the classification table and the gate),
`internal/app/mcp_tools.go` (tool schemas), and `internal/app/operator.go`
(agent attribution).

## `jarvis ops`

```sh
jarvis ops [--root DIR]
```

This lists the operations this build serves, as reported by the server's
`hello`, with each one's class:

| Class | Meaning | Can `call` it? |
|---|---|---|
| `agent` | Reads, compiles or diagnoses from disk. Not strictly read-only: `inputs.list-keys` appends an audit line to `.local/inputs/serve.log`, and `capability.compile` with `"register":true` adds a draft catalog revision, as `jarvis compile --register` already does. | yes |
| `human-only` | Approves, acts, takes over, promotes, sets a credential, reads or writes a sensitive input, listens to or repeats what a person said (`jarvis.voice.*`), writes, purges or exports memory, or exports an existing run (`jarvis.evidence.export`) | never: `E_AGENT_REFUSED` |
| `process-scoped` | Addresses a run or job held in the memory of the process that started it | no: `E_PROCESS_SCOPED`. Use `--events` |
| `refused` | A Manvi host-plane built-in (`policy.*`, `chat.*`, …) or an unclassified op | no: use the `manvi` CLI |

A `jarvis.*` op added without a classification is refused. It also fails
`TestEveryServedJarvisOpIsClassified`.

## `jarvis call`

```sh
jarvis call OP [--params JSON|@FILE|-] [--root DIR] [--timeout 35s]
jarvis call jarvis.capability.read --params '{"path":"examples/balance.json"}'
jarvis call jarvis.trace.replay --params @replay.json
jarvis call jarvis.doctor
```

stdout is exactly one JSON line, the host plane's response envelope:
`{"id":"call","ok":true,"result":…}` or
`{"id":"call","ok":false,"error":{"code":…,"message":…}}`.

- **Synchronous ops** write the server's own bytes unchanged.
- **Background ops** (`jarvis.doctor`) are polled with `jarvis.job.get` until
  they end. Their `result` is the operation's result, not the job record.
- **`--timeout`** bounds the whole call, polling included. It must be at most
  10 minutes.

The admit check enforces these limits:

- **`run.control`:** the `approve` and `resume` kinds are refused as
  human-only. They are checked before process scope, so a later transport that
  can reach live runs cannot let them through.
- **Path params** (`path`, `capability_path`), matched case-insensitively as
  `encoding/json` matches them:
  - They must resolve through symlinks to an existing file inside `--root`.
  - They must not resolve under `.local/`, which holds sensitive inputs,
    provider-private discovery sessions and promotion records.
- **`jarvis.trace.replay`** takes params only from `@FILE` or `-` (stdin), so
  input values stay out of argv and shell history.

## `--events` on replay, discover and run

```sh
jarvis replay --events --capability examples/balance.json --tenant north
```

stdout carries one JSON object per line. stderr keeps its human-readable lines.

| `event` | Fields |
|---|---|
| `started` | `run_id` |
| `phase` | `phase`, `epoch`, `controller`, `reason`, on every phase change |
| `needs_human` | `phase` (`awaiting_approval` or `paused`), `action_id`, `observation_id`, `epoch`, and `detail`: what the step would do (its command, script, request or keys) |
| `timeout` | `phase`, `epoch`, `reason`, emitted before `finished` when `--timeout` expires |
| `cancelled` | `phase`, `epoch`, `reason`, emitted when the run is cancelled by an interrupt |
| `finished` | `phase` and `run`, the final run view (the shape `jarvis.run.get` returns) |
| `exported` | `path`, emitted when `--export FILE.zip` writes the finalized run's evidence |
| `task` | `task`: `route`, `run_id`, `capability_id`, `revision` and the rest of the result; the last line of `jarvis run --events` only |

`jarvis run` replays a matching capability or discovers the task, so one command
can stream two runs, each with its own `started` and `finished`.

In `--events` mode stdin is not read. At the first human gate the run is
cancelled at the gate's epoch, the run finishes, and the command exits 4. If
the cancelled run has not finished within 30 seconds, the command still exits
4. To approve, rerun at a terminal without `--events`, or use the workbench.
`--timeout` bounds the overall run (`replay` defaults to unbounded; `discover`
defaults to 15m). It is capped: `replay` accepts at most 24h and `discover` at
most 15m (the former fixed discovery limit), and a larger value is a usage error
(exit 2). `jarvis serve` clients' `timeout_ms` is held to the same ceilings and
is rejected with an error naming the maximum. On expiry the command exports evidence if `--export` was requested, and exits 5.
A first SIGINT cancels the run, waits up to 30 seconds for evidence
finalization, writes `--export` if requested, and exits non-zero; a second
SIGINT aborts immediately without waiting.

## Yolo mode

Yolo is the owner's choice to let agents drive Jarvis end to end. It is off by
default.

**Turning it on.** Pass `--yolo` to `call`, `ops`, `mcp`, `replay`, `discover` or
`run`, or set `JARVIS_AGENT_MODE=yolo` in the agent's environment.

- Any value other than `yolo`, `default` or empty is a usage error (exit 2).
- Only `cmd/jarvis` reads the mode. For `jarvis serve` it decides what agents may
  do over the agent socket and the MCP gateway; the workbench's own stdio plane
  has no mode. `cmd/qualify` and every other command ignore it.
- On a host a person also uses, a yolo agent's runs and promotions are still
  recorded as the agent's. It may stop a person's run but not decide on it:
  approve, act, takeover, handback and assist are refused with
  `E_AGENT_REFUSED`, because the run's journal would record them as the person's.

### Answering gates

```sh
jarvis replay --events --yolo --capability examples/create-subaccount.json \
  --inputs scenarios/subaccount.inputs.json --contract scenarios/subaccount.contract.json \
  --export evidence/out.zip
```

At each gate, the `needs_human` event carries `"answer":"stdin"` along with the
gate's `epoch`, `action_id` and `observation_id`. The agent answers by writing
one JSON object per line to stdin:

```
{"kind":"approve","epoch":3,"action_id":"…","observation_id":"…"}
{"kind":"deny","epoch":3,"action_id":"…","observation_id":"…"}
{"kind":"cancel|pause|resume|refresh|focus|takeover|handback","epoch":3}
{"kind":"act","epoch":3,"spec":"press Submit"}
{"kind":"assist"}
```

The rules:

- **The policy decides whether an agent may change anything.** An agent-operated
  replay or discovery refuses a capability with a `change` step unless the
  reviewed policy sets `unattended_change: true`. The shipped
  `policies/jarvis-bank.json` sets it to `false`, so the
  `create-subaccount` example above is refused at admission until a human
  reviews and changes that policy. Read-only capabilities are unaffected, and so
  is `jarvis drift`, which never acts.
- **Strict decoding.** Unknown, duplicate and case-variant member names are
  refused. Lines are capped at 64 KiB.
- **Exact match.** `approve` and `deny` must name the pending gate exactly.
  Every kind except `assist` must carry the current epoch, so an answer written
  for one gate cannot land on the next.
- **Acknowledgement.** Each line gets a `{"event":"control","kind":…,"sent":…}`
  reply. `sent` means the control reached the run, not that the run applied
  it. A refusal by the run arrives as a `control_refused` event.
- **No answer.** If stdin reaches EOF while a gate is waiting, or
  `--gate-timeout` (default 5m) passes, the run is cancelled and the command
  exits 4. EOF before any gate is fine: a read-only run finishes normally.
- **Export.** `--export FILE.zip` writes the evidence of the run this command
  just ran, in every mode, including after an exit-4 cancel. That differs from
  `jarvis.evidence.export` over `call`, which can export any run and stays
  human-only. The destination may be any path the user can write, outside the
  root included; an existing file is never overwritten.

Without `--events`, yolo does not answer gates. The interactive loop keeps its
terminal-only rule for `approve`, `act` and the rest.

### One-shot calls

`jarvis call --yolo` also admits `jarvis.catalog.promote`, `jarvis.inputs.put`,
`jarvis.inputs.delete`, `jarvis.inputs.insert-input`, `jarvis.memory.quirk.put`,
`jarvis.memory.purge` and `jarvis.memory.export-lessons`. The two `put` operations,
`inputs.delete` and `inputs.insert-input` take params only from `@FILE` or `-`.

These stay refused even in yolo:

- **Ops that need a live run or credential:** `run.*`, `key.set`, `export`,
  `frame` and `anchor` (`E_PROCESS_SCOPED`). Use `--events --yolo` instead,
  and `GEMINI_API_KEY` in the environment for discovery.
- **`jarvis.inputs.get`:** it prints a stored secret into the agent's
  transcript, and no run needs it.
- **Unclassified ops, Manvi built-ins, and private paths:** path params under
  `.local/` or outside the root are refused.

Stored inputs are a read-modify-write file guarded only by an in-process lock. A
yolo `inputs.put` that races a live workbench writing the same file can lose one
of the two updates: the last writer wins. Promotions hold a lock shared by every
Jarvis process on the root, and write their record before the catalog changes.

### Attribution

An agent-operated run never claims a human approval. These records attribute
the run to the agent:

- **`operator.json`** is written into the run's evidence directory before the
  run can accept a control:
  `{"schema_version":1,"operator":"agent","mode":"yolo","human_qualified":false}`.
- **The journal** (`events.jsonl`) and the run view record the agent in place
  of `"human"`. Manvi's runner writes "human" for acts and takeovers. It also
  journals approve and deny as `"automation"`, because a control carries no
  actor. Both become `"agent"`.
- **The run view** carries `"operator":"agent"`, and promotion history carries
  `"promoted_by":"agent"`.
- **Unattended replay** (`jarvis replay --unattended`) refuses a capability
  revision whose latest promotion an agent made, whoever starts the replay. The
  catalog status alone says only "approved"; a person promoting the same
  revision again is what admits it. An approved revision with no promotion
  record is refused too, because nothing says who approved it. Damaged run hints
  ([What a run learns](applications.md#what-a-run-learns)) also refuse an unattended or agent-operated run.
- **`cmd/qualify`** refuses to start when `JARVIS_AGENT_MODE` is set, and its
  interactive approver requires a terminal. It builds its own App with no
  operator, so the per-run refusal of an operator-marked run is defence in depth
  for a host that marks runs, not what keeps agents out.

Two places still say "human" and are known residue:

- **`bundle.json`** files agent acts under `human_actions`, because DevCouncil's
  Bundle has no actor field.
- **The run's `controller`** reads `human` after an agent takeover. This is
  Manvi's term for "not automation".

`operator.json` is the authority for both. The verifier reads neither actors
nor unlisted files. That conclusion comes from reading the `dc-evidence` and
`dc-verify` sources, not from a verified run.

## MCP server

```sh
jarvis mcp                          # stdio: what an MCP client's configuration runs
jarvis mcp --http 127.0.0.1:8787    # HTTP and WebSocket, for several local clients
```

### Tools

The agent socket refuses Manvi's own operations (`policy.*`, `chat.*`,
`capability.probe`, …) whoever sends them. Only `hello` and the `serve.*`
operations that manage the caller's connection are served beside `jarvis.*`.

Each tool is one `jarvis.*` operation under its own name, with a typed schema
(`internal/app/mcp_tools.go`). `tools/call` also accepts the name with
underscores (`jarvis_run_list`), for clients that allow no dots.

- Default mode lists the `agent` and `process-scoped` operations. `--yolo` adds
  the `human-only` ones except `jarvis.inputs.get`, which is refused in every
  mode.
- Every call passes one gate, `app.AdmitAgentLive`, before it is sent and again
  in the host that runs it. It is the `jarvis call` gate with `process-scoped`
  operations admitted: a person's decisions stay refused, `run.control` takes
  only the safe kinds, and path params must resolve inside the root and outside
  `.local/`.
- `jarvis.session.*` steps an application by hand. An answer with `busy` set is
  still being worked on: poll `jarvis.session.get` with the last `event_cursor`.
  An agent may open a session in `dry_run`, `background` or `guide`; `drive`,
  `voice_enabled` and the step kinds `approve` and `voice` need yolo mode, and a
  session that a person opened is refused in every mode. Close it when done: it
  holds the desktop for up to 15 idle minutes.
- `jarvis.discovery.start` and a `jarvis.task.run` that discovers send no input
  unless `mode` is `drive` or `background`, and `drive` needs yolo mode. Without `mode` a discovery is a dry
  run: read `mode` in the run view or the task result before you report a task
  as done.
- `provider` and `base_url` (`jarvis.discovery.start`, `jarvis.task.run`), and
  `assist_provider` and `assist_base_url` (`jarvis.run.start`), are refused
  outside yolo mode, because they choose which host is sent the screen. Only the
  fixture providers, which send nothing, may be named. A person sets the others
  with the CLI flags or `.local/model-profile.json`. `target` of
  `jarvis.anchor.create` is refused too, in yolo mode as well: only a person keeps an
  anchor for later runs.
- A refused or failed operation is a tool result with `isError: true` and
  `{"op","code","message"}`. A JSON-RPC error means the message was malformed.
- Background operations are polled to their result. `jarvis.frame.get` returns
  the metadata as text and the screenshot as an image.
- Read-only calls time out after 10 seconds, background operations and calls
  that change something after 2 minutes, with `E_TIMEOUT`. A timed-out change
  may still take effect.

### Where runs live

On Linux and macOS, `jarvis mcp` reaches a `jarvis serve` host over an agent
socket. It is chosen by user, product root and mode
(`$TMPDIR/jarvis-UID/HASH.sock`, or `--socket PATH` or `JARVIS_MCP_SOCKET`):

- **The workbench's host**, when one is open on that root. A stdio
  `jarvis serve` also serves the agent socket, so an agent sees the runs a person
  sees. If the socket cannot be served, the host logs why and carries on.
- **A daemon**, otherwise. The first tool call starts
  `jarvis serve --listen PATH --idle-exit D` detached from the client, so a run
  outlives it. The daemon exits after `--idle-exit` (default 5m) with no client
  and no active run or job. `jarvis logs` reads its log.

A workbench opened while such a daemon is running cannot take the socket: until
the daemon exits, agents see the daemon's runs and not the workbench's.

On other platforms there is no authenticated socket, so `jarvis mcp` holds its
runs itself and they end with it.

The socket is Manvi's `serve.ListenSocket`: a `0700` directory, a `0600` socket,
and a kernel check that the peer is the same user. The client checks in turn that
the directory and socket belong to this user before it connects. One client
controls a socket at a time; `jarvis mcp` connects per call and waits up to 10
seconds for its turn, then answers `E_CONTROLLER_BUSY`. Requests on the socket
are gated by the host whoever sends them. Its mode is the host's
`JARVIS_AGENT_MODE`, which a client cannot raise.

### HTTP and WebSocket

`jarvis mcp --http 127.0.0.1:PORT` serves `POST /mcp`, a WebSocket at
`GET /mcp/ws` (or `GET /mcp` with an upgrade), and `GET /healthz`.
`jarvis serve --mcp-listen 127.0.0.1:PORT` serves the same from inside a host,
which it keeps running until it is stopped.

- It binds only to `127.0.0.1`. Port 0 picks a free port, printed on stderr.
- Every request needs `Authorization: Bearer TOKEN`, else 401. The token is new
  at each launch and is written only to a `0600` file, never to a log:
  `mcp-PORT.token` in the private state directory (`JARVIS_STATE_DIR`,
  `$XDG_STATE_HOME/jarvis` or `~/.local/state/jarvis` on Linux,
  `~/Library/Application Support/Jarvis` on macOS), or `--token-file PATH`
  (`--mcp-token-file` for `serve`). It is removed on shutdown.
- A request with an `Origin` other than `127.0.0.1` or `localhost` gets 403.

### Loading Jarvis in a Manvi agent

`plugins/jarvis/` is an Agent Plugin 1.0 manifest that runs `jarvis mcp`. Point
Manvi's plugin directories at it with `jarvis` on `PATH`. Manvi refuses to start
the server until its fingerprint is in `mcp-trust.json` or `MANVI_MCP_TRUST`. It
starts it in the manifest's directory, from which `jarvis mcp` finds the checkout
above it, and passes on few environment variables: `JARVIS_*` and
`GEMINI_API_KEY` are not among them, so a daemon it starts runs in default mode
and its live discovery has no credential.

The pinned Manvi has no `serve --module`, so Jarvis cannot be mounted inside a
`manvi serve` host.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | ok, or help (`-h`, `--help`, `help`) |
| 1 | The operation ran and failed, the run failed, or verification did not pass |
| 2 | Usage error (unknown command, invalid flag, bad arguments), or `E_BAD_REQUEST` / `E_TOO_LARGE` |
| 3 | Refused by the agent gate (`E_AGENT_REFUSED`, `E_PROCESS_SCOPED`) or promotion approval verification (`E_APPROVAL_REFUSED`) |
| 4 | A run reached a human gate under `--events` that no one answered, and was cancelled |
| 5 | `--timeout` passed (`E_TIMEOUT`) |

All `jarvis` commands exit 0 on help (`-h`, `--help`, `help [command]`) and exit 2 on usage or flag errors, writing help and usage diagnostics to stderr. Non-agent commands exit 1 on runtime failures.

## Signed human promotion tokens

For headless CLI and CI/CD pipelines, `jarvis catalog` provides an offline
Ed25519 approval workflow so a human reviewer can authorize a specific
capability digest without giving the pipeline or any agent process a signing
key:

```sh
# 1. On a human workstation holding the private Ed25519 key (0600, outside .local/):
jarvis catalog sign --capability examples/balance.json \
  --key "$HOME/.keys/jarvis-approver.pem" \
  --key-id reviewer-1 \
  --ttl 24h \
  --out approval.json

# 2. In a headless CI/CD pipeline (no TTY required when --approval-token verifies):
jarvis catalog promote --id bank.balance --revision 1 --approval-token approval.json

# 3. Inspect promotion audit records (including approver_key_id and token_sha256):
jarvis catalog history --id bank.balance
```

### Trust store and verification rules

- **Trusted approver keys:** By default, `jarvis catalog promote` loads trusted
  Ed25519 public keys from `<root>/.local/approvers.json`, or from an explicit
  read-only path passed via `--approvers PATH` (recommended in CI/CD so same-user
  agent processes cannot write the trust store):

  ```json
  {
    "schema_version": 1,
    "keys": {
      "reviewer-1": "<base64-ed25519-public-key-or-PEM>"
    }
  }
  ```

- **Strict decoding and binding:** Approval tokens are decoded with
  `workflow.DecodeStrict` (rejecting unknown, duplicate, or case-variant fields)
  and bind `schema_version`, `capability_id`, `revision`, `sha256`, `issued_at`,
  `expires_at`, and `key_id` under a domain-separated Ed25519 signature.
- **Refusal behaviour:** Any missing token without a TTY, expired timestamp,
  untrusted `key_id`, invalid signature, or digest/revision mismatch exits `3`
  with a structured JSON error on stderr and leaves the catalog and
  `.local/promotions/<id>.json` untouched.
- **Interactive fallback:** When `--approval-token` is omitted at an interactive
  terminal, `jarvis catalog promote` prompts for confirmation before promoting.
  Piped/non-TTY stdin without `--approval-token` is refused with exit `3`.
- **Unattended replay:** Verified human-signed promotions leave `promoted_by`
  empty and record `approver_key_id` and `token_sha256` in
  `.local/promotions/<id>.json`, so `jarvis replay --unattended` admits them
  while continuing to refuse agent `--yolo` promotions (`promoted_by: "agent"`).
- **`jarvis run --approval-token`:** promotes the matched revision and starts it
  in one command, so it is refused (exit `3`) without a terminal, with
  `--events` and in yolo mode. It reads only `<root>/.local/approvers.json`;
  there is no `--approvers`. In CI, promote first with `jarvis catalog promote`.
- **Yolo:** with `JARVIS_AGENT_MODE=yolo`, `jarvis catalog promote` records the
  promotion as the agent's, token or not.
- **What a token does not prove:** `--approvers` and `.local/approvers.json` are
  files of the user who runs the command. A process of that same user can write
  its own trust store. Keep the store where agents cannot write it, and check
  `approver_key_id` in the history.
- **Private key storage rules:** Never pass private keys or raw secrets on the
  command line in argv. `jarvis catalog sign --key` reads keys only from a
  regular file with strict permissions (`0600` or stricter on Unix) and refuses
  any key path stored inside `<root>/.local/`.

## Security

**In yolo mode:**

- Any process running as the owner that sets one flag or environment variable
  can approve account-changing actions, type into the attached application,
  take over the desktop, promote capabilities for unattended replay, and
  overwrite stored sensitive inputs.
- Nothing technical separates an agent from a person here. The mode is intent
  plus audit, not a boundary.
- What it preserves is honesty: agent-operated runs are marked before the first
  control and never journal a human actor, and qualification refuses them.
- Credentials still never enter argv. `inputs.get` stays refused.

**Outside yolo mode,** the human approval gate is also enforced on the
interactive CLI:

- `jarvis replay` and `jarvis discover` accept `approve`, `resume`, `assist`,
  `takeover`, `handback` and `act …` only when stdin is a terminal.
- Piped stdin may still send `deny`, `cancel`, `pause`, `refresh` and `focus`,
  which can only stop or re-observe.
- Before this change, a process piping `approve` into `jarvis replay` could
  answer an account-changing approval.

These are same-user fences against accidental self-approval and transcript
leakage, not a security boundary:

- A pseudo-terminal passes the terminal check.
- A same-user process can still read `.local/` directly or pipe NDJSON into
  `jarvis serve`, which is unchanged for the workbench.
- A same-user process can reach the agent socket and read the gateway's token
  file. Both lead to the agent gate, not around it.
- The path check on `jarvis call` and `jarvis mcp` params resolves symlinks once, and the
  handler opens the path again, so a symlink swapped in between is followed. A
  hard link into `.local` is not seen as `.local` at all. The bound applies
  only to those two; other subcommands' path flags are not bounded.

A real boundary needs an approval credential the agent cannot hold. That is a
change to Manvi's broker.

## When the tool MCP servers are down

These CLIs answer from the same stores as their MCP servers. Both binaries
were found on PATH on 2026-11-18.

| MCP tool | CLI fallback |
|---|---|
| `devmap_*` | `devmap`. Ran on 2026-11-18: `paths --json`, `status --json`, `impact FILE::SYMBOL --json`, `affected FILE --json`, `gap-record`. Listed in `AGENTS.md` but not run: `explore`, `search`, `ask --evidence`. |
| DevCouncil MCP | `devcouncil`, also installed as `dev` and `devc`. Taken from `devcouncil --help`, not run: `gate status --json`, `task show ID --json`, `verify TASK_ID --json`, `doctor --json`. |
| `waylode_*` | No query CLI was found; `waylode-hook` is the hook entry point. Report the gap rather than substituting another tool. |

If a devmap MCP entry points at a missing binary, the CLI on PATH still
answers. `devmap paths --json` reports the dead registration as
`missing_binary_warning` and names the config file that holds it. On
2026-11-18 that was a user-level Claude config, not a file in this repository.
