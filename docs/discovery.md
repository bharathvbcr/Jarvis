# Discovery and assisted mode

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

## Other models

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
