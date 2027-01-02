package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/mcpserver"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// gatewayCloseTimeout bounds how long a stopping gateway waits for its clients.
const gatewayCloseTimeout = 3 * time.Second

func usageErrorf(format string, args ...any) error {
	return &exitError{code: exitUsage, err: fmt.Errorf(format, args...)}
}

func checkIdleExit(d time.Duration) error {
	if d <= 0 || d > serve.MaxIdleExit {
		return usageErrorf("--idle-exit needs a duration between 1ns and %s, not %s", serve.MaxIdleExit, d)
	}
	return nil
}

func checkGateway(addrFlag, addr, tokenFlag, tokenFile string) error {
	if addr == "" {
		if tokenFile != "" {
			return usageErrorf("%s applies to %s", tokenFlag, addrFlag)
		}
		return nil
	}
	if err := errors.Join(mcpserver.ValidateLoopbackAddr(addr), mcpserver.ValidateTokenFile(tokenFile)); err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	return nil
}

// runMCP serves MCP on stdio, or on the loopback gateway with --http. Runs live
// in a `jarvis serve` host behind the agent socket: the workbench's when one is
// open on this root, else a daemon started here on the first tool call.
func runMCP(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*mcpFlags)
	if err := errors.Join(checkIdleExit(opts.idleExit), checkGateway("--http", opts.http, "--token-file", opts.tokenFile)); err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	mode, err := resolveAgentMode(opts.yolo)
	if err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	root, err := resolveMCPRoot(opts.root)
	if err != nil {
		return err
	}
	var sock string
	if mcpserver.SocketsSupported() {
		if sock, err = mcpserver.AgentSocketPath(opts.socket, root, mode); err != nil {
			return &exitError{code: exitUsage, err: err}
		}
	} else if opts.socket != "" {
		return usageErrorf("--socket needs a platform with authenticated unix sockets (linux or darwin)")
	}

	ctx, stop := untilTerminated(ctx)
	defer stop()
	// With a host behind the socket this App only gates calls.
	cfg := opts.appConfig(root, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank, cfg.Operator = opts.broker, opts.verifier, opts.bank, operatorFor(mode)
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()

	var caller mcpserver.Caller
	if sock != "" {
		caller = mcpserver.NewSocketCaller(mcpserver.SocketConfig{
			Path:  sock,
			Start: func() (<-chan error, error) { return startDaemon(opts, root, sock, mode) },
		})
	} else if caller, err = mcpserver.NewAppCaller(ctx, a, mode); err != nil {
		return err
	}
	defer func() { _ = caller.Close() }()
	server, err := mcpserver.NewServer(mcpserver.ServerConfig{App: a, Caller: caller, Mode: mode, Version: buildVersion()})
	if err != nil {
		return err
	}
	if opts.http == "" {
		return server.ServeStdio(ctx, stdin, stdout)
	}
	gateway, err := mcpserver.Start(mcpserver.Config{ListenAddr: opts.http, TokenFile: opts.tokenFile, Server: server, Log: stderr})
	if err != nil {
		return err
	}
	<-ctx.Done()
	return closeGateway(gateway)
}

func closeGateway(g *mcpserver.Gateway) error {
	ctx, cancel := context.WithTimeout(context.Background(), gatewayCloseTimeout)
	defer cancel()
	return g.Close(ctx)
}

// startDaemon starts a detached `jarvis serve --listen` that outlives this
// process, so runs survive an MCP client restart. Its output goes to the null
// device (a pipe would break when this process ends); `jarvis logs` has its log.
func startDaemon(opts *mcpFlags, root, sock string, mode app.AgentMode) (<-chan error, error) {
	bin, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := []string{"serve", "--listen", sock, "--idle-exit", opts.idleExit.String(), "--root", root}
	for _, f := range [][2]string{{"--broker", opts.broker}, {"--verifier", opts.verifier}, {"--bank", opts.bank}} {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	cmd := exec.Command(bin, args...)
	// The mode came from a flag or this environment; say which, so the daemon
	// cannot read a different one.
	cmd.Env = append(os.Environ(), "JARVIS_AGENT_MODE="+string(mode))
	detachDaemonCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}

// resolveMCPRoot resolves the product root. An MCP host runs a plugin's command
// in the plugin's own directory (plugins/jarvis), so the default "." looks up to
// four parents for the checkout; the manifest then needs no path of its own.
func resolveMCPRoot(raw string) (string, error) {
	root, err := filepath.Abs(raw)
	if err != nil || raw != "." {
		return root, err
	}
	dir := root
	for range 5 {
		if isJarvisRoot(dir) {
			return dir, nil
		}
		dir = filepath.Dir(dir)
	}
	return root, nil
}

func isJarvisRoot(dir string) bool {
	for _, name := range []string{"profiles", "examples"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// hostAgentSocket serves a on the default agent socket for as long as a stdio
// host lives, so an agent's `jarvis mcp` reaches the runs the workbench holds
// instead of a second App on the same root. The workbench does not need it:
// when it cannot be served the reason is logged and the host carries on.
func hostAgentSocket(ctx context.Context, a *app.App, root string, stderr io.Writer) (stop func()) {
	if !mcpserver.SocketsSupported() {
		return func() {}
	}
	skip := func(err error) func() {
		_, _ = fmt.Fprintf(stderr, "jarvis serve: no agent socket: %v\n", err)
		return func() {}
	}
	mode, err := resolveAgentMode(false)
	if err != nil {
		return skip(err)
	}
	path, err := mcpserver.AgentSocketPath("", root, mode)
	if err != nil {
		return skip(err)
	}
	server, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:    path,
		Options: serve.Options{HardRules: true, Modules: []serve.Module{a.AgentModule(mode)}},
		// Its life is the stdio host's: never idle.
		BackgroundActivity: func() int { return 1 },
		IdleExit:           serve.MaxIdleExit,
		Log:                stderr,
	})
	if err != nil {
		return skip(err)
	}
	if mode == app.AgentModeYolo {
		_, _ = fmt.Fprintln(stderr, "jarvis serve: JARVIS_AGENT_MODE=yolo: agents on this host's socket may promote capabilities and write stored inputs")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(ctx); err != nil {
			_, _ = fmt.Fprintf(stderr, "jarvis serve: agent socket stopped: %v\n", err)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func validSocketFlag(path string) bool {
	return filepath.IsAbs(path) && !strings.ContainsRune(path, 0)
}
