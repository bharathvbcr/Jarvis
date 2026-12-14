package main

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var (
	releaseVersionPattern    = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	plistShortVersionPattern = regexp.MustCompile(`(<key>CFBundleShortVersionString</key>\s*<string>)([^<]*)(</string>)`)
)

func validateReleaseVersion(version string) error {
	if !releaseVersionPattern.MatchString(version) {
		return fmt.Errorf("invalid release version %q: expected vMAJOR.MINOR.PATCH[-prerelease]", version)
	}
	return nil
}

func readPins() (lock, error) {
	return readPinsFrom(".")
}

func readPinsFrom(root string) (lock, error) {
	var pins lock
	raw, err := os.ReadFile(filepath.Join(root, "upstream.lock.json"))
	if err != nil {
		return pins, err
	}
	if err = json.Unmarshal(raw, &pins); err != nil {
		return pins, err
	}
	if pins.SchemaVersion != 1 {
		return pins, errors.New("unsupported source pin schema")
	}
	for _, p := range pins.checkouts("", "", "") {
		if p.pin == (source{}) {
			// Lock files from before the gusset pin was added carry two
			// entries. Say which one is missing rather than "invalid".
			return pins, fmt.Errorf("upstream.lock.json has no %s pin; Manvi's go.mod replaces %s with its sibling checkout, so the lock must pin it", strings.ToLower(p.name), p.name)
		}
		hash, err := hex.DecodeString(p.pin.Revision)
		if err != nil || len(hash) != 20 || !strings.HasPrefix(p.pin.URL, "https://github.com/bharathvbcr/") {
			return pins, fmt.Errorf("invalid %s source revision or origin", p.name)
		}
	}
	return pins, nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// goModuleRevision reports the Manvi commit that go.mod resolves to. The Go
// host builds from this version while the Rust native side builds from the
// pinned checkout, so a divergence silently ships two different Manvi revisions
// in one artifact. Returns the commit for a pseudo-version directly and
// resolves a tagged version against the checkout.
func goModuleRevision(ctx context.Context, manvi string) (string, error) {
	raw, err := os.ReadFile("go.mod")
	if err != nil {
		return "", err
	}
	const module = "github.com/bharathvbcr/Manvi/manvi"
	version := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		// Accept both the single-line "require mod ver" form and a require block.
		if len(fields) >= 3 && fields[0] == "require" {
			fields = fields[1:]
		}
		if len(fields) >= 2 && fields[0] == module {
			version = fields[1]
			break
		}
	}
	if version == "" {
		return "", fmt.Errorf("go.mod does not require %s", module)
	}
	// A pseudo-version ends in -<12 hex digits of the commit>.
	if i := strings.LastIndex(version, "-"); i >= 0 && len(version)-i-1 == 12 {
		if _, err := hex.DecodeString(version[i+1:]); err == nil {
			return version[i+1:], nil
		}
	}
	return git(ctx, manvi, "rev-parse", version+"^{commit}")
}

// checkGoModuleMatchesPin fails when go.mod and upstream.lock.json disagree.
func checkGoModuleMatchesPin(ctx context.Context, manvi string, pin source) error {
	rev, err := goModuleRevision(ctx, manvi)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(pin.Revision, rev) && rev != pin.Revision {
		return fmt.Errorf("go.mod builds Manvi %s but upstream.lock.json pins %s; the Go host and the native workspace would not share a revision", rev, pin.Revision)
	}
	return nil
}

func checkPins(ctx context.Context, manvi, dc, gusset string) error {
	pins, err := readPins()
	if err != nil {
		return err
	}
	for _, p := range pins.checkouts(manvi, dc, gusset) {
		head, err := git(ctx, p.path, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if head != p.pin.Revision {
			return fmt.Errorf("upstream HEAD differs from pin: %s", p.path)
		}
		dirty, err := git(ctx, p.path, "status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			return err
		}
		if dirty != "" {
			return fmt.Errorf("upstream contains changes outside pinned revision: %s", p.path)
		}
	}
	if err := checkUpstreamPinsAgree(manvi, dc, pins); err != nil {
		return err
	}
	return checkGoModuleMatchesPin(ctx, manvi, pins.Manvi)
}

// checkUpstreamPinsAgree requires the upstreams' own pins to name the
// revisions this lock pins. Manvi pins DevCouncil and gusset in
// scripts/module-pins.txt, and DevCouncil pins gusset in its setup-gusset
// action; each was only ever kept in step by hand, so a lock bumped without
// them would build Jarvis against one gusset while Manvi's and DevCouncil's
// CI proved another.
func checkUpstreamPinsAgree(manvi, dc string, pins lock) error {
	raw, err := os.ReadFile(filepath.Join(manvi, "scripts", "module-pins.txt"))
	if err != nil {
		return fmt.Errorf("Manvi module pins: %w", err)
	}
	manviPins := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) == 3 && !strings.HasPrefix(fields[0], "#") {
			manviPins[fields[0]] = fields[2]
		}
	}
	for _, want := range []struct{ name, rev string }{{"DevCouncil", pins.DevCouncil.Revision}, {"gusset", pins.Gusset.Revision}} {
		if got := manviPins[want.name]; got != want.rev {
			return fmt.Errorf("Manvi's scripts/module-pins.txt pins %s at %q, upstream.lock.json at %q", want.name, got, want.rev)
		}
	}
	action, err := os.ReadFile(filepath.Join(dc, ".github", "actions", "setup-gusset", "action.yml"))
	if err != nil {
		return fmt.Errorf("DevCouncil setup-gusset action: %w", err)
	}
	if !strings.Contains(string(action), "ref: "+pins.Gusset.Revision+"\n") {
		return fmt.Errorf("DevCouncil's setup-gusset action does not pin gusset %s, which upstream.lock.json pins", pins.Gusset.Revision)
	}
	return nil
}

func bootstrap(ctx context.Context, manvi, dc, gusset, bundles string) error {
	pins, err := readPins()
	if err != nil {
		return err
	}
	for _, p := range pins.checkouts(manvi, dc, gusset) {
		origin := p.pin.URL
		bundle, err := filepath.Abs(filepath.Join(bundles, p.name+".bundle"))
		if err != nil {
			return err
		}
		if info, err := os.Lstat(bundle); err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("source bundle must be a regular file")
			}
			origin = bundle
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := os.Stat(p.path); err == nil {
			if err := advanceCheckout(ctx, p, origin); err != nil {
				return err
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(p.path), 0700); err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(filepath.Dir(p.path), ".jarvis-source-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if _, err := git(ctx, ".", "clone", "--no-checkout", origin, tmp); err != nil {
			return err
		}
		if _, err := git(ctx, tmp, "checkout", "--detach", p.pin.Revision); err != nil {
			return err
		}
		if _, err := git(ctx, tmp, "remote", "set-url", "origin", p.pin.URL); err != nil {
			return err
		}
		if err := os.Rename(tmp, p.path); err != nil {
			return err
		}
	}
	return checkPins(ctx, manvi, dc, gusset)
}

// advanceCheckout moves an existing upstream checkout to its pin. bootstrap
// used to skip every checkout that existed, so a lock bumped after the first
// bootstrap left the old revision in place and check-pins refused it from then
// on (.local/upstream/Manvi stayed at 5f2eb796 through two pin bumps). Only a
// detached checkout moves, which is what bootstrap's own clones are: a
// checkout on a branch is someone's working tree (--manvi and JARVIS_*_SOURCE
// can name one), and Manvi's fetch-modules.sh refuses to move those too. It
// must be clean, and it only moves forward: its HEAD must be an ancestor of the
// pin, so no commit made in the checkout becomes unreachable and a lock moved
// backwards is reported rather than obeyed.
func advanceCheckout(ctx context.Context, p upstream, origin string) error {
	head, err := git(ctx, p.path, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head == p.pin.Revision {
		return nil
	}
	if branch, err := git(ctx, p.path, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		return fmt.Errorf("upstream %s is on branch %s, not a detached pinned checkout; not moving it from %s to pin %s", p.path, branch, head, p.pin.Revision)
	}
	dirty, err := git(ctx, p.path, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return err
	}
	if dirty != "" {
		return fmt.Errorf("upstream %s has local changes; not moving it from %s to pin %s", p.path, head, p.pin.Revision)
	}
	// A bundle holds the HEAD it was made from; a remote is asked for the
	// pinned commit itself.
	args := []string{"fetch", "--quiet", origin}
	if origin == p.pin.URL {
		args = append(args, p.pin.Revision)
	}
	if _, err := git(ctx, p.path, args...); err != nil {
		return err
	}
	if _, err := git(ctx, p.path, "cat-file", "-e", p.pin.Revision+"^{commit}"); err != nil {
		return fmt.Errorf("pin %s is not in %s after fetching %s: %w", p.pin.Revision, p.path, origin, err)
	}
	if _, err := git(ctx, p.path, "merge-base", "--is-ancestor", head, p.pin.Revision); err != nil {
		return fmt.Errorf("upstream %s is at %s, which pin %s does not contain; move it by hand: %w", p.path, head, p.pin.Revision, err)
	}
	_, err = git(ctx, p.path, "checkout", "--quiet", "--detach", p.pin.Revision)
	return err
}

func bundleSources(ctx context.Context, manvi, dc, gusset, bundles string) error {
	pins, err := readPins()
	if err != nil {
		return err
	}
	if err := checkPins(ctx, manvi, dc, gusset); err != nil {
		return err
	}
	if err := os.MkdirAll(bundles, 0700); err != nil {
		return err
	}
	for _, p := range pins.checkouts(manvi, dc, gusset) {
		out, err := filepath.Abs(filepath.Join(bundles, p.name+".bundle"))
		if err != nil {
			return err
		}
		if _, err := os.Lstat(out); err == nil {
			return fmt.Errorf("bundle already exists: %s", out)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := git(ctx, p.path, "bundle", "create", out, "HEAD"); err != nil {
			return err
		}
		if _, err := git(ctx, p.path, "bundle", "verify", out); err != nil {
			return err
		}
	}
	return nil
}

func bundleMacApp(root, version string) error {
	if version != "" {
		if err := validateReleaseVersion(version); err != nil {
			return err
		}
	}
	contents := filepath.Join(root, "build", "JarvisWorkbench.app", "Contents")
	if err := os.MkdirAll(filepath.Join(contents, "MacOS"), 0755); err != nil {
		return err
	}
	if err := copyBinary(filepath.Join(root, "build", "jarvis-workbench"), filepath.Join(contents, "MacOS", "jarvis-workbench")); err != nil {
		return err
	}
	plist, err := os.ReadFile(filepath.Join(root, "desktop", "packaging", "macos", "Info.plist"))
	if err != nil {
		return err
	}
	if version != "" {
		shortVersion := strings.TrimPrefix(version, "v")
		if !plistShortVersionPattern.Match(plist) {
			return errors.New("Info.plist missing CFBundleShortVersionString")
		}
		plist = plistShortVersionPattern.ReplaceAll(plist, []byte("${1}"+shortVersion+"${3}"))
	}
	return os.WriteFile(filepath.Join(contents, "Info.plist"), plist, 0644)
}

type packageFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func packageBuild(root, version string) (err error) {
	name := "jarvis-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip"
	if version != "" {
		if err := validateReleaseVersion(version); err != nil {
			return err
		}
		name = "jarvis-" + version + "-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip"
	}
	path := filepath.Join(root, "build", name)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("package already exists: %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	shaPath := path + ".sha256"
	if version != "" {
		if _, err := os.Lstat(shaPath); err == nil {
			return fmt.Errorf("checksum file already exists: %s", shaPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	tmp, err := os.CreateTemp(filepath.Join(root, "build"), ".package-*.zip")
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	zipHash := sha256.New()
	z := zip.NewWriter(io.MultiWriter(tmp, zipHash))
	files := []packageFile{}
	add := func(path, name string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("package input must be regular: %s", path)
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name, header.Method = filepath.ToSlash(name), zip.Deflate
		writer, err := z.CreateHeader(header)
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		opened, err := in.Stat()
		if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			_ = in.Close()
			return errors.Join(err, errors.New("package input changed during open"))
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(writer, h), io.LimitReader(in, info.Size()+1))
		if err := errors.Join(copyErr, in.Close()); err != nil {
			return err
		}
		if n != info.Size() {
			return errors.New("package input size changed during copy")
		}
		files = append(files, packageFile{header.Name, hex.EncodeToString(h.Sum(nil)), n})
		return nil
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	for _, name := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		if err := add(filepath.Join(root, "build", name+suffix), filepath.Join("build", name+suffix)); err != nil {
			return err
		}
	}
	for _, name := range []string{"README.md", "REPORT.md", "LICENSE", "LICENSE-MIT", "LICENSE-APACHE", "NOTICE", "go.mod", "go.sum", "upstream.lock.json"} {
		if err := add(filepath.Join(root, name), name); err != nil {
			return err
		}
	}
	for _, dir := range []string{"cmd", "internal", "examples", "profiles", "policies", "overlays", "scenarios", "docs", "tests", "desktop/crates", "desktop/packaging", "build/upstream"} {
		if err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path == filepath.Join(root, "tests", "native-platform", "local") {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			return add(path, rel)
		}); err != nil {
			return err
		}
	}
	for _, name := range []string{"desktop/.cargo/config.toml", "desktop/Cargo.toml", "desktop/Cargo.lock", "desktop/README.md", "desktop/WORKBENCH.md"} {
		if err := add(filepath.Join(root, name), name); err != nil {
			return err
		}
	}
	// Only deliberately curated example bundles and top-level qualification
	// reports are exportable. Raw per-run evidence/private is never traversed.
	evidence := filepath.Join(root, "evidence")
	if entries, err := os.ReadDir(evidence); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && (strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "README.md") {
				if err := add(filepath.Join(evidence, entry.Name()), filepath.Join("evidence", entry.Name())); err != nil {
					return err
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	curated := filepath.Join(evidence, "examples")
	if info, err := os.Lstat(curated); err == nil {
		if !info.IsDir() {
			return errors.New("curated evidence must be a directory")
		}
		if err := filepath.WalkDir(curated, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			return add(path, rel)
		}); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if runtime.GOOS == "darwin" {
		for _, name := range []string{"Contents/Info.plist", "Contents/MacOS/jarvis-workbench"} {
			rel := filepath.Join("build", "JarvisWorkbench.app", name)
			if err := add(filepath.Join(root, rel), rel); err != nil {
				return err
			}
		}
	}
	w, err := z.Create("artifact-manifest.json")
	if err != nil {
		return err
	}
	if err := json.NewEncoder(w).Encode(files); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		return err
	}
	if version != "" {
		sumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(zipHash.Sum(nil)), name)
		if err := writeNewFileAtomically(shaPath, []byte(sumLine), 0644); err != nil {
			return err
		}
	}
	return nil
}

func writeNewFileAtomically(dst string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".jarvis-out-*")
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Link(tmp.Name(), dst)
}

type buildVerificationUpstream struct {
	Manvi      string `json:"manvi"`
	DevCouncil string `json:"devcouncil"`
	Gusset     string `json:"gusset"`
}

type buildVerification struct {
	SchemaVersion        int                       `json:"schema_version"`
	ReleaseVersion       string                    `json:"release_version,omitempty"`
	RecordedDate         string                    `json:"recorded_date"`
	Platform             string                    `json:"platform"`
	JarvisSourceRevision string                    `json:"jarvis_source_revision"`
	Upstream             buildVerificationUpstream `json:"upstream"`
	Files                []packageFile             `json:"files"`
}

func hashRegularFile(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("input must be regular: %s", path)
	}
	in, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return "", 0, errors.Join(err, errors.New("input changed during open"))
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(in, info.Size()+1))
	if err != nil {
		return "", 0, err
	}
	if n != info.Size() {
		return "", 0, errors.New("input size changed during hash")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func writeBuildVerification(ctx context.Context, root, bundles, version, outPath string) error {
	if version != "" {
		if err := validateReleaseVersion(version); err != nil {
			return err
		}
	}
	pins, err := readPinsFrom(root)
	if err != nil {
		return err
	}
	rev, err := git(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	bundlesDir := bundles
	if !filepath.IsAbs(bundlesDir) {
		bundlesDir = filepath.Join(root, bundlesDir)
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	var inputs []string
	for _, name := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		inputs = append(inputs, filepath.Join(root, "build", name+suffix))
	}
	for _, p := range pins.checkouts("", "", "") {
		inputs = append(inputs, filepath.Join(bundlesDir, p.name+".bundle"))
	}
	inputs = append(inputs, filepath.Join(root, "upstream.lock.json"))

	files := make([]packageFile, 0, len(inputs))
	for _, absPath := range inputs {
		sum, size, err := hashRegularFile(absPath)
		if err != nil {
			return err
		}
		display := absPath
		if rel, err := filepath.Rel(root, absPath); err == nil && !strings.HasPrefix(rel, "..") {
			display = rel
		}
		files = append(files, packageFile{
			Path:   filepath.ToSlash(display),
			SHA256: sum,
			Bytes:  size,
		})
	}

	manifest := buildVerification{
		SchemaVersion:        1,
		ReleaseVersion:       version,
		RecordedDate:         time.Now().UTC().Format("2006-01-02"),
		Platform:             runtime.GOOS + "/" + runtime.GOARCH,
		JarvisSourceRevision: rev,
		Upstream: buildVerificationUpstream{
			Manvi:      pins.Manvi.Revision,
			DevCouncil: pins.DevCouncil.Revision,
			Gusset:     pins.Gusset.Revision,
		},
		Files: files,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	if outPath == "" {
		outPath = filepath.Join(root, "build", fmt.Sprintf("build-verification-%s-%s.json", runtime.GOOS, runtime.GOARCH))
	} else if !filepath.IsAbs(outPath) {
		outPath = filepath.Join(root, outPath)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(outPath, raw, 0644); err != nil {
		return err
	}
	if version != "" {
		sum := sha256.Sum256(raw)
		sumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), filepath.Base(outPath))
		if err := os.WriteFile(outPath+".sha256", []byte(sumLine), 0644); err != nil {
			return err
		}
	}
	return nil
}
