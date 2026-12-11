// SPDX-License-Identifier: AGPL-3.0-or-later

// Command storageplane is the gateway binary (built as storageplane-gateway).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/metrics"
	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
	"github.com/cforqol/storageplane/internal/version"
)

// shutdownGrace bounds how long in-flight requests may finish after a stop signal.
const shutdownGrace = 15 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil); err != nil {
		fmt.Fprintln(os.Stderr, "storageplane-gateway:", err)
		os.Exit(1)
	}
}

// run parses args, serves until ctx is cancelled and shuts down gracefully.
// If ready is non-nil the bound listen address is sent on it once serving.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, ready chan<- string) error {
	fs := flag.NewFlagSet("storageplane-gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("listen", "127.0.0.1:8080", "listen address (loopback; a TLS-terminating proxy fronts it)")
	configPath := fs.String("config", "", "path to the remotes file (YAML)")
	logLevel := fs.String("log-level", "info", "log level: debug, info, warn or error")
	showVersion := fs.Bool("version", false, "print version and exit")
	dev := fs.Bool("dev", false, "dev mode: loopback-only listener, every request served as -dev-identity")
	rcloneBin := fs.String("rclone-bin", "", "rclone binary used to read each remote's feature report (`rclone backend features`); empty skips the report")
	devID := fs.String("dev-identity", "dev", "identity used for every request in dev mode")
	if err := fs.Parse(args); err != nil {
		return err
	}
	devIDSet := false
	fs.Visit(func(f *flag.Flag) { devIDSet = devIDSet || f.Name == "dev-identity" })

	if *showVersion {
		_, err := fmt.Fprintf(stdout, "storageplane-gateway %s\n", version.String())
		return err
	}

	level, err := logging.ParseLevel(*logLevel)
	if err != nil {
		return err
	}
	log := logging.New(stderr, level)

	var idMiddleware func(http.Handler) http.Handler
	adminGuard := func(next http.Handler) http.Handler { return next }
	switch {
	case *dev:
		if err := config.LoopbackOnly(*addr); err != nil {
			return fmt.Errorf("dev mode: %w", err)
		}
		var fixed func(http.Handler) http.Handler
		if fixed, err = identity.Fixed(*devID); err != nil {
			return fmt.Errorf("dev-identity: %w", err)
		}
		// The guard runs first, on every route: a browser page must not reach the API.
		idMiddleware = func(next http.Handler) http.Handler { return identity.DevGuard(fixed(next)) }
		// The admin listener has no identity to fix, but DNS rebinding reaches it as well.
		adminGuard = identity.DevGuard
		log.Warn("dev mode: every request is served as a fixed identity; never use outside a developer machine", "cn_hash", identity.Hash(*devID))
	case devIDSet:
		return errors.New("-dev-identity needs -dev")
	}

	var cfg *config.Config
	var lst config.Listeners
	var trigger <-chan struct{}
	if *configPath != "" {
		// SIGHUP is taken before the first build and kept until run returns, the shutdown
		// grace included: it must never reach its default action, which ends the process.
		sigCtx, stopSig := context.WithCancel(context.Background())
		defer stopSig()
		trigger = reloadSignal(sigCtx)
		// Invalid configuration is fatal at startup: report it to the caller,
		// never serve with it. A later reload keeps the old one instead.
		if cfg, err = config.Load(*configPath, config.WithLogger(log)); err != nil {
			return err
		}
		lst = cfg.Listeners()
	}
	reg := metrics.New(version.Version)
	bld := &builder{log: log, rcloneBin: *rcloneBin, fixedID: idMiddleware, metrics: reg, noHealthz: lst.Admin != ""}
	snap, err := bld.build(ctx, cfg)
	if err != nil {
		return err
	}
	api := newServed(snap)
	defer api.close()
	if *configPath != "" {
		rctx, stopReload := context.WithCancel(ctx)
		reloaded := make(chan struct{})
		rl := &reloader{log: log, path: *configPath, b: bld, v: api, current: lst, done: onReload, count: reg.Reload}
		go func() { defer close(reloaded); rl.run(rctx, trigger) }()
		defer func() { stopReload(); <-reloaded }()
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() { _ = ln.Close() }()
	listeners := []listener{{"client", ln, logging.Middleware(log)(api)}}

	if lst.Admin != "" {
		aln, err := lc.Listen(ctx, "tcp", lst.Admin)
		if err != nil {
			return fmt.Errorf("admin listen: %w", err)
		}
		defer func() { _ = aln.Close() }()
		listeners = append(listeners, listener{"admin", aln, logging.Middleware(log)(adminGuard(router.AdminWith(reg.Handler())))})
	}
	if lst.UnixSocket != "" {
		uln, err := listenUnix(ctx, lst.UnixSocket, lst.UnixSocketMode)
		if err != nil {
			return fmt.Errorf("unix socket: %w", err)
		}
		defer func() { _ = uln.Close() }()
		// Peers on the socket are the co-located proxy: trusted for the identity header.
		listeners = append(listeners, listener{"unix", uln, logging.Middleware(log)(identity.TrustListener(api))})
	}
	err = serveAll(ctx, listeners, log, ready, shutdownGrace)
	if afterServe != nil {
		afterServe()
	}
	return err
}

// afterServe, when set, runs once serving has ended, before run releases anything it holds
// (the SIGHUP handler included). Tests use it to look at that moment.
var afterServe func()

// listener is one bound socket and the handler behind it.
type listener struct {
	name    string
	ln      net.Listener
	handler http.Handler
}

// listenUnix binds a unix socket at path with exactly mode. A stale socket file
// from a crashed run is replaced; a live one, or any other kind of file, is an
// error. Closing the listener removes the socket file.
func listenUnix(ctx context.Context, path string, mode os.FileMode) (net.Listener, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s exists and is not a socket", path)
	default:
		dialCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		var d net.Dialer
		if c, err := d.DialContext(dialCtx, "unix", path); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("%s is in use by another process", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	// Create the socket with no wider access than mode from the first instant.
	old := syscall.Umask(int(^mode & 0o777))
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// aboutRunner runs `rclone about`; nil executes the binary. Tests replace it.
var aboutRunner caps.Runner

// writeProbe checks that an upstream really accepts writes; tests replace it.
var writeProbe = func(ctx context.Context, c *upstream.Client) error { return upstream.ProbeWrite(ctx, c) }

// featureSource builds the reader of rclone's feature report; tests replace it.
var featureSource = func(bin string) caps.Source { return caps.NewCLI(bin, nil) }

// upstreamOptions applies the configured timeouts; zero values keep the
// upstream client's defaults.
func upstreamOptions(t config.Timeouts, log *slog.Logger) []upstream.Option {
	opts := []upstream.Option{upstream.WithLogger(log)}
	if t.Connect > 0 {
		opts = append(opts, upstream.WithConnectTimeout(t.Connect))
	}
	if t.TLSHandshake > 0 {
		opts = append(opts, upstream.WithTLSHandshakeTimeout(t.TLSHandshake))
	}
	if t.Response > 0 {
		opts = append(opts, upstream.WithResponseTimeout(t.Response))
	}
	return opts
}

// policyFor turns a remote's grants into its access policy. No grants means a
// policy that denies everything.
func policyFor(grants []config.Grant) *policy.Policy {
	gs := make([]policy.Grant, len(grants))
	for i, g := range grants {
		gs[i] = policy.Grant{CN: g.CN, Prefix: g.Prefix, Write: g.Mode == config.ModeRW}
	}
	return policy.New(gs)
}

// identityConfig maps the file's identity block to the middleware settings. The
// shared secret comes from the environment variable the file names.
func identityConfig(c config.Identity, getenv func(string) string) (identity.Config, error) {
	out := identity.Config{Header: c.Header, Trusted: c.TrustedProxies, SecretHeader: c.SecretHeader}
	if c.SecretEnv != "" {
		v := getenv(c.SecretEnv)
		if v == "" {
			return identity.Config{}, fmt.Errorf("identity.secret_env: environment variable %s is not set", c.SecretEnv)
		}
		out.Secret = []byte(v)
	}
	return out, nil
}

// serve runs handler on ln until ctx is cancelled, then shuts down gracefully.
func serve(ctx context.Context, ln net.Listener, handler http.Handler, log *slog.Logger, ready chan<- string, grace time.Duration) error {
	return serveAll(ctx, []listener{{"client", ln, handler}}, log, ready, grace)
}

// newServer is the http.Server of one listener. There is no overall write
// timeout, because transfers can be long: a client that stops reading is cut by
// the per-write deadline the router sets (limits.idle_timeout).
func newServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute, // keep-alive connections with no request
		MaxHeaderBytes:    16 << 10,        // a path is at most limits.max_path_length
	}
}

// serveAll runs every listener until ctx is cancelled or one of them fails,
// then shuts all of them down within grace. The first listener is the client
// one: its address is what ready receives.
func serveAll(ctx context.Context, ls []listener, log *slog.Logger, ready chan<- string, grace time.Duration) error {
	srvs := make([]*http.Server, len(ls))
	serveErr := make(chan error, len(ls))
	for i, l := range ls {
		srvs[i] = newServer(l.handler)
		go func(s *http.Server, ln net.Listener) { serveErr <- s.Serve(ln) }(srvs[i], l.ln)
	}

	client := ls[0].ln.Addr().String()
	log.Info("starting", "addr", client, "version", version.Version, "commit", version.Commit)
	for _, l := range ls[1:] {
		log.Info("listener started", "listener", l.name, "addr", l.ln.Addr().String())
	}
	if ready != nil {
		ready <- client
	}

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server failed", "err", err)
			for _, s := range srvs {
				_ = s.Close()
			}
			// A listener is closed when its Serve call returns, which can be after
			// Close above for a server that had not started yet: wait for all.
			for range len(ls) - 1 {
				if e := <-serveErr; !errors.Is(e, http.ErrServerClosed) {
					log.Error("server failed", "err", e)
				}
			}
			return err
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		var first error
		for _, s := range srvs {
			if err := s.Shutdown(shutdown); err != nil && first == nil {
				first = err
			}
		}
		if first != nil {
			log.Error("shutdown failed", "err", first)
			return first
		}
	}
	log.Info("stopped")
	return nil
}
