package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAuditLockfilesCoversAllShippedRustWorkspaces(t *testing.T) {
	root := t.TempDir()
	manvi := filepath.Join(root, ".local", "upstream", "Manvi")
	dc := filepath.Join(root, ".local", "upstream", "DevCouncil")
	ws := shippedRustWorkspaces(root, manvi, dc)

	writeFixture(t, ws.desktop, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.manviNative, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.devCouncil, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.gussetEngine, "Cargo.lock", []byte("version = 3\n"))

	got, err := auditLockfiles(root, manvi, dc)
	if err != nil {
		t.Fatalf("auditLockfiles: %v", err)
	}
	want := []auditTarget{
		{name: "desktop", lockfile: filepath.Join(root, "desktop", "Cargo.lock")},
		{name: "manvi-native", lockfile: filepath.Join(manvi, "native", "Cargo.lock")},
		{name: "devcouncil-rust", lockfile: filepath.Join(dc, "rust", "Cargo.lock")},
		{name: "devcouncil-gusset-engine", lockfile: filepath.Join(dc, "rust", "gusset-engine", "Cargo.lock")},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("auditLockfiles = %+v, want %+v", got, want)
	}
}

func TestAuditLockfilesSkipsAbsentOrDuplicateGussetEngineLockfile(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		root := t.TempDir()
		manvi := filepath.Join(root, ".local", "upstream", "Manvi")
		dc := filepath.Join(root, ".local", "upstream", "DevCouncil")
		ws := shippedRustWorkspaces(root, manvi, dc)

		writeFixture(t, ws.desktop, "Cargo.lock", []byte("version = 3\n"))
		writeFixture(t, ws.manviNative, "Cargo.lock", []byte("version = 3\n"))
		writeFixture(t, ws.devCouncil, "Cargo.lock", []byte("version = 3\n"))

		got, err := auditLockfiles(root, manvi, dc)
		if err != nil {
			t.Fatalf("auditLockfiles: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("expected 3 lockfiles when gusset-engine/Cargo.lock is absent, got %+v", got)
		}
		if got[0].name != "desktop" || got[1].name != "manvi-native" || got[2].name != "devcouncil-rust" {
			t.Fatalf("unexpected targets: %+v", got)
		}
	})

	t.Run("symlinked_duplicate", func(t *testing.T) {
		root := t.TempDir()
		manvi := filepath.Join(root, ".local", "upstream", "Manvi")
		dc := filepath.Join(root, ".local", "upstream", "DevCouncil")
		ws := shippedRustWorkspaces(root, manvi, dc)

		writeFixture(t, ws.desktop, "Cargo.lock", []byte("version = 3\n"))
		writeFixture(t, ws.manviNative, "Cargo.lock", []byte("version = 3\n"))
		writeFixture(t, ws.devCouncil, "Cargo.lock", []byte("version = 3\n"))
		if err := os.MkdirAll(ws.gussetEngine, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ws.devCouncil, "Cargo.lock"), filepath.Join(ws.gussetEngine, "Cargo.lock")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		got, err := auditLockfiles(root, manvi, dc)
		if err != nil {
			t.Fatalf("auditLockfiles: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("expected 3 lockfiles when gusset-engine/Cargo.lock links to rust/Cargo.lock, got %+v", got)
		}
	})
}

func TestRunAuditRejectsMissingLockfilesBeforeInvokingCargo(t *testing.T) {
	root := t.TempDir()
	manvi := filepath.Join(root, ".local", "upstream", "Manvi")
	dc := filepath.Join(root, ".local", "upstream", "DevCouncil")

	// Only desktop/Cargo.lock exists; upstreams have not been bootstrapped.
	writeFixture(t, filepath.Join(root, "desktop"), "Cargo.lock", []byte("version = 3\n"))

	called := 0
	err := runAudit(context.Background(), root, manvi, dc, func(dir, name string, args ...string) error {
		called++
		return nil
	})
	if err == nil {
		t.Fatal("expected error for missing upstream lockfiles, got nil")
	}
	if called != 0 {
		t.Fatalf("cargo audit was invoked %d time(s) despite missing lockfiles", called)
	}
	wantManvi := filepath.Join(manvi, "native", "Cargo.lock")
	wantDC := filepath.Join(dc, "rust", "Cargo.lock")
	for _, wantPath := range []string{wantManvi, wantDC} {
		if !strings.Contains(err.Error(), wantPath) {
			t.Errorf("error %q did not name missing lockfile %q", err.Error(), wantPath)
		}
	}
}

func TestRunAuditReusesAdvisoryDBAndAggregatesAllFailures(t *testing.T) {
	root := t.TempDir()
	manvi := filepath.Join(root, ".local", "upstream", "Manvi")
	dc := filepath.Join(root, ".local", "upstream", "DevCouncil")
	ws := shippedRustWorkspaces(root, manvi, dc)

	writeFixture(t, ws.desktop, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.manviNative, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.devCouncil, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.gussetEngine, "Cargo.lock", []byte("version = 3\n"))

	type call struct {
		dir  string
		name string
		args []string
	}
	var calls []call
	err := runAudit(context.Background(), root, manvi, dc, func(dir, name string, args ...string) error {
		calls = append(calls, call{dir: dir, name: name, args: append([]string(nil), args...)})
		lockfile := args[len(args)-1]
		if strings.Contains(lockfile, filepath.Join("desktop", "Cargo.lock")) {
			return errors.New("exit status 1: desktop advisory")
		}
		if strings.Contains(lockfile, filepath.Join("rust", "Cargo.lock")) && !strings.Contains(lockfile, "gusset-engine") {
			return errors.New("exit status 1: devcouncil advisory")
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected aggregated error, got nil")
	}
	if len(calls) != 4 {
		t.Fatalf("expected all 4 lockfiles to be audited despite earlier failures, got %d calls: %+v", len(calls), calls)
	}

	wantArgs := [][]string{
		{"audit", "--file", filepath.Join(ws.desktop, "Cargo.lock")},
		{"audit", "--no-fetch", "--file", filepath.Join(ws.manviNative, "Cargo.lock")},
		{"audit", "--no-fetch", "--file", filepath.Join(ws.devCouncil, "Cargo.lock")},
		{"audit", "--no-fetch", "--file", filepath.Join(ws.gussetEngine, "Cargo.lock")},
	}
	for i, want := range wantArgs {
		if calls[i].dir != root || calls[i].name != "cargo" || !slices.Equal(calls[i].args, want) {
			t.Errorf("call %d = %+v, want dir=%q name=%q args=%q", i, calls[i], root, "cargo", want)
		}
	}

	msg := err.Error()
	for _, wantSubstr := range []string{
		"2 of 4 workspace(s)",
		"desktop",
		filepath.Join(ws.desktop, "Cargo.lock"),
		"devcouncil-rust",
		filepath.Join(ws.devCouncil, "Cargo.lock"),
	} {
		if !strings.Contains(msg, wantSubstr) {
			t.Errorf("aggregated error %q missing %q", msg, wantSubstr)
		}
	}
	if strings.Contains(msg, "manvi-native") || strings.Contains(msg, "devcouncil-gusset-engine") {
		t.Errorf("aggregated error %q unexpectedly named passing workspaces", msg)
	}
}

func TestRunAuditPassesWhenAllWorkspacesPass(t *testing.T) {
	root := t.TempDir()
	manvi := filepath.Join(root, ".local", "upstream", "Manvi")
	dc := filepath.Join(root, ".local", "upstream", "DevCouncil")
	ws := shippedRustWorkspaces(root, manvi, dc)

	writeFixture(t, ws.desktop, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.manviNative, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.devCouncil, "Cargo.lock", []byte("version = 3\n"))
	writeFixture(t, ws.gussetEngine, "Cargo.lock", []byte("version = 3\n"))

	called := 0
	if err := runAudit(context.Background(), root, manvi, dc, func(dir, name string, args ...string) error {
		called++
		return nil
	}); err != nil {
		t.Fatalf("runAudit: %v", err)
	}
	if called != 4 {
		t.Fatalf("expected 4 cargo audit calls, got %d", called)
	}
}
