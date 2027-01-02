# Applications, host steps and browser pages

What Jarvis can drive besides the bundled synthetic bank, and what it keeps from one run to the next.

## Desktop applications beyond the bank

A desktop target is a `profiles/<tenant>.json` that names a reviewed `policies/<id>.json`. The profile may only narrow its policy: window matching is an exact `window_title` or a `window_matcher` (`title`, `title_prefix`, `process_name`), and every program is checked against the policy's targets, step kinds and effects. Jarvis launches only the synthetic bank; any other application is attached with `--pid`. Fault and variant switches exist only for the bank. No profile for another application ships.

A policy may declare a `sandbox`. The pinned native broker does not support sandbox manifests, so Jarvis refuses to attach under such a policy rather than run without the sandbox.

## Host-plane steps and tiers

A schema 2 capability may also run steps on the host instead of in a window: `http_request`, `exec_script`, `run_command`, `run_applescript` and `run_browser_script`. They are refused unless the policy (`schema_version: 2`) has a `script_policy` that names the programs, argument patterns, working directories, environment keys, HTTP hosts and script digests allowed. A profile or an overlay may only narrow it, and a policy may not have both a `script_policy` and a `sandbox`: host-plane steps run outside the broker's confinement. Every command also passes one gate, which refuses destructive commands whatever the policy lists. What a step does is judged by the gate, not by the effect its capability claims: a change stops for approval, and so does any script and any command the gate does not know to be read-only. The approval prompt shows the command, script or request itself. A run an agent operates is refused such a step before it starts unless the policy sets `unattended_change: true`, because the agent would answer its own prompt. A working folder or an argument that is, holds or leads to Jarvis's private state (`.local/`, `evidence/private/` and the like) is refused too, so name a folder outside the product root or a public one inside it. No shipped policy has a `script_policy`.

A schema 2 capability may declare several `tiers` that do the same task, such as an API call and the window. A replay tries them best first by what each did before for that tenant (`.local/task-memory/store.json`); a tier that failed goes last for a while, not for good. The next tier runs only if the failed one certainly changed nothing, and never after a person denied or cancelled. `replay --tier NAME` runs one tier only. The run view names the tier and why an earlier one was left, and each tier writes its own evidence bundle.

## Browser pages

`jarvis browser-check --application ID --url URL` opens one page in a fresh headless Chromium and reports how many elements each DOM selector of `policies/ID.json` matches, and which gate (final submit, MFA or CAPTCHA) the page would stop at. It types and clicks nothing, and prints no text or value from the page. The policy must list the page in `allowed_origins`, its path in `allowed_url_paths` when that is set, and `cdp` in `allowed_transports`; origin and path are checked again on each answer. Only the top frame is read. Chromium keeps its own sandbox on and therefore refuses to run as root.

Workflows do not drive browser pages. The code also has a client for an extension bridge and for WebDriver BiDi, but no released extension host exists and nothing in Jarvis starts either, so an interactive browser session is refused.

## What a run learns

Each replay leaves hints for later replays of the same program and tenant in `.local/run-hints/`: which reviewed selector resolved, how long a freshly opened window needed to settle, and which notice around the pressed control a person's or an assisted recovery's read-only press cleared. A run uses them only within the policy. They reorder or narrow reviewed selectors, wait at most 3 seconds, and may repeat a press on a button the policy lists as read-only while the same notice is showing. Selectors and recoveries are learned only from runs that passed verification, and no recovery from an agent-operated run. The hints a run was given are sealed in its bundle as `run-hints.json`. A seeded fault or variant neither uses nor leaves any.

Each file carries a plain SHA-256 that finds damage, not a deliberate forgery. With a damaged file, a run a person attends goes on without hints; an unattended or agent-operated one is refused. Delete the directory to start afresh. `jarvis memory export-overlay --capability PATH --tenant NAME --out FILE` writes what was learned as a tenant overlay to review; nothing uses it until a profile names it.
