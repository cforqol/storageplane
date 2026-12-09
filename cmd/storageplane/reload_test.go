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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/upstream"
)

// reloadRig runs the gateway with a config file the test can rewrite and a
// SIGHUP the test can send.
type reloadRig struct {
	addr    string
	path    string
	logs    *bytes.Buffer
	trigger chan struct{}
	done    chan bool
	stop    func() error
}

func startReloadable(t *testing.T, yaml string) *reloadRig {
	t.Helper()
	rig := &reloadRig{logs: &bytes.Buffer{}, trigger: make(chan struct{}, 1), done: make(chan bool, 4)}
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
		exited <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", rig.path}, io.Discard, rig.logs, ready)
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
	if ok := <-rig.done; ok {
		t.Fatal("a missing file was reported as reloaded")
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
