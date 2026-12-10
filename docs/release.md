# Release Pipeline

Jarvis publishes signed, notarized, and attested releases through `.github/workflows/release.yml` whenever a semantic version tag (`vX.Y.Z` or `vX.Y.Z-prerelease`) is pushed or dispatched via `workflow_dispatch`.

## Release Artifacts

Each GitHub Release attaches:

- `jarvis-<version>-darwin-arm64.zip` and `jarvis-<version>-darwin-arm64.zip.sha256` (includes Developer ID signed, notarized, and stapled `JarvisWorkbench.app` plus signed CLI binaries)
- `jarvis-<version>-linux-amd64.zip` and `jarvis-<version>-linux-amd64.zip.sha256`
- `SHA256SUMS` (aggregated SHA-256 checksums for all release archives, SBOM, and build verification files)
- `jarvis-<version>.cdx.json` (CycloneDX SBOM covering `go.mod`, `desktop/Cargo.lock`, and pinned `upstream.lock.json` revisions for `Manvi`, `DevCouncil`, and `gusset`)
- `build-verification.json` and `build-verification-linux-amd64.json` (fresh build verification evidence recording commit SHA, build date, platform, upstream pins, and binary SHA-256 digests)
- SLSA build provenance attestations via `actions/attest-build-provenance`

## GitHub Environment Setup (`release`)

Apple Developer ID signing and notarization credentials are restricted strictly to the `build-macos` job via a protected GitHub Environment named `release`.

Configure the `release` environment in repository settings (**Settings → Environments → release**):

1. Set **Deployment branches and tags** to allow only tag patterns matching `v*` so pull requests and forks can never access signing secrets.
2. Add the following environment secrets:

| Secret | Description |
| --- | --- |
| `APPLE_CERTIFICATE_P12` | Base64-encoded Developer ID Application `.p12` certificate (`base64 -i cert.p12 \| tr -d '\n'`) |
| `APPLE_CERTIFICATE_PASSWORD` | Password used to export the `.p12` certificate |
| `APPLE_NOTARY_KEY` | Base64-encoded App Store Connect API `.p8` private key for `notarytool` |
| `APPLE_NOTARY_KEY_ID` | App Store Connect API Key ID |
| `APPLE_NOTARY_ISSUER_ID` | App Store Connect Issuer UUID |

During the `build-macos` job, the `.p12` certificate is imported into an ephemeral keychain under `$RUNNER_TEMP` and deleted along with all decoded secret files in an `if: always()` cleanup step.

## Local Release Commands

Build and bundle locally (with optional version stamping and macOS signing):

```bash
go run ./cmd/dev bootstrap
go run ./cmd/dev test
go run ./cmd/dev bundle-sources

# Build binaries and stamp macOS JarvisWorkbench.app Info.plist
go run ./cmd/dev build --release --version v0.3.0 --build-number 1

# Optional: sign macOS binaries and JarvisWorkbench.app with a Developer ID identity
go run ./cmd/dev build --release \
  --version v0.3.0 \
  --build-number 1 \
  --sign-identity "Developer ID Application: Example Corp (TEAMID)"

# Emit versioned archive and detached .sha256 file
go run ./cmd/dev package --version v0.3.0

# Emit fresh build-verification.json
go run ./cmd/dev evidence --version v0.3.0 --out build/build-verification.json
```

Omitting `--version` on `go run ./cmd/dev package` preserves the unversioned archive filename (`jarvis-<GOOS>-<GOARCH>.zip`) alongside its detached `.sha256` file.

## Verifying a Downloaded Release

```bash
# 1. Verify archive checksums
sha256sum -c SHA256SUMS

# 2. Verify SLSA build provenance attestations
gh attestation verify jarvis-v0.3.0-darwin-arm64.zip --repo bharathvbcr/Jarvis
gh attestation verify SHA256SUMS --repo bharathvbcr/Jarvis
gh attestation verify jarvis-v0.3.0.cdx.json --repo bharathvbcr/Jarvis

# 3. On macOS, verify code signature and Gatekeeper notarization after extracting
codesign --verify --deep --strict --verbose=2 build/JarvisWorkbench.app
spctl --assess --type execute --verbose=4 build/JarvisWorkbench.app
```
