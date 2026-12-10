package main

import (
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
		for _, env := range engine {
			if !slices.Contains(s.env, env) {
				t.Fatalf("step %q env %q lacks %q", want.id, s.env, env)
			}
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
