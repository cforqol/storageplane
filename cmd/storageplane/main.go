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
	"github.com/cforqol/storageplane/internal/router"
)

// shutdownGrace bounds how long in-flight requests may finish after a stop signal.
const shutdownGrace = 15 * time.Second

// Set via -ldflags at build time.
var (
	version = "0.0.0-dev"
	commit  = "unknown"
)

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
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *showVersion {
		_, err := fmt.Fprintf(stdout, "storageplane-gateway %s (%s)\n", version, commit)
		return err
	}

	log := slog.New(slog.NewJSONHandler(stderr, nil))

	if *configPath != "" {
		// Invalid configuration is fatal: report it to the caller, never serve with it.
		if _, err := config.Load(*configPath, config.WithLogger(log)); err != nil {
			return err
		}
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	return serve(ctx, ln, router.New(), log, ready, shutdownGrace)
}

// serve runs handler on ln until ctx is cancelled, then shuts down gracefully.
func serve(ctx context.Context, ln net.Listener, handler http.Handler, log *slog.Logger, ready chan<- string, grace time.Duration) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	log.Info("starting", "addr", ln.Addr().String(), "version", version, "commit", commit)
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
