# Evidence and verification

## Run bundles and offline replay

Run bundles live in `evidence/private/RUN_ID/`: exact capability and contract bytes, tenant binding, sanitized screenshots and accessibility trees, action/event journal, deterministic trace, Perfetto-compatible trace and the independent verification report. The workbench exports an explicit completed run as a ZIP. Provider-private signed continuation is kept separately under `.local/discovery/`; public journals remove opaque continuation and signatures.

Discovery uses the same recorder as replay and leaves the same `events.jsonl` and `bundle.json`. A capability is published only after the verifier passes that bundle under the held-out lock, but without `--contract` it is asked only for a declared success. That does not show the answer was right: `discovery.json` marks such an outcome `"outcome_basis":"declared"`, because the capability was never run as a whole. Replay it against an independent acceptance contract for that. An unsuccessful executed discovery step cancels the outer model loop. Run history and program generations keep controls bound to the selected invocation even when discovery advances between microprograms.

The structured editor edits parameters, targets, ordered steps, references and limits through the canonical compiler. Bounded visual anchors can be cropped from the current trusted masked frame for controls without accessibility semantics. Their templates are immutable inline PNGs; protected search regions, ambiguous matches and changed frame geometry are refused. Every visual click requires fresh approval, and visual matches cannot supply extracted text.

```sh
./build/jarvis trace replay --capability evidence/private/RUN_ID/capability.json --trace evidence/private/RUN_ID/trace.json
./build/jarvis verify --contract CONTRACT --bundle BUNDLE --contract-sha256 EXPECTED_CONTRACT_HASH --capability-sha256 EXPECTED_CAPABILITY_HASH --run-id EXPECTED_RUN --session-id EXPECTED_SESSION --epoch 1 --verifier-sha256 EXPECTED_VERIFIER_HASH [--policy-sha256 EXPECTED_POLICY_HASH] [--artifacts-root DIR]
```

`trace replay` uses the exported pure workflow reducer and has no desktop backend. `verify` runs out-of-band without initializing the broker or bank and requires independent expected identities, including the SHA-256 of the verifier binary: `VerifyAgainstHeldOutLock` enforces the verifier, contract, capability and optional policy digests and verdict soundness. `--allow-unlocked` skips that lock for local debugging; it does not read a runner's `passed` flag. Missing prerequisites produce `incomplete`. Hashes identify exact bytes and detect inconsistency, not truthful observation by an untrusted coordinator. A separate qualification-only oracle checks saved bank state and is unavailable to discovery.

## Evidence status

The build recorded in [`evidence/build-verification.json`](../evidence/build-verification.json)
(2026-09-09, Manvi `4818dc2`, DevCouncil `4ccadc6`) passed its automated suites; that
run has not been re-recorded at the pins now in `upstream.lock.json`; only the manifest's
upstream revisions and lockfile digest follow the current pins. The campaigns
below record their own executables, not those pins. The fresh macOS campaign on that build completed
**23/40 read-only replays**, with **17 safe suspensions after input-counter changes**;
all 40 independent saved-state checks passed. Those suspensions were attributed to
bare pointer motion by a [controlled experiment](../evidence/guard-partition/) and the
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
[`evidence/`](../evidence/README.md) and the remaining [acceptance gates](requirements-evidence.md).
