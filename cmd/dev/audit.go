package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// rustWorkspaces names every Rust workspace that `dev build` compiles or links
// into Jarvis, so `dev build`, `gussetEnv`, and `dev audit` derive their paths
// from one shared definition and cannot drift.
type rustWorkspaces struct {
	desktop      string
	manviNative  string
	devCouncil   string
	gussetEngine string
}

func shippedRustWorkspaces(root, manvi, dc string) rustWorkspaces {
	return rustWorkspaces{
		desktop:      filepath.Join(root, "desktop"),
		manviNative:  filepath.Join(manvi, "native"),
		devCouncil:   filepath.Join(dc, "rust"),
		gussetEngine: filepath.Join(dc, "rust", "gusset-engine"),
	}
}

type auditTarget struct {
	name     string
	lockfile string
}

type auditRunner func(dir, name string, args ...string) error

// auditLockfiles resolves the Cargo.lock files for every shipped Rust
// workspace and verifies each required lockfile exists on disk before any
// `cargo audit` invocation runs. DevCouncil's gusset-engine lockfile is
// included when it exists as a distinct lockfile from DevCouncil's
// rust/Cargo.lock.
func auditLockfiles(root, manvi, dc string) ([]auditTarget, error) {
	ws := shippedRustWorkspaces(root, manvi, dc)
	required := []auditTarget{
		{name: "desktop", lockfile: filepath.Join(ws.desktop, "Cargo.lock")},
		{name: "manvi-native", lockfile: filepath.Join(ws.manviNative, "Cargo.lock")},
		{name: "devcouncil-rust", lockfile: filepath.Join(ws.devCouncil, "Cargo.lock")},
	}

	var targets []auditTarget
	var seen []os.FileInfo
	var missing []error

	for _, t := range required {
		info, err := os.Stat(t.lockfile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				missing = append(missing, fmt.Errorf("%s: missing lockfile %s (run `go run ./cmd/dev bootstrap` if upstreams are not checked out)", t.name, t.lockfile))
			} else {
				missing = append(missing, fmt.Errorf("%s: cannot stat lockfile %s: %w", t.name, t.lockfile, err))
			}
			continue
		}
		if info.IsDir() {
			missing = append(missing, fmt.Errorf("%s: lockfile path %s is a directory", t.name, t.lockfile))
			continue
		}
		targets = append(targets, t)
		seen = append(seen, info)
	}
	if len(missing) > 0 {
		return nil, errors.Join(missing...)
	}

	gussetLock := filepath.Join(ws.gussetEngine, "Cargo.lock")
	info, err := os.Stat(gussetLock)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("devcouncil-gusset-engine: cannot stat lockfile %s: %w", gussetLock, err)
		}
		return targets, nil
	}
	if info.IsDir() {
		return nil, fmt.Errorf("devcouncil-gusset-engine: lockfile path %s is a directory", gussetLock)
	}
	for _, prev := range seen {
		if os.SameFile(prev, info) {
			return targets, nil
		}
	}
	targets = append(targets, auditTarget{
		name:     "devcouncil-gusset-engine",
		lockfile: gussetLock,
	})
	return targets, nil
}

// runAudit runs `cargo audit` against every shipped Rust lockfile. It fetches
// the advisory database on the first lockfile and passes `--no-fetch` on
// subsequent lockfiles to reuse it within one invocation. All lockfiles are
// checked even if an earlier one fails, and every failure is summarized in the
// returned error.
func runAudit(ctx context.Context, root, manvi, dc string, run auditRunner) error {
	targets, err := auditLockfiles(root, manvi, dc)
	if err != nil {
		return err
	}

	var failures []error
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		var args []string
		if i == 0 {
			args = []string{"audit", "--file", target.lockfile}
		} else {
			args = []string{"audit", "--no-fetch", "--file", target.lockfile}
		}
		if err := run(root, "cargo", args...); err != nil {
			failures = append(failures, fmt.Errorf("%s (%s): %w", target.name, target.lockfile, err))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("cargo audit failed for %d of %d workspace(s):\n%w", len(failures), len(targets), errors.Join(failures...))
	}
	return nil
}
