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
func run() error {
	if len(os.Args) < 2 {
		return errors.New("commands: bootstrap, workspace, build, lint, test, audit, pre-commit, gusset, qualify, check-pins, check-specs, bundle-sources, package, release-evidence")
	}
	action := os.Args[1]
	f := flag.NewFlagSet(action, flag.ContinueOnError)
	manvi := f.String("manvi", os.Getenv("JARVIS_MANVI_SOURCE"), "Manvi checkout root")
	dc := f.String("devcouncil", os.Getenv("JARVIS_DEVCOUNCIL_SOURCE"), "DevCouncil checkout root")
	gusset := f.String("gusset", os.Getenv("JARVIS_GUSSET_SOURCE"), "gusset checkout root (default: next to the Manvi checkout, where Manvi's go.mod replace looks)")
	release := f.Bool("release", false, "optimized Rust build")
	engine := f.Bool("engine", runtime.GOOS == "linux" || runtime.GOOS == "darwin", "build: link the Gusset engine into the jarvis host, so policy decisions run on it (unix only)")
	bundles := f.String("bundles", "build/upstream", "directory containing portable upstream Git bundles")
	serial := f.Bool("serial", false, "test: run the steps one at a time in plan order, instead of one Go and one Rust step at once")
	version := f.String("version", "", "release version (e.g. v0.3.0) for Info.plist stamping, versioned package archives, and release evidence")
	out := f.String("out", "", "release-evidence: output path for build verification JSON (default: build/build-verification-<GOOS>-<GOARCH>.json)")
	manifest := f.String("manifest", "", "pin-parity: optional path to active DevCouncil release-train.json manifest")
	localWorkspace := f.String("local-workspace", "", "pin-parity: optional parent directory containing sibling upstream checkouts")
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
		dcargs := append(append([]string(nil), flags...), "-p", "dc-verify", "--target-dir", filepath.Join(ws.devCouncil, "target"))
		if err := command(ws.devCouncil, "cargo", dcargs...); err != nil {
			return err
		}
		suffix := ""
		if runtime.GOOS == "windows" {
			suffix = ".exe"
		}
		for name, path := range map[string]string{"manvi-desktop": filepath.Join(ws.manviNative, "target", flavor, "manvi-desktop"+suffix), "dcverify": filepath.Join(ws.devCouncil, "target", flavor, "dcverify"+suffix), "jarvis-bank": filepath.Join(ws.desktop, "target", flavor, "jarvis-bank"+suffix), "jarvis-workbench": filepath.Join(ws.desktop, "target", flavor, "jarvis-workbench"+suffix)} {
			if err := copyBinary(path, filepath.Join(root, "build", name+suffix)); err != nil {
				return err
			}
		}
		// The host links the Gusset engine on unix, so the Manvi policy gates
		// it runs decide through it; gusset is unix-only, so Windows stays
		// cgo-off and decides with fnmatch. The binary proves the link and
		// the I2 panic firewall before the build counts.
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
		return runSteps(ctx, testSteps(root, *manvi, *dc, host, hostEnv), *serial, os.Stderr, execTestStep)
	case "audit":
		return runAudit(ctx, root, *manvi, *dc, command)
	case "gusset":
		// The engine's test leg: `dev build` links the engine into the host
		// and runs its gusset-check; this runs the race detector over the
		// packages that call it, against the same cgo environment.
		if err := workspace(); err != nil {
			return err
		}
		// Not refused on a mismatch — a developer runs this against working
		// checkouts — but never silent: the proof names what it ran against.
		reportRevisions(ctx, *manvi, *dc, *gusset)
		env, err := gussetEnv(ctx, *manvi, *dc, *gusset)
		if err != nil {
			return err
		}
		for _, step := range []struct {
			dir  string
			args []string
		}{
			{root, []string{"test", "-race", "-count=1", "./cmd/jarvis", "./internal/app"}},
			{filepath.Join(*manvi, "manvi"), []string{"test", "-count=1", "./gussetcheck", "./serve"}},
			{root, []string{"run", "./cmd/jarvis", "gusset-check"}},
		} {
			if err := commandEnv(env, step.dir, "go", step.args...); err != nil {
				return err
			}
		}
		return nil
	case "qualify":
		return command(root, "go", append([]string{"run", "./cmd/qualify"}, f.Args()...)...)
	default:
		return fmt.Errorf("unknown command %q", action)
	}
}

// testStep is one command `dev test` or `dev lint` runs; env is added after
// runCommand's CGO_ENABLED=0, so it wins. id names the step in output and in
// needs, which lists the steps that must pass before this one starts. name
// picks the lane: see stepLane. When run is non-nil, execTestStep calls it
// instead of spawning name directly.
type testStep struct {
	id        string
	dir, name string
	args, env []string
	needs     []string
	run       func(context.Context, io.Writer) error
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
// the fixture build waits behind the whole desktop run.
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
func testSteps(root, manvi, dc, host string, hostEnv []string) []testStep {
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
		testStep{id: "go-manvi", dir: filepath.Join(manvi, "manvi"), name: "go", args: []string{"test", "./workflow/...", "./computer/...", "./llm/budget/...", "./session", "./tools", "./llm/replay", "./llm/gemini", "./llm/transport", "./agent", "./serve", "./gussetcheck"}},
		testStep{id: "cargo-desktop", dir: filepath.Join(root, "desktop"), name: "cargo", args: []string{"test", "--locked", "--workspace"}, needs: []string{"go-jarvis"}},
		clippyStep,
		testStep{id: "cargo-manvi-native", dir: filepath.Join(manvi, "native"), name: "cargo", args: []string{"test", "--locked", "--workspace"}},
		testStep{id: "devcouncil-host", dir: filepath.Join(dc, "backend", "go_orchestrator"), name: "go", args: []string{"build", "-o", host, "./cmd/devcouncil"}, env: append([]string{"GOWORK=off"}, hostEnv...)},
		testStep{id: "check-specs", dir: root, name: host, args: []string{"spec", "validate", "--all", "--strict"}, needs: []string{"devcouncil-host"}},
		testStep{id: "cargo-dc-verify", dir: filepath.Join(dc, "rust"), name: "cargo", args: []string{"test", "--locked", "-p", "dc-evidence", "-p", "dc-verify"}, env: []string{"DEVCOUNCIL_BIN=" + host}, needs: []string{"devcouncil-host"}},
		testStep{id: "qualify-boundaries", dir: root, name: "go", args: []string{"run", "./cmd/qualify", "--check-boundaries"}},
	)
	if len(hostEnv) > 0 {
		env := append([]string(nil), hostEnv...)
		steps = append(steps,
			testStep{id: "gusset-jarvis-race", dir: root, name: "go", args: []string{"test", "-race", "-count=1", "./cmd/jarvis", "./internal/app"}, env: env, needs: []string{"cargo-dc-verify"}},
			testStep{id: "gusset-manvi", dir: filepath.Join(manvi, "manvi"), name: "go", args: []string{"test", "-count=1", "./gussetcheck", "./serve"}, env: env},
			testStep{id: "gusset-check", dir: root, name: "go", args: []string{"run", "./cmd/jarvis", "gusset-check"}, env: env},
		)
	}
	return steps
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
