package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if err := disableGitAutoMaintenance(); err != nil {
		os.Stderr.WriteString("cmd/dev tests: " + err.Error() + "\n")
		os.Exit(2)
	}
	os.Exit(m.Run())
}

// disableGitAutoMaintenance appends to any GIT_CONFIG_COUNT entries the
// environment already carries rather than replacing them.
func disableGitAutoMaintenance() error {
	n := 0
	if raw := os.Getenv("GIT_CONFIG_COUNT"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			return fmt.Errorf("GIT_CONFIG_COUNT=%q is not a count", raw)
		}
		n = parsed
	}
	for _, kv := range [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}} {
		i := strconv.Itoa(n)
		if err := os.Setenv("GIT_CONFIG_KEY_"+i, kv[0]); err != nil {
			return err
		}
		if err := os.Setenv("GIT_CONFIG_VALUE_"+i, kv[1]); err != nil {
			return err
		}
		n++
	}
	return os.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(n))
}

// Every git fetch and commit ends by starting "git maintenance run --auto
// --detach". The detached process outlives the command that started it, and in
// a fixture repository under t.TempDir it can still be writing objects/pack
// when the test's cleanup removes the directory:
// "TempDir RemoveAll cleanup: unlinkat .../objects/pack: directory not empty"
// failed TestBootstrapAdvancesAnExistingCheckoutToABumpedPin on Linux CI.
// TestMain turns automatic maintenance off for this process and every git and
// go run it starts, so no git command a test runs leaves a writer behind.
func TestGitAutoMaintenanceIsOffForTests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := t.TempDir()
	if _, err := git(ctx, repo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"maintenance.auto": "false", "gc.auto": "0"} {
		out, err := exec.CommandContext(ctx, "git", "-C", repo, "config", "--get", key).Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("git config %s = %q (%v), want %q: a detached maintenance run can outlive the test and race its TempDir cleanup", key, got, err, want)
		}
	}
}
