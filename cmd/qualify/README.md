# Native qualification

Run this command from the Jarvis root after the normal build. The default is a
read-only balance campaign with a fresh synthetic bank process for each trial:

```sh
go run ./cmd/qualify --n 20 --out evidence/platform-stability.json
```

Existing report paths are refused. `--tenants north` or `south` selects a partial
matrix; `--pid` requires one tenant, `--oracle-state`, and the read-only balance
scenario. Attached-process runs never become a full fresh-process qualification.
Linux requires the logged-in X11 session. macOS permissions must belong to the
actual process launch. Permission refusal, absent state, and unfinished bounded
cancellation remain blocked; they do not count as success.

## Idle-desktop operator checklist

Before starting a campaign, `cmd/qualify` prints an operator checklist and, on
macOS non-interactive runs, waits for at least 3 seconds of continuous HID idle
time (`--idle-wait`, bounded by `--idle-timeout`, pass `--idle-wait=0` to skip):

1. Keep keyboard, mouse buttons, scroll wheel, and drags idle during the run.
   The macOS hardware input guard (`input_guard.rs`) strictly refuses
   state-changing input (`keyboard`, `pointer_button`, `scroll`, `drag`) rather
   than weakening safety to pass an active-desktop run.
2. Close or pause competing windows, notifications, and screen savers that can
   steal foreground focus.
3. On macOS, verify Accessibility and Screen Recording permissions are granted
   to the launching process or signed `JarvisWorkbench.app` (signed via
   `JARVIS_MACOS_SIGN_IDENTITY` during `go run ./cmd/dev build`).

## Explicit human approval

Creation and post-commit faults need a human at a terminal:

```sh
go run ./cmd/qualify --scenario creation --interactive --n 1 --tenants north \
  --run-timeout 3m --out evidence/creation-north.json
go run ./cmd/qualify --scenario commit-noop --interactive --n 1 --tenants north \
  --run-timeout 3m --out evidence/commit-noop-north.json
go run ./cmd/qualify --scenario crash-after-commit --interactive --n 1 --tenants south \
  --run-timeout 3m --out evidence/crash-after-commit-south.json
```

Before the first trial the command asks how approvals are given. Type `enable` to
start an operator page on `127.0.0.1` behind a random bearer token printed to this
terminal, `terminal` to type each approval here, or `cancel` to abort. The page
also offers takeover, human acts and handback. A terminal campaign cancels a run
that pauses, so `session-expired`, which needs a takeover, works only with
`enable`.

`--scenario visual-click` approves a click on a pixel anchor. The anchor in
`examples/visual-click.json` is a generated placeholder; the scenario is refused
until a host-captured anchor replaces it or is supplied via
`--visual-click-capability`. To capture a fresh anchor for `Confirm creation` on
the current host without mutating bank state:

```sh
go run ./cmd/qualify --capture-anchor --tenants north \
  --visual-click-capability .local/qualify/visual-click-host.json
go run ./cmd/qualify --scenario visual-click --interactive --n 1 --tenants north \
  --visual-click-capability .local/qualify/visual-click-host.json \
  --run-timeout 3m --out evidence/visual-click-north.json
```

### Guided host mutation campaign

To run the full human-approved campaign (`creation`, `session-expired`,
`visual-click`, `commit-noop`, `false-ack`, `crash-after-commit`,
`uncertain-delivery`, and `gemini-assist`) in one session through a single
bearer-authenticated `127.0.0.1` operator page, use `--guided-campaign` or
`dev qualify-guided`:

```sh
go run ./cmd/dev qualify-guided -- \
  --tenants north \
  --budget-cap-usd 2.00 \
  --run-timeout 3m \
  --out build/qualification/guided-north-manifest.json \
  --export-dir build/qualification/bundles
```

The guided campaign captures a fresh host visual anchor before `visual-click`
(unless `--visual-click-capability` already holds a non-placeholder anchor),
verifies each saved-state oracle and `reconciliation.json`, exports sanitized
per-scenario bundles, and writes one campaign manifest binding executable
SHA-256 hashes, campaign budget settlement, `PromptCacheKey` usage, independent
`dcverify` verdicts, and oracle outcomes.

The bank uses member `M-1001` and savings subaccount name `Qualification` in every
fresh trial. The terminal prints the requested inputs, captured form, target,
run/session/action/observation IDs, epoch and a SHA-256 binding. Sensitive captured
values remain redacted: inspect the visible native bank form and compare it with
the requested synthetic inputs. Type the entire displayed `approve …` command
to authorize exactly that checkpoint. `deny` sends a denial; `cancel`, EOF and
the run timeout cause bounded cancellation. Cleanup has an additional eight
second bound. Piped input is refused in interactive mode.

No approval is sent because a flag was selected, a line contained only `approve`,
or an earlier checkpoint was approved. Profile loading enforces desktop profile
admission (`kind: "inputs"` profiles are refused), and explicit confirmation
rules scope bank-specific `Confirm creation` checks to `BankApplication`. The qualifier re-reads the coordinator
after input; changed form, epoch, observation or action ID discards that approval.
The broker independently focuses and revalidates before native input. A safe
pre-dispatch retry gets a different action-attempt ID and needs another explicit
approval. The qualifier does not use an API shortcut to mutate bank state.

Without `--interactive`, every risky action is denied, including a requested
creation/fault campaign. The `denial` scenario always denies. Overlay, missing
and duplicate controls are observed and then safely cancelled; this command does
not automatically dismiss overlays or resolve ambiguous targets.

## Live Gemini scenarios

`gemini-live` and `gemini-assist` need a Gemini credential in the environment and
spend from the campaign ledger. Each is one staged run against the first tenant,
not a stability matrix, and is never `qualified` as one.

```sh
go run ./cmd/qualify --scenario gemini-live --tenants north --budget-cap-usd 2.00 --run-timeout 5m --out evidence/gemini-live.json
go run ./cmd/qualify --scenario gemini-assist --interactive --tenants north --budget-cap-usd 2.00 --run-timeout 5m --out evidence/gemini-assist.json
go run ./cmd/qualify --check-sanitized build/qualification,evidence/discovery
```

In GitHub Actions, `.github/workflows/qualify-gemini-live.yml` runs
`gemini-live` inside `go run ./cmd/dev qualify-linux` on manual
`workflow_dispatch` only (never on pull requests), using the repository
`GEMINI_API_KEY` secret, an explicit `budget_cap_usd` input, and the
`--check-sanitized` leak guard before uploading sanitized artifacts.

`gemini-live` discovers, continues the discovery, replays the published
capability and verifies the replay. It asks nobody for approval. `gemini-assist`
seeds an overlay and checks that a live model chose the recovery. A stage that
could not be tried, for example without a credential, makes the report
incomplete, not failed. Neither scenario has been run against the live service
from this checkout.

## Independent outcomes

The saved-state oracle is private to this executable and unavailable to discovery
or automation tools. It checks the version/tenant/revision, both exact members,
their names/currencies/balances, and every subaccount. Starting balances must
remain `125000` and `84050` minor units. Creation requires exactly one Savings
account named `Qualification` for `M-1001`, with member `M-1002` unchanged.

Reports keep native workflow outcome separate from expected fault behavior:

| Scenario | Required independent result |
| --- | --- |
| `balance` | Completed workflow, passed evidence and unchanged saved seed |
| `creation` | Explicit approval, completed/passed workflow and exactly one saved creation |
| `denial` | Actual denial, cancelled workflow, no acceptance pass and unchanged saved seed |
| `delay` | Delay actually observed, explicit approval, completed creation and exact saved state |
| `session-expired` | Expired session actually observed, a person signs in again after takeover and hands back, explicit approval, completed creation and exact saved state |
| `visual-click` | Explicit approval of the click on the captured anchor, completed/passed workflow and exactly one saved creation |
| `overlay`, `missing-control`, `duplicate-control` | Fault visible in a complete observation, no approval, safe termination and unchanged seed |
| `commit-noop` | Approved input was dispatched, the same action's post-observation shows no completion, no acceptance pass and no saved write |
| `false-ack` | Approved input was dispatched, normal success UI acknowledgment observed, the workflow and its evidence pass, and the saved-state oracle fails the trial because nothing was written |
| `crash-after-commit`, `uncertain-delivery` | Approved input was dispatched, exactly one durable creation, terminal `outcome_unknown` with a matching `reconciliation.json`, and no acceptance pass |

`expected_behavior_verified` can be true for a caught no-op or correctly unknown
post-commit outcome; it never changes that run's failed/incomplete acceptance into
passed. `campaign_passed` means every requested trial verified its expected
behavior. `qualified` is narrower: both tenants, fresh processes, at least twenty
balance trials each, and complete passing workflow/evidence/oracle results.

Observation retries and proven-not-sent input retries are separate counts. A
first-attempt success requires both to be zero. The one-sided 95% bound describes
the observed acceptance count under an independence assumption; repeated trials
in this controlled setup do not establish independent production reliability.

## Reproducibility and checks

Reports include exact path, resolved path, size and SHA-256 bindings for
capability, acceptance contract, broker, bank, verifier and this executable.
Bindings are checked before each trial; replacing an artifact stops later trials.
Git revision and clean/dirty/unavailable source status are recorded when possible.
A dirty source tree is allowed. Source revision is context; the executable hashes
identify what was actually admitted. These hashes do not authenticate artifacts
against a malicious writer racing the trusted local workspace.

Schema 4 adds optional fields to schema 3, whose reports still load: per-trial
phase `timings`, `rung_indexes` (which reviewed selector each target resolved on)
and `recoveries`, and p50/p95/p99 `latency_percentiles`. A percentile is the nearest
rank, so with 20 trials p95 and p99 are among the slowest one or two.

A `balance` or `creation` campaign also updates the stability of the registered
capability, which ranks it for `jarvis run`. When that cannot be stored, for
example because the capability is not registered, the campaign only says so;
`--apply-catalog` makes it an error.

```sh
go test ./cmd/qualify
go test -race ./cmd/qualify
go vet ./cmd/qualify
```

The tests simulate approval input and coordinator state to attack stale grants,
then exercise independent files for oracle and artifact-binding failures. They
do not claim a person approved a real creation, nor establish macOS/Windows/Linux
physical execution. Interactive creation/no-op/crash campaigns must be run with
the actual human and native target before those platform gates can be marked met.
