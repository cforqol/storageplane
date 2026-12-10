// SPDX-License-Identifier: AGPL-3.0-or-later

package caps_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/caps"
)

// What `rclone backend features` prints for the local and S3 backends, cut to
// the keys the gateway reads (rclone v1.72.1, unchanged on v1.76.1: the conformance suite checks the derived capabilities).
const (
	localReport = `{"Name":"local","Features":{"Move":true,"DirMove":true,"CanHaveEmptyDirectories":true,"PutStream":true,"About":true,"Copy":false}}`
	s3Report    = `{"Name":"s3","Features":{"Move":false,"DirMove":false,"CanHaveEmptyDirectories":false,"PutStream":true,"About":false,"Copy":true}}`
)

func TestParseFeatures(t *testing.T) {
	f, err := caps.ParseFeatures([]byte(localReport))
	if err != nil || !f["Move"] || f["Copy"] {
		t.Fatalf("features %v, err %v", f, err)
	}
	for _, bad := range []string{``, `not json`, `{}`, `{"Features":null}`, `{"Features":{"Move":"yes"}}`} {
		if _, err := caps.ParseFeatures([]byte(bad)); err == nil {
			t.Errorf("ParseFeatures(%q) accepted a report it cannot trust", bad)
		}
	}
}

// Derive follows docs/rclone-capabilities.md: features alone say nothing about
// writability, and every write capability hangs on it.
func TestDerive(t *testing.T) {
	local, _ := caps.ParseFeatures([]byte(localReport))
	s3, _ := caps.ParseFeatures([]byte(s3Report))
	for _, tc := range []struct {
		name     string
		f        caps.Features
		writable bool
		want     caps.Capabilities
	}{
		{"writable local", local, true, caps.Capabilities{Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true}},
		{"writable S3: move by copy and delete, not atomic, no empty dirs", s3, true, caps.Capabilities{Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true}},
		{"read-only local keeps the read facts only", local, false, caps.Capabilities{HasDirs: true, CanAbout: true}},
		{"no feature report: writable alone", nil, true, caps.Capabilities{Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true}},
		{"nothing known, not writable", nil, false, caps.Capabilities{}},
	} {
		if got := caps.Derive(tc.f, tc.writable); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestCapabilitiesJSONNames(t *testing.T) {
	b, _ := json.Marshal(caps.Capabilities{Writable: true})
	for _, k := range []string{"writable", "can_move", "move_atomic", "can_mkdir", "has_dirs", "can_stream_put", "can_about"} {
		if !strings.Contains(string(b), `"`+k+`":`) {
			t.Errorf("json %s lacks %s", b, k)
		}
	}
}

type fakeSource struct {
	f   caps.Features
	err error
	got [2]string
}

func (s *fakeSource) Features(_ context.Context, remote, cfg string) (caps.Features, error) {
	s.got = [2]string{remote, cfg}
	return s.f, s.err
}

func resolve(t *testing.T, readOnly bool, probe func(context.Context) error, src caps.Source) (caps.Capabilities, string) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	got := caps.Resolve(context.Background(), log, caps.Spec{Name: "docs", ReadOnly: readOnly, Remote: "s3:bucket", Config: "rclone.conf"}, probe, src)
	return got, buf.String()
}

func ok(context.Context) error { return nil }

func TestResolveHappyPath(t *testing.T) {
	f, _ := caps.ParseFeatures([]byte(localReport))
	src := &fakeSource{f: f}
	got, logs := resolve(t, false, ok, src)
	want := caps.Derive(f, true)
	if got != want || src.got != [2]string{"s3:bucket", "rclone.conf"} {
		t.Fatalf("got %+v from %v, want %+v", got, src.got, want)
	}
	if !strings.Contains(logs, "capabilities derived") || !strings.Contains(logs, `"remote":"docs"`) {
		t.Errorf("log: %s", logs)
	}
}

// read_only: true is the ceiling: the write probe never runs.
func TestResolveReadOnlyConfigSkipsTheProbe(t *testing.T) {
	f, _ := caps.ParseFeatures([]byte(localReport))
	probed := false
	got, _ := resolve(t, true, func(context.Context) error { probed = true; return nil }, &fakeSource{f: f})
	if probed || got.Writable || got.CanMove {
		t.Fatalf("probed %v, caps %+v", probed, got)
	}
}

// A failed write probe leaves the remote read-only but keeps the facts the
// feature report gave.
func TestResolveFailedWriteProbeIsReadOnly(t *testing.T) {
	f, _ := caps.ParseFeatures([]byte(localReport))
	got, logs := resolve(t, false, func(context.Context) error { return errors.New("probe put: status 405") }, &fakeSource{f: f})
	if got.Writable || got.CanMove || !got.HasDirs {
		t.Fatalf("caps %+v", got)
	}
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, "write probe failed") || !strings.Contains(logs, "status 405") {
		t.Errorf("log: %s", logs)
	}
}

// A feature report that cannot be had fails closed: read-only, no move, and
// nothing else claimed. The write probe is not even tried.
func TestResolveFailedFeatureReportFailsClosed(t *testing.T) {
	probed := false
	got, logs := resolve(t, false, func(context.Context) error { probed = true; return nil }, &fakeSource{err: errors.New("exit status 1")})
	if got != (caps.Capabilities{}) || probed {
		t.Fatalf("caps %+v, probed %v", got, probed)
	}
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, "feature report failed") {
		t.Errorf("log: %s", logs)
	}
}

// Without a source the report is not attempted (the gateway only connects to
// rclone): writable still comes from config and the probe.
func TestResolveWithoutASource(t *testing.T) {
	got, _ := resolve(t, false, ok, nil)
	if want := caps.Derive(nil, true); got != want {
		t.Fatalf("caps %+v, want %+v", got, want)
	}
}
