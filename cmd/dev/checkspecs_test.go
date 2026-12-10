package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runDev runs the dev command line from dir with PATH set to path, as
// `go run ./cmd/dev <args>` would from that directory.
func runDev(t *testing.T, dir, path string, args ...string) error {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	saved := os.Args
	os.Args = append([]string{"dev"}, args...)
	t.Cleanup(func() { os.Args = saved })
	t.Setenv("PATH", path)
	return run()
}

// check-specs is the spec gate: it runs exactly `devcouncil spec validate
// --all --strict` from the repository root, passes when that passes, and fails
// when it fails or when devcouncil is not installed. A gate that could not run
// must not report the same result as one that ran and passed.
func TestCheckSpecsRunsTheStrictSpecGateFromTheRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake devcouncil is a shell script")
	}
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "devcouncil.args")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$(pwd -P)\" \"$*\" > \"$FAKE_DEVCOUNCIL_RECORD\"\nexit \"${FAKE_DEVCOUNCIL_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "devcouncil"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DEVCOUNCIL_RECORD", record)
	root := t.TempDir()
	want, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("FAKE_DEVCOUNCIL_EXIT", "0")
	if err := runDev(t, root, bin, "check-specs"); err != nil {
		t.Fatalf("passing gate reported failure: %v", err)
	}
	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("devcouncil was not run: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 2 || lines[0] != want || lines[1] != "spec validate --all --strict" {
		t.Fatalf("ran %q, want cwd %q and args %q", lines, want, "spec validate --all --strict")
	}

	t.Setenv("FAKE_DEVCOUNCIL_EXIT", "1")
	if err := runDev(t, root, bin, "check-specs"); err == nil {
		t.Fatal("failing gate reported success")
	}

	if err := runDev(t, root, t.TempDir(), "check-specs"); err == nil {
		t.Fatal("missing devcouncil binary reported success")
	}
}

// writeBuildHostFixture creates a minimal Jarvis root with an enclosing go.work
// and sibling Manvi, DevCouncil, and gusset checkouts so `dev check-specs
// --build-host` can compile and execute a fixture devcouncil binary offline.
func writeBuildHostFixture(t *testing.T, dcMain string, cgoEnvScript string) (root, dc string) {
	t.Helper()
	root = t.TempDir()
	writeFixture(t, root, "go.mod", []byte("module example.com/jarvis\n\ngo 1.26.6\n"))
	writeFixture(t, root, "go.work", []byte("go 1.26.6\n\nuse .\n"))

	upstreamRoot := filepath.Join(root, ".local", "upstream")
	manvi := filepath.Join(upstreamRoot, "Manvi")
	dc = filepath.Join(upstreamRoot, "DevCouncil")
	gusset := filepath.Join(upstreamRoot, "gusset")
	if err := os.MkdirAll(manvi, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, gusset, "go.mod", []byte("module example.com/gusset\n\ngo 1.26.6\n"))
	if cgoEnvScript != "" {
		script := filepath.Join(dc, "rust", "gusset-engine", "cgo-env.sh")
		writeFixture(t, filepath.Dir(script), filepath.Base(script), []byte(cgoEnvScript))
		if err := os.Chmod(script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	orchestrator := filepath.Join(dc, "backend", "go_orchestrator")
	writeFixture(t, orchestrator, "go.mod", []byte("module github.com/bharathvbcr/DevCouncil/backend/go_orchestrator\n\ngo 1.26.6\n"))
	writeFixture(t, orchestrator, "cmd/devcouncil/main.go", []byte(dcMain))
	return root, dc
}

func TestCheckSpecsBuildHostCompilesAndRunsFromRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cgo-env.sh fixture requires bash")
	}
	const dcMain = `package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	wd, err := os.Getwd()
	if err != nil {
		os.Exit(2)
	}
	out := fmt.Sprintf("%s\n%s\n", wd, strings.Join(os.Args[1:], " "))
	if err := os.WriteFile(os.Getenv("FAKE_DEVCOUNCIL_RECORD"), []byte(out), 0o600); err != nil {
		os.Exit(3)
	}
	if os.Getenv("FAKE_DEVCOUNCIL_EXIT") == "1" {
		os.Exit(1)
	}
}
`
	const fakeCgoEnv = "#!/bin/sh\necho CGO_ENABLED=0\necho CGO_LDFLAGS=\necho CGO_CFLAGS=-DTEST=1\n"
	root, dc := writeBuildHostFixture(t, dcMain, fakeCgoEnv)
	want, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "devcouncil.args")
	t.Setenv("FAKE_DEVCOUNCIL_RECORD", record)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "")

	t.Setenv("FAKE_DEVCOUNCIL_EXIT", "0")
	if err := runDev(t, root, os.Getenv("PATH"), "check-specs", "--build-host"); err != nil {
		t.Fatalf("check-specs --build-host failed: %v", err)
	}
	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("built devcouncil was not executed: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 2 || lines[0] != want || lines[1] != "spec validate --all --strict" {
		t.Fatalf("ran %q, want cwd %q and args %q", lines, want, "spec validate --all --strict")
	}

	// Verify no compiled binary was left inside the DevCouncil checkout.
	if _, err := os.Stat(filepath.Join(dc, "backend", "go_orchestrator", "devcouncil")); !os.IsNotExist(err) {
		t.Fatalf("compiled devcouncil binary was left inside DevCouncil checkout: err=%v", err)
	}

	// Verify non-zero exit from the built binary propagates as an error.
	t.Setenv("FAKE_DEVCOUNCIL_EXIT", "1")
	if err := runDev(t, root, os.Getenv("PATH"), "check-specs", "--build-host"); err == nil {
		t.Fatal("failing spec validation under --build-host reported success")
	}
}

func TestCheckSpecsBuildHostPropagatesCheckoutAndBuildErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cgo-env.sh fixture requires bash")
	}
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "")

	t.Run("missing DevCouncil checkout", func(t *testing.T) {
		root := t.TempDir()
		err := runDev(t, root, os.Getenv("PATH"), "check-specs", "--build-host")
		if err == nil {
			t.Fatal("expected error when pinned checkouts are missing")
		}
	})

	t.Run("failing cgo-env script", func(t *testing.T) {
		root, _ := writeBuildHostFixture(t, "package main\nfunc main() {}\n", "#!/bin/sh\nexit 1\n")
		err := runDev(t, root, os.Getenv("PATH"), "check-specs", "--build-host")
		if err == nil || !strings.Contains(err.Error(), "cgo-env.sh") {
			t.Fatalf("got %v, want cgo-env.sh error", err)
		}
	})

	t.Run("failing go build", func(t *testing.T) {
		const fakeCgoEnv = "#!/bin/sh\necho CGO_ENABLED=0\necho CGO_LDFLAGS=\necho CGO_CFLAGS=-DTEST=1\n"
		root, _ := writeBuildHostFixture(t, "package main\nfunc main( {}\n", fakeCgoEnv)
		err := runDev(t, root, os.Getenv("PATH"), "check-specs", "--build-host")
		if err == nil || !strings.Contains(err.Error(), "build devcouncil host") {
			t.Fatalf("got %v, want build devcouncil host error", err)
		}
	})
}
