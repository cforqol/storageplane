// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
)

type fakeSource struct {
	f    caps.Features
	err  error
	seen []string
}

func (s *fakeSource) Features(_ context.Context, remote, cfg string) (caps.Features, error) {
	s.seen = append(s.seen, remote+"|"+cfg)
	return s.f, s.err
}

// withFeatureSource replaces how the gateway builds its feature source and
// records the binary it was asked to run.
func withFeatureSource(t *testing.T, src caps.Source) *string {
	t.Helper()
	old := featureSource
	var bin string
	featureSource = func(b string) caps.Source { bin = b; return src }
	t.Cleanup(func() { featureSource = old })
	return &bin
}

func runWithArgs(t *testing.T, cfg string, extra ...string) (addr string, logs *bytes.Buffer, stop func() error) {
	t.Helper()
	logs = &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan string, 1)
	done := make(chan error, 1)
	args := append([]string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, cfg)}, extra...)
	go func() { done <- run(ctx, args, io.Discard, logs, ready) }()
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	return addr, logs, func() error { cancel(); return <-done }
}

func listedCaps(t *testing.T, addr string) map[string]bool {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/r", nil)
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
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || len(body.Remotes) != 1 {
		t.Fatalf("listing: %+v, %v", body, err)
	}
	return body.Remotes[0].Capabilities
}

// With -rclone-bin the feature report feeds the listing and the write probe
// feeds writable.
func TestRunReportsCapabilitiesFromTheFeatureReport(t *testing.T) {
	src := &fakeSource{f: caps.Features{"Move": true, "DirMove": true, "CanHaveEmptyDirectories": true, "About": true}}
	bin := withFeatureSource(t, src)
	addr, logs, stop := runWithArgs(t, writableConfig(), "-rclone-bin", "/opt/rclone")
	got := listedCaps(t, addr)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]bool{
		"writable": true, "can_move": true, "move_atomic": true, "can_mkdir": true, "has_dirs": true, "can_stream_put": true, "can_about": true,
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v (%v)", k, got[k], want, got)
		}
	}
	if *bin != "/opt/rclone" || len(src.seen) != 1 || src.seen[0] != "s3:bucket|" {
		t.Errorf("bin %q, source asked %v", *bin, src.seen)
	}
	if !strings.Contains(logs.String(), "capabilities derived") {
		t.Errorf("log: %s", logs)
	}
}

// A feature report that fails closes the remote: no writes (403), no
// capabilities, startup goes on.
func TestRunFailsClosedWhenTheFeatureReportFails(t *testing.T) {
	withFeatureSource(t, &fakeSource{err: errors.New("exit status 1")})
	addr, logs, stop := runWithArgs(t, writableConfig(), "-rclone-bin", "rclone")
	got := listedCaps(t, addr)
	put := putStatus(t, addr)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if put != http.StatusForbidden {
		t.Errorf("put = %d, want 403", put)
	}
	for k, v := range got {
		if v {
			t.Errorf("%s is true after a failed report", k)
		}
	}
	if !strings.Contains(logs.String(), "feature report failed") {
		t.Errorf("log: %s", logs)
	}
}

// Without -rclone-bin no report is attempted (the gateway only connects to
// rclone): writable still comes from config and the probe.
func TestRunWithoutRcloneBinSkipsTheFeatureReport(t *testing.T) {
	src := &fakeSource{err: errors.New("must not be asked")}
	bin := withFeatureSource(t, src)
	addr, _, stop := runWithArgs(t, writableConfig())
	got := listedCaps(t, addr)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if *bin != "" || len(src.seen) != 0 {
		t.Errorf("source built for %q and asked %v", *bin, src.seen)
	}
	if !got["writable"] || !got["can_move"] || got["has_dirs"] || got["move_atomic"] {
		t.Errorf("caps %v", got)
	}
}

// read_only stays the ceiling whatever rclone reports.
func TestRunReadOnlyRemoteStaysNotWritable(t *testing.T) {
	withFeatureSource(t, &fakeSource{f: caps.Features{"Move": true, "DirMove": true, "CanHaveEmptyDirectories": true}})
	addr, _, stop := runWithArgs(t, strings.Replace(testRemotes, "9001", "1", 1), "-rclone-bin", "rclone")
	got := listedCaps(t, addr)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if got["writable"] || got["can_move"] || got["move_atomic"] || !got["has_dirs"] {
		t.Errorf("caps %v", got)
	}
}
