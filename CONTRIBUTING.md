# Contributing to Jarvis

Thank you for your interest in contributing to Jarvis!

## Development Workflow

- Read [AGENTS.md](AGENTS.md) and [README.md](README.md) for architecture and
  qualification invariants.
- Run the Go tests (`go test ./...`) and desktop Rust checks
  (`cargo test --manifest-path desktop/Cargo.toml`) before opening a PR.
- Keep commits scoped and describe the verification you ran in your PR description.

## Licensing & Developer Certificate of Origin (DCO 1.1)

Jarvis is dual-licensed under the [MIT License](LICENSE-MIT) or the
[Apache License, Version 2.0](LICENSE-APACHE) (`MIT OR Apache-2.0`), at your option.

### Inbound = Outbound Contribution Terms

Unless you explicitly state otherwise, any contribution intentionally submitted
for inclusion in this work by you, as defined in the Apache-2.0 license, shall
be dual-licensed as above (`MIT OR Apache-2.0`), without any additional terms
or conditions.

### Developer Certificate of Origin (DCO 1.1)

We use the [Developer Certificate of Origin 1.1](DCO.txt)
([developercertificate.org](https://developercertificate.org/)) rather than a
separate Contributor License Agreement (CLA). Every commit must carry a
`Signed-off-by:` trailer using your real name and email address:

```bash
git commit -s -m "feat: your change"
```

To add a sign-off to existing commits on your branch:

```bash
git commit --amend -s --no-edit          # single commit
git rebase --signoff main                # multiple commits
```

#### Local `commit-msg` Hook (Lefthook)

Jarvis tracks a `commit-msg` hook in [`lefthook.yml`](lefthook.yml) that validates
the `Signed-off-by:` trailer locally before you push (using POSIX `sh` with no
Python or Node runtime required).

Install Lefthook (pinned recommended version: `v2.3.2`) and activate the hooks in
your checkout:

```bash
# macOS / Linux (Homebrew)
brew install lefthook

# Or install the pinned version with Go
go install github.com/evilmartians/lefthook/v2@v2.3.2

# Install Git hooks for this repository
lefthook install
```

#### Manual Local DCO Verification

To verify all non-merge commits on your branch against `main` without Lefthook:

```bash
git log --no-merges --format='%H %s' main..HEAD | while read -r sha subject; do
  git show -s --format='%B' "$sha" | grep -Eq '^Signed-off-by: [^[:space:]].* <[^[:space:]<>@]+@[^[:space:]<>@]+>[[:space:]]*$' || {
    echo "Missing DCO Signed-off-by trailer: $sha $subject" >&2
    exit 1
  }
done
```

#### Pull Request Enforcement (DCO GitHub App)

Pull requests targeting `main` are verified by the
[DCO GitHub App](https://github.com/apps/dco) configured in
[`.github/dco.yml`](.github/dco.yml), which reports the required `DCO` status
check. If any non-merge commit is missing a sign-off, the Checks tab lists each
failing commit with copy-paste `git rebase --signoff` remediation instructions.
For verified exceptions (such as automated bot commits), a repository maintainer
may record an audited override via the **Set DCO to pass** action in the GitHub
Checks UI.
