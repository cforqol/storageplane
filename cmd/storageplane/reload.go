// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/ratelimit"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/space"
	"github.com/cforqol/storageplane/internal/upstream"
)

// snapshot is one served configuration: the API handler and the upstream
// clients behind it.
type snapshot struct {
	api     http.Handler
	clients []*upstream.Client
	remotes int
}

// close releases the idle connections of the snapshot's clients. A client stays
// usable after it, so a request still running on an old snapshot finishes.
func (s *snapshot) close() {
	for _, c := range s.clients {
		c.Close()
	}
}

// builder turns a configuration into a snapshot. Every build runs the write
// probe and the capability derivation again, so a reload sees what changed
// upstream since the last one (#32, #57).
type builder struct {
	log       *slog.Logger
	rcloneBin string
	fixedID   func(http.Handler) http.Handler // dev mode: replaces the identity middleware
	metrics   router.Recorder                 // survives reloads; nil records nothing
	noHealthz bool                            // the admin listener bound at startup serves healthz, not the client one
}

// builtRemote is one remote made by build.
type builtRemote struct {
	client *upstream.Client
	opts   []router.RemoteOption
	err    error
}

// build assembles the handler for cfg; a nil cfg serves no remotes.
func (b *builder) build(ctx context.Context, cfg *config.Config) (*snapshot, error) {
	var routes []router.Option
	var idCfg identity.Config
	snap := &snapshot{}
	if cfg != nil {
		var err error
		if idCfg, err = identityConfig(cfg.Identity(), os.Getenv); err != nil {
			return nil, err
		}
		var src caps.Source
		if b.rcloneBin != "" {
			src = featureSource(b.rcloneBin)
		}
		// The remotes are probed together, so a build takes as long as the slowest
		// probe and not the sum of them (#70). Order is kept by index.
		remotes := cfg.Remotes()
		built := make([]builtRemote, len(remotes))
		var wg sync.WaitGroup
		for i, r := range remotes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := upstream.New(r, upstreamOptions(r.Upstream.Timeouts, b.log)...)
				if err != nil {
					built[i].err = fmt.Errorf("remote %q: %w", r.Name, err)
					return
				}
				built[i].client = c
				built[i].opts = b.remoteOptions(ctx, r, c, src)
			}()
		}
		wg.Wait()
		for _, br := range built {
			if br.client != nil {
				snap.clients = append(snap.clients, br.client)
			}
		}
		for i, r := range remotes {
			if built[i].err != nil {
				snap.close() // every client made so far, not just those before the failure
				return nil, built[i].err
			}
			routes = append(routes, router.WithRemote(r.Name, built[i].client, built[i].opts...))
		}
		snap.remotes = len(snap.clients)
	}
	if b.noHealthz {
		// The admin listener serves healthz; the client listener must not. This follows
		// the listeners bound at startup, never the file being reloaded.
		routes = append(routes, router.WithoutHealthz())
	}
	if b.metrics != nil {
		routes = append(routes, router.Metrics(b.metrics))
	}
	mw := b.fixedID
	if mw == nil {
		mw = identity.Middleware(idCfg)
	}
	snap.api = mw(router.New(routes...))
	return snap, nil
}

func (b *builder) remoteOptions(ctx context.Context, r config.Remote, c *upstream.Client, src caps.Source) []router.RemoteOption {
	opts := []router.RemoteOption{
		router.MaxObjectSize(r.Limits.MaxObjectSize),
		router.MaxPathLength(r.Limits.MaxPathLength),
		router.MaxNameLength(r.Limits.MaxNameLength),
		router.IdleTimeout(r.Limits.IdleTimeout),
		router.DirMoveTimeout(r.Limits.DirMoveTimeout),
		router.Authorize(policyFor(r.Grants)),
	}
	if l := ratelimit.New(r.Limits.RequestsPerSecond, r.Limits.Burst, nil); l != nil {
		opts = append(opts, router.RateLimit(l))
	}
	if b.rcloneBin != "" {
		// Applies only where the remote reports can_about; the router decides.
		about := space.NewAbout(space.Spec{Bin: b.rcloneBin, Remote: r.Upstream.Rclone.Remote, Config: r.Upstream.Rclone.Config, Name: r.Name}, aboutRunner, nil, b.log)
		opts = append(opts, router.FreeSpace(about.Free))
	}
	opts = append(opts, router.Capabilities(caps.Resolve(ctx, b.log, caps.Spec{
		Name: r.Name, ReadOnly: r.ReadOnly, Remote: r.Upstream.Rclone.Remote, Config: r.Upstream.Rclone.Config,
	}, func(ctx context.Context) error { return writeProbe(ctx, c) }, src)))
	if len(r.Grants) == 0 {
		b.log.Warn("remote has no grants: every request to it is denied", "remote", r.Name)
	}
	return opts
}

// served is the handler the listeners call. Swapping it is atomic: a request
// runs start to finish on the snapshot it began on.
type served struct {
	mu   sync.Mutex // guards snap
	snap *snapshot
	h    atomic.Pointer[http.Handler]
}

func newServed(s *snapshot) *served {
	v := &served{snap: s}
	v.h.Store(&s.api)
	return v
}

func (v *served) ServeHTTP(w http.ResponseWriter, r *http.Request) { (*v.h.Load()).ServeHTTP(w, r) }

// swap serves next from now on and releases the previous snapshot.
func (v *served) swap(next *snapshot) {
	v.mu.Lock()
	old := v.snap
	v.snap = next
	v.h.Store(&next.api)
	v.mu.Unlock()
	old.close()
}

// close releases the current snapshot at shutdown.
func (v *served) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.snap.close()
}

// reloader re-reads the configuration file on every trigger.
type reloader struct {
	log     *slog.Logger
	path    string
	b       *builder
	v       *served
	current config.Listeners
	// done, when set, is told after each attempt whether it succeeded.
	done func(ok bool)
	// count, when set, records the outcome of each attempt.
	count func(ok bool)
}

// run handles triggers until ctx ends. A reload that fails for any reason
// keeps the configuration in service and is logged; one never stops the
// gateway.
func (rl *reloader) run(ctx context.Context, trigger <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			ok := rl.reload(ctx)
			if rl.count != nil {
				rl.count(ok)
			}
			if rl.done != nil {
				rl.done(ok)
			}
		}
	}
}

func (rl *reloader) reload(ctx context.Context) bool {
	start := time.Now()
	rl.log.Info("reload requested")
	cfg, err := config.Load(rl.path, config.WithLogger(rl.log))
	if err != nil {
		rl.log.Error("reload failed: keeping the current configuration", "err", err)
		return false
	}
	// Probes and feature reports are bounded as a whole: a remote whose upstream does
	// not answer in time is served read-only, and the reload does not wait for it.
	bctx, cancel := context.WithTimeout(ctx, reloadBuildTimeout)
	defer cancel()
	next, err := rl.b.build(bctx, cfg)
	if err != nil {
		rl.log.Error("reload failed: keeping the current configuration", "err", err)
		return false
	}
	if lst := cfg.Listeners(); !reflect.DeepEqual(lst, rl.current) {
		rl.log.Warn("listeners changed: they are bound at startup, restart to apply")
	}
	rl.v.swap(next)
	rl.log.Info("configuration reloaded", "remotes", next.remotes, "took", time.Since(start).String())
	return true
}

// reloadBuildTimeout bounds the build of a reload as a whole. Tests shorten it.
var reloadBuildTimeout = 45 * time.Second

// reloadSignal delivers one value per SIGHUP until ctx ends. Tests replace it.
var reloadSignal = func(ctx context.Context) <-chan struct{} {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGHUP)
	out := make(chan struct{}, 1)
	go func() {
		defer signal.Stop(sigs)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sigs:
				select {
				case out <- struct{}{}:
				default: // a reload is already queued
				}
			}
		}
	}()
	return out
}

// onReload, when set, is told after each reload attempt. Tests use it to wait.
var onReload func(ok bool)
