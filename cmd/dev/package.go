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
	"strconv"
	"strings"
	"time"
)

var (
	releaseVersionPattern = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.-]+)?$`)
	buildNumberPattern    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
	plistShortVersionRe   = regexp.MustCompile(`(<key>CFBundleShortVersionString</key>\s*<string>)[^<]*(</string>)`)
	plistBundleVersionRe  = regexp.MustCompile(`(<key>CFBundleVersion</key>\s*<string>)[^<]*(</string>)`)
)

func readPins() (lock, error) {
	return readPinsAt(".")
}

func readPinsAt(root string) (lock, error) {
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

type macBundleOptions struct {
	Version      string
	BuildNumber  string
	SignIdentity string
	Entitlements string
	runCodesign  func(ctx context.Context, dir string, args ...string) error
}

func validateVersion(version string) error {
	if version == "" {
		return nil
	}
	if !releaseVersionPattern.MatchString(version) {
		return fmt.Errorf("invalid release version %q: must match ^v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?$", version)
	}
	return nil
}

func macBundleVersions(version, buildNumber string) (shortVersion, bundleVersion string, err error) {
	if err := validateVersion(version); err != nil {
		return "", "", err
	}
	if buildNumber != "" && !buildNumberPattern.MatchString(buildNumber) {
		return "", "", fmt.Errorf("invalid build number %q: must be dot-separated non-negative integers", buildNumber)
	}
	if version != "" {
		matches := releaseVersionPattern.FindStringSubmatch(version)
		major, _ := strconv.Atoi(matches[1])
		minor, _ := strconv.Atoi(matches[2])
		patch, _ := strconv.Atoi(matches[3])
		shortVersion = fmt.Sprintf("%d.%d.%d", major, minor, patch)
		if buildNumber == "" {
			bundleVersion = strconv.Itoa(major*10000 + minor*100 + patch)
		} else {
			bundleVersion = buildNumber
		}
		return shortVersion, bundleVersion, nil
	}
	return "", buildNumber, nil
}

func stampInfoPlist(raw []byte, version, buildNumber string) ([]byte, error) {
	if version == "" && buildNumber == "" {
		return raw, nil
	}
	shortVersion, bundleVersion, err := macBundleVersions(version, buildNumber)
	if err != nil {
		return nil, err
	}
	updated := string(raw)
	if shortVersion != "" {
		if !plistShortVersionRe.MatchString(updated) {
			return nil, errors.New("Info.plist missing CFBundleShortVersionString entry")
		}
		updated = plistShortVersionRe.ReplaceAllString(updated, "${1}"+shortVersion+"${2}")
	}
	if bundleVersion != "" {
		if !plistBundleVersionRe.MatchString(updated) {
			return nil, errors.New("Info.plist missing CFBundleVersion entry")
		}
		updated = plistBundleVersionRe.ReplaceAllString(updated, "${1}"+bundleVersion+"${2}")
	}
	return []byte(updated), nil
}

func execCodesign(ctx context.Context, dir string, args ...string) error {
	return runCommand(ctx, os.Stdin, os.Stdout, os.Stderr, nil, dir, "codesign", args...)
}

func bundleMacApp(ctx context.Context, root string, opts macBundleOptions) error {
	appPath := filepath.Join(root, "build", "JarvisWorkbench.app")
	contents := filepath.Join(appPath, "Contents")
	if err := os.MkdirAll(filepath.Join(contents, "MacOS"), 0755); err != nil {
		return err
	}
	bundledExec := filepath.Join(contents, "MacOS", "jarvis-workbench")
	if err := copyBinary(filepath.Join(root, "build", "jarvis-workbench"), bundledExec); err != nil {
		return err
	}
	plist, err := os.ReadFile(filepath.Join(root, "desktop", "packaging", "macos", "Info.plist"))
	if err != nil {
		return err
	}
	plist, err = stampInfoPlist(plist, opts.Version, opts.BuildNumber)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), plist, 0644); err != nil {
		return err
	}
	if opts.SignIdentity == "" {
		return nil
	}
	entitlements := opts.Entitlements
	if entitlements == "" {
		entitlements = filepath.Join(root, "desktop", "packaging", "macos", "entitlements.plist")
	}
	if info, err := os.Stat(entitlements); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("macOS entitlements file unavailable at %s: %w", entitlements, err)
	}
	codesign := opts.runCodesign
	if codesign == nil {
		codesign = execCodesign
	}
	sign := func(target string) error {
		return codesign(ctx, root, "--force", "--options", "runtime", "--timestamp", "--entitlements", entitlements, "--sign", opts.SignIdentity, target)
	}
	for _, name := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		binPath := filepath.Join(root, "build", name)
		if info, err := os.Stat(binPath); err == nil && info.Mode().IsRegular() {
			if err := sign(binPath); err != nil {
				return fmt.Errorf("codesign %s: %w", name, err)
			}
		}
	}
	if err := sign(bundledExec); err != nil {
		return fmt.Errorf("codesign bundled jarvis-workbench: %w", err)
	}
	if err := sign(appPath); err != nil {
		return fmt.Errorf("codesign JarvisWorkbench.app: %w", err)
	}
	if err := codesign(ctx, root, "--verify", "--deep", "--strict", appPath); err != nil {
		return fmt.Errorf("codesign verify JarvisWorkbench.app: %w", err)
	}
	return nil
}

type packageFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func packageArchiveName(version, goos, goarch string) string {
	if version != "" {
		return fmt.Sprintf("jarvis-%s-%s-%s.zip", version, goos, goarch)
	}
	return fmt.Sprintf("jarvis-%s-%s.zip", goos, goarch)
}

func packageBuild(root, version string) (err error) {
	if err := validateVersion(version); err != nil {
		return err
	}
	name := packageArchiveName(version, runtime.GOOS, runtime.GOARCH)
	path := filepath.Join(root, "build", name)
	checksumPath := path + ".sha256"
	for _, target := range []string{path, checksumPath} {
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("package already exists: %s", target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if runtime.GOOS == "darwin" && version != "" {
		appPath := filepath.Join(root, "build", "JarvisWorkbench.app")
		codeSigPath := filepath.Join(appPath, "Contents", "_CodeSignature")
		plistPath := filepath.Join(appPath, "Contents", "Info.plist")
		if _, sigErr := os.Stat(codeSigPath); errors.Is(sigErr, os.ErrNotExist) {
			if rawPlist, readErr := os.ReadFile(plistPath); readErr == nil {
				if stamped, stampErr := stampInfoPlist(rawPlist, version, ""); stampErr == nil {
					if writeErr := os.WriteFile(plistPath, stamped, 0644); writeErr != nil {
						return writeErr
					}
				}
			}
		}
	}
	tmp, err := os.CreateTemp(filepath.Join(root, "build"), ".package-*.zip")
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	archiveHash := sha256.New()
	z := zip.NewWriter(io.MultiWriter(tmp, archiveHash))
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
	for _, name := range []string{"README.md", "REPORT.md", "go.mod", "upstream.lock.json"} {
		if err := add(filepath.Join(root, name), name); err != nil {
			return err
		}
	}
	for _, dir := range []string{"cmd", "internal", "examples", "profiles", "scenarios", "docs", "tests", "desktop/crates", "desktop/packaging", "build/upstream"} {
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
	for _, name := range []string{"desktop/Cargo.toml", "desktop/Cargo.lock", "desktop/README.md", "desktop/WORKBENCH.md"} {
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
		appRoot := filepath.Join(root, "build", "JarvisWorkbench.app")
		if err := filepath.WalkDir(appRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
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
	sumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(archiveHash.Sum(nil)), name)
	sumTmp, err := os.CreateTemp(filepath.Join(root, "build"), ".package-*.sha256")
	if err != nil {
		return err
	}
	defer func() { _ = sumTmp.Close(); _ = os.Remove(sumTmp.Name()) }()
	if _, err := sumTmp.WriteString(sumLine); err != nil {
		return err
	}
	if err := sumTmp.Sync(); err != nil {
		return err
	}
	if err := sumTmp.Close(); err != nil {
		return err
	}
	return os.Link(sumTmp.Name(), checksumPath)
}

type buildVerificationEvidence struct {
	SchemaVersion        int                     `json:"schema_version"`
	RecordedDate         string                  `json:"recorded_date"`
	Platform             string                  `json:"platform"`
	JarvisVersion        string                  `json:"jarvis_version,omitempty"`
	JarvisSourceRevision string                  `json:"jarvis_source_revision"`
	Upstream             buildVerificationPins   `json:"upstream"`
	Files                []buildVerificationFile `json:"files"`
}

type buildVerificationPins struct {
	Manvi      string `json:"manvi"`
	DevCouncil string `json:"devcouncil"`
	Gusset     string `json:"gusset"`
}

type buildVerificationFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

func sha256File(path string) (string, error) {
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	h := sha256.New()
	if _, err := io.Copy(h, in); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func generateBuildVerification(ctx context.Context, root, version, outPath string) error {
	if err := validateVersion(version); err != nil {
		return err
	}
	pins, err := readPinsAt(root)
	if err != nil {
		return err
	}
	rev, err := git(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		rev = strings.TrimSpace(os.Getenv("GITHUB_SHA"))
		if rev == "" {
			return fmt.Errorf("resolve jarvis commit SHA: %w", err)
		}
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	var files []buildVerificationFile
	addFile := func(rel string, required bool) error {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, statErr := os.Stat(full)
		if statErr != nil {
			if !required && errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
			return statErr
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("evidence input must be a regular file: %s", rel)
		}
		digest, err := sha256File(full)
		if err != nil {
			return err
		}
		files = append(files, buildVerificationFile{Path: rel, SHA256: digest})
		return nil
	}
	for _, name := range []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify"} {
		if err := addFile("build/"+name+suffix, true); err != nil {
			return err
		}
	}
	for _, rel := range []string{
		"build/JarvisWorkbench.app/Contents/MacOS/jarvis-workbench",
		"build/JarvisWorkbench.app/Contents/Info.plist",
		"build/upstream/Manvi.bundle",
		"build/upstream/DevCouncil.bundle",
		"build/upstream/gusset.bundle",
		"upstream.lock.json",
	} {
		if err := addFile(rel, false); err != nil {
			return err
		}
	}
	archiveRel := "build/" + packageArchiveName(version, runtime.GOOS, runtime.GOARCH)
	if err := addFile(archiveRel, false); err != nil {
		return err
	}
	evidence := buildVerificationEvidence{
		SchemaVersion:        1,
		RecordedDate:         time.Now().UTC().Format("2006-01-02"),
		Platform:             runtime.GOOS + "/" + runtime.GOARCH,
		JarvisVersion:        version,
		JarvisSourceRevision: rev,
		Upstream: buildVerificationPins{
			Manvi:      pins.Manvi.Revision,
			DevCouncil: pins.DevCouncil.Revision,
			Gusset:     pins.Gusset.Revision,
		},
		Files: files,
	}
	encoded, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if outPath == "" {
		outPath = filepath.Join(root, "build", "build-verification.json")
	} else if !filepath.IsAbs(outPath) {
		outPath = filepath.Join(root, outPath)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".build-verification-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(encoded); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), outPath)
}

func enrichCycloneDXSBOM(root, sbomPath string) error {
	if sbomPath == "" {
		return errors.New("--sbom path is required")
	}
	pins, err := readPinsAt(root)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(sbomPath) {
		sbomPath = filepath.Join(root, sbomPath)
	}
	raw, err := os.ReadFile(sbomPath)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse CycloneDX SBOM: %w", err)
	}
	components, _ := doc["components"].([]any)
	existingPURLs := map[string]bool{}
	for _, c := range components {
		if m, ok := c.(map[string]any); ok {
			if purl, ok := m["purl"].(string); ok && purl != "" {
				existingPURLs[purl] = true
			}
		}
	}
	for _, p := range pins.checkouts("", "", "") {
		repoName := strings.TrimSuffix(strings.TrimPrefix(p.pin.URL, "https://github.com/"), ".git")
		purl := fmt.Sprintf("pkg:github/%s@%s", repoName, p.pin.Revision)
		if existingPURLs[purl] {
			continue
		}
		components = append(components, map[string]any{
			"type":    "library",
			"bom-ref": purl,
			"name":    p.name,
			"version": p.pin.Revision,
			"purl":    purl,
			"externalReferences": []map[string]string{
				{
					"type": "vcs",
					"url":  p.pin.URL,
				},
			},
			"properties": []map[string]string{
				{
					"name":  "jarvis:source",
					"value": "upstream.lock.json",
				},
			},
		})
	}
	doc["components"] = components
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(sbomPath), ".sbom-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(encoded); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), sbomPath)
}
