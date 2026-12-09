// Command storageplane is the gateway binary (built as storageplane-gateway).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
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
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *showVersion {
		_, err := fmt.Fprintf(stdout, "storageplane-gateway %s\n", version.String())
		return err
	}

	level, err := logging.ParseLevel(*logLevel)
	if err != nil {
		return err
	}
	log := logging.New(stderr, level)

	var routes []router.Option
	var idCfg identity.Config
	if *configPath != "" {
		// Invalid configuration is fatal: report it to the caller, never serve with it.
		cfg, err := config.Load(*configPath, config.WithLogger(log))
		if err != nil {
			return err
		}
		if idCfg, err = identityConfig(cfg.Identity(), os.Getenv); err != nil {
			return err
		}
		for _, r := range cfg.Remotes() {
			c, err := upstream.New(r, upstreamOptions(r.Upstream.Timeouts, log)...)
			if err != nil {
				return fmt.Errorf("remote %q: %w", r.Name, err)
			}
			defer c.Close()
			opts := []router.RemoteOption{
				router.MaxObjectSize(r.Limits.MaxObjectSize),
				router.MaxPathLength(r.Limits.MaxPathLength),
				router.MaxNameLength(r.Limits.MaxNameLength),
				router.IdleTimeout(r.Limits.IdleTimeout),
				router.Authorize(policyFor(r.Grants)),
			}
			if !r.ReadOnly {
				opts = append(opts, router.Writable())
			}
			if len(r.Grants) == 0 {
				log.Warn("remote has no grants: every request to it is denied", "remote", r.Name)
			}
			routes = append(routes, router.WithRemote(r.Name, c, opts...))
		}
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	handler := logging.Middleware(log)(identity.Middleware(idCfg)(router.New(routes...)))
	return serve(ctx, ln, handler, log, ready, shutdownGrace)
}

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
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	log.Info("starting", "addr", ln.Addr().String(), "version", version.Version, "commit", version.Commit)
	if ready != nil {
		ready <- ln.Addr().String()
	}

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server failed", "err", err)
			return err
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			log.Error("shutdown failed", "err", err)
			return err
		}
	}
	log.Info("stopped")
	return nil
}
