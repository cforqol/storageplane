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
	"strings"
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
	plan    *plan               // what the handler was made from; nil for a bare snapshot
	caps    []caps.Capabilities // the capabilities it serves, per plan remote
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

// plannedRemote is one remote of a plan: its client and the options that do not
// depend on its capabilities.
type plannedRemote struct {
	cfg    config.Remote
	client *upstream.Client
	opts   []router.RemoteOption
	kept   bool // the client is the previous one, because the new one could not be built
}

// plan is a configuration made ready to serve except for the capabilities of its
// remotes, which need slow probes. Identity, grants and limits are all in it, so a
// handler made from a plan enforces the new grants before any probe has run (#70).
type plan struct {
	b       *builder
	mw      func(http.Handler) http.Handler
	src     caps.Source
	remotes []plannedRemote
	clients []*upstream.Client // released with the snapshot made from this plan
	initial []caps.Capabilities
	carried []bool // per remote: initial holds the capabilities of the previous snapshot, not a fail-closed zero
}

// close releases every client of the plan.
func (p *plan) close() {
	for _, c := range p.clients {
		c.Close()
	}
}

// find returns the remote of the plan with the name, and its index.
func (p *plan) find(name string) (plannedRemote, int, bool) {
	for i, r := range p.remotes {
		if r.cfg.Name == name {
			return r, i, true
		}
	}
	return plannedRemote{}, 0, false
}

// prepare makes the plan for cfg without probing anything; a nil cfg serves no
// remotes. prev is the snapshot being served, nil at startup. A remote that cannot
// be built is, on a reload, kept on its previous client (with the new grants and
// limits) or, if it is new, left out, and the problem is logged; at startup it is an
// error. Capabilities start at what the previous snapshot had for the remote, as long
// as its upstream is unchanged, and fail closed (read-only) otherwise.
func (b *builder) prepare(cfg *config.Config, prev *snapshot) (*plan, error) {
	p := &plan{b: b}
	var idCfg identity.Config
	if cfg != nil {
		// Dev mode ignores the identity block, so the secret variable it names is not read.
		if b.fixedID == nil {
			var err error
			if idCfg, err = identityConfig(cfg.Identity(), os.Getenv); err != nil {
				return nil, err
			}
		}
		if b.rcloneBin != "" {
			p.src = featureSource(b.rcloneBin)
		}
		var old *plan
		if prev != nil {
			old = prev.plan
		}
		for _, r := range cfg.Remotes() {
			var c *upstream.Client
			var err error
			if len(r.FileProblems) > 0 {
				err = fmt.Errorf("upstream files: %s", strings.Join(r.FileProblems, "; "))
			} else {
				c, err = upstream.New(r, upstreamOptions(r.Upstream.Timeouts, b.log)...)
			}
			var before plannedRemote
			var at int
			var had bool
			if old != nil {
				before, at, had = old.find(r.Name)
			}
			kept := false
			if err != nil {
				switch {
				case prev == nil:
					p.close()
					return nil, fmt.Errorf("remote %q: %w", r.Name, err)
				case had:
					b.log.Error("remote cannot be built: keeping its previous upstream client, the new grants apply", "remote", r.Name, "err", err)
					c, kept = before.client, true
				default:
					b.log.Error("remote cannot be built: it is not served", "remote", r.Name, "err", err)
					continue
				}
			}
			var start caps.Capabilities
			carried := had && !r.ReadOnly && (kept || reflect.DeepEqual(before.cfg.Upstream, r.Upstream))
			if carried {
				start = prev.caps[at] // a read_only remote never inherits: the new file forbids writes
			}
			p.clients = append(p.clients, c)
			p.remotes = append(p.remotes, plannedRemote{cfg: r, client: c, opts: b.remoteOptions(r), kept: kept})
			p.initial = append(p.initial, start)
			p.carried = append(p.carried, carried)
		}
	}
	p.mw = b.fixedID
	if p.mw == nil {
		p.mw = identity.Middleware(idCfg)
	}
	return p, nil
}

// resolve probes remote i and derives its capabilities; it is the slow part.
func (p *plan) resolve(ctx context.Context, i int) caps.Capabilities {
	r, c := p.remotes[i].cfg, p.remotes[i].client
	return caps.Resolve(ctx, p.b.log, caps.Spec{
		Name: r.Name, ReadOnly: r.ReadOnly, Remote: r.Upstream.Rclone.Remote, Config: r.Upstream.Rclone.Config,
	}, func(ctx context.Context) error { return writeProbe(ctx, c) }, p.src)
}

// snapshot makes the handler for the plan with the given capabilities, one per
// remote. The slice is kept, so the caller hands over one it will not change.
func (p *plan) snapshot(cs []caps.Capabilities) *snapshot {
	var routes []router.Option
	for i, r := range p.remotes {
		opts := append(append([]router.RemoteOption(nil), r.opts...), router.Capabilities(cs[i]))
		routes = append(routes, router.WithRemote(r.cfg.Name, r.client, opts...))
	}
	if p.b.noHealthz {
		// The admin listener serves healthz; the client listener must not. This follows
		// the listeners bound at startup, never the file being reloaded.
		routes = append(routes, router.WithoutHealthz())
	}
	if p.b.metrics != nil {
		routes = append(routes, router.Metrics(p.b.metrics))
	}
	return &snapshot{api: p.mw(router.New(routes...)), clients: p.clients, remotes: len(p.remotes), plan: p, caps: cs}
}

// build assembles the handler for cfg and waits for every probe: it is the startup
// path, where nothing is served before the capabilities are known. A nil cfg serves
// no remotes.
func (b *builder) build(ctx context.Context, cfg *config.Config) (*snapshot, error) {
	p, err := b.prepare(cfg, nil)
	if err != nil {
		return nil, err
	}
	// The remotes are probed together, so a build takes as long as the slowest
	// probe and not the sum of them (#70).
	cs := make([]caps.Capabilities, len(p.remotes))
	var wg sync.WaitGroup
	for i := range p.remotes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cs[i] = p.resolve(ctx, i)
		}()
	}
	wg.Wait()
	return p.snapshot(cs), nil
}

// remoteOptions are the router options of r that do not depend on its capabilities.
func (b *builder) remoteOptions(r config.Remote) []router.RemoteOption {
	opts := []router.RemoteOption{
		router.MaxObjectSize(r.Limits.MaxObjectSize),
		router.MaxPathLength(r.Limits.MaxPathLength),
		router.MaxNameLength(r.Limits.MaxNameLength),
		router.MaxDepth(r.Limits.MaxDepth),
		router.MaxInFlight(r.Limits.MaxInFlight),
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

// current is the snapshot being served.
func (v *served) current() *snapshot {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.snap
}

// update serves next in place of the current snapshot without releasing it: next
// shares its clients, and differs only in the capabilities of some remote.
func (v *served) update(next *snapshot) {
	v.mu.Lock()
	v.snap = next
	v.h.Store(&next.api)
	v.mu.Unlock()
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
	// count, when set, records the outcome of each attempt that ran to its end. A
	// reload that gave way to a newer trigger is not counted: the attempt that
	// replaces it is. ok means the file was applied; a remote that could not be
	// built or probed is logged, and does not make the reload fail.
	count func(ok bool)
	// unprobed names the remotes that a superseded reload left read-only without a
	// probe result. Only the reload goroutine touches it.
	unprobed []string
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
		}
		// A reload that finds a newer trigger while it waits for probes gives way and
		// reports again, so a revocation is never queued behind slow probes (#70).
		for again := true; again; {
			var ok bool
			ok, again = rl.reload(ctx, trigger)
			if rl.count != nil && !again {
				rl.count(ok)
			}
			if rl.done != nil {
				rl.done(ok)
			}
		}
	}
}

// reload applies the file in two steps (#70). First identity, grants and limits are
// swapped in, so a removed grant is effective at once; each remote keeps the
// capabilities it had until its own probe finishes. Then the probes run together and
// each remote's capabilities are swapped in as its probe completes, so a slow or
// hanging upstream delays only its own remote. It reports whether the file was
// applied and whether a newer trigger arrived meanwhile.
func (rl *reloader) reload(ctx context.Context, trigger <-chan struct{}) (ok, again bool) {
	start := time.Now()
	rl.log.Info("reload requested")
	// A remote whose CA, certificate or key cannot be read must not stop the rest of
	// the file, grants included, from being applied.
	cfg, err := config.Load(rl.path, config.WithLogger(rl.log), config.TolerateUpstreamFiles())
	if err != nil {
		rl.log.Error("reload failed: keeping the current configuration", "err", err)
		rl.warnUnprobed()
		return false, false
	}
	p, err := rl.b.prepare(cfg, rl.v.current())
	if err != nil {
		rl.log.Error("reload failed: keeping the current configuration", "err", err)
		rl.warnUnprobed()
		return false, false
	}
	if lst := cfg.Listeners(); !reflect.DeepEqual(lst, rl.current) {
		rl.log.Warn("listeners changed: they are bound at startup, restart to apply")
	}
	cur := append([]caps.Capabilities(nil), p.initial...)
	snap := func() *snapshot { return p.snapshot(append([]caps.Capabilities(nil), cur...)) }
	rl.v.swap(snap())
	rl.log.Info("identity and grants reloaded: probing the remotes", "remotes", len(p.remotes), "took", time.Since(start).String())

	// The probes are bounded as a whole: a remote whose upstream does not answer in
	// time is served read-only, and the reload does not wait for it.
	bctx, cancel := context.WithTimeout(ctx, reloadBuildTimeout)
	defer cancel()
	type result struct {
		i int
		c caps.Capabilities
	}
	results := make(chan result, len(p.remotes)) // buffered: a late probe never blocks
	finished := make([]bool, len(p.remotes))
	pending := 0
	for i, r := range p.remotes {
		if r.kept {
			continue // its client is the old one, whose capabilities are already carried over
		}
		pending++
		go func() { results <- result{i, p.resolve(bctx, i)} }()
	}
	for pending > 0 {
		select {
		case res := <-results:
			pending--
			finished[res.i], cur[res.i] = true, res.c
			rl.v.update(snap())
		case <-trigger:
			rl.log.Info("reload superseded by a newer request: its remaining probes are dropped", "took", time.Since(start).String())
			rl.unprobed = nil
			for i, r := range p.remotes {
				if !finished[i] && !r.kept && !p.carried[i] {
					rl.unprobed = append(rl.unprobed, r.cfg.Name)
				}
			}
			return true, true
		case <-bctx.Done():
			if ctx.Err() != nil {
				return false, false
			}
			for i, r := range p.remotes {
				if !finished[i] && !r.kept {
					rl.log.Warn("probe did not finish in time: remote is served read-only", "remote", r.cfg.Name)
					cur[i] = caps.Capabilities{}
				}
			}
			rl.v.update(snap())
			pending = 0
		}
	}
	rl.unprobed = nil
	rl.log.Info("configuration reloaded", "remotes", len(p.remotes), "took", time.Since(start).String())
	return true, false
}

// warnUnprobed says which remotes are still read-only because a superseded reload
// dropped their probe and the reload that followed did not get as far as probing.
func (rl *reloader) warnUnprobed() {
	if len(rl.unprobed) == 0 {
		return
	}
	rl.log.Warn("remotes stay read-only: their upstream changed, an earlier reload was superseded before probing them, and this reload failed; fix the file and reload again",
		"remotes", rl.unprobed)
}

// reloadBuildTimeout bounds the probes of a reload as a whole. Tests shorten it.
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
