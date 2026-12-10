package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// logEnv points the durable log at a fresh absolute temp directory. Under
// `go test` the log is disabled without JARVIS_LOG_DIR, so every test that
// wants a log sets it. Tests here swap os.Args, os.Stdin and os.Stderr and
// therefore never run in parallel.
func logEnv(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "logs")
	t.Setenv("JARVIS_LOG_DIR", dir)
	t.Setenv("JARVIS_FILE_LOG", "")
	t.Setenv("JARVIS_LOG_LEVEL", "")
	return dir
}

func withStdin(t *testing.T, data string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(data); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })
}

// swapStderr points os.Stderr at a temp file and returns a reader of it.
func swapStderr(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = old; _ = f.Close() })
	return func() string {
		b, _ := os.ReadFile(f.Name())
		return string(b)
	}
}

func setArgs(t *testing.T, args ...string) {
	t.Helper()
	old := os.Args
	os.Args = append([]string{"jarvis"}, args...)
	t.Cleanup(func() { os.Args = old })
}

func readLog(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "jarvis.log"))
	if err != nil {
		t.Fatalf("no live log: %v", err)
	}
	return string(b)
}

func TestServeWritesMarkersAndLeavesStdoutToTheProtocol(t *testing.T) {
	dir := logEnv(t)
	root := t.TempDir()
	hello, err := json.Marshal(serve.Request{ID: "hello", Op: serve.OpHello})
	if err != nil {
		t.Fatal(err)
	}
	withStdin(t, string(hello)+"\n")
	stderr := swapStderr(t)
	setArgs(t, "serve", "--root", root)
	out, err := captureStdout(t, run)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	if len(lines) == 0 || len(lines[0]) == 0 {
		t.Fatalf("serve answered nothing: %q (stderr %q)", out, stderr())
	}
	for _, l := range lines {
		var r serve.Response
		if err := json.Unmarshal(l, &r); err != nil || r.ID != "hello" {
			t.Fatalf("stdout carries something other than a protocol response: %q", l)
		}
	}
	if bytes.Contains(out, []byte("jarvis serve")) || bytes.Contains(out, []byte("starting")) {
		t.Fatalf("log text reached stdout: %q", out)
	}
	got := readLog(t, dir)
	for _, want := range []string{"--- jarvis serve start pid ", " INFO [serve] starting args=", "--- jarvis serve end pid ", "(outcome ok)"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
}

func TestServeMirrorsStderrAndDrainedEngineLogsKeepingStderr(t *testing.T) {
	dir := logEnv(t)
	withStdin(t, "")
	stderr := swapStderr(t)
	old := drainGussetLogs
	drainGussetLogs = func(w io.Writer) (int, error) {
		return io.WriteString(w, "gusset: worker respawned after panic\n")
	}
	t.Cleanup(func() { drainGussetLogs = old })
	setArgs(t, "serve", "--root", t.TempDir())
	if _, err := captureStdout(t, run); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr(), "gusset: worker respawned after panic") {
		t.Errorf("stderr no longer shows the engine log: %q", stderr())
	}
	if got := readLog(t, dir); !strings.Contains(got, "WARN [stderr] gusset: worker respawned after panic") {
		t.Errorf("engine log not mirrored:\n%s", got)
	}
}

func TestMirrorStderrCatchesDirectWritesAndRestores(t *testing.T) {
	read := swapStderr(t)
	real := os.Stderr
	var mirror bytes.Buffer
	restore := mirrorStderr(&mirror)
	if os.Stderr == real {
		t.Fatal("os.Stderr was not swapped")
	}
	if _, err := io.WriteString(os.Stderr, "manvi serve: internal defect: boom\n"); err != nil {
		t.Fatal(err)
	}
	restore()
	if os.Stderr != real {
		t.Fatal("os.Stderr was not restored")
	}
	if want := "manvi serve: internal defect: boom\n"; read() != want || mirror.String() != want {
		t.Fatalf("real %q, mirror %q", read(), mirror.String())
	}
}

func TestServeFailureIsLoggedWithItsExitCode(t *testing.T) {
	dir := logEnv(t)
	swapStderr(t)

	// 1. `jarvis serve --help` exits 0 and skips durable log setup.
	setArgs(t, "serve", "--help")
	if out, err := captureStdout(t, run); err != nil || len(out) != 0 {
		t.Fatalf("serve --help: out=%q err=%v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "jarvis.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("serve --help should not create durable log, stat err=%v", err)
	}

	// 2. `jarvis serve --bogus-flag` fails at flag parsing with exitUsage (2).
	setArgs(t, "serve", "--bogus-flag")
	if err := run(); exitCode(err) != exitUsage {
		t.Fatalf("serve --bogus-flag exit = %d (%v), want %d", exitCode(err), err, exitUsage)
	}

	// 3. A runtime failure inside `serve` (e.g., unreadable stdin) is logged
	// with its exit code.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	_ = r.Close() // closed reader forces serve.Serve to return an I/O error
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	setArgs(t, "serve", "--root", t.TempDir())
	if err := run(); err == nil {
		t.Fatal("expected serve to fail on closed stdin")
	}
	got := readLog(t, dir)
	if !strings.Contains(got, "ERROR [serve] serve failed err=") || !strings.Contains(got, "(outcome exit 1)") {
		t.Errorf("log:\n%s", got)
	}
}

func TestLogsJSONShape(t *testing.T) {
	dir := logEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"jarvis.log": "l1\nl2\nl3\n", "manvi.log": "not ours\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setArgs(t, "logs", "--json", "--tail", "2")
	out, err := captureStdout(t, run)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Dir       string `json:"dir"`
		Enabled   bool   `json:"enabled"`
		Retention struct {
			Days         int   `json:"days"`
			MaxDirBytes  int64 `json:"max_dir_bytes"`
			MaxFileBytes int64 `json:"max_file_bytes"`
		} `json:"retention"`
		Files []struct {
			Name     string    `json:"name"`
			Path     string    `json:"path"`
			Stem     string    `json:"stem"`
			Live     bool      `json:"live"`
			Bytes    int64     `json:"bytes"`
			Modified time.Time `json:"modified"`
		} `json:"files"`
		Tail struct {
			Stem  string   `json:"stem"`
			Lines []string `json:"lines"`
		} `json:"tail"`
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if rep.Dir != dir || !rep.Enabled || rep.Retention.Days != 7 || rep.Retention.MaxDirBytes != 64<<20 {
		t.Errorf("report = %+v", rep)
	}
	if len(rep.Files) != 1 || rep.Files[0].Stem != "jarvis" {
		t.Errorf("files = %+v (manvi.log is not ours)", rep.Files)
	}
	if rep.Tail.Stem != "jarvis" || strings.Join(rep.Tail.Lines, ",") != "l2,l3" {
		t.Errorf("tail = %+v", rep.Tail)
	}
}

func TestLogsPathAndBadArguments(t *testing.T) {
	dir := logEnv(t)
	var out, errOut bytes.Buffer
	if err := logsCommand([]string{"--path"}, &out, &errOut); err != nil || strings.TrimSpace(out.String()) != dir {
		t.Fatalf("--path = %q, %v", out.String(), err)
	}
	err := logsCommand([]string{"--tail", "-1"}, io.Discard, &errOut)
	var exit *exitError
	if !errors.As(err, &exit) || exit.code != exitUsage {
		t.Fatalf("bad arguments: %v", err)
	}
}

func TestOnlyServePrunes(t *testing.T) {
	dir := logEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "jarvis.2026-01-01T000000Z.log")
	if err := os.WriteFile(stale, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * 24 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if !durableLogOptions("serve").Prune || durableLogOptions("replay").Prune || durableLogOptions("doctor").Prune {
		t.Fatal("only serve may prune")
	}
	// logs reads the directory and a non-serve logger opens it; neither prunes.
	var out bytes.Buffer
	if err := logsCommand(nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	lg := openDurableLog("replay")
	lg.Slog().Info("probe")
	closeCtx(lg)
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("a non-serve mode pruned the directory: %v", err)
	}
	withStdin(t, "")
	swapStderr(t)
	setArgs(t, "serve", "--root", t.TempDir())
	if _, err := captureStdout(t, run); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(stale); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("serve did not prune the expired archive")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// The test binary must never write to the real per-user log directory: with
// no JARVIS_LOG_DIR the shared package is disabled under `go test`.
func TestTestsNeverWriteTheRealUserLogDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv("JARVIS_LOG_DIR", "")
	t.Setenv("JARVIS_FILE_LOG", "")
	withStdin(t, "")
	swapStderr(t)
	setArgs(t, "serve", "--root", t.TempDir())
	if _, err := captureStdout(t, run); err != nil {
		t.Fatal(err)
	}
	if lg := openDurableLog("serve"); lg.Enabled() {
		t.Error("the durable log is enabled under go test with no explicit directory")
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("HOME was written to: %v", entries)
	}
}

func TestDoctorReportsLogStatusAndKeepsDiagnosticFields(t *testing.T) {
	dir := logEnv(t)
	raw, err := json.Marshal(doctorReport{Diagnostic: app.Diagnostic{Platform: "p", Qualification: "q"}, Log: currentLogStatus()})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"platform", "qualification", "gusset", "log"} {
		if _, ok := m[k]; !ok {
			t.Errorf("doctor output lacks %q: %s", k, raw)
		}
	}
	var l logStatus
	if err := json.Unmarshal(m["log"], &l); err != nil || l.Dir != dir || !l.Enabled {
		t.Errorf("log = %+v, %v", l, err)
	}
	t.Setenv("JARVIS_FILE_LOG", "0")
	if currentLogStatus().Enabled {
		t.Error("JARVIS_FILE_LOG=0 still reports enabled")
	}
}

func closeCtx(lg interface{ Close(context.Context) }) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lg.Close(ctx)
}

func TestServePanicIsLoggedAsPanicAndStillPanics(t *testing.T) {
	dir := logEnv(t)
	withStdin(t, "")
	swapStderr(t)
	old := drainGussetLogs
	drainGussetLogs = func(io.Writer) (int, error) { panic("engine drain exploded") }
	t.Cleanup(func() { drainGussetLogs = old })
	setArgs(t, "serve", "--root", t.TempDir())
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		_, _ = captureStdout(t, run)
	}()
	got := readLog(t, dir)
	if !strings.Contains(got, "ERROR [serve] serve panicked panic=\"engine drain exploded\"") || !strings.Contains(got, "(outcome panic)") {
		t.Errorf("log:\n%s", got)
	}
}

func TestLogWriteFailureIsReportedOnTheRealStderrOnce(t *testing.T) {
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JARVIS_LOG_DIR", file) // a regular file where the directory should be
	t.Setenv("JARVIS_FILE_LOG", "")
	withStdin(t, "")
	stderr := swapStderr(t)
	setArgs(t, "serve", "--root", t.TempDir())
	out, err := captureStdout(t, run)
	if err != nil || len(out) != 0 {
		t.Fatalf("serve = %q, %v", out, err)
	}
	if n := strings.Count(stderr(), "durable log:"); n != 1 {
		t.Errorf("log failure reported %d times on stderr: %q", n, stderr())
	}
}
