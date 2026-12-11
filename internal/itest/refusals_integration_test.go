// SPDX-License-Identifier: AGPL-3.0-or-later

package itest_test

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/router"
)

// gatewayOver serves the router over a real rclone front, with device-1 granted
// read-write on "docs" and only device-2 granted on "other".
func gatewayOver(t *testing.T, b *itest.Backend) http.Handler {
	t.Helper()
	client := itest.StartRclone(t, b).Client(t)
	writable := caps.Capabilities{Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true}
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/", Write: true}})
	otherPol := policy.New([]policy.Grant{{CN: "device-2", Prefix: "/", Write: true}})
	return identity.Middleware(identity.Config{})(router.New(
		router.WithRemote("docs", client, router.Capabilities(writable), router.Authorize(pol)),
		router.WithRemote("other", client, router.Capabilities(writable), router.Authorize(otherPol)),
	))
}

func gatewayCall(ctx context.Context, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("X-Client-CN", "device-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// The reserved probe prefix and the .rclonelink suffix are refused with 400 on
// put, mkdir and the target of mv, and nothing reaches the backend (#76, #77).
func TestReservedNamesAreRefusedAndNothingIsCreatedUpstream(t *testing.T) {
	itest.Require(t)
	b := itest.LocalWebDAV(t)
	h := gatewayOver(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if rec := gatewayCall(ctx, h, http.MethodPut, "/r/docs/put?path=/ok.txt", "hello"); rec.Code != http.StatusNoContent {
		t.Fatalf("put of a normal name = %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct{ name, method, target, body string }{
		{"put under a probe-prefix directory", http.MethodPut, "/r/docs/put?path=/.storageplane-probe-a/f.txt", "x"},
		{"put of a probe-prefix file", http.MethodPut, "/r/docs/put?path=/.storageplane-probe-b", "x"},
		{"mkdir of a probe-prefix name", http.MethodPost, "/r/docs/mkdir?path=/.storageplane-probe-c", ""},
		{"mv to a probe-prefix name", http.MethodPost, "/r/docs/mv?path=/ok.txt&to=/.storageplane-probe-d/ok.txt", ""},
		{"put of a .rclonelink name", http.MethodPut, "/r/docs/put?path=/sub/x.rclonelink", "x"},
		{"mkdir of a .rclonelink name", http.MethodPost, "/r/docs/mkdir?path=/y.rclonelink", ""},
		{"mv to a .rclonelink name", http.MethodPost, "/r/docs/mv?path=/ok.txt&to=/z.rclonelink", ""},
	} {
		if rec := gatewayCall(ctx, h, tc.method, tc.target, tc.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", tc.name, rec.Code, rec.Body.String())
		}
	}

	// The backend's own directory: only the normal file may be there.
	err := filepath.WalkDir(b.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(b.Dir, p)
		if rel != "." && rel != "ok.txt" {
			t.Errorf("the backend holds %q after the refused requests", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// And through the upstream: the root lists the normal file alone, and the source of
	// the refused mv is still where it was.
	rec := gatewayCall(ctx, h, http.MethodGet, "/r/docs/ls?path=/", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "rclonelink") || strings.Contains(rec.Body.String(), "probe") ||
		!strings.Contains(rec.Body.String(), "ok.txt") {
		t.Errorf("listing = %d %s", rec.Code, rec.Body.String())
	}
}

// A remote that does not exist answers exactly what a remote the caller holds no
// grant on answers: status and body (#80).
func TestUnknownRemoteAnswersLikeANotGrantedOne(t *testing.T) {
	itest.Require(t)
	h := gatewayOver(t, itest.LocalWebDAV(t))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for _, tc := range []struct{ method, op, query, body string }{
		{http.MethodGet, "stat", "?path=/a.txt", ""},
		{http.MethodGet, "ls", "?path=/", ""},
		{http.MethodPut, "put", "?path=/a.txt", "x"},
		{http.MethodPost, "mkdir", "?path=/d", ""},
	} {
		unknown := gatewayCall(ctx, h, tc.method, "/r/nope/"+tc.op+tc.query, tc.body)
		notGranted := gatewayCall(ctx, h, tc.method, "/r/other/"+tc.op+tc.query, tc.body)
		if unknown.Code != http.StatusForbidden || notGranted.Code != http.StatusForbidden {
			t.Errorf("%s: unknown %d, not granted %d, want 403 for both", tc.op, unknown.Code, notGranted.Code)
		}
		if unknown.Body.String() != notGranted.Body.String() {
			t.Errorf("%s: bodies differ: %q vs %q", tc.op, unknown.Body.String(), notGranted.Body.String())
		}
	}
}
