// dev is the product's reproducible build/check entry point. It invokes pinned
// upstream workspaces without adding CGO or another first-party language.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type lock struct {
	SchemaVersion int    `json:"schema_version"`
	Manvi         source `json:"manvi"`
	DevCouncil    source `json:"devcouncil"`
	// Gusset is required because Manvi's go.mod replaces gusset with the
	// sibling of its checkout: without it the Go workspace does not resolve.
	Gusset source `json:"gusset"`
}

// upstream is one pinned source and where it is checked out.
type upstream struct {
	name, path string
	pin        source
}

// checkouts lists every pinned source in one place, so bootstrap, check-pins
// and bundle-sources cannot disagree about which sources exist.
func (l lock) checkouts(manvi, dc, gusset string) []upstream {
	return []upstream{{"Manvi", manvi, l.Manvi}, {"DevCouncil", dc, l.DevCouncil}, {"gusset", gusset, l.Gusset}}
}

type source struct {
	URL      string `json:"url"`
	Revision string `json:"revision"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "dev:", err)
		os.Exit(1)
	}
}
func run() (runErr error) {
	if len(os.Args) < 2 {
		return errors.New("commands: bootstrap, workspace, build, lint, test, audit, pre-commit, gusset, qualify, qualify-linux, qualify-guided, check-pins, pin-parity, check-specs, bundle-sources, package, release-evidence")
	}
	action := os.Args[1]
	f := flag.NewFlagSet(action, flag.ContinueOnError)
	manvi := f.String("manvi", os.Getenv("JARVIS_MANVI_SOURCE"), "Manvi checkout root")
	dc := f.String("devcouncil", os.Getenv("JARVIS_DEVCOUNCIL_SOURCE"), "DevCouncil checkout root")
	gusset := f.String("gusset", os.Getenv("JARVIS_GUSSET_SOURCE"), "gusset checkout root (default: next to the Manvi checkout, where Manvi's go.mod replace looks)")
	release := f.Bool("release", false, "optimized Rust build")
	engine := f.Bool("engine", runtime.GOOS == "linux" || runtime.GOOS == "darwin", "build: link the Gusset Go-Rust FFI runtime into the jarvis host for its self-test (unix only; live policy decisions run in Go fnmatch)")
	bundles := f.String("bundles", "build/upstream", "directory containing portable upstream Git bundles")
	serial := f.Bool("serial", false, "test: run the steps one at a time in plan order, instead of one Go and one Rust step at once")
	version := f.String("version", "", "release version (e.g. v0.3.0) for Info.plist stamping, versioned package archives, and release evidence")
	out := f.String("out", "", "release-evidence: output path for build verification JSON (default: build/build-verification-<GOOS>-<GOARCH>.json)")
	manifest := f.String("manifest", "", "pin-parity: optional path to active DevCouncil release-train.json manifest")
	localWorkspace := f.String("local-workspace", "", "pin-parity: optional parent directory of sibling upstream checkouts to measure pin lag against")
	maxLag := f.Int("max-lag", 0, "pin-parity: optional override for max upstream commit lag")
	if err := f.Parse(os.Args[2:]); err != nil {
		return err
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	if *manvi == "" {
		*manvi = filepath.Join(root, ".local", "upstream", "Manvi")
	}
	if *dc == "" {
		*dc = filepath.Join(root, ".local", "upstream", "DevCouncil")
	}
	*manvi, err = filepath.Abs(*manvi)
	if err != nil {
		return err
	}
	*dc, err = filepath.Abs(*dc)
	if err != nil {
		return err
	}
	if *gusset == "" {
		*gusset = filepath.Join(filepath.Dir(*manvi), "gusset")
	}
	*gusset, err = filepath.Abs(*gusset)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// commandEnv runs one step. Every step gets CGO_ENABLED=0 unless extra
	// overrides it: exec keeps the last value of a repeated key, and extra
	// comes last. `dev gusset` and the jarvis host in `dev build` do.
	commandEnv := func(extra []string, dir, name string, args ...string) error {
		fmt.Fprintln(os.Stderr, name, strings.Join(args, " "))
		return runCommand(ctx, os.Stdin, os.Stdout, os.Stderr, extra, dir, name, args...)
	}
	command := func(dir, name string, args ...string) error {
		return commandEnv(nil, dir, name, args...)
	}
	workspace := func() error {
		if _, err := os.Stat(filepath.Join(*manvi, "manvi", "go.mod")); err != nil {
			return fmt.Errorf("Manvi checkout missing: %w", err)
		}
		text := fmt.Sprintf("go 1.27.5\nuse (\n .\n %q\n)\nreplace github.com/bharathvbcr/Manvi/manvi v0.0.0 => %q\n", filepath.Join(*manvi, "manvi"), filepath.Join(*manvi, "manvi"))
		return os.WriteFile(filepath.Join(root, "go.work"), []byte(text), 0600)
	}
	switch action {
	case "bootstrap":
		if err := bootstrap(ctx, *manvi, *dc, *gusset, *bundles); err != nil {
			return err
		}
		return workspace()
	case "bundle-sources":
		return bundleSources(ctx, *manvi, *dc, *gusset, *bundles)
	case "package":
		return packageBuild(root, *version)
	case "release-evidence":
		return writeBuildVerification(ctx, root, *bundles, *version, *out)
	case "workspace":
		return workspace()
	case "check-pins":
		return checkPins(ctx, *manvi, *dc, *gusset)
	case "pin-parity":
		problems := checkPinParity(pinParityOptions{
			Root:           root,
			ManifestPath:   *manifest,
			LocalWorkspace: *localWorkspace,
			MaxLag:         *maxLag,
			Notes:          func(note string) { fmt.Fprintln(os.Stderr, "pin-parity: note:", note) },
		})
		if len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintln(os.Stderr, "pin-parity: FAIL:", p)
			}
			return fmt.Errorf("pin parity failed with %d problem(s)", len(problems))
		}
		fmt.Println("pin-parity: OK (Jarvis pins and toolchains aligned)")
		return nil
	case "check-specs":
		return command(root, "devcouncil", "spec", "validate", "--all", "--strict")
	case "pre-commit":
		return runPreCommit(ctx, root, os.Stderr)
	case "build":
		if err := workspace(); err != nil {
			return err
		}
		if err := os.MkdirAll("build", 0755); err != nil {
			return err
		}
		flavor := "debug"
		flags := []string{"build", "--locked"}
		if *release {
			flags = append(flags, "--release")
			flavor = "release"
		}
		ws := shippedRustWorkspaces(root, *manvi, *dc)
		for _, dir := range []string{ws.manviNative, ws.desktop} {
			args := append(append([]string(nil), flags...), "--target-dir", filepath.Join(dir, "target"))
			if err := command(dir, "cargo", args...); err != nil {
				return err
			}
		}
		dcargs := append(append([]string(nil), flags...), "-p", "dc-verify", "-p", "dc-compat", "--target-dir", filepath.Join(ws.devCouncil, "target"))
		if err := command(ws.devCouncil, "cargo", dcargs...); err != nil {
			return err
		}
		suffix := ""
		if runtime.GOOS == "windows" {
			suffix = ".exe"
		}
		for name, path := range map[string]string{"manvi-desktop": filepath.Join(ws.manviNative, "target", flavor, "manvi-desktop"+suffix), "dcverify": filepath.Join(ws.devCouncil, "target", flavor, "dcverify"+suffix), "dc-compat": filepath.Join(ws.devCouncil, "target", flavor, "dc-compat"+suffix), "jarvis-bank": filepath.Join(ws.desktop, "target", flavor, "jarvis-bank"+suffix), "jarvis-workbench": filepath.Join(ws.desktop, "target", flavor, "jarvis-workbench"+suffix)} {
			if err := copyBinary(path, filepath.Join(root, "build", name+suffix)); err != nil {
				return err
			}
		}
		// The host links the Gusset Go-Rust FFI runtime on unix, for its
		// self-test only: live policy decisions run in Go fnmatch on every
		// platform. gusset is unix-only, so Windows stays cgo-off. The binary
		// proves the link and the I2 panic firewall before the build counts.
		var hostEnv []string
		if *engine {
			if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
				return fmt.Errorf("--engine: gusset is unix-only; build with --engine=false on %s", runtime.GOOS)
			}
			reportRevisions(ctx, *manvi, *dc, *gusset)
			if hostEnv, err = gussetEnv(ctx, *manvi, *dc, *gusset); err != nil {
				return err
			}
		}
		host := filepath.Join(root, "build", "jarvis"+suffix)
		if err := commandEnv(hostEnv, root, "go", "build", "-trimpath", "-o", host, "./cmd/jarvis"); err != nil {
			return err
		}
		if *engine {
			if err := command(root, host, "gusset-check"); err != nil {
				return fmt.Errorf("built host failed its engine check: %w", err)
			}
		}
		if err := checkBuiltCompanions(ctx, root, suffix); err != nil {
			return err
		}
		if runtime.GOOS == "darwin" {
			return bundleMacApp(root, *version)
		}
		return nil
	case "lint":
		if err := workspace(); err != nil {
			return err
		}
		return runSteps(ctx, lintSteps(root), *serial, os.Stderr, execTestStep)
	case "test":
		if err := workspace(); err != nil {
			return err
		}
		manviGo, removeManviGo, err := isolateManvi(ctx, *manvi, *dc, *gusset, os.Stderr)
		if err != nil {
			return err
		}
		defer func() { runErr = errors.Join(runErr, removeManviGo()) }()
		var hostEnv []string
		if *engine {
			if hostEnv, err = gussetEnv(ctx, *manvi, *dc, *gusset); err != nil {
				return err
			}
		}
		hostDir, err := os.MkdirTemp("", "jarvis-devcouncil-host-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(hostDir)
		host := filepath.Join(hostDir, "devcouncil")
		if runtime.GOOS == "windows" {
			host += ".exe"
		}
		return runSteps(ctx, testSteps(root, *manvi, manviGo, *dc, host, hostEnv), *serial, os.Stderr, execTestStep)
	case "audit":
		return runAudit(ctx, root, *manvi, *dc, command)
	case "gusset":
		// The engine's test leg: `dev build` links the engine into the host
		// and runs its gusset-check; this runs the race detector over the
		// packages that call it and Manvi's engine tests, against the same cgo
		// environment.
		if err := workspace(); err != nil {
			return err
		}
		// Not refused on a mismatch — a developer runs this against working
		// checkouts — but never silent: the proof names what it ran against.
		reportRevisions(ctx, *manvi, *dc, *gusset)
		manviGo, removeManviGo, err := isolateManvi(ctx, *manvi, *dc, *gusset, os.Stderr)
		if err != nil {
			return err
		}
		defer func() { runErr = errors.Join(runErr, removeManviGo()) }()
		env, err := gussetEnv(ctx, *manvi, *dc, *gusset)
		if err != nil {
			return err
		}
		return runSteps(ctx, append([]testStep{manviBinaries(*manvi, manviGo)}, gussetSteps(root, *manvi, manviGo, env)...), true, os.Stderr, execTestStep)
	case "qualify":
		return command(root, "go", append([]string{"run", "./cmd/qualify"}, f.Args()...)...)
	case "qualify-linux":
		return runQualifyLinux(ctx, root, f.Args())
	case "qualify-guided":
		return command(root, "go", append([]string{"run", "./cmd/qualify", "--guided-campaign", "--interactive"}, f.Args()...)...)
	default:
		return fmt.Errorf("unknown command %q", action)
	}
}

// testStep is one command `dev test` or `dev lint` runs; env is added after
// runCommand's CGO_ENABLED=0, so it wins. id names the step in output and in
// needs, which lists the steps that must pass before this one starts. name
// picks the lane: see stepLane. When run is non-nil, execTestStep calls it
// instead of spawning name directly. limit, if set, bounds the whole step. beat
// marks a `go test -json` step whose events are turned back into text, and is
// how long it may be quiet before it says what is running: see runGoTest.
type testStep struct {
	id        string
	dir, name string
	args, env []string
	needs     []string
	run       func(context.Context, io.Writer) error

	limit, beat time.Duration
}

// lintSteps is the shared Go and Rust formatting and static-analysis plan run
// by both `dev lint` and `dev test`.
func lintSteps(root string) []testStep {
	desktopDir := filepath.Join(root, "desktop")
	desktopManifest := filepath.Join(desktopDir, "Cargo.toml")
	return []testStep{
		{
			id:   "go-fmt",
			dir:  root,
			name: "go",
			args: []string{"gofmt", "-l"},
			run: func(ctx context.Context, w io.Writer) error {
				paths, err := discoverGoFiles(ctx, root)
				if err != nil {
					return fmt.Errorf("gofmt: discover Go files: %w", err)
				}
				return checkGofmt(ctx, root, paths, w)
			},
		},
		{id: "go-vet", dir: root, name: "go", args: []string{"vet", "./..."}},
		{id: "cargo-desktop-fmt", dir: desktopDir, name: "cargo", args: []string{"fmt", "--manifest-path", desktopManifest, "--check"}},
		{id: "cargo-desktop-clippy", dir: desktopDir, name: "cargo", args: []string{"clippy", "--manifest-path", desktopManifest, "--locked", "--workspace", "--all-targets", "--", "-D", "warnings"}},
	}
}

// testSteps is the plan `dev test` runs: one Go step and one cargo step at a
// time, in the order listed within each, with the Go host build ahead of
// dc-verify. --serial runs it in this order, one step at a time.
//
// cargo-desktop and cargo-desktop-clippy wait for go-jarvis because go-jarvis
// runs cargo itself: the cmd/dev tests build Rust fixtures. Left to overlap,
// that is two cargo jobs at once, and on a host that gates cargo to one slot
// the fixture build waits behind the whole desktop run. manvi-binaries waits
// for it for the same reason, and go-manvi waits for manvi-binaries.
//
// dc-verify's json_contract audits DevCouncil's Go host and fails, by design,
// when there is none, so the host is built from the pinned checkout first and
// named in DEVCOUNCIL_BIN. check-specs reuses that same built host binary to
// validate Jarvis's specs from the repository root. host is outside the
// checkout, which check-pins requires clean. The build needs GOWORK=off
// because Jarvis's go.work encloses .local/upstream without listing
// DevCouncil, and hostEnv (the gusset engine's cgo environment) because gusset
// does not compile without cgo. When hostEnv is non-empty (unix with
// --engine=true), the plan also runs the cgo Gusset race and engine-check
// steps from `dev gusset`.
//
// manviGo is isolateManvi's copy of the Manvi checkout, where Manvi's Go tests
// run because Jarvis's go.work must not enclose them. Its Rust tests are not
// affected and run in the checkout itself.
func testSteps(root, manvi, manviGo, dc, host string, hostEnv []string) []testStep {
	var earlyLint []testStep
	var clippyStep testStep
	for _, s := range lintSteps(root) {
		if s.id == "cargo-desktop-clippy" {
			s.needs = append([]string(nil), "go-jarvis")
			clippyStep = s
			continue
		}
		earlyLint = append(earlyLint, s)
	}
	steps := make([]testStep, 0, len(earlyLint)+8)
	steps = append(steps, earlyLint...)
	steps = append(steps,
		testStep{id: "go-jarvis", dir: root, name: "go", args: []string{"test", "./..."}},
		manviBinaries(manvi, manviGo, "go-jarvis"),
		testStep{id: "go-manvi", dir: filepath.Join(manviGo, "manvi"), name: "go", args: []string{"test", "-json", manviTestTimeout, manviTestCount, "./workflow/...", "./computer/...", "./llm/budget/...", "./session", "./tools", "./llm/replay", "./llm/gemini", "./llm/transport", "./agent", "./serve", "./gussetcheck", "./internal/treefile", "./internal/winpath"}, env: isolatedManviEnv(manvi), needs: []string{"manvi-binaries"}, limit: manviTestLimit, beat: manviTestBeat},
		testStep{id: "go-safefile", dir: filepath.Join(dc, "backend", "go_orchestrator"), name: "go", args: []string{"test", "./safefile"}, env: []string{"GOWORK=off"}},
		testStep{id: "cargo-desktop", dir: filepath.Join(root, "desktop"), name: "cargo", args: []string{"test", "--locked", "--workspace"}, needs: []string{"go-jarvis"}},
		clippyStep,
		testStep{id: "cargo-manvi-native", dir: filepath.Join(manvi, "native"), name: "cargo", args: []string{"test", "--locked", "--workspace"}},
		testStep{id: "devcouncil-host", dir: filepath.Join(dc, "backend", "go_orchestrator"), name: "go", args: []string{"build", "-o", host, "./cmd/devcouncil"}, env: append([]string{"GOWORK=off"}, hostEnv...)},
		testStep{id: "check-specs", dir: root, name: host, args: []string{"spec", "validate", "--all", "--strict"}, needs: []string{"devcouncil-host"}},
		testStep{id: "cargo-dc-verify", dir: filepath.Join(dc, "rust"), name: "cargo", args: []string{"test", "--locked", "-p", "dc-evidence", "-p", "dc-verify", "-p", "dc-compat"}, env: []string{"DEVCOUNCIL_BIN=" + host}, needs: []string{"devcouncil-host"}},
		testStep{id: "qualify-boundaries", dir: root, name: "go", args: []string{"run", "./cmd/qualify", "--check-boundaries"}},
		testStep{
			id:   "check-build-verification",
			dir:  root,
			name: "go",
			args: []string{"check-build-verification"},
			run: func(_ context.Context, w io.Writer) error {
				if err := checkBuildVerificationFreshness(root); err != nil {
					return err
				}
				_, err := fmt.Fprintln(w, "evidence/build-verification.json matches upstream.lock.json")
				return err
			},
		},
	)
	if len(hostEnv) > 0 {
		cgo := gussetSteps(root, manvi, manviGo, hostEnv)
		cgo[0].needs = []string{"cargo-dc-verify"}
		steps = append(steps, cgo...)
	}
	return steps
}

// manviTestTimeout is the per-package bound Manvi's own CI gives its Go tests.
// go test's default is ten minutes, and ./serve alone took 514 s here beside
// other work.
const manviTestTimeout = "-timeout=20m"

// manviTestCount turns go test's result cache off, as Manvi's own CI does. It
// loses nothing: the isolated checkout has a new path on every run, so a
// result from an earlier one is never reused.
//
// The cache is also work no -timeout covers. With it on, the test binary logs
// every file and variable it looks at, and once the tests have passed cmd/go
// resolves the logged paths again to key the result, printing nothing. ./serve
// logs 2.5 million lines on Linux, and go test spent 13.6 s there between its
// ok line and its end. That is the likely reason, not a proven one, that this
// step was silent for 83 minutes after ./agent on a Windows runner, until the
// CI job's own limit: it was not measured on Windows.
const manviTestCount = "-count=1"

// manviTestLimit bounds a whole step of Manvi's Go tests, because
// manviTestTimeout covers only a test binary that has started: not a compile,
// a link, or what go test does after the tests. It leaves room for a package to
// run into its own timeout and be reported by go test, and is half of the CI
// job's limit, so a wedged step is stopped and reported by dev, not by CI.
const manviTestLimit = 45 * time.Minute

// manviBinariesLimit bounds the cold cargo build ahead of those tests.
const manviBinariesLimit = 20 * time.Minute

// manviTestBeat is how long a step of Manvi's Go tests may be quiet before it
// says what is running.
const manviTestBeat = 2 * time.Minute

// manviBinaries builds the three Rust binaries Manvi's Go tests execute, so
// that a cold compile has its own step and time and is not charged to the first
// test that asks for one. The builds are the ones those tests make themselves
// and that Manvi's CI makes ahead of them, one cargo invocation each: a single
// one naming all three can resolve features differently, and the tests would
// then compile again.
func manviBinaries(manvi, manviGo string, needs ...string) testStep {
	builds := [][]string{
		{"build", "-p", "dc-store", "--bin", "dcstore"},
		{"build", "-p", "dc-verify", "--bin", "dcverify"},
		{"build", "-p", "dc-grep", "--bin", "dcgrep"},
	}
	step := testStep{id: "manvi-binaries", dir: filepath.Join(manviGo, "crates"), name: "cargo", args: []string{"build", "--bin", "dcstore", "--bin", "dcverify", "--bin", "dcgrep"}, env: isolatedManviEnv(manvi), needs: needs, limit: manviBinariesLimit}
	step.run = func(ctx context.Context, w io.Writer) error {
		for _, args := range builds {
			if err := execTestStep(ctx, testStep{dir: step.dir, name: step.name, args: args, env: step.env}, w); err != nil {
				return fmt.Errorf("cargo %s: %w", strings.Join(args, " "), err)
			}
		}
		return nil
	}
	return step
}

// gussetSteps is the engine's test leg, run by `dev gusset` and, where the
// engine is linked, at the end of `dev test`: the race detector over the
// packages that call the engine, Manvi's own engine tests, and gusset-check.
func gussetSteps(root, manvi, manviGo string, hostEnv []string) []testStep {
	env := append([]string(nil), hostEnv...)
	return []testStep{
		{id: "gusset-jarvis-race", dir: root, name: "go", args: []string{"test", "-race", "-count=1", "./cmd/jarvis", "./internal/app", "./internal/llmrouter", "./internal/mcpserver", "./internal/memory", "./internal/safety", "./internal/voice"}, env: env},
		{id: "gusset-manvi", dir: filepath.Join(manviGo, "manvi"), name: "go", args: []string{"test", "-json", manviTestTimeout, manviTestCount, "./gussetcheck", "./serve"}, env: append(isolatedManviEnv(manvi), hostEnv...), limit: manviTestLimit, beat: manviTestBeat},
		{id: "gusset-check", dir: root, name: "go", args: []string{"run", "./cmd/jarvis", "gusset-check"}, env: env},
	}
}

func copyBinary(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("binary source must be regular")
	}
	if target, err := os.Lstat(dst); err == nil {
		if !target.Mode().IsRegular() || os.SameFile(info, target) {
			return errors.New("binary destination must be a different regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return errors.New("binary source changed during open")
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".jarvis-binary-*")
	if err != nil {
		return err
	}
	defer func() { _ = out.Close(); _ = os.Remove(out.Name()) }()
	if err := out.Chmod(0755); err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, info.Size()+1))
	if err != nil {
		return err
	}
	if n != info.Size() {
		return errors.New("binary source size changed during copy")
	}
	if err = out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(out.Name(), dst)
}
