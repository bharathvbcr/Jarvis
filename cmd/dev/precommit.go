package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// runPreCommit runs all staged commit guardrails against the Git index in root
// without requiring `dev bootstrap`, `.local/upstream/`, or `go.work`, and
// without modifying working-tree files or mutating the Git index.
func runPreCommit(ctx context.Context, root string, w io.Writer) error {
	staged, err := listStagedFiles(ctx, root)
	if err != nil {
		return err
	}

	var stagedGo, stagedRust, stagedWorkflows []string
	cargoManifestStaged := false
	for _, rel := range staged {
		if rel == "desktop/Cargo.toml" {
			cargoManifestStaged = true
		}
		switch {
		case strings.HasSuffix(rel, ".go"):
			stagedGo = append(stagedGo, rel)
		case strings.HasSuffix(rel, ".rs"):
			stagedRust = append(stagedRust, rel)
		case isWorkflowPath(rel):
			stagedWorkflows = append(stagedWorkflows, rel)
		}
	}

	var tmpDir string
	if len(stagedGo) > 0 || len(stagedRust) > 0 || len(stagedWorkflows) > 0 {
		tmpDir, err = os.MkdirTemp("", "jarvis-pre-commit-*")
		if err != nil {
			return fmt.Errorf("pre-commit: create temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)
	}

	var failures []error

	// 1. Block tracked ignored files in the Git index.
	if err := checkTrackedIgnoredFiles(ctx, root, w); err != nil {
		failures = append(failures, err)
	}

	// 2. Scan staged changes for secrets with gitleaks.
	if err := checkStagedSecrets(ctx, root, w); err != nil {
		failures = append(failures, err)
	}

	// 3. Check Go formatting on staged .go blobs.
	if len(stagedGo) > 0 {
		if err := checkStagedGofmt(ctx, root, tmpDir, stagedGo, w); err != nil {
			failures = append(failures, err)
		}
	}

	// 4. Check Rust formatting on staged .rs blobs.
	if len(stagedRust) > 0 {
		if err := checkStagedRustfmt(ctx, root, tmpDir, stagedRust, cargoManifestStaged, w); err != nil {
			failures = append(failures, err)
		}
	}

	// 5. Lint staged GitHub Actions workflow blobs with actionlint.
	if len(stagedWorkflows) > 0 {
		if err := checkStagedActionlint(ctx, root, tmpDir, stagedWorkflows, w); err != nil {
			failures = append(failures, err)
		}
	}

	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return nil
}

func isWorkflowPath(rel string) bool {
	if path.Dir(rel) != ".github/workflows" {
		return false
	}
	ext := path.Ext(rel)
	return ext == ".yml" || ext == ".yaml"
}

func gitStdout(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := newCommand(ctx, nil, dir, "git", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	ownProcessGroup(cmd)
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	stopProcessGroup(cmd)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// listStagedFiles returns repo-relative slash-separated paths of staged files
// (added, copied, modified, or renamed) from the Git index.
func listStagedFiles(ctx context.Context, root string) ([]string, error) {
	out, err := gitStdout(ctx, root, "diff", "--cached", "--name-only", "--diff-filter=ACMR", "-z")
	if err != nil {
		return nil, fmt.Errorf("pre-commit: list staged files: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	parts := bytes.Split(out, []byte{0})
	files := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		files = append(files, string(p))
	}
	slices.Sort(files)
	return files, nil
}

// materializeStagedFiles extracts each repo-relative staged path from the Git
// index via `git show :<path>` into tmpDir, preserving relative paths.
func materializeStagedFiles(ctx context.Context, root, tmpDir string, relPaths []string) ([]string, error) {
	outPaths := make([]string, 0, len(relPaths))
	for _, rel := range relPaths {
		if err := validateRelativeGitPath(rel); err != nil {
			return nil, fmt.Errorf("pre-commit: %w", err)
		}
		blob, err := gitStdout(ctx, root, "show", ":"+rel)
		if err != nil {
			return nil, fmt.Errorf("pre-commit: read staged blob %s: %w", rel, err)
		}
		localRel := filepath.FromSlash(rel)
		dst := filepath.Join(tmpDir, localRel)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return nil, fmt.Errorf("pre-commit: mkdir for %s: %w", rel, err)
		}
		if err := os.WriteFile(dst, blob, 0600); err != nil {
			return nil, fmt.Errorf("pre-commit: write staged blob %s: %w", rel, err)
		}
		outPaths = append(outPaths, localRel)
	}
	return outPaths, nil
}

func validateRelativeGitPath(rel string) error {
	if rel == "" || path.IsAbs(rel) {
		return fmt.Errorf("invalid staged path %q", rel)
	}
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("staged path %q escapes repository root", rel)
	}
	return nil
}

func checkTrackedIgnoredFiles(ctx context.Context, root string, w io.Writer) error {
	out, err := gitStdout(ctx, root, "ls-files", "-i", "--exclude-standard", "-c")
	if err != nil {
		return fmt.Errorf("pre-commit [tracked-ignored]: %w", err)
	}
	var tracked []string
	for _, line := range strings.Split(string(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			tracked = append(tracked, trimmed)
		}
	}
	if len(tracked) == 0 {
		return nil
	}
	fmt.Fprintf(w, "pre-commit [tracked-ignored]: tracked files match .gitignore rules:\n%s\n", strings.Join(tracked, "\n"))
	fmt.Fprintf(w, "pre-commit [tracked-ignored]: remove them from the index (e.g. git rm --cached <file>) or update .gitignore.\n")
	return fmt.Errorf("pre-commit [tracked-ignored]: %d tracked file(s) match .gitignore rules (%s)", len(tracked), strings.Join(tracked, ", "))
}

func checkStagedSecrets(ctx context.Context, root string, w io.Writer) error {
	if _, err := exec.LookPath("gitleaks"); err != nil {
		msg := "pre-commit [gitleaks]: gitleaks is required to scan staged changes for secrets.\n" +
			"pre-commit [gitleaks]: install with: go install github.com/zricethezav/gitleaks/v8@v8.30.1 (or brew install gitleaks).\n" +
			"pre-commit [gitleaks]: bypass only if necessary with: git commit --no-verify\n"
		_, _ = io.WriteString(w, msg)
		return errors.New("pre-commit [gitleaks]: gitleaks not found on PATH (install with: go install github.com/zricethezav/gitleaks/v8@v8.30.1, or bypass with: git commit --no-verify)")
	}
	cmd := newCommand(ctx, nil, root, "gitleaks", "protect", "--staged", "--redact")
	cmd.Stdout, cmd.Stderr = w, w
	ownProcessGroup(cmd)
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	stopProcessGroup(cmd)
	if err != nil {
		fmt.Fprintf(w, "pre-commit [gitleaks]: secret scan failed; remove secrets from staged changes and re-run `go run ./cmd/dev pre-commit`.\n")
		return fmt.Errorf("pre-commit [gitleaks]: %w", err)
	}
	return nil
}

func checkStagedGofmt(ctx context.Context, root, tmpDir string, stagedGo []string, w io.Writer) error {
	if _, err := exec.LookPath("gofmt"); err != nil {
		msg := "pre-commit [gofmt]: gofmt is required to check staged Go files.\n" +
			"pre-commit [gofmt]: install Go (see go.mod) or bypass only if necessary with: git commit --no-verify\n"
		_, _ = io.WriteString(w, msg)
		return errors.New("pre-commit [gofmt]: gofmt not found on PATH (install Go per go.mod, or bypass with: git commit --no-verify)")
	}
	paths, err := materializeStagedFiles(ctx, root, tmpDir, stagedGo)
	if err != nil {
		return err
	}
	if err := checkGofmt(ctx, tmpDir, paths, w); err != nil {
		fmt.Fprintf(w, "pre-commit [gofmt]: staged Go files are not formatted with gofmt; run `gofmt -w <files>` and re-stage them.\n")
		return fmt.Errorf("pre-commit [gofmt]: %w", err)
	}
	return nil
}

func checkStagedRustfmt(ctx context.Context, root, tmpDir string, stagedRust []string, cargoManifestStaged bool, w io.Writer) error {
	if _, err := exec.LookPath("rustfmt"); err != nil {
		msg := "pre-commit [rustfmt]: rustfmt is required to check staged Rust files.\n" +
			"pre-commit [rustfmt]: install with: rustup component add rustfmt (matching desktop/Cargo.toml).\n" +
			"pre-commit [rustfmt]: bypass only if necessary with: git commit --no-verify\n"
		_, _ = io.WriteString(w, msg)
		return errors.New("pre-commit [rustfmt]: rustfmt not found on PATH (install with: rustup component add rustfmt, or bypass with: git commit --no-verify)")
	}
	edition, err := readDesktopRustEdition(ctx, root, cargoManifestStaged)
	if err != nil {
		return fmt.Errorf("pre-commit [rustfmt]: %w", err)
	}
	// rustfmt follows `mod foo;` declarations from a crate root, so the staged
	// files are checked inside a checkout of every staged .rs blob, not just the
	// changed ones; otherwise a staged lib.rs fails with "file not found for module".
	treeDir := filepath.Join(tmpDir, "rustfmt-tree")
	if err := checkoutStagedRust(ctx, root, treeDir); err != nil {
		return err
	}
	paths := make([]string, 0, len(stagedRust))
	for _, rel := range stagedRust {
		if err := validateRelativeGitPath(rel); err != nil {
			return fmt.Errorf("pre-commit: %w", err)
		}
		paths = append(paths, filepath.FromSlash(rel))
	}
	args := append([]string{"--edition", edition, "--check"}, paths...)
	cmd := newCommand(ctx, nil, treeDir, "rustfmt", args...)
	cmd.Stdout, cmd.Stderr = w, w
	ownProcessGroup(cmd)
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	stopProcessGroup(cmd)
	if err != nil {
		fmt.Fprintf(w, "pre-commit [rustfmt]: staged Rust files are not formatted with rustfmt (edition %s); run `cargo fmt --manifest-path desktop/Cargo.toml` and re-stage them.\n", edition)
		return fmt.Errorf("pre-commit [rustfmt]: staged Rust files need formatting (edition %s): %w", edition, err)
	}
	return nil
}

// checkoutStagedRust writes every .rs blob of the Git index into treeDir,
// preserving relative paths, without touching the working tree or the index.
func checkoutStagedRust(ctx context.Context, root, treeDir string) error {
	list, err := gitStdout(ctx, root, "ls-files", "-z", "--cached", "--", "*.rs")
	if err != nil {
		return fmt.Errorf("pre-commit [rustfmt]: list indexed Rust files: %w", err)
	}
	if err := os.MkdirAll(treeDir, 0700); err != nil {
		return fmt.Errorf("pre-commit [rustfmt]: create staged tree: %w", err)
	}
	cmd := newCommand(ctx, nil, root, "git", "checkout-index", "-z", "--stdin", "--prefix="+treeDir+string(filepath.Separator))
	cmd.Stdin = bytes.NewReader(list)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	ownProcessGroup(cmd)
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	stopProcessGroup(cmd)
	if err != nil {
		return fmt.Errorf("pre-commit [rustfmt]: check out staged Rust files: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func checkStagedActionlint(ctx context.Context, root, tmpDir string, stagedWorkflows []string, w io.Writer) error {
	if _, err := exec.LookPath("actionlint"); err != nil {
		msg := "pre-commit [actionlint]: actionlint is required to validate staged GitHub Actions workflows.\n" +
			"pre-commit [actionlint]: install with: go install github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 (or brew install actionlint).\n" +
			"pre-commit [actionlint]: bypass only if necessary with: git commit --no-verify\n"
		_, _ = io.WriteString(w, msg)
		return errors.New("pre-commit [actionlint]: actionlint not found on PATH (install with: go install github.com/rhysd/actionlint/cmd/actionlint@v1.7.12, or bypass with: git commit --no-verify)")
	}
	paths, err := materializeStagedFiles(ctx, root, tmpDir, stagedWorkflows)
	if err != nil {
		return err
	}
	cmd := newCommand(ctx, nil, tmpDir, "actionlint", paths...)
	cmd.Stdout, cmd.Stderr = w, w
	ownProcessGroup(cmd)
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	stopProcessGroup(cmd)
	if err != nil {
		fmt.Fprintf(w, "pre-commit [actionlint]: staged workflow validation failed; fix the workflow errors above and re-stage them.\n")
		return fmt.Errorf("pre-commit [actionlint]: %w", err)
	}
	return nil
}

// readDesktopRustEdition reads the Rust edition from desktop/Cargo.toml,
// preferring the staged index blob when desktop/Cargo.toml is staged so
// edition bumps are validated consistently.
func readDesktopRustEdition(ctx context.Context, root string, cargoManifestStaged bool) (string, error) {
	var data []byte
	var err error
	if cargoManifestStaged {
		data, err = gitStdout(ctx, root, "show", ":desktop/Cargo.toml")
		if err != nil {
			return "", fmt.Errorf("read staged desktop/Cargo.toml: %w", err)
		}
	} else {
		data, err = os.ReadFile(filepath.Join(root, "desktop", "Cargo.toml"))
		if err != nil {
			return "", fmt.Errorf("read desktop/Cargo.toml: %w", err)
		}
	}
	return parseRustEdition(data)
}

// parseRustEdition extracts the `edition` value from the `[workspace.package]`
// or `[package]` section of a Cargo.toml file.
func parseRustEdition(data []byte) (string, error) {
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section != "workspace.package" && section != "package" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "edition" {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if val == "" || !isDigits(val) {
			return "", fmt.Errorf("invalid Rust edition %q in desktop/Cargo.toml", val)
		}
		return val, nil
	}
	return "", errors.New("could not find edition under [workspace.package] or [package] in desktop/Cargo.toml")
}

func stripTOMLComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(line) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return line[:i]
		}
	}
	return line
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}
