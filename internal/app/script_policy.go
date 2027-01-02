package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/realpath"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ScriptPolicy is the one reviewed allowlist for everything a run does on the
// host plane instead of through the desktop: run_command, run_applescript,
// run_browser_script, exec_script and http_request. It needs a schema_version 2
// policy. Profiles and tenant overlays may only narrow it.
//
// It is not SandboxPolicy: that one describes the OS confinement the native
// broker has to enforce, and host-plane steps run outside it, so a policy may
// declare only one of the two.
type ScriptPolicy struct {
	AllowedBinaries     []string `json:"allowed_binaries,omitempty"`
	AllowedArgvPatterns []string `json:"allowed_argv_patterns,omitempty"`
	// AllowedRoots are the working directories of the run_* steps.
	AllowedRoots          []string `json:"allowed_roots,omitempty"`
	AllowedEnvKeys        []string `json:"allowed_env_keys,omitempty"`
	AllowedBrowserOrigins []string `json:"allowed_browser_origins,omitempty"`
	AlwaysConfirmBinaries []string `json:"always_confirm_binaries,omitempty"`
	// AllowedHosts are the hosts http_request may reach, as host or host:port.
	// An entry without a port admits every port.
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	// AllowedScriptDigests, when set, limits exec_script to programs whose file
	// has one of these SHA-256 digests.
	AllowedScriptDigests []string `json:"allowed_script_digests,omitempty"`
	MaxOutputBytes       int      `json:"max_output_bytes,omitempty"`
	TimeoutSeconds       int      `json:"timeout_seconds,omitempty"`
}

func uniqueEntries(field string, entries []string, key func(string) string, check func(string) error) error {
	seen := map[string]bool{}
	for _, entry := range entries {
		if err := check(entry); err != nil {
			return fmt.Errorf("invalid %s entry %q: %w", field, entry, err)
		}
		k := entry
		if key != nil {
			k = key(entry)
		}
		if seen[k] {
			return fmt.Errorf("duplicate %s entry %q", field, entry)
		}
		seen[k] = true
	}
	return nil
}

func validateBinaryEntry(b string) error {
	if b == "" || strings.ContainsAny(b, "*? \t\r\n\x00") || strings.Contains(b, "..") {
		return errors.New("must be one program name or path without wildcards")
	}
	return nil
}

func validateRootEntry(r string) error {
	switch {
	case !filepath.IsAbs(r) || strings.ContainsRune(r, 0):
		return errors.New("must be an absolute path")
	case pathHasTraversal(r):
		return errors.New("must not contain traversal")
	case filepath.Dir(filepath.Clean(r)) == filepath.Clean(r):
		return errors.New("cannot be the filesystem root")
	case pathHitsDefaultDenied(r):
		return errors.New("targets a default-denied state or credential path")
	}
	return nil
}

func splitHostEntry(entry string) (host, port string, err error) {
	if strings.HasPrefix(entry, "[") || strings.Count(entry, ":") == 1 {
		if h, p, splitErr := net.SplitHostPort(entry); splitErr == nil {
			return normalPolicyHost(h), p, nil
		}
	}
	host = normalPolicyHost(strings.Trim(entry, "[]"))
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return "", "", errors.New("must be host or host:port")
	}
	return host, "", nil
}

func normalPolicyHost(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

func validateHostEntry(entry string) error {
	host, port, err := splitHostEntry(entry)
	if err != nil {
		return err
	}
	if host == "" || strings.ContainsAny(entry, "*/@?# \t\r\n\x00") || strings.HasSuffix(entry, ":") {
		return errors.New("must be a host name without scheme, path or wildcard")
	}
	if port != "" && strings.Trim(port, "0123456789") != "" {
		return errors.New("port must be a number")
	}
	return nil
}

func (sp ScriptPolicy) validate() error {
	if len(sp.AllowedBinaries) == 0 && len(sp.AllowedHosts) == 0 {
		return errors.New("allowed_binaries or allowed_hosts must be non-empty")
	}
	for name, list := range map[string][]string{
		"allowed_binaries": sp.AllowedBinaries, "allowed_argv_patterns": sp.AllowedArgvPatterns,
		"allowed_roots": sp.AllowedRoots, "allowed_env_keys": sp.AllowedEnvKeys,
		"allowed_browser_origins": sp.AllowedBrowserOrigins, "always_confirm_binaries": sp.AlwaysConfirmBinaries,
		"allowed_hosts": sp.AllowedHosts, "allowed_script_digests": sp.AllowedScriptDigests,
	} {
		if len(list) > maxSandboxEntries {
			return fmt.Errorf("%s exceeds %d entries", name, maxSandboxEntries)
		}
	}
	if err := uniqueEntries("allowed_binaries", sp.AllowedBinaries, nil, validateBinaryEntry); err != nil {
		return err
	}
	if err := uniqueEntries("allowed_argv_patterns", sp.AllowedArgvPatterns, nil, func(pat string) error {
		if strings.Trim(pat, "* \t") == "" {
			return errors.New("must name a command")
		}
		return nil
	}); err != nil {
		return err
	}
	if len(sp.AllowedBinaries) > 0 && len(sp.AllowedRoots) == 0 {
		return errors.New("allowed_roots must be non-empty when allowed_binaries is set")
	}
	if err := uniqueEntries("allowed_roots", sp.AllowedRoots, filepath.Clean, validateRootEntry); err != nil {
		return err
	}
	withheld := map[string]bool{}
	for _, k := range childenv.Withheld() {
		withheld[childenv.Key(k)] = true
	}
	if err := uniqueEntries("allowed_env_keys", sp.AllowedEnvKeys, childenv.Key, func(k string) error {
		if k == "" || strings.ContainsAny(k, "=*? \t\r\n\x00") {
			return errors.New("must be one variable name")
		}
		if withheld[childenv.Key(k)] {
			return errors.New("is a withheld credential")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := uniqueEntries("allowed_browser_origins", sp.AllowedBrowserOrigins, nil, validateStrictOrigin); err != nil {
		return err
	}
	if err := uniqueEntries("always_confirm_binaries", sp.AlwaysConfirmBinaries, nil, validateBinaryEntry); err != nil {
		return err
	}
	if err := uniqueEntries("allowed_hosts", sp.AllowedHosts, strings.ToLower, validateHostEntry); err != nil {
		return err
	}
	if err := uniqueEntries("allowed_script_digests", sp.AllowedScriptDigests, strings.ToLower, func(d string) error {
		if raw, err := hex.DecodeString(d); err != nil || len(raw) != 32 {
			return errors.New("must be 64 hex characters")
		}
		return nil
	}); err != nil {
		return err
	}
	if sp.MaxOutputBytes < 0 || sp.MaxOutputBytes > workflow.MaxArtifactBytes {
		return fmt.Errorf("max_output_bytes must be within 0..%d", workflow.MaxArtifactBytes)
	}
	if sp.TimeoutSeconds < 0 || sp.TimeoutSeconds > 300 {
		return errors.New("timeout_seconds must be within 0..300")
	}
	return nil
}

func (sp *ScriptPolicy) allowsRoot(candidate string) bool {
	if !filepath.IsAbs(candidate) || pathHasTraversal(candidate) || strings.ContainsRune(candidate, 0) {
		return false
	}
	for _, root := range sp.AllowedRoots {
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func (sp *ScriptPolicy) allowsEnvKey(key string) bool {
	return slices.ContainsFunc(sp.AllowedEnvKeys, func(k string) bool { return childenv.Key(k) == childenv.Key(key) })
}

func (sp *ScriptPolicy) allowsHost(want string) bool {
	host, port, err := splitHostEntry(want)
	if err != nil || host == "" {
		return false
	}
	return slices.ContainsFunc(sp.AllowedHosts, func(entry string) bool {
		h, p, err := splitHostEntry(entry)
		return err == nil && h == host && (p == "" || p == port)
	})
}

func (sp *ScriptPolicy) allowsDigest(sum string) bool {
	return len(sp.AllowedScriptDigests) == 0 ||
		slices.ContainsFunc(sp.AllowedScriptDigests, func(d string) bool { return strings.EqualFold(d, sum) })
}

// narrowing is a profile's or an overlay's part of a script policy. A field
// that is absent (nil, or zero) keeps the base's value.
type narrowing struct {
	binaries, argvPatterns, roots, envKeys, origins, confirm, hosts, digests []string
	maxOutput, timeout                                                       int
}

func (sp ScriptPolicy) narrowing() narrowing {
	return narrowing{sp.AllowedBinaries, sp.AllowedArgvPatterns, sp.AllowedRoots, sp.AllowedEnvKeys, sp.AllowedBrowserOrigins, sp.AlwaysConfirmBinaries, sp.AllowedHosts, sp.AllowedScriptDigests, sp.MaxOutputBytes, sp.TimeoutSeconds}
}

func overlayNarrowing(o workflow.ScriptPolicyOverlay) narrowing {
	return narrowing{binaries: o.AllowedBinaries, argvPatterns: o.AllowedArgvPatterns, roots: o.AllowedRoots, envKeys: o.AllowedEnvKeys, origins: o.AllowedBrowserOrigins, maxOutput: o.MaxOutputBytes, timeout: o.TimeoutSeconds}
}

// narrowScriptPolicy applies n to a reviewed base and refuses anything that
// would widen it. always_confirm_binaries is the exception that only grows,
// because each entry adds a question.
func narrowScriptPolicy(base *ScriptPolicy, n narrowing) (*ScriptPolicy, error) {
	if base == nil {
		return nil, errors.New("the reviewed policy declares no script_policy")
	}
	out := *base
	for _, part := range []struct {
		name string
		dst  *[]string
		want []string
		ok   func(string) bool
	}{
		{"allowed_binaries", &out.AllowedBinaries, n.binaries, func(s string) bool { return slices.Contains(base.AllowedBinaries, s) }},
		{"allowed_argv_patterns", &out.AllowedArgvPatterns, n.argvPatterns, func(s string) bool {
			return len(base.AllowedArgvPatterns) == 0 || slices.Contains(base.AllowedArgvPatterns, s)
		}},
		{"allowed_roots", &out.AllowedRoots, n.roots, base.allowsRoot},
		{"allowed_env_keys", &out.AllowedEnvKeys, n.envKeys, base.allowsEnvKey},
		{"allowed_browser_origins", &out.AllowedBrowserOrigins, n.origins, func(s string) bool { return slices.Contains(base.AllowedBrowserOrigins, s) }},
		{"allowed_hosts", &out.AllowedHosts, n.hosts, base.allowsHost},
		{"allowed_script_digests", &out.AllowedScriptDigests, n.digests, base.allowsDigest},
	} {
		for _, entry := range part.want {
			if !part.ok(entry) {
				return nil, fmt.Errorf("%q is outside the reviewed %s", entry, part.name)
			}
		}
		if part.want == nil {
			continue
		}
		// For these two an empty list means no limit, so it cannot narrow.
		if len(part.want) == 0 && (part.name == "allowed_argv_patterns" || part.name == "allowed_script_digests") {
			continue
		}
		*part.dst = slices.Clone(part.want)
	}
	for _, b := range n.confirm {
		if !slices.Contains(out.AlwaysConfirmBinaries, b) {
			out.AlwaysConfirmBinaries = append(slices.Clone(out.AlwaysConfirmBinaries), b)
		}
	}
	for _, limit := range []struct {
		name string
		dst  *int
		want int
		// dflt is what the runner applies to a zero.
		dflt int
	}{
		{"max_output_bytes", &out.MaxOutputBytes, n.maxOutput, 64 << 10},
		{"timeout_seconds", &out.TimeoutSeconds, n.timeout, 15},
	} {
		if limit.want == 0 {
			continue
		}
		reviewed := *limit.dst
		if reviewed == 0 {
			reviewed = limit.dflt
		}
		if limit.want < 0 || limit.want > reviewed {
			return nil, fmt.Errorf("%s %d exceeds the reviewed limit %d", limit.name, limit.want, reviewed)
		}
		*limit.dst = limit.want
	}
	if err := out.validate(); err != nil {
		return nil, err
	}
	return &out, nil
}

// validateHostStep holds a step that runs on the host plane to the script
// policy before any run starts. The runner checks again when the step runs.
func validateHostStep(step workflow.Step, sp *ScriptPolicy) error {
	if sp == nil {
		return fmt.Errorf("step %s of kind %q needs a script_policy, and the reviewed policy has none", step.ID, step.Kind)
	}
	switch step.Kind {
	case "http_request":
		if step.HTTP == nil {
			return fmt.Errorf("step %s is missing its http spec", step.ID)
		}
		u, err := url.Parse(step.HTTP.URL)
		if err != nil || u.Host == "" {
			return fmt.Errorf("step %s has an invalid URL", step.ID)
		}
		host := u.Host
		if u.Port() == "" {
			port := "443"
			if u.Scheme == "http" {
				port = "80"
			}
			host = net.JoinHostPort(u.Hostname(), port)
		}
		if !sp.allowsHost(host) {
			return fmt.Errorf("step %s host %q is outside allowed_hosts", step.ID, u.Host)
		}
	case "exec_script":
		if step.Script == nil {
			return fmt.Errorf("step %s is missing its script spec", step.ID)
		}
		if !slices.Contains(sp.AllowedBinaries, step.Script.Binary) {
			return fmt.Errorf("step %s binary %q is outside allowed_binaries", step.ID, step.Script.Binary)
		}
		if step.Script.SHA256 != "" && !sp.allowsDigest(step.Script.SHA256) {
			return fmt.Errorf("step %s program digest is outside allowed_script_digests", step.ID)
		}
		for i, ref := range step.Script.Args {
			if ref.Source == "output" {
				return fmt.Errorf("step %s argument %d comes from an output, which the command gate cannot judge before the run", step.ID, i)
			}
		}
	default:
		if !sp.allowsRoot(step.Root) {
			return fmt.Errorf("step %s root %q is outside allowed_roots", step.ID, step.Root)
		}
		for _, k := range step.EnvKeys {
			if !sp.allowsEnvKey(k) {
				return fmt.Errorf("step %s env key %q is outside allowed_env_keys", step.ID, k)
			}
		}
		if step.Kind == "run_browser_script" && !slices.Contains(sp.AllowedBrowserOrigins, step.Origin) {
			return fmt.Errorf("step %s origin %q is outside allowed_browser_origins", step.ID, step.Origin)
		}
	}
	return nil
}

// stepMayChange reports whether running step has to be treated as a change: refused
// unattended unless the policy allows unattended changes, never called read-only,
// and never repeated by another tier. The effect label of a command, an
// AppleScript or a browser script is the artifact's own claim, so such a step
// counts as a read only when the safety gate would run it unasked. A prompt the
// gate raises would be answered by the agent that started the run. sp adds the
// policy's always_confirm_binaries; it may be nil.
func stepMayChange(step workflow.Step, sp *ScriptPolicy) bool {
	if step.MayChange() || !step.IsScript() {
		return step.MayChange()
	}
	argv := step.Argv
	if len(argv) == 0 {
		argv = strings.Fields(step.Command)
	}
	if step.Kind == "run_command" && len(argv) == 0 {
		return true
	}
	binary := ""
	if len(argv) > 0 {
		binary = argv[0]
	}
	var cfg computer.SafetyGateConfig
	if sp != nil {
		cfg.AlwaysConfirmBinaries = sp.AlwaysConfirmBinaries
	}
	return computer.NewSafetyGate(cfg).Evaluate(step, binary, shellLine(argv)).Decision != computer.SafetyAllow
}

// privateLocations are the places no host-plane step may read: this
// installation's private state and the credential stores of the account.
func privateLocations(productRoot string) []string {
	out := []string{
		filepath.Join(productRoot, ".local"),
		filepath.Join(productRoot, ".devcouncil"),
		filepath.Join(productRoot, "evidence", "private"),
	}
	if state, err := StateDir(); err == nil {
		out = append(out, state) // the gateway's bearer token
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		for _, name := range defaultDeniedSandboxSegments {
			out = append(out, filepath.Join(home, name))
		}
	}
	return out
}

// followed is path with links resolved, as far as it exists.
func followed(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for dir := path; ; {
		if real, err := realpath.Resolve(dir); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}
		dir, rest = parent, filepath.Join(filepath.Base(dir), rest)
	}
}

// pathWithin compares without case, so that a file system which ignores it
// cannot be asked for a private place by another spelling.
func pathWithin(path, dir string) bool {
	rel, err := filepath.Rel(strings.ToLower(dir), strings.ToLower(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// privatePlaces are private locations as they are named and where they lead.
type privatePlaces struct{ named, real []string }

func placesAt(private []string) privatePlaces {
	p := privatePlaces{named: private}
	for _, place := range private {
		p.real = append(p.real, followed(place))
	}
	return p
}

// reachedBy reports a path that is, is inside, or holds private state. A
// program told to read a folder reads what is under it, without naming it.
func (p privatePlaces) reachedBy(path string) bool {
	if refused, ok := shellOnly(path); ok {
		return refused || pathHitsDefaultDenied(path)
	}
	// Before anything opens it: opening a path on a share signs in to its server.
	if onForeignShare(path, p.named) {
		return true
	}
	path = followed(path)
	if pathHitsDefaultDenied(path) || onForeignShare(path, p.real) {
		return true
	}
	for _, place := range p.real {
		if pathWithin(path, place) || pathWithin(place, path) {
			return true
		}
	}
	for _, name := range defaultDeniedSandboxSegments {
		if _, err := os.Lstat(filepath.Join(path, name)); err == nil {
			return true
		}
	}
	return false
}

// hostPath is one way to read an argument: below, taken from the folder start.
// shell marks the reading of the tools that Git for Windows brings.
type hostPath struct {
	start, below string
	shell        bool
}

func pathSegments(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r < 0x80 && os.IsPathSeparator(uint8(r)) })
}

// named is the path as text, where ".." takes the segment before it away.
func (h hostPath) named() string {
	cur := h.start
	for _, seg := range pathSegments(h.below) {
		switch seg = plainSegment(seg); seg {
		case "", ".":
		case "..":
			cur = parentFolder(cur, h.shell)
		default:
			cur = childPath(cur, seg)
		}
	}
	return cur
}

// maxPatternNames bounds the names looked at for the wildcards of one argument.
// An argument that needs more is refused.
const maxPatternNames = 1 << 14

// reachedThrough reports whether h leads to private state. A program may read
// ".." as text or as the parent of the folder a link leads to, so both count.
func (p privatePlaces) reachedThrough(h hostPath) bool {
	names := maxPatternNames
	segs := pathSegments(h.below)
	if p.walk(h.start, segs, h.shell, &names) {
		return true
	}
	if !slices.ContainsFunc(segs, func(seg string) bool { return plainSegment(seg) == ".." }) {
		return false
	}
	named := h.named()
	if _, ok := shellOnly(named); ok {
		return p.reachedBy(named)
	}
	root := filepath.VolumeName(named) + string(filepath.Separator)
	return p.walk(root, pathSegments(named[len(root)-1:]), h.shell, &names)
}

func (p privatePlaces) walk(cur string, segs []string, shell bool, names *int) bool {
	for i, seg := range segs {
		seg = plainSegment(seg)
		_, virtual := shellOnly(cur)
		switch {
		case seg == "" || seg == ".":
		case seg == "..":
			if !virtual {
				if onForeignShare(cur, p.named) {
					return true
				}
				cur = followed(cur)
			}
			cur = parentFolder(cur, shell)
		case strings.ContainsAny(seg, wildcards) && !virtual:
			// The folder itself holds nothing private once this passes, so only
			// a link in it can lead there. Which names match depends on the
			// program, so every name counts.
			if p.reachedBy(cur) {
				return true
			}
			rest := segs[i+1:]
			// "*" passes over the parent folder, and ".*" finds it.
			if parent, _ := filepath.Match(strings.ReplaceAll(seg, "[!", "[^"), ".."); parent && seg[0] == '.' && p.walk(cur, append([]string{".."}, rest...), shell, names) {
				return true
			}
			entries, _ := os.ReadDir(cur) // what cannot be listed matches nothing
			for _, entry := range entries {
				if *names--; *names < 0 || p.walk(filepath.Join(cur, entry.Name()), rest, shell, names) {
					return true
				}
			}
			return false
		default:
			cur = childPath(cur, seg)
		}
	}
	return p.reachedBy(cur)
}

// keepsOutOfPrivateState refuses a working folder that holds private state. It
// looks at the disk, so it is asked whenever a binding is loaded.
func (sp *ScriptPolicy) keepsOutOfPrivateState(productRoot string) error {
	if sp == nil {
		return nil
	}
	private := placesAt(privateLocations(productRoot))
	for _, root := range sp.AllowedRoots {
		if slices.ContainsFunc(hostPaths(root, root), private.reachedBy) {
			return fmt.Errorf("script_policy allowed_roots entry %q holds or reaches private state or credentials; name a folder without them", root)
		}
	}
	return nil
}

// fileURLPath is the file that a file URL in arg names, in any of the spellings
// "file:/x", "file:///x" and "file://localhost/x". Another host is left to be
// read as a share.
func fileURLPath(arg string) (string, bool) {
	i := strings.Index(strings.ToLower(arg), "file:")
	if i < 0 {
		return "", false
	}
	path := arg[i+len("file:"):]
	if end := strings.IndexAny(path, "?#"); end >= 0 {
		path = path[:end]
	}
	if plain, err := url.PathUnescape(path); err == nil {
		path = plain
	}
	if rest, ok := strings.CutPrefix(path, "//"); ok {
		host, below, _ := strings.Cut(rest, "/")
		if host == "" || strings.EqualFold(host, "localhost") || host == "127.0.0.1" {
			path = "/" + below
		}
	}
	return path, true
}

// argumentPaths is what a program may read arg as a path: the argument, the file
// of a URL, the value of an option written with "=" or right after its letter,
// and a file named after "@".
func argumentPaths(arg string) []string {
	out := []string{arg}
	if path, ok := fileURLPath(arg); ok {
		out = append(out, path)
	}
	if _, value, ok := strings.Cut(arg, "="); ok {
		out = append(out, value)
	}
	if strings.HasPrefix(arg, "-") {
		if i := strings.IndexAny(arg, "./"); i > 0 && !restOfURL(arg[:i], arg[i:]) {
			out = append(out, arg[i:])
		}
		if len(arg) > 2 {
			out = append(out, arg[2:])
		}
	}
	out = append(out, platformArgumentPaths(arg)...)
	for _, path := range slices.Clone(out) {
		if rest, ok := strings.CutPrefix(path, "@"); ok {
			out = append(out, rest)
		}
	}
	return out
}

var errPrivateArgument = errors.New("the command names a path that holds or reaches private state or credentials")

// refusePrivateArguments holds the arguments of a program started in dir to what
// it may read.
func refusePrivateArguments(dir string, args, private []string) error {
	places := placesAt(private)
	for _, arg := range args {
		for _, word := range argumentWords(arg) {
			for _, path := range argumentPaths(word) {
				if path == "" || strings.ContainsRune(path, 0) {
					continue
				}
				if slices.ContainsFunc(readings(dir, path), places.reachedThrough) {
					return errPrivateArgument
				}
			}
		}
	}
	return nil
}

// runnerGate is the command gate of the run_* steps, which also keeps their
// folder and their arguments out of private state.
type runnerGate struct {
	computer.CommandPolicyGate
	private []string
}

func (g runnerGate) CheckCommand(ctx context.Context, req computer.CommandPolicyRequest) (computer.CommandPolicyDecision, error) {
	decision, err := g.CommandPolicyGate.CheckCommand(ctx, req)
	if err != nil || decision.Blocked() {
		return decision, err
	}
	words := shellWords(req.Command)
	if len(words) > 0 {
		words[0] = "." // the program itself is held to allowed_binaries
	}
	if err := refusePrivateArguments(req.Root, words, g.private); err != nil {
		return computer.CommandPolicyDecision{Action: "deny", Rule: "script.private_state", Severity: "hard", Reason: err.Error()}, nil
	}
	return decision, nil
}

// BrowserScriptBroker executes a bounded browser script on the Manvi native
// broker. *computer.Client satisfies this interface.
type BrowserScriptBroker interface {
	RunBrowserScript(ctx context.Context, s computer.Session, req computer.BrowserScriptRequest) (computer.BrowserScriptResult, error)
}

type browserScriptTarget struct {
	broker  BrowserScriptBroker
	session computer.Session
}

// newScriptRunner runs the run_* steps of a policy. It is nil without a script
// policy, and the runner then refuses all of them. When a broker target is
// provided, BrowserScriptExec is bound to computer.Client.RunBrowserScript
// behind Jarvis's origin allowlist check.
func (p PolicyDocument) newScriptRunner(productRoot string, targets ...browserScriptTarget) *computer.ScriptRunner {
	sp := p.ScriptPolicy
	if sp == nil {
		return nil
	}
	runner := computer.NewScriptRunner(computer.ScriptPolicyConfig{
		AllowedBinaries:       slices.Clone(sp.AllowedBinaries),
		AllowedArgvPatterns:   slices.Clone(sp.AllowedArgvPatterns),
		AllowedRoots:          slices.Clone(sp.AllowedRoots),
		AllowedEnvKeys:        slices.Clone(sp.AllowedEnvKeys),
		AllowedBrowserOrigins: slices.Clone(sp.AllowedBrowserOrigins),
		AlwaysConfirmBinaries: slices.Clone(sp.AlwaysConfirmBinaries),
		UnattendedChange:      p.UnattendedChange,
		MaxOutputBytes:        sp.MaxOutputBytes,
		TimeoutSeconds:        sp.TimeoutSeconds,
	}, runnerGate{newCommandGate(), privateLocations(productRoot)})
	if len(targets) > 0 && targets[0].broker != nil {
		broker := targets[0].broker
		session := targets[0].session
		runner.BrowserScriptExec = func(ctx context.Context, origin, script, root string, maxOutputBytes int) ([]byte, []byte, int, error) {
			if !p.AllowsOrigin(origin) {
				return nil, nil, -1, fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, origin)
			}
			res, err := broker.RunBrowserScript(ctx, session, computer.BrowserScriptRequest{
				Origin:         origin,
				Script:         script,
				Root:           root,
				MaxOutputBytes: maxOutputBytes,
			})
			if err != nil {
				if errors.Is(err, computer.ErrExtensionTransportUnavailable) {
					return nil, nil, -1, fmt.Errorf("%w: %w", ErrExtensionTransportUnavailable, err)
				}
				return nil, nil, -1, err
			}
			return []byte(res.Stdout), []byte(res.Stderr), res.ExitCode, nil
		}
	}
	return runner
}

// offDesktopPolicy bounds http_request and exec_script. It is nil without a
// script policy, and the runner then refuses both.
func (p PolicyDocument) offDesktopPolicy() *computer.OffDesktopPolicy {
	sp := p.ScriptPolicy
	if sp == nil {
		return nil
	}
	return &computer.OffDesktopPolicy{
		AllowedHosts:         slices.Clone(sp.AllowedHosts),
		AllowedBinaries:      slices.Clone(sp.AllowedBinaries),
		AllowedScriptDigests: slices.Clone(sp.AllowedScriptDigests),
		AllowedEnv:           slices.Clone(sp.AllowedEnvKeys),
		MaxTimeout:           time.Duration(sp.TimeoutSeconds) * time.Second,
		MaxResponseBytes:     int64(sp.MaxOutputBytes),
	}
}

// gateExecScripts sends every exec_script command of p through the command gate
// with its real arguments. The runner's own check for this kind is a binary
// allowlist only; the run_* kinds reach the gate through their ScriptRunner.
func (p PolicyDocument) gateExecScripts(ctx context.Context, program *workflow.Program, inputs map[string]workflow.Value, root string) error {
	for _, step := range program.Capability().Steps {
		if step.Kind != "exec_script" {
			continue
		}
		if err := validateHostStep(step, p.ScriptPolicy); err != nil {
			return err
		}
		argv := []string{step.Script.Binary}
		for _, ref := range step.Script.Args {
			value := ref.Literal
			if ref.Source == "input" {
				value = inputs[ref.Key]
			}
			argv = append(argv, value.Display())
		}
		// exec_script starts its program in this process's own folder.
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		if err := refusePrivateArguments(dir, argv[1:], privateLocations(root)); err != nil {
			return fmt.Errorf("step %s: %w", step.ID, err)
		}
		allowed := slices.Clone(p.ScriptPolicy.AllowedArgvPatterns)
		if len(allowed) == 0 {
			allowed = []string{step.Script.Binary, step.Script.Binary + " *"}
		}
		decision, err := newCommandGate().CheckCommand(ctx, computer.CommandPolicyRequest{
			Command:          shellLine(argv),
			AllowedCommands:  allowed,
			EnforceAllowlist: true,
			Root:             root,
		})
		if err != nil {
			return fmt.Errorf("step %s: %w", step.ID, err)
		}
		if decision.Blocked() {
			// The reason can quote the command, and an argument can be an input.
			return fmt.Errorf("step %s was refused by the command gate (%s)", step.ID, decision.Rule)
		}
	}
	return nil
}

// shellLine spells argv the way a shell would have to be told it, so the gate
// reads one word per argument.
func shellLine(argv []string) string {
	words := make([]string, len(argv))
	for i, arg := range argv {
		if arg != "" && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-") == "" {
			words[i] = arg
			continue
		}
		words[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(words, " ")
}

// shellWords is the argv that shellLine spelled, or the words of a plain line.
func shellWords(line string) []string {
	var words []string
	var word strings.Builder
	started, quoted := false, false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case quoted && c == '\'':
			quoted = false
		case quoted:
			word.WriteByte(c)
		case c == '\'':
			quoted, started = true, true
		case c == '\\' && i+1 < len(line):
			i++
			word.WriteByte(line[i])
			started = true
		case c == ' ' || c == '\t':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteByte(c)
			started = true
		}
	}
	if started {
		words = append(words, word.String())
	}
	return words
}
