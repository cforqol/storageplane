// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/upstream"
)

// The other tests use unreachable upstreams; they must not be probed, so the
// probe is a no-op unless a test installs its own.
func init() {
	writeProbe = func(context.Context, *upstream.Client) error { return nil }
}

func withProbe(t *testing.T, fn func(context.Context, *upstream.Client) error) {
	t.Helper()
	old := writeProbe
	writeProbe = fn
	t.Cleanup(func() { writeProbe = old })
}

func writableConfig() string {
	cfg := strings.Replace(testRemotes, "- name: files", "- name: files\n    read_only: false", 1)
	cfg = strings.Replace(cfg, "mode: ro", "mode: rw", 1)
	return strings.Replace(cfg, "9001", "1", 1)
}

func runLogged(t *testing.T, cfg string) (addr string, logs *bytes.Buffer, stop func() error) {
	t.Helper()
	logs = &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, cfg)}, io.Discard, logs, ready)
	}()
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	return addr, logs, func() error { cancel(); return <-done }
}

func putStatus(t *testing.T, addr string) int {
	t.Helper()
	return status(t, http.MethodPut, "http://"+addr+"/r/files/put?path=/x", map[string]string{"X-Client-CN": "device-1"})
}

// A probe that passes leaves the remote writable (502: the write reached the
// unreachable upstream).
func TestRunKeepsARemoteWritableWhenTheProbePasses(t *testing.T) {
	var calls atomic.Int32
	withProbe(t, func(context.Context, *upstream.Client) error { calls.Add(1); return nil })
	addr, logs, stop := runLogged(t, writableConfig())
	if got := putStatus(t, addr); got != http.StatusBadGateway {
		t.Errorf("put = %d, want 502", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || !strings.Contains(logs.String(), "write probe passed") {
		t.Errorf("calls %d, logs %s", calls.Load(), logs.String())
	}
}

// A failing probe fails closed: the remote is served read-only, startup does
// not crash, and the operator is told why.
func TestRunServesARemoteReadOnlyWhenTheProbeFails(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return errors.New("probe put: status 405") })
	addr, logs, stop := runLogged(t, writableConfig())
	if got := putStatus(t, addr); got != http.StatusForbidden {
		t.Errorf("put = %d, want 403", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"level":"WARN"`, "write probe failed", `"remote":"files"`, "status 405"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %s: %s", want, logs.String())
		}
	}
}

// read_only: true skips the probe altogether: nothing is ever written.
func TestRunSkipsTheProbeForReadOnlyRemotes(t *testing.T) {
	var calls atomic.Int32
	withProbe(t, func(context.Context, *upstream.Client) error { calls.Add(1); return nil })
	_, _, stop := runLogged(t, strings.Replace(testRemotes, "9001", "1", 1))
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Errorf("probe ran %d times for a read-only remote", calls.Load())
	}
}

// The real probe against an unreachable upstream fails closed too.
func TestRunProbeAgainstAnUnreachableUpstreamFailsClosed(t *testing.T) {
	withProbe(t, func(ctx context.Context, c *upstream.Client) error { return upstream.ProbeWrite(ctx, c) })
	addr, _, stop := runLogged(t, writableConfig())
	if got := putStatus(t, addr); got != http.StatusForbidden {
		t.Errorf("put = %d, want 403", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
