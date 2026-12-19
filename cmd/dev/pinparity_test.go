package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeJarvisFixture(t *testing.T, lockJSON, goMod string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "upstream.lock.json"), []byte(lockJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const validJarvisLock = `{
  "schema_version": 1,
  "manvi": { "url": "https://github.com/bharathvbcr/Manvi.git", "revision": "f13549ef90d089d9c333ba54a99f6162f90e8cfb" },
  "devcouncil": { "url": "https://github.com/bharathvbcr/DevCouncil.git", "revision": "7a38ae6409e99254fa3d2cd7a2bef97f5f6d8131" },
  "gusset": { "url": "https://github.com/bharathvbcr/gusset.git", "revision": "4bf426aeaa18a3f70908b87f7385835be553bd9a" }
}
`

const validJarvisGoMod = `module github.com/bharathvbcr/Jarvis

go 1.27.5

require (
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261219150459-7a38ae6409e9
	github.com/bharathvbcr/Manvi/manvi v0.0.0-20261219144918-f13549ef90d0
	github.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18 // indirect
)
`

func TestPinParity_Valid(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	problems := checkPinParity(pinParityOptions{
		Root:         dir,
		LagOverrides: map[string]int{"DevCouncil": 0, "Manvi": 0, "gusset": 0},
	})
	if len(problems) != 0 {
		t.Fatalf("expected no problems, got: %v", problems)
	}
}

func TestPinParity_DetectsInternalConflict(t *testing.T) {
	conflictMod := strings.ReplaceAll(validJarvisGoMod, "7a38ae6409e9", "111111111111")
	dir := makeJarvisFixture(t, validJarvisLock, conflictMod)
	problems := checkPinParity(pinParityOptions{Root: dir})
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "internal pin conflict") {
		t.Fatalf("expected internal pin conflict, got: %v", problems)
	}
}

func TestPinParity_DetectsMissingToolchain(t *testing.T) {
	noToolchain := strings.ReplaceAll(validJarvisGoMod, "go 1.27.5", "go 1.27.0")
	dir := makeJarvisFixture(t, validJarvisLock, noToolchain)
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`{"toolchains":{"go":"1.27.0","go_toolchain":"go1.27.5"},"lag_limits":{"max_commits":50}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	problems := checkPinParity(pinParityOptions{Root: dir, ManifestPath: manifestPath})
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "missing toolchain directive") {
		t.Fatalf("expected missing toolchain directive, got: %v", problems)
	}
}

func TestPinParity_DetectsLagOverflow(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	problems := checkPinParity(pinParityOptions{
		Root:         dir,
		LagOverrides: map[string]int{"DevCouncil": 0, "Manvi": 80, "gusset": 0},
	})
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "lags HEAD by 80 commits (limit: 50)") {
		t.Fatalf("expected lag overflow error, got: %v", problems)
	}
}
