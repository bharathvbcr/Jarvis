package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFixture(t *testing.T, root, path string, data []byte) {
	t.Helper()
	path = filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func sourceRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("test source unavailable")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
}

func packageFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, path := range []string{"README.md", "REPORT.md", "LICENSE", "LICENSE-MIT", "LICENSE-APACHE", "NOTICE", "go.mod", "go.sum", "upstream.lock.json", "cmd/dev/main.go", "internal/app/app.go", "examples/balance.json", "profiles/north.json", "policies/jarvis-bank.json", "policies/vani.json", "overlays/south-balance.json", "scenarios/balance.contract.json", "docs/IMPLEMENTATION.md", "tests/native-platform/test.go", "desktop/.cargo/config.toml", "desktop/crates/bank-demo/Cargo.toml", "desktop/crates/workbench/Cargo.toml", "desktop/crates/desktop-ui/Cargo.toml", "desktop/crates/desktop-ui/src/lib.rs", "desktop/packaging/macos/Info.plist", "desktop/Cargo.toml", "desktop/Cargo.lock", "desktop/README.md", "desktop/WORKBENCH.md", "build/upstream/Manvi.bundle", "build/upstream/DevCouncil.bundle", "evidence/report.json", "evidence/examples/reviewed/frame.png", "evidence/private/secret.json", "evidence/unreviewed/frame.png"} {
		writeFixture(t, root, path, []byte(path))
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	for _, name := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		writeFixture(t, root, "build/"+name+suffix, []byte(name))
	}
	if runtime.GOOS == "darwin" {
		for _, path := range []string{"build/JarvisWorkbench.app/Contents/Info.plist", "build/JarvisWorkbench.app/Contents/MacOS/jarvis-workbench"} {
			writeFixture(t, root, path, []byte(path))
		}
	}
	return root
}

func TestPackageIncludesCuratedEvidenceAndCompleteRustWorkspace(t *testing.T) {
	root := packageFixture(t)
	writeFixture(t, root, "tests/native-platform/local/private-vm/disk.img", []byte("private guest state"))
	if err := packageBuild(root, ""); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.OpenReader(filepath.Join(root, "build", "jarvis-"+runtime.GOOS+"-"+runtime.GOARCH+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	entries := map[string][]byte{}
	for _, file := range reader.File {
		in, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(in)
		closeErr := in.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		entries[file.Name] = data
	}
	required := []string{
		"LICENSE",
		"LICENSE-MIT",
		"LICENSE-APACHE",
		"NOTICE",
		"go.sum",
		"policies/jarvis-bank.json",
		"policies/vani.json",
		"overlays/south-balance.json",
		"desktop/.cargo/config.toml",
		"evidence/report.json",
		"evidence/examples/reviewed/frame.png",
		"desktop/Cargo.toml",
		"desktop/Cargo.lock",
		"desktop/crates/desktop-ui/Cargo.toml",
		"desktop/crates/desktop-ui/src/lib.rs",
	}
	for _, path := range required {
		if _, ok := entries[path]; !ok {
			t.Errorf("required package entry missing: %s", path)
		}
	}
	for path := range entries {
		if strings.HasPrefix(path, "tests/native-platform/local/") || strings.HasPrefix(path, "evidence/private/") || strings.HasPrefix(path, "evidence/unreviewed/") {
			t.Errorf("unselected evidence packaged: %s", path)
		}
	}
	var manifest []packageFile
	if err := json.Unmarshal(entries["artifact-manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest) != len(entries)-1 {
		t.Fatal("manifest inventory does not match ZIP")
	}
	manifestByPath := map[string]packageFile{}
	for _, item := range manifest {
		data, ok := entries[item.Path]
		sum := sha256.Sum256(data)
		if !ok || int64(len(data)) != item.Bytes || hex.EncodeToString(sum[:]) != item.SHA256 {
			t.Fatalf("manifest mismatch: %+v", item)
		}
		if _, dup := manifestByPath[item.Path]; dup {
			t.Fatalf("duplicate manifest entry: %s", item.Path)
		}
		manifestByPath[item.Path] = item
	}
	for _, path := range required {
		if _, ok := manifestByPath[path]; !ok {
			t.Errorf("required package entry missing from manifest: %s", path)
		}
	}
}

func TestCopyBinaryRefusesSymlinkAndLeavesTargetUnchanged(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	dst := filepath.Join(root, "destination")
	writeFixture(t, root, "source", []byte("new binary"))
	writeFixture(t, root, "target", []byte("preserve me"))
	if err := os.Symlink(target, dst); err != nil {
		t.Fatal(err)
	}
	if err := copyBinary(src, dst); err == nil {
		t.Error("symlink destination accepted")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "preserve me" {
		t.Fatalf("symlink target overwritten: %q %v", data, err)
	}
}

func TestPackageDoesNotReplaceDestinationCreatedDuringAssembly(t *testing.T) {
	root := packageFixture(t)
	writeFixture(t, root, "cmd/large-fixture.data", bytes.Repeat([]byte("large fixture input\n"), 2<<20))
	destination := filepath.Join(root, "build", "jarvis-"+runtime.GOOS+"-"+runtime.GOARCH+".zip")
	done := make(chan error, 1)
	go func() { done <- packageBuild(root, "") }()
	deadline := time.After(5 * time.Second)
	for {
		staged, err := filepath.Glob(filepath.Join(root, "build", ".package-*.zip"))
		if err != nil {
			t.Fatal(err)
		}
		if len(staged) > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("assembly ended before publication test: %v", err)
		case <-deadline:
			t.Fatal("assembly did not stage archive")
		case <-time.After(time.Millisecond):
		}
	}
	if err := os.WriteFile(destination, []byte("concurrent reservation"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Error("package replaced a destination created during assembly")
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "concurrent reservation" {
		t.Fatal("concurrent destination was overwritten")
	}
}

// bootstrapFixture lays out a copy of cmd/dev with three fixture upstreams,
// each committed once and bundled under build/upstream, and a lock pinning
// them. repos names each upstream's source repository, so a test can commit
// to it and re-pin.
func bootstrapFixture(t *testing.T, ctx context.Context) (root string, mod []byte, pins lock, repos map[string]string) {
	t.Helper()
	root = t.TempDir()
	original := sourceRoot(t)
	files, err := os.ReadDir(filepath.Join(original, "cmd/dev"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".go") && !strings.HasSuffix(file.Name(), "_test.go") {
			raw, err := os.ReadFile(filepath.Join(original, "cmd/dev", file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			writeFixture(t, root, "cmd/dev/"+file.Name(), raw)
		}
	}
	mod, err = os.ReadFile(filepath.Join(original, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	pins = lock{SchemaVersion: 1}
	repos = map[string]string{}
	// Dependency order: each upstream pins the ones before it, and check-pins
	// requires those pins to agree with the lock.
	for _, item := range []struct {
		name string
		pin  *source
	}{{"gusset", &pins.Gusset}, {"DevCouncil", &pins.DevCouncil}, {"Manvi", &pins.Manvi}} {
		repo := t.TempDir()
		repos[item.name] = repo
		switch item.name {
		case "Manvi":
			writeFixture(t, repo, "manvi/go.mod", []byte("module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.26.6\n"))
			writeFixture(t, repo, "scripts/module-pins.txt", []byte(
				"DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t"+pins.DevCouncil.Revision+
					"\ngusset\thttps://github.com/bharathvbcr/gusset.git\t"+pins.Gusset.Revision+"\n"))
		case "DevCouncil":
			writeFixture(t, repo, ".github/actions/setup-gusset/action.yml", []byte("        ref: "+pins.Gusset.Revision+"\n"))
		default:
			writeFixture(t, repo, "README.md", []byte("fixture"))
		}
		if _, err := git(ctx, repo, "init", "-b", "main"); err != nil {
			t.Fatal(err)
		}
		*item.pin = source{URL: "https://github.com/bharathvbcr/" + item.name + ".git", Revision: commitAndBundle(t, ctx, root, item.name, repo)}
	}
	writeBootstrapLock(t, root, mod, pins)
	return root, mod, pins, repos
}

// commitAndBundle commits everything in repo and replaces the bundle the
// offline bootstrap clones and fetches name from. It returns the new revision.
func commitAndBundle(t *testing.T, ctx context.Context, root, name, repo string) string {
	t.Helper()
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=Bootstrap test", "-c", "user.email=bootstrap@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture"}} {
		if _, err := git(ctx, repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	revision, err := git(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "build", "upstream", name+".bundle")
	if err := os.MkdirAll(filepath.Dir(bundle), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bundle); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "bundle", "create", bundle, "HEAD"); err != nil {
		t.Fatal(err)
	}
	return revision
}

// writeBootstrapLock writes upstream.lock.json and a go.mod naming the same
// Manvi revision. Copying the product's go.mod verbatim would leave the pair
// inconsistent and check-pins would rightly refuse to bootstrap it.
func writeBootstrapLock(t *testing.T, root string, mod []byte, pins lock) {
	t.Helper()
	const manviModule = "github.com/bharathvbcr/Manvi/manvi"
	version := "v0.0.0-00010101000000-" + pins.Manvi.Revision[:12]
	lines := strings.Split(string(mod), "\n")
	rewritten := 0
	for i, line := range lines {
		fields := strings.Fields(line)
		switch {
		// A single-line require, as go.mod had while Manvi was its only one.
		case len(fields) >= 3 && fields[0] == "require" && fields[1] == manviModule:
			lines[i] = "require " + manviModule + " " + version
			rewritten++
		// Inside a require block, which go mod tidy writes once there is more
		// than one direct requirement (DevCouncil joined Manvi there).
		case len(fields) >= 2 && fields[0] == manviModule:
			lines[i] = "\t" + manviModule + " " + version
			rewritten++
		}
	}
	// A go.mod whose Manvi line was not found would keep the product's
	// revision, and check-pins would refuse the fixture for a reason that has
	// nothing to do with the test.
	if rewritten != 1 {
		t.Fatalf("go.mod names %s on %d lines, want exactly 1", manviModule, rewritten)
	}
	writeFixture(t, root, "go.mod", []byte(strings.Join(lines, "\n")))
	raw, err := json.Marshal(pins)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "upstream.lock.json", raw)
}

func runBootstrap(ctx context.Context, root string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/dev", "bootstrap")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
	return cmd.CombinedOutput()
}

func TestBootstrapRunsOfflineWithoutWorkspaceOrUpstreamModules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root, _, pins, _ := bootstrapFixture(t, ctx)
	output, err := runBootstrap(ctx, root)
	if err != nil {
		t.Fatalf("fresh offline bootstrap failed: %v\n%s", err, output)
	}
	work, err := os.ReadFile(filepath.Join(root, "go.work"))
	if err != nil || !bytes.Contains(work, []byte(filepath.Join(root, ".local", "upstream", "Manvi", "manvi"))) {
		t.Fatalf("workspace missing or wrong: %q %v", work, err)
	}
	for _, item := range []struct {
		name string
		pin  source
	}{{"Manvi", pins.Manvi}, {"DevCouncil", pins.DevCouncil}, {"gusset", pins.Gusset}} {
		head, err := git(ctx, filepath.Join(root, ".local", "upstream", item.name), "rev-parse", "HEAD")
		if err != nil || head != item.pin.Revision {
			t.Fatalf("wrong restored pin %s: %s %v", item.name, head, err)
		}
	}
}

// A lock bumped after the first bootstrap must move the existing checkout to
// the new pin. bootstrap used to skip every checkout that existed, so the
// checkout stayed on the old revision and check-pins refused it from then on:
// .local/upstream/Manvi sat at 5f2eb796 through two Manvi pin bumps.
func TestBootstrapAdvancesAnExistingCheckoutToABumpedPin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root, mod, pins, repos := bootstrapFixture(t, ctx)
	if output, err := runBootstrap(ctx, root); err != nil {
		t.Fatalf("fresh offline bootstrap failed: %v\n%s", err, output)
	}
	checkout := filepath.Join(root, ".local", "upstream", "Manvi")
	old := pins.Manvi.Revision
	writeFixture(t, repos["Manvi"], "CHANGELOG.md", []byte("next\n"))
	pins.Manvi.Revision = commitAndBundle(t, ctx, root, "Manvi", repos["Manvi"])
	writeBootstrapLock(t, root, mod, pins)
	if output, err := runBootstrap(ctx, root); err != nil {
		t.Fatalf("bootstrap after a pin bump failed: %v\n%s", err, output)
	}
	if head, err := git(ctx, checkout, "rev-parse", "HEAD"); err != nil || head != pins.Manvi.Revision {
		t.Fatalf("existing checkout not moved to the bumped pin: at %s (was %s, pin %s) %v", head, old, pins.Manvi.Revision, err)
	}

	// A checkout with work in it is refused and left where it is: moving it
	// would carry or discard changes the pin does not contain.
	writeFixture(t, checkout, "local-note.txt", []byte("work in progress"))
	at := pins.Manvi.Revision
	writeFixture(t, repos["Manvi"], "CHANGELOG.md", []byte("after\n"))
	pins.Manvi.Revision = commitAndBundle(t, ctx, root, "Manvi", repos["Manvi"])
	writeBootstrapLock(t, root, mod, pins)
	output, err := runBootstrap(ctx, root)
	if err == nil || !bytes.Contains(output, []byte("local changes")) {
		t.Fatalf("bootstrap moved or accepted a dirty checkout: %v\n%s", err, output)
	}
	if head, err := git(ctx, checkout, "rev-parse", "HEAD"); err != nil || head != at {
		t.Fatalf("dirty checkout moved: at %s, want %s %v", head, at, err)
	}
	if err := os.Remove(filepath.Join(checkout, "local-note.txt")); err != nil {
		t.Fatal(err)
	}

	// A checkout on a branch is a working tree, not one bootstrap cloned, and
	// is left alone even when clean and behind the pin.
	if _, err := git(ctx, checkout, "switch", "--quiet", "-c", "local-work"); err != nil {
		t.Fatal(err)
	}
	output, err = runBootstrap(ctx, root)
	if err == nil || !bytes.Contains(output, []byte("is on branch local-work")) {
		t.Fatalf("bootstrap moved a checkout that is on a branch: %v\n%s", err, output)
	}
	if head, err := git(ctx, checkout, "rev-parse", "HEAD"); err != nil || head != at {
		t.Fatalf("branch checkout moved: at %s, want %s %v", head, at, err)
	}
	if _, err := git(ctx, checkout, "checkout", "--quiet", "--detach"); err != nil {
		t.Fatal(err)
	}

	// A pin that does not contain the checkout's HEAD is refused: moving there
	// could orphan a commit made in the checkout, and a lock moved backwards
	// is a mistake to report, not an instruction to follow.
	pins.Manvi.Revision = old
	writeBootstrapLock(t, root, mod, pins)
	output, err = runBootstrap(ctx, root)
	if err == nil || !bytes.Contains(output, []byte("does not contain")) {
		t.Fatalf("bootstrap moved a checkout to a pin that does not contain its HEAD: %v\n%s", err, output)
	}
	if head, err := git(ctx, checkout, "rev-parse", "HEAD"); err != nil || head != at {
		t.Fatalf("checkout moved backwards: at %s, want %s %v", head, at, err)
	}
}

// fixtureBuildTimeout bounds a build of the Rust fixtures. They compile in
// about a second, but cargo can wait in a host's build-slot queue first, and
// that wait counts against any bound set here: a 295s wait at load 58 failed
// this test under its old fixed 45s without the code being wrong. So the bound
// is what the package's own timeout leaves, less a margin to report a failure
// in, and never tighter than the 45s it had. Past the package timeout the
// test is still red; that is host contention, not a defect in the build.
func fixtureBuildTimeout(remaining time.Duration, hasDeadline bool) time.Duration {
	const margin, floor, fallback = 15 * time.Second, 45 * time.Second, 10 * time.Minute
	if !hasDeadline {
		return fallback
	}
	return max(remaining-margin, floor)
}

func TestFixtureBuildTimeoutLeavesRoomForAHostBuildQueue(t *testing.T) {
	for _, c := range []struct {
		name      string
		remaining time.Duration
		has       bool
		want      time.Duration
	}{
		{"default go test timeout", 10 * time.Minute, true, 10*time.Minute - 15*time.Second},
		{"a recorded 295s queue wait fits", 10 * time.Minute, true, 585 * time.Second},
		{"never tighter than the old bound", 20 * time.Second, true, 45 * time.Second},
		{"no timeout set", 0, false, 10 * time.Minute},
	} {
		if got := fixtureBuildTimeout(c.remaining, c.has); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if fixtureBuildTimeout(10*time.Minute, true) < 295*time.Second+10*time.Second {
		t.Error("the bound would not survive the 295s queue wait this test was recorded failing on")
	}
}

func TestBuildFindsBinariesWithInheritedCargoTargetDirectory(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("Cargo unavailable; Rust build integration not exercised")
	}
	root := t.TempDir()
	original := sourceRoot(t)
	files, err := os.ReadDir(filepath.Join(original, "cmd/dev"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".go") && !strings.HasSuffix(file.Name(), "_test.go") {
			raw, err := os.ReadFile(filepath.Join(original, "cmd/dev", file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			writeFixture(t, root, "cmd/dev/"+file.Name(), raw)
		}
	}
	writeFixture(t, root, "go.mod", []byte("module github.com/bharathvbcr/Jarvis\n\ngo 1.26.6\n"))
	writeFixture(t, root, "cmd/jarvis/main.go", []byte("package main\nfunc main() {}\n"))
	writeFixture(t, root, "desktop/packaging/macos/Info.plist", []byte("<plist/>"))
	manvi, dc := filepath.Join(root, "Manvi"), filepath.Join(root, "DevCouncil")
	writeFixture(t, manvi, "manvi/go.mod", []byte("module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.26.6\n"))
	remaining, hasDeadline := time.Duration(0), false
	if d, ok := t.Deadline(); ok {
		remaining, hasDeadline = time.Until(d), true
	}
	ctx, cancel := context.WithTimeout(context.Background(), fixtureBuildTimeout(remaining, hasDeadline))
	defer cancel()
	for _, item := range []struct {
		dir, name string
		bins      []string
	}{{filepath.Join(manvi, "native"), "native-fixture", []string{"manvi-desktop"}}, {filepath.Join(root, "desktop"), "desktop-fixture", []string{"jarvis-bank", "jarvis-workbench"}}, {filepath.Join(dc, "rust"), "dc-verify", []string{"dcverify"}}} {
		manifest := "[package]\nname = \"" + item.name + "\"\nversion = \"0.1.0\"\nedition = \"2024\"\n[workspace]\n"
		for _, bin := range item.bins {
			manifest += "[[bin]]\nname = \"" + bin + "\"\npath = \"src/" + bin + ".rs\"\n"
			writeFixture(t, item.dir, "src/"+bin+".rs", []byte("fn main() {}\n"))
		}
		writeFixture(t, item.dir, "Cargo.toml", []byte(manifest))
		cmd := exec.CommandContext(ctx, "cargo", "generate-lockfile", "--offline")
		cmd.Dir = item.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture Cargo.lock: %v\n%s", err, out)
		}
	}
	// --engine=false: the fixture has no gusset checkout and a stub host.
	// No unit test covers the linked build: it needs real Manvi, DevCouncil
	// and gusset checkouts and a Rust toolchain. `dev build` proves it on
	// every run instead, by running the built host's gusset-check and failing
	// the build if it does not pass.
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/dev", "build", "--engine=false", "--manvi", manvi, "--devcouncil", dc)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CARGO_NET_OFFLINE=true", "CARGO_TARGET_DIR="+filepath.Join(root, "redirected-target"))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build lost Cargo artifacts with inherited target directory: %v\n%s", err, output)
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	for _, bin := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		info, err := os.Stat(filepath.Join(root, "build", bin+suffix))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			t.Fatalf("missing built fixture %s: %v", bin, err)
		}
	}
}

// The Go host builds Manvi from go.mod while the native workspace builds from
// the pinned checkout. Nothing compared the two, so they drifted onto different
// revisions and shipped a Go host and a Rust broker from different sources in
// one artifact. check-pins must refuse that.
func TestCheckPinsRefusesAGoModuleThatDisagreesWithThePin(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	pinned := "4818dc2081a53240eb8f4bde48026ad8d704e351"
	write := func(version string) {
		if err := os.WriteFile("go.mod", []byte(
			"module example.com/host\n\ngo 1.26.6\n\nrequire github.com/bharathvbcr/Manvi/manvi "+version+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pin := source{URL: "https://github.com/bharathvbcr/Manvi.git", Revision: pinned}

	write("v0.0.0-20260910143105-adeb253a76f2")
	err = checkGoModuleMatchesPin(context.Background(), dir, pin)
	if err == nil {
		t.Fatal("divergent go.mod accepted")
	}
	if !strings.Contains(err.Error(), "adeb253a76f2") || !strings.Contains(err.Error(), pinned) {
		t.Fatalf("error should name both revisions: %v", err)
	}

	write("v0.0.0-20260910143105-" + pinned[:12])
	if err := checkGoModuleMatchesPin(context.Background(), dir, pin); err != nil {
		t.Fatalf("matching pseudo-version rejected: %v", err)
	}

	if err := os.WriteFile("go.mod", []byte("module example.com/host\n\ngo 1.26.6\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkGoModuleMatchesPin(context.Background(), dir, pin); err == nil {
		t.Fatal("go.mod without the module accepted")
	}
}

func TestPackageVersionedArchiveAndDetachedSHA256(t *testing.T) {
	root := packageFixture(t)
	version := "v0.3.0"
	if err := packageBuild(root, version); err != nil {
		t.Fatal(err)
	}
	archiveName := "jarvis-" + version + "-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip"
	archivePath := filepath.Join(root, "build", archiveName)
	shaPath := archivePath + ".sha256"

	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("versioned archive missing: %v", err)
	}
	wantSum := sha256.Sum256(archiveBytes)
	wantLine := hex.EncodeToString(wantSum[:]) + "  " + archiveName + "\n"

	gotSHA, err := os.ReadFile(shaPath)
	if err != nil {
		t.Fatalf("detached .sha256 missing: %v", err)
	}
	if string(gotSHA) != wantLine {
		t.Fatalf("detached .sha256 mismatch:\ngot:  %q\nwant: %q", string(gotSHA), wantLine)
	}

	unversionedPath := filepath.Join(root, "build", "jarvis-"+runtime.GOOS+"-"+runtime.GOARCH+".zip")
	if _, err := os.Stat(unversionedPath); !os.IsNotExist(err) {
		t.Fatalf("unversioned archive should not exist when --version is set: %v", err)
	}

	for _, bad := range []string{"0.3.0", "../v0.3.0", "v0.3.0;rm -rf /", "v0.3"} {
		if err := packageBuild(root, bad); err == nil {
			t.Errorf("invalid version %q accepted by packageBuild", bad)
		}
	}
}

func TestBundleMacAppStampsReleaseVersion(t *testing.T) {
	plistTemplate, err := os.ReadFile(filepath.Join(sourceRoot(t), "desktop", "packaging", "macos", "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("stamps release version", func(t *testing.T) {
		root := t.TempDir()
		writeFixture(t, root, "build/jarvis-workbench", []byte("workbench-bin"))
		writeFixture(t, root, "desktop/packaging/macos/Info.plist", plistTemplate)

		if err := bundleMacApp(root, "v0.3.0-rc.1"); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(root, "build", "JarvisWorkbench.app", "Contents", "Info.plist"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), "<key>CFBundleShortVersionString</key><string>0.3.0-rc.1</string>") {
			t.Fatalf("Info.plist did not stamp release version:\n%s", got)
		}
		if strings.Contains(string(got), "<string>0.2.0</string>") {
			t.Fatalf("Info.plist retained hardcoded 0.2.0:\n%s", got)
		}
	})

	t.Run("preserves template when version omitted", func(t *testing.T) {
		root := t.TempDir()
		writeFixture(t, root, "build/jarvis-workbench", []byte("workbench-bin"))
		writeFixture(t, root, "desktop/packaging/macos/Info.plist", plistTemplate)

		if err := bundleMacApp(root, ""); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(root, "build", "JarvisWorkbench.app", "Contents", "Info.plist"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, plistTemplate) {
			t.Fatalf("Info.plist modified when version omitted:\ngot:  %s\nwant: %s", got, plistTemplate)
		}
	})

	t.Run("rejects invalid version or missing key", func(t *testing.T) {
		root := t.TempDir()
		writeFixture(t, root, "build/jarvis-workbench", []byte("workbench-bin"))
		writeFixture(t, root, "desktop/packaging/macos/Info.plist", []byte("<plist><dict/></plist>"))

		if err := bundleMacApp(root, "0.3.0"); err == nil {
			t.Error("invalid version accepted by bundleMacApp")
		}
		if err := bundleMacApp(root, "v0.3.0"); err == nil {
			t.Error("Info.plist missing CFBundleShortVersionString accepted when version set")
		}
	})
}

func TestWriteBuildVerificationRecordsPinsAndFileDigests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	root := t.TempDir()
	pins := lock{
		SchemaVersion: 1,
		Manvi:         source{URL: "https://github.com/bharathvbcr/Manvi.git", Revision: "1111111111111111111111111111111111111111"},
		DevCouncil:    source{URL: "https://github.com/bharathvbcr/DevCouncil.git", Revision: "2222222222222222222222222222222222222222"},
		Gusset:        source{URL: "https://github.com/bharathvbcr/gusset.git", Revision: "3333333333333333333333333333333333333333"},
	}
	rawPins, err := json.MarshalIndent(pins, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "upstream.lock.json", rawPins)

	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"add", "upstream.lock.json"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "initial"},
	} {
		if _, err := git(ctx, root, args...); err != nil {
			t.Fatal(err)
		}
	}
	wantCommit, err := git(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	expectedContents := map[string][]byte{
		"upstream.lock.json": rawPins,
	}
	for _, bin := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		rel := "build/" + bin + suffix
		data := []byte("binary:" + bin)
		writeFixture(t, root, rel, data)
		expectedContents[rel] = data
	}
	for _, bundle := range []string{"Manvi.bundle", "DevCouncil.bundle", "gusset.bundle"} {
		rel := "build/upstream/" + bundle
		data := []byte("bundle:" + bundle)
		writeFixture(t, root, rel, data)
		expectedContents[rel] = data
	}

	if err := writeBuildVerification(ctx, root, "build/upstream", "v0.3.0", ""); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(root, "build", "build-verification-"+runtime.GOOS+"-"+runtime.GOARCH+".json")
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("build verification manifest missing: %v", err)
	}
	var got buildVerification
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("invalid build verification JSON: %v", err)
	}
	if got.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", got.SchemaVersion)
	}
	if got.ReleaseVersion != "v0.3.0" {
		t.Errorf("release_version = %q, want %q", got.ReleaseVersion, "v0.3.0")
	}
	if _, err := time.Parse("2006-01-02", got.RecordedDate); err != nil {
		t.Errorf("recorded_date %q not YYYY-MM-DD: %v", got.RecordedDate, err)
	}
	if got.Platform != runtime.GOOS+"/"+runtime.GOARCH {
		t.Errorf("platform = %q, want %q", got.Platform, runtime.GOOS+"/"+runtime.GOARCH)
	}
	if got.JarvisSourceRevision != wantCommit {
		t.Errorf("jarvis_source_revision = %q, want %q", got.JarvisSourceRevision, wantCommit)
	}
	if got.Upstream.Manvi != pins.Manvi.Revision || got.Upstream.DevCouncil != pins.DevCouncil.Revision || got.Upstream.Gusset != pins.Gusset.Revision {
		t.Errorf("upstream pins mismatch: got %+v", got.Upstream)
	}
	if len(got.Files) != len(expectedContents) {
		t.Fatalf("file count = %d, want %d", len(got.Files), len(expectedContents))
	}
	for _, f := range got.Files {
		data, ok := expectedContents[f.Path]
		if !ok {
			t.Errorf("unexpected file in manifest: %s", f.Path)
			continue
		}
		sum := sha256.Sum256(data)
		if f.SHA256 != hex.EncodeToString(sum[:]) || f.Bytes != int64(len(data)) {
			t.Errorf("digest mismatch for %s: got %+v", f.Path, f)
		}
	}

	shaPath := outPath + ".sha256"
	gotSHA, err := os.ReadFile(shaPath)
	if err != nil {
		t.Fatalf("detached manifest checksum missing: %v", err)
	}
	wantSum := sha256.Sum256(raw)
	wantSHALine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(wantSum[:]), filepath.Base(outPath))
	if string(gotSHA) != wantSHALine {
		t.Errorf("detached manifest checksum = %q, want %q", string(gotSHA), wantSHALine)
	}

	// Local reruns overwrite both the manifest and its detached checksum cleanly.
	if err := writeBuildVerification(ctx, root, "build/upstream", "v0.3.1", ""); err != nil {
		t.Fatalf("rerun writeBuildVerification failed: %v", err)
	}
	rerunRaw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("rerun manifest missing: %v", err)
	}
	rerunSHA, err := os.ReadFile(shaPath)
	if err != nil {
		t.Fatalf("rerun detached manifest checksum missing: %v", err)
	}
	rerunSum := sha256.Sum256(rerunRaw)
	wantRerunSHALine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(rerunSum[:]), filepath.Base(outPath))
	if string(rerunSHA) != wantRerunSHALine {
		t.Errorf("rerun detached manifest checksum = %q, want %q", string(rerunSHA), wantRerunSHALine)
	}

	// Unversioned invocations do not emit a detached .sha256 file.
	unversionedOut := filepath.Join(root, "build", "unversioned-verification.json")
	if err := writeBuildVerification(ctx, root, "build/upstream", "", unversionedOut); err != nil {
		t.Fatalf("unversioned writeBuildVerification failed: %v", err)
	}
	if _, err := os.Stat(unversionedOut); err != nil {
		t.Fatalf("unversioned manifest missing: %v", err)
	}
	if _, err := os.Stat(unversionedOut + ".sha256"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected no detached checksum when version is empty, stat err = %v", err)
	}
}
