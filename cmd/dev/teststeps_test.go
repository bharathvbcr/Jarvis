package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// dc-verify's json_contract audits DevCouncil's Go host and fails, by design,
// when there is none. `dev test` ran it without one, so it failed on every
// clean bootstrap. The plan must build the host first and hand it over.
func TestTestStepsBuildTheDevCouncilHostBeforeDcVerify(t *testing.T) {
	root, manvi, dc := "/j", "/j/.local/upstream/Manvi", "/j/.local/upstream/DevCouncil"
	host := filepath.Join(t.TempDir(), "devcouncil")
	engine := []string{"CGO_ENABLED=1", "CGO_LDFLAGS=-L/x", "CGO_CFLAGS=-DKEY=1"}
	steps := testSteps(root, manvi, dc, host, engine)

	build := slices.IndexFunc(steps, func(s testStep) bool {
		return s.name == "go" && slices.Contains(s.args, "./cmd/devcouncil")
	})
	verify := slices.IndexFunc(steps, func(s testStep) bool {
		return s.name == "cargo" && slices.Contains(s.args, "dc-verify")
	})
	if build < 0 || verify < 0 {
		t.Fatalf("plan lacks the host build (%d) or the dc-verify leg (%d): %+v", build, verify, steps)
	}
	if build > verify {
		t.Fatalf("host is built at step %d, after dc-verify runs at step %d", build, verify)
	}
	b := steps[build]
	if b.dir != filepath.Join(dc, "backend", "go_orchestrator") || !slices.Equal(b.args, []string{"build", "-o", host, "./cmd/devcouncil"}) {
		t.Fatalf("host build = %+v", b)
	}
	// Jarvis's go.work sits above .local/upstream, so without GOWORK=off the
	// DevCouncil module is outside the workspace and does not build. gusset
	// refuses to compile without cgo, so the engine environment must reach it.
	for _, want := range append([]string{"GOWORK=off"}, engine...) {
		if !slices.Contains(b.env, want) {
			t.Fatalf("host build env %q lacks %q", b.env, want)
		}
	}
	if !slices.Contains(steps[verify].env, "DEVCOUNCIL_BIN="+host) {
		t.Fatalf("dc-verify env %q does not name the host it was built for", steps[verify].env)
	}
	if rel, err := filepath.Rel(dc, host); err == nil && !strings.HasPrefix(rel, "..") {
		t.Fatalf("host %s is inside the DevCouncil checkout, which check-pins requires clean", host)
	}
}

// The step must actually build when the checkout sits under a directory whose
// go.work does not list it, which is where bootstrap puts it.
func TestDevCouncilHostBuildsUnderAnEnclosingWorkspace(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "go.mod", []byte("module example.com/host\n\ngo 1.26.6\n"))
	writeFixture(t, root, "go.work", []byte("go 1.26.6\n\nuse .\n"))
	manvi, dc := filepath.Join(root, ".local/upstream/Manvi"), filepath.Join(root, ".local/upstream/DevCouncil")
	orchestrator := filepath.Join(dc, "backend", "go_orchestrator")
	writeFixture(t, orchestrator, "go.mod", []byte("module github.com/bharathvbcr/DevCouncil/backend/go_orchestrator\n\ngo 1.26.6\n"))
	writeFixture(t, orchestrator, "cmd/devcouncil/main.go", []byte("package main\n\nfunc main() {}\n"))
	host := filepath.Join(t.TempDir(), "devcouncil")

	steps := testSteps(root, manvi, dc, host, nil)
	i := slices.IndexFunc(steps, func(s testStep) bool { return slices.Contains(s.args, "./cmd/devcouncil") })
	if i < 0 {
		t.Fatal("plan has no host build")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s := steps[i]
	cmd := exec.CommandContext(ctx, s.name, s.args...)
	cmd.Dir = s.dir
	// GOWORK= resets any inherited value, so only the step's env decides.
	cmd.Env = append(append(os.Environ(), "GOWORK=", "CGO_ENABLED=0", "GOPROXY=off", "GOTOOLCHAIN=local"), s.env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("host build under an enclosing go.work: %v\n%s", err, out)
	}
	if info, err := os.Stat(host); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("host not built at %s: %v", host, err)
	}
}

func TestLintStepsIncludeAllFourChecksAndValidateWithoutCycles(t *testing.T) {
	root := "/j"
	steps := lintSteps(root)
	for _, serial := range []bool{false, true} {
		if err := validateSteps(steps, serial); err != nil {
			t.Fatalf("lintSteps validateSteps(serial=%v): %v", serial, err)
		}
	}

	byID := make(map[string]testStep, len(steps))
	for _, s := range steps {
		byID[s.id] = s
		if s.name != "go" && s.name != "cargo" {
			t.Fatalf("step %q uses unexpected lane %q", s.id, s.name)
		}
	}

	desktopDir := filepath.Join(root, "desktop")
	desktopManifest := filepath.Join(desktopDir, "Cargo.toml")

	goFmt, ok := byID["go-fmt"]
	if !ok || goFmt.name != "go" || goFmt.dir != root || goFmt.run == nil {
		t.Fatalf("go-fmt step = %+v", goFmt)
	}
	goVet, ok := byID["go-vet"]
	if !ok || goVet.name != "go" || goVet.dir != root || !slices.Equal(goVet.args, []string{"vet", "./..."}) {
		t.Fatalf("go-vet step = %+v", goVet)
	}
	cargoFmt, ok := byID["cargo-desktop-fmt"]
	if !ok || cargoFmt.name != "cargo" || cargoFmt.dir != desktopDir || !slices.Equal(cargoFmt.args, []string{"fmt", "--manifest-path", desktopManifest, "--check"}) {
		t.Fatalf("cargo-desktop-fmt step = %+v", cargoFmt)
	}
	cargoClippy, ok := byID["cargo-desktop-clippy"]
	if !ok || cargoClippy.name != "cargo" || cargoClippy.dir != desktopDir || !slices.Equal(cargoClippy.args, []string{"clippy", "--manifest-path", desktopManifest, "--locked", "--workspace", "--all-targets", "--", "-D", "warnings"}) {
		t.Fatalf("cargo-desktop-clippy step = %+v", cargoClippy)
	}
}

func TestTestStepsIncludeAllLintChecksAndOrderClippyAfterGoJarvis(t *testing.T) {
	root, manvi, dc := "/j", "/j/.local/upstream/Manvi", "/j/.local/upstream/DevCouncil"
	steps := testSteps(root, manvi, dc, "/tmp/h/devcouncil", nil)
	for _, serial := range []bool{false, true} {
		if err := validateSteps(steps, serial); err != nil {
			t.Fatalf("testSteps validateSteps(serial=%v): %v", serial, err)
		}
	}

	byID := make(map[string]testStep, len(steps))
	for _, s := range steps {
		byID[s.id] = s
		if s.id != "check-specs" && s.name != "go" && s.name != "cargo" {
			t.Fatalf("step %q uses unexpected lane %q", s.id, s.name)
		}
	}

	for _, id := range []string{"go-fmt", "go-vet", "cargo-desktop-fmt", "cargo-desktop-clippy", "check-specs"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("testSteps missing lint step %q", id)
		}
	}

	clippy := byID["cargo-desktop-clippy"]
	if clippy.name != "cargo" || !slices.Contains(clippy.needs, "go-jarvis") {
		t.Fatalf("cargo-desktop-clippy must run in cargo lane after go-jarvis: %+v", clippy)
	}
}

// initGitDir makes dir a Git repository: go-fmt takes its file list from Git.
func initGitDir(t *testing.T, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := git(ctx, dir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
}

func TestCheckGofmtFailsOnUnformattedFiles(t *testing.T) {
	dir := t.TempDir()
	initGitDir(t, dir)
	writeFixture(t, dir, "cmd/sample/main.go", []byte("package main\n\nfunc main() {}\n"))
	writeFixture(t, dir, "internal/sample/sample.go", []byte("package sample\n\nfunc Ok() int { return 1 }\n"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var log bytes.Buffer
	steps := lintSteps(dir)
	i := slices.IndexFunc(steps, func(s testStep) bool { return s.id == "go-fmt" })
	if i < 0 {
		t.Fatal("lintSteps missing go-fmt")
	}
	if err := runSteps(ctx, []testStep{steps[i]}, true, &log, execTestStep); err != nil {
		t.Fatalf("formatted files failed go-fmt: %v\n%s", err, log.String())
	}

	badRel := filepath.Join("internal", "sample", "sample.go")
	writeFixture(t, dir, badRel, []byte("package sample\nfunc   Bad(  )int{return 1}\n"))

	log.Reset()
	err := runSteps(ctx, []testStep{steps[i]}, true, &log, execTestStep)
	if err == nil {
		t.Fatalf("unformatted file passed go-fmt:\n%s", log.String())
	}
	if !strings.Contains(err.Error(), "sample.go") || !strings.Contains(log.String(), "sample.go") {
		t.Fatalf("go-fmt failure did not name %s: err=%v\n%s", badRel, err, log.String())
	}
}

func TestCheckGofmtCoversTestsAndExamplesAndSkipsIgnoredDirs(t *testing.T) {
	dir := t.TempDir()
	initGitDir(t, dir)
	writeFixture(t, dir, ".gitignore", []byte(".local/\nbuild/\ndesktop/target/\n"))
	writeFixture(t, dir, "cmd/sample/main.go", []byte("package main\n\nfunc main() {}\n"))
	writeFixture(t, dir, "internal/sample/sample.go", []byte("package sample\n\nfunc Ok() int { return 1 }\n"))
	writeFixture(t, dir, "tests/native-platform/platform_test.go", []byte("package main\n\nfunc ok() {}\n"))
	writeFixture(t, dir, "examples/generated/balance/capability.go", []byte("package balance\n\nfunc ok() {}\n"))
	// Unformatted files in skipped directories must not fail go-fmt.
	for _, skipped := range []string{
		".local/upstream/bad.go",
		".git/hooks/bad.go",
		"build/gen/bad.go",
		"desktop/target/debug/bad.go",
	} {
		writeFixture(t, dir, skipped, []byte("package bad\nfunc   Bad(  )int{return 1}\n"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	steps := lintSteps(dir)
	i := slices.IndexFunc(steps, func(s testStep) bool { return s.id == "go-fmt" })
	if i < 0 {
		t.Fatal("lintSteps missing go-fmt")
	}

	var log bytes.Buffer
	if err := runSteps(ctx, []testStep{steps[i]}, true, &log, execTestStep); err != nil {
		t.Fatalf("formatted workspace with unformatted skipped dirs failed go-fmt: %v\n%s", err, log.String())
	}

	for _, target := range []string{
		filepath.Join("tests", "native-platform", "platform_test.go"),
		filepath.Join("examples", "generated", "balance", "capability.go"),
	} {
		t.Run(filepath.ToSlash(target), func(t *testing.T) {
			orig, err := os.ReadFile(filepath.Join(dir, target))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { writeFixture(t, dir, target, orig) })

			writeFixture(t, dir, target, []byte("package bad\nfunc   Bad(  )int{return 1}\n"))
			var out bytes.Buffer
			err = runSteps(ctx, []testStep{steps[i]}, true, &out, execTestStep)
			if err == nil {
				t.Fatalf("unformatted %s passed go-fmt:\n%s", target, out.String())
			}
			if !strings.Contains(err.Error(), filepath.Base(target)) {
				t.Fatalf("go-fmt failure did not name %s: err=%v\n%s", target, err, out.String())
			}
		})
	}
}

func TestTestStepsRunsCheckSpecsAfterDevCouncilHost(t *testing.T) {
	root, manvi, dc := "/j", "/j/.local/upstream/Manvi", "/j/.local/upstream/DevCouncil"
	host := filepath.Join(t.TempDir(), "devcouncil")
	for _, hostEnv := range [][]string{nil, {"CGO_ENABLED=1", "CGO_LDFLAGS=-L/x", "CGO_CFLAGS=-DKEY=1"}} {
		steps := testSteps(root, manvi, dc, host, hostEnv)
		for _, serial := range []bool{false, true} {
			if err := validateSteps(steps, serial); err != nil {
				t.Fatalf("hostEnv=%v serial=%v: %v", hostEnv, serial, err)
			}
		}
		build := slices.IndexFunc(steps, func(s testStep) bool { return s.id == "devcouncil-host" })
		specs := slices.IndexFunc(steps, func(s testStep) bool { return s.id == "check-specs" })
		if build < 0 || specs < 0 {
			t.Fatalf("plan lacks devcouncil-host (%d) or check-specs (%d): %+v", build, specs, steps)
		}
		if build >= specs {
			t.Fatalf("check-specs at %d must follow devcouncil-host at %d", specs, build)
		}
		s := steps[specs]
		if s.dir != root || s.name != host || !slices.Equal(s.args, []string{"spec", "validate", "--all", "--strict"}) {
			t.Fatalf("check-specs step = %+v", s)
		}
		if !slices.Contains(s.needs, "devcouncil-host") {
			t.Fatalf("check-specs needs %v, want devcouncil-host", s.needs)
		}
	}
}

func TestTestStepsConditionalCgoGussetSteps(t *testing.T) {
	root, manvi, dc := "/j", "/j/.local/upstream/Manvi", "/j/.local/upstream/DevCouncil"
	host := filepath.Join(t.TempDir(), "devcouncil")
	engine := []string{"CGO_ENABLED=1", "CGO_LDFLAGS=-L/x", "CGO_CFLAGS=-DKEY=1"}

	withEngine := testSteps(root, manvi, dc, host, engine)
	for _, serial := range []bool{false, true} {
		if err := validateSteps(withEngine, serial); err != nil {
			t.Fatalf("with engine serial=%v: %v", serial, err)
		}
	}
	wantSteps := []struct {
		id   string
		dir  string
		args []string
	}{
		{"gusset-jarvis-race", root, []string{"test", "-race", "-count=1", "./cmd/jarvis", "./internal/app"}},
		{"gusset-manvi", filepath.Join(manvi, "manvi"), []string{"test", "-count=1", "./gussetcheck", "./serve"}},
		{"gusset-check", root, []string{"run", "./cmd/jarvis", "gusset-check"}},
	}
	for _, want := range wantSteps {
		idx := slices.IndexFunc(withEngine, func(s testStep) bool { return s.id == want.id })
		if idx < 0 {
			t.Fatalf("plan with hostEnv lacks step %q: %+v", want.id, withEngine)
		}
		s := withEngine[idx]
		if s.name != "go" || s.dir != want.dir || !slices.Equal(s.args, want.args) {
			t.Fatalf("step %q = %+v, want dir=%q args=%q", want.id, s, want.dir, want.args)
		}
		if !slices.Equal(s.env, engine) {
			t.Fatalf("step %q env = %q, want exact match %q", want.id, s.env, engine)
		}
	}

	race := slices.IndexFunc(withEngine, func(s testStep) bool { return s.id == "gusset-jarvis-race" })
	if !slices.Contains(withEngine[race].needs, "cargo-dc-verify") {
		t.Fatalf("gusset-jarvis-race needs %v, want cargo-dc-verify so it does not overlap dc-verify", withEngine[race].needs)
	}
	for _, id := range []string{"go-fmt", "go-vet", "cargo-desktop-fmt", "cargo-desktop-clippy", "check-specs"} {
		if slices.IndexFunc(withEngine, func(s testStep) bool { return s.id == id }) < 0 {
			t.Fatalf("combined plan lacks step %q", id)
		}
	}

	for _, emptyEnv := range [][]string{nil, {}} {
		withoutEngine := testSteps(root, manvi, dc, host, emptyEnv)
		for _, want := range wantSteps {
			if slices.IndexFunc(withoutEngine, func(s testStep) bool { return s.id == want.id }) >= 0 {
				t.Fatalf("plan with empty hostEnv=%v unexpectedly included cgo step %q", emptyEnv, want.id)
			}
		}
	}
}
