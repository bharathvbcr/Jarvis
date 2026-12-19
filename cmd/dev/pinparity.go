package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	defaultGoVersion   = "1.27.5"
	defaultGoToolchain = "go1.27.5"
	defaultMaxLag      = 50
)

var (
	reGoDirective        = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reGoRequire          = regexp.MustCompile(`(?m)^\s*(?:require\s+)?(github\.com/bharathvbcr/\S+)\s+(\S+)`)
	rePseudoCommit12     = regexp.MustCompile(`-([0-9a-f]{12})$`)
	reSHA40              = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type trainManifest struct {
	LagLimits struct {
		MaxCommits int `json:"max_commits"`
	} `json:"lag_limits"`
	Toolchains struct {
		Go          string `json:"go"`
		GoToolchain string `json:"go_toolchain"`
	} `json:"toolchains"`
	Upstreams map[string]struct {
		Commit        string `json:"commit"`
		PseudoVersion string `json:"pseudo_version"`
	} `json:"upstreams"`
}

type pinParityOptions struct {
	Root           string
	ManifestPath   string
	LocalWorkspace string
	MaxLag         int
	LagOverrides   map[string]int
}

func measureLocalCommitLag(repoDir, pinnedSHA string) (int, bool) {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return 0, false
	}
	out, err := exec.Command("git", "-C", repoDir, "rev-list", "--count", pinnedSHA+"..HEAD").Output()
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, false
	}
	return n, true
}

func checkPinParity(opts pinParityOptions) []string {
	var problems []string
	expectedGo := defaultGoVersion
	expectedTC := defaultGoToolchain
	maxLag := opts.MaxLag
	if maxLag <= 0 {
		maxLag = defaultMaxLag
	}

	var manifest *trainManifest
	manifestPath := opts.ManifestPath
	if manifestPath == "" && opts.LocalWorkspace != "" {
		manifestPath = filepath.Join(opts.LocalWorkspace, "DevCouncil", "release-train.json")
	}
	if manifestPath != "" {
		if raw, err := os.ReadFile(manifestPath); err == nil {
			var m trainManifest
			if err := json.Unmarshal(raw, &m); err != nil {
				problems = append(problems, fmt.Sprintf("failed to parse manifest %s: %v", manifestPath, err))
			} else {
				manifest = &m
				if m.Toolchains.Go != "" {
					expectedGo = m.Toolchains.Go
				}
				if m.Toolchains.GoToolchain != "" {
					expectedTC = m.Toolchains.GoToolchain
				}
				if opts.MaxLag <= 0 && m.LagLimits.MaxCommits > 0 {
					maxLag = m.LagLimits.MaxCommits
				}
			}
		}
	}

	lockBytes, err := os.ReadFile(filepath.Join(opts.Root, "upstream.lock.json"))
	if err != nil {
		return []string{fmt.Sprintf("missing upstream.lock.json: %v", err)}
	}
	var l lock
	if err := json.Unmarshal(lockBytes, &l); err != nil {
		return []string{fmt.Sprintf("invalid upstream.lock.json: %v", err)}
	}

	lockPins := map[string]string{
		"DevCouncil": l.DevCouncil.Revision,
		"Manvi":      l.Manvi.Revision,
		"gusset":     l.Gusset.Revision,
	}
	for name, sha := range lockPins {
		if !reSHA40.MatchString(sha) {
			problems = append(problems, fmt.Sprintf("upstream.lock.json: %s revision %q is not a 40-char lowercase SHA", name, sha))
		}
	}

	goModBytes, err := os.ReadFile(filepath.Join(opts.Root, "go.mod"))
	if err != nil {
		return append(problems, fmt.Sprintf("missing go.mod: %v", err))
	}
	goModText := string(goModBytes)

	if m := reGoDirective.FindStringSubmatch(goModText); m == nil || m[1] != expectedGo {
		got := "(missing)"
		if m != nil {
			got = m[1]
		}
		problems = append(problems, fmt.Sprintf("go.mod: declares go %s, expected go %s", got, expectedGo))
	}
	needsExplicitTC := expectedTC != "go"+expectedGo
	if m := reToolchainDirective.FindStringSubmatch(goModText); m == nil {
		if needsExplicitTC {
			problems = append(problems, fmt.Sprintf("go.mod: missing toolchain directive (expected toolchain %s)", expectedTC))
		}
	} else if m[1] != expectedTC {
		problems = append(problems, fmt.Sprintf("go.mod: declares toolchain %s, expected toolchain %s", m[1], expectedTC))
	}

	requires := map[string]string{}
	for _, m := range reGoRequire.FindAllStringSubmatch(goModText, -1) {
		requires[m[1]] = m[2]
	}

	moduleMap := map[string]string{
		"DevCouncil": "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator",
		"Manvi":      "github.com/bharathvbcr/Manvi/manvi",
		"gusset":     "github.com/bharathvbcr/gusset",
	}
	for name, modPath := range moduleMap {
		ver, ok := requires[modPath]
		if !ok {
			problems = append(problems, fmt.Sprintf("go.mod: missing require for %s", modPath))
			continue
		}
		pm := rePseudoCommit12.FindStringSubmatch(ver)
		if pm == nil || !strings.HasPrefix(lockPins[name], pm[1]) {
			problems = append(problems, fmt.Sprintf(
				"internal pin conflict: go.mod requires %s %s while upstream.lock.json pins %s at %s",
				modPath, ver, name, lockPins[name],
			))
		}
	}

	if manifest != nil {
		for name, sha := range lockPins {
			if up, ok := manifest.Upstreams[name]; ok && up.Commit != "" && sha != up.Commit {
				problems = append(problems, fmt.Sprintf(
					"manifest mismatch: upstream.lock.json pins %s at %s but release-train manifest expects %s",
					name, sha, up.Commit,
				))
			}
		}
	}

	for name, sha := range lockPins {
		if !reSHA40.MatchString(sha) {
			continue
		}
		var lag int
		var have bool
		if opts.LagOverrides != nil {
			lag, have = opts.LagOverrides[name]
		} else if opts.LocalWorkspace != "" {
			lag, have = measureLocalCommitLag(filepath.Join(opts.LocalWorkspace, name), sha)
		}
		if have && lag > maxLag {
			problems = append(problems, fmt.Sprintf(
				"upstream %s pin %s lags HEAD by %d commits (limit: %d)",
				name, sha[:12], lag, maxLag,
			))
		}
	}

	return problems
}
