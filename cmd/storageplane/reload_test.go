// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/upstream"
)

// lockedBuffer is a log sink that probe goroutines may write while the test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// reloadRig runs the gateway with a config file the test can rewrite and a
// SIGHUP the test can send.
type reloadRig struct {
	addr    string
	path    string
	logs    *lockedBuffer
	trigger chan struct{}
	done    chan bool
	stop    func() error
}

func startReloadable(t *testing.T, yaml string, extra ...string) *reloadRig {
	t.Helper()
	rig := &reloadRig{logs: &lockedBuffer{}, trigger: make(chan struct{}, 1), done: make(chan bool, 4)}
	oldSig, oldDone := reloadSignal, onReload
	reloadSignal = func(context.Context) <-chan struct{} { return rig.trigger }
	onReload = func(ok bool) { rig.done <- ok }
	t.Cleanup(func() { reloadSignal, onReload = oldSig, oldDone })

	rig.path = writeConfig(t, yaml)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan string, 1)
	exited := make(chan error, 1)
	go func() {
		exited <- run(ctx, append([]string{"-listen", "127.0.0.1:0", "-config", rig.path}, extra...), io.Discard, rig.logs, ready)
	}()
	select {
	case rig.addr = <-ready:
	case err := <-exited:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	rig.stop = func() error { cancel(); return <-exited }
	return rig
}

// reload rewrites the config, sends SIGHUP and waits for the attempt to end.
func (r *reloadRig) reload(t *testing.T, yaml string) bool {
	t.Helper()
	if err := os.WriteFile(r.path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	r.trigger <- struct{}{}
	select {
	case ok := <-r.done:
		return ok
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not finish")
		return false
	}
}

func (r *reloadRig) names(t *testing.T) []string {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+r.addr+"/r", nil)
	req.Header.Set("X-Client-CN", "device-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Remotes []struct {
			Name string `json:"name"`
		} `json:"remotes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range body.Remotes {
		out = append(out, r.Name)
	}
	return out
}

// A valid change takes effect on SIGHUP without a restart (#32).
func TestReloadAppliesAChangedConfig(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	if got := rig.names(t); len(got) != 1 || got[0] != "files" {
		t.Fatalf("before: %v", got)
	}
	if !rig.reload(t, strings.Replace(writableConfig(), "name: files", "name: other", 1)) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if got := rig.names(t); len(got) != 1 || got[0] != "other" {
		t.Errorf("after: %v", got)
	}
	if err := rig.stop(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"reload requested", "configuration reloaded"} {
		if !strings.Contains(rig.logs.String(), want) {
			t.Errorf("no %q in the log", want)
		}
	}
}

// An invalid file leaves the old configuration in service and says so (#32).
func TestReloadKeepsTheOldConfigWhenTheNewOneIsInvalid(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	if rig.reload(t, "remotes: [this is not valid") {
		t.Fatal("an invalid config was reported as reloaded")
	}
	if got := rig.names(t); len(got) != 1 || got[0] != "files" {
		t.Errorf("the old config is not served: %v", got)
	}
	// And a good file after a bad one works again.
	if !rig.reload(t, strings.Replace(writableConfig(), "name: files", "name: again", 1)) {
		t.Fatal("a valid reload after a failed one failed")
	}
	if got := rig.names(t); len(got) != 1 || got[0] != "again" {
		t.Errorf("after recovery: %v", got)
	}
	if err := rig.stop(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rig.logs.String(), "reload failed: keeping the current configuration") {
		t.Errorf("no error logged: %s", rig.logs)
	}
}

func TestReloadOfAMissingFileKeepsTheOldConfig(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	if err := os.Remove(rig.path); err != nil {
		t.Fatal(err)
	}
	rig.trigger <- struct{}{}
	select {
	case ok := <-rig.done:
		if ok {
			t.Fatal("a missing file was reported as reloaded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not finish")
	}
	if got := rig.names(t); len(got) != 1 {
		t.Errorf("remotes %v", got)
	}
	_ = rig.stop()
}

// The write probe runs again on every reload: a remote whose upstream stopped
// accepting writes is served read-only, and the reload still succeeds (#57).
func TestReloadRerunsTheWriteProbe(t *testing.T) {
	var calls atomic.Int32
	withProbe(t, func(context.Context, *upstream.Client) error {
		if calls.Add(1) == 1 {
			return nil
		}
		return errors.New("upstream is read-only now")
	})
	rig := startReloadable(t, writableConfig())
	if !listedCaps(t, rig.addr)["writable"] {
		t.Fatal("not writable at startup")
	}
	if !rig.reload(t, writableConfig()) {
		t.Fatalf("a failed probe must not fail the reload: %s", rig.logs)
	}
	if listedCaps(t, rig.addr)["writable"] {
		t.Error("still writable after the probe failed on reload")
	}
	if got := putStatus(t, rig.addr); got != http.StatusForbidden {
		t.Errorf("put after the failed probe = %d, want 403", got)
	}
	if calls.Load() != 2 {
		t.Errorf("probe ran %d times, want 2", calls.Load())
	}
	_ = rig.stop()
}

// Listeners are bound at startup: a change is not applied and the operator is
// told, while the rest of the file is.
func TestReloadWarnsWhenListenersChange(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	if !rig.reload(t, "listeners:\n  admin: 127.0.0.1:0\n"+writableConfig()) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	_ = rig.stop()
	if !strings.Contains(rig.logs.String(), "listeners changed") {
		t.Errorf("no warning: %s", rig.logs)
	}
}

// A request runs to the end on the snapshot it started on, and later requests
// use the new one (#32).
func TestSwapLeavesInFlightRequestsAlone(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	old := &snapshot{api: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "old")
	})}
	v := newServed(old)
	first := make(chan string, 1)
	go func() {
		rec := httptest.NewRecorder()
		v.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://gw.test/", nil))
		first <- rec.Body.String()
	}()
	<-started
	v.swap(&snapshot{api: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "new") })})
	rec := httptest.NewRecorder()
	v.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://gw.test/", nil))
	if rec.Body.String() != "new" {
		t.Errorf("a request after the swap got %q", rec.Body.String())
	}
	close(release)
	if got := <-first; got != "old" {
		t.Errorf("the in-flight request got %q, want old", got)
	}
	v.close()
}

// healthz follows the listeners bound at startup: adding an admin listener to
// the file must not take it off the client listener, which would leave no
// healthz anywhere until a restart.
func TestReloadKeepsHealthzWhereTheListenersAre(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	if !rig.reload(t, "listeners:\n  admin: "+freeAddr(t)+"\n"+writableConfig()) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if got := status(t, http.MethodGet, "http://"+rig.addr+"/healthz", nil); got != http.StatusOK {
		t.Errorf("client healthz after the reload = %d, want 200", got)
	}
	_ = rig.stop()
}

// An identity block that cannot be built (secret_env names an unset variable)
// fails the reload and the old configuration stays.
func TestReloadKeepsTheOldConfigWhenTheSecretIsMissing(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	bad := "identity:\n  secret_env: SP_RELOAD_TEST_UNSET_SECRET\n" + writableConfig()
	if rig.reload(t, bad) {
		t.Fatal("a reload with an unset secret_env succeeded")
	}
	if got := rig.names(t); len(got) != 1 || got[0] != "files" {
		t.Errorf("the old config is not served: %v", got)
	}
	_ = rig.stop()
	if !strings.Contains(rig.logs.String(), "SP_RELOAD_TEST_UNSET_SECRET") || strings.Contains(rig.logs.String(), "edge-secret") {
		t.Errorf("log: %s", rig.logs)
	}
}

// Requests keep being served, with no error and no race, while reloads swap the
// configuration under them (run with -race).
func TestRequestsDuringReloadsAreAllServed(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	stopLoad := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Int32
	var served atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopLoad:
					return
				default:
				}
				code, err := tryStatus(http.MethodGet, "http://"+rig.addr+"/r/files/stat?path=/x")
				if err != nil || code != http.StatusBadGateway { // the upstream is unreachable by design
					bad.Add(1)
				}
				served.Add(1)
			}
		}()
	}
	for range 3 {
		if !rig.reload(t, writableConfig()) {
			t.Fatalf("reload failed: %s", rig.logs)
		}
	}
	close(stopLoad)
	wg.Wait()
	_ = rig.stop()
	if bad.Load() != 0 || served.Load() == 0 {
		t.Errorf("%d of %d requests during reloads were not answered normally", bad.Load(), served.Load())
	}
}

// The unix socket serves the swapped configuration too: its handler is the same
// one the TCP listener uses.
func TestReloadAppliesToTheUnixSocket(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	sock := filepath.Join(socketDir(t), "gw.sock")
	yaml := "listeners:\n  unix_socket: " + sock + "\n" + writableConfig()
	rig := startReloadable(t, yaml)
	hdr := map[string]string{"X-Client-CN": "device-1"}
	if got := unixStatus(t, sock, "/r/files/stat?path=/x", hdr); got != http.StatusBadGateway {
		t.Fatalf("before: %d", got)
	}
	if !rig.reload(t, strings.Replace(yaml, "name: files", "name: other", 1)) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if got := unixStatus(t, sock, "/r/files/stat?path=/x", hdr); got != http.StatusForbidden {
		t.Errorf("the old remote name on the socket after the reload = %d, want 403", got)
	}
	if got := unixStatus(t, sock, "/r/other/stat?path=/x", hdr); got != http.StatusBadGateway {
		t.Errorf("the new remote name on the socket = %d, want 502", got)
	}
	_ = rig.stop()
}

// SIGHUP is taken before the first build, and for as long as run lives, the
// shutdown included, so a signal can never reach its default action.
func TestSignalIsTakenBeforeTheFirstProbeAndHeldToTheEnd(t *testing.T) {
	var order []string
	var sigCtx context.Context
	liveAtTheEnd := false
	oldSig, oldDone, oldAfter := reloadSignal, onReload, afterServe
	reloadSignal = func(ctx context.Context) <-chan struct{} {
		order = append(order, "signal")
		sigCtx = ctx
		return make(chan struct{})
	}
	onReload = nil
	afterServe = func() { liveAtTheEnd = sigCtx.Err() == nil }
	t.Cleanup(func() { reloadSignal, onReload, afterServe = oldSig, oldDone, oldAfter })
	withProbe(t, func(context.Context, *upstream.Client) error { order = append(order, "probe"); return nil })

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	exited := make(chan error, 1)
	go func() {
		exited <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, writableConfig())}, io.Discard, io.Discard, ready)
	}()
	<-ready
	cancel() // shutdown begins; the signal context must outlive this
	if err := <-exited; err != nil {
		t.Fatal(err)
	}
	if len(order) < 2 || order[0] != "signal" || order[1] != "probe" {
		t.Errorf("order %v, want the signal first", order)
	}
	if !liveAtTheEnd {
		t.Error("the signal context was already released when serving ended: a SIGHUP during the shutdown grace would end the process")
	}
	if sigCtx.Err() == nil {
		t.Error("the signal context is still live after run returned")
	}
}

// The real signal source turns SIGHUP into a trigger (the process has a handler
// for it, so the signal does not end the test binary).
func TestRealSIGHUPTriggersAReload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trigger := reloadSignal(ctx)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-trigger:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP produced no trigger")
	}
}

// The other direction: an admin listener bound at startup and dropped from the
// file keeps healthz off the client listener, and the admin one keeps serving.
func TestReloadDroppingTheAdminListenerKeepsHealthzOnIt(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	admin := freeAddr(t)
	rig := startReloadable(t, "listeners:\n  admin: "+admin+"\n"+writableConfig())
	if !rig.reload(t, writableConfig()) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if got := status(t, http.MethodGet, "http://"+rig.addr+"/healthz", nil); got != http.StatusNotFound {
		t.Errorf("client healthz = %d, want 404", got)
	}
	if got := status(t, http.MethodGet, "http://"+admin+"/healthz", nil); got != http.StatusOK {
		t.Errorf("admin healthz = %d, want 200", got)
	}
	_ = rig.stop()
}

// twoRemotes is writableConfig with a second remote of the same shape.
func twoRemotes() string {
	base := writableConfig()
	i := strings.Index(base, "  - name: files")
	return base + strings.Replace(base[i:], "name: files", "name: files2", 1)
}

func (r *reloadRig) listedWritable(t *testing.T) map[string]bool {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+r.addr+"/r", nil)
	req.Header.Set("X-Client-CN", "device-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Remotes []struct {
			Name         string          `json:"name"`
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"remotes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, r := range body.Remotes {
		out[r.Name] = r.Capabilities["writable"]
	}
	return out
}

// The remotes are probed together: a reload takes as long as the slowest one,
// not the sum, so a revocation is not held up by unrelated remotes (#70). The
// probes wait for each other here, so a serial build would time them out.
func TestReloadProbesRemotesInParallel(t *testing.T) {
	var phase atomic.Int32 // 0 while starting up, 1 once reloading
	var entered atomic.Int32
	both := make(chan struct{})
	withProbe(t, func(context.Context, *upstream.Client) error {
		if phase.Load() == 0 {
			return nil
		}
		if entered.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return nil
		case <-time.After(3 * time.Second):
			return errors.New("the other remote was never probed at the same time")
		}
	})
	rig := startReloadable(t, twoRemotes())
	phase.Store(1)
	if !rig.reload(t, twoRemotes()) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	got := rig.listedWritable(t)
	if !got["files"] || !got["files2"] {
		t.Errorf("writable after the reload: %v (a serial build times one probe out)", got)
	}
	_ = rig.stop()
}

// The whole build is bounded: a probe that never answers leaves its remote
// read-only when time runs out, and the reload still completes.
func TestReloadBuildIsBounded(t *testing.T) {
	old := reloadBuildTimeout
	reloadBuildTimeout = 50 * time.Millisecond
	t.Cleanup(func() { reloadBuildTimeout = old })
	var phase atomic.Int32
	withProbe(t, func(ctx context.Context, _ *upstream.Client) error {
		if phase.Load() == 0 {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	})
	rig := startReloadable(t, writableConfig())
	phase.Store(1)
	if !rig.reload(t, writableConfig()) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if rig.listedWritable(t)["files"] {
		t.Error("a remote whose probe timed out is still writable")
	}
	_ = rig.stop()
}

func TestReloadLogsHowLongItTook(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig())
	if !rig.reload(t, writableConfig()) {
		t.Fatal("reload failed")
	}
	_ = rig.stop()
	if !strings.Contains(rig.logs.String(), `"took"`) {
		t.Errorf("no duration in the log: %s", rig.logs)
	}
}

// firstGrants is the grants block of the first remote in twoRemotes.
const firstGrants = "    grants:\n      - {cn: device-1, prefix: /, mode: rw}\n"

// revoked removes the first remote's grants, which revokes device-1 there.
func revoked(yaml string) string { return strings.Replace(yaml, firstGrants, "", 1) }

// withBrokenCA points the second remote's CA at a file that is not there.
func withBrokenCA(yaml string) string {
	i := strings.Index(yaml, "name: files2")
	return yaml[:i] + strings.Replace(yaml[i:], "ca: ca.pem", "ca: absent.pem", 1)
}

// hangingProbes makes every probe after startup block until released (or the
// build is cut off) and counts how many started.
type hangingProbes struct {
	phase   atomic.Int32
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newHangingProbes(t *testing.T) *hangingProbes {
	t.Helper()
	h := &hangingProbes{entered: make(chan struct{}, 16), release: make(chan struct{})}
	t.Cleanup(h.unblock)
	withProbe(t, func(ctx context.Context, _ *upstream.Client) error {
		if h.phase.Load() == 0 {
			return nil
		}
		h.entered <- struct{}{}
		select {
		case <-h.release:
		case <-ctx.Done():
		}
		return nil
	})
	return h
}

func (h *hangingProbes) unblock() { h.once.Do(func() { close(h.release) }) }

func (h *hangingProbes) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no probe started")
	}
}

// statOf is the status of a stat of /x on the remote as device-1.
func (r *reloadRig) statOf(t *testing.T, remote string) int {
	t.Helper()
	return status(t, http.MethodGet, "http://"+r.addr+"/r/"+remote+"/stat?path=/x", map[string]string{"X-Client-CN": "device-1"})
}

// refusedWithin polls until device-1 is refused on the remote, or the bound passes.
func (r *reloadRig) refusedWithin(t *testing.T, remote string, bound time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(bound)
	for r.statOf(t, remote) != http.StatusForbidden {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// send rewrites the config and raises SIGHUP without waiting for the outcome.
func (r *reloadRig) send(t *testing.T, yaml string) {
	t.Helper()
	if err := os.WriteFile(r.path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	r.trigger <- struct{}{}
}

func (r *reloadRig) waitDone(t *testing.T) bool {
	t.Helper()
	select {
	case ok := <-r.done:
		return ok
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not finish")
		return false
	}
}

// A revoked CN is refused as soon as the reload starts, however long another
// remote's probe takes: identity and policies are swapped first, and the other
// remote keeps its previous capabilities until its probe finishes (#70).
func TestRevocationDoesNotWaitForAProbe(t *testing.T) {
	h := newHangingProbes(t)
	rig := startReloadable(t, twoRemotes())
	if got := rig.statOf(t, "files"); got != http.StatusBadGateway {
		t.Fatalf("before the revocation: %d", got)
	}
	h.phase.Store(1)
	rig.send(t, revoked(twoRemotes()))

	if !rig.refusedWithin(t, "files", time.Second) {
		t.Fatal("the revoked CN still has access while a probe is running")
	}
	h.waitEntered(t) // the probes really were in flight
	if got := rig.statOf(t, "files2"); got != http.StatusBadGateway {
		t.Errorf("the other remote while its probe runs: %d, want 502 (served)", got)
	}
	if !rig.listedWritable(t)["files2"] {
		t.Error("the other remote lost its capabilities before its probe finished")
	}
	h.unblock()
	if !rig.waitDone(t) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if !rig.listedWritable(t)["files2"] {
		t.Error("the other remote is not writable after its probe passed")
	}
	_ = rig.stop()
}

// A revocation sent while an earlier reload is still waiting for probes is not
// queued behind them: the earlier reload gives way (#70).
func TestRevocationIsNotQueuedBehindAnEarlierReload(t *testing.T) {
	h := newHangingProbes(t)
	rig := startReloadable(t, twoRemotes())
	h.phase.Store(1)
	rig.send(t, twoRemotes())
	h.waitEntered(t)
	rig.send(t, revoked(twoRemotes()))
	if !rig.refusedWithin(t, "files", time.Second) {
		t.Fatal("the revocation waited for the earlier reload's probes")
	}
	h.unblock()
	rig.waitDone(t)
	rig.waitDone(t)
	_ = rig.stop()
}

// A remote that cannot be built (its CA file is gone) does not hold up the
// reload: the grant is still removed, the remote keeps its previous upstream
// client and capabilities, and the problem is logged (#70).
func TestUnbuildableRemoteKeepsItsStateAndDoesNotBlockRevocation(t *testing.T) {
	rig := startReloadable(t, twoRemotes())
	if !rig.reload(t, withBrokenCA(revoked(twoRemotes()))) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if !rig.refusedWithin(t, "files", time.Second) {
		t.Error("the revoked CN still has access because another remote could not be built")
	}
	if got := rig.statOf(t, "files2"); got != http.StatusBadGateway {
		t.Errorf("the unbuildable remote: %d, want 502 (still served on its previous client)", got)
	}
	if !rig.listedWritable(t)["files2"] {
		t.Error("the unbuildable remote lost its capabilities")
	}
	_ = rig.stop()
	if out := rig.logs.String(); !strings.Contains(out, "remote cannot be built") || !strings.Contains(out, "files2") || !strings.Contains(out, "absent.pem") {
		t.Errorf("the problem is not logged: %s", out)
	}
}

// Its grants follow the new file even though its client does not: a CN removed
// from the unbuildable remote is refused there too (#70).
func TestUnbuildableRemoteStillAppliesItsNewGrants(t *testing.T) {
	rig := startReloadable(t, twoRemotes())
	both := twoRemotes()
	i := strings.Index(both, "name: files2")
	noGrants := both[:i] + strings.Replace(both[i:], firstGrants, "", 1)
	if !rig.reload(t, withBrokenCA(noGrants)) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if !rig.refusedWithin(t, "files2", time.Second) {
		t.Error("a CN removed from a remote that could not be rebuilt still has access")
	}
	_ = rig.stop()
}

// A new remote that cannot be built is not served; the others are unaffected.
func TestNewUnbuildableRemoteIsSkipped(t *testing.T) {
	rig := startReloadable(t, writableConfig())
	if !rig.reload(t, withBrokenCA(twoRemotes())) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if got := rig.names(t); len(got) != 1 || got[0] != "files" {
		t.Errorf("served after the reload: %v, want only files", got)
	}
	_ = rig.stop()
	if !strings.Contains(rig.logs.String(), "remote cannot be built") {
		t.Errorf("the problem is not logged: %s", rig.logs)
	}
}

// moved is writableConfig with the upstream of its remote on another port, so the
// remote cannot inherit its capabilities and starts read-only until it is probed.
func moved() string { return strings.Replace(writableConfig(), "127.0.0.1:1", "127.0.0.1:2", 1) }

// A reload superseded before it probed a remote with a changed upstream, followed by
// a reload that cannot load, leaves that remote read-only: the log says so, with the
// remote's name, and the next good reload probes it again (QA-1.3).
func TestSupersededReloadFollowedByAFailedOneWarnsAboutUnprobedRemotes(t *testing.T) {
	h := newHangingProbes(t)
	rig := startReloadable(t, writableConfig())
	h.phase.Store(1)
	rig.send(t, moved())
	h.waitEntered(t)
	rig.send(t, "remotes: [") // supersedes the reload above, then fails to load
	rig.waitDone(t)
	if rig.waitDone(t) {
		t.Fatal("the invalid file was applied")
	}
	out := rig.logs.String()
	if !strings.Contains(out, "remotes stay read-only") || !strings.Contains(out, `"remotes":["files"]`) {
		t.Errorf("no warning naming the remote left without a probe: %s", out)
	}
	if rig.listedWritable(t)["files"] {
		t.Error("a remote with a changed upstream and no probe result is writable")
	}
	h.unblock()
	if !rig.reload(t, moved()) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	if !rig.listedWritable(t)["files"] {
		t.Error("the remote did not recover on the next good reload")
	}
	_ = rig.stop()
}

// A reload that gave way to a newer one is not counted as a success; the one that
// replaced it is (QA-1.4).
func TestSupersededReloadIsNotCountedAsASuccess(t *testing.T) {
	h := newHangingProbes(t)
	admin := freeAddr(t)
	head := "listeners:\n  admin: " + admin + "\n"
	rig := startReloadable(t, head+writableConfig())
	h.phase.Store(1)
	rig.send(t, head+moved())
	h.waitEntered(t)
	rig.send(t, head+writableConfig())
	h.unblock()
	rig.waitDone(t)
	rig.waitDone(t)
	_, body, _ := fetchWith(t, "http://"+admin+"/metrics", nil)
	if !strings.Contains(body, `storageplane_config_reloads_total{result="ok"} 1`) {
		t.Errorf("want exactly one counted reload:\n%s", body)
	}
	_ = rig.stop()
}
