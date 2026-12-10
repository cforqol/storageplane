// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// A real GET travels gateway -> upstream client -> mTLS -> real rclone serve
// webdav -> backend directory, with no mocks anywhere.
func TestGetThroughTheGatewayToARealRclone(t *testing.T) {
	itest.Require(t)
	front := itest.StartRclone(t, itest.LocalWebDAV(t))
	c := front.Client(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := c.Put(ctx, "/hello.txt", strings.NewReader("hello gateway"), 13); err != nil {
		t.Fatal(err)
	}

	// A remote whose upstream is down: its port is free, nothing listens.
	deadRemote := front.Remote
	deadRemote.Upstream.URL = "https://127.0.0.1:1"
	unreachable, err := upstream.New(deadRemote, upstream.WithConnectTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unreachable.Close)

	var logs strings.Builder
	h := logging.Middleware(logging.New(&logs, slog.LevelDebug))(router.New(
		router.WithRemote("docs", c),
		router.WithRemote("down", unreachable),
		router.WithRemote("rw", c, router.Writable(), router.MaxObjectSize(20)),
	))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	fetch := func(target string) (int, string, http.Header) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+target, nil)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}

	if code, body, hdr := fetch("/r/docs/get?path=/hello.txt"); code != 200 || body != "hello gateway" || hdr.Get(logging.RequestIDHeader) == "" {
		t.Fatalf("success: %d %q %v", code, body, hdr)
	}
	// Range, stat and ls against the same real backend.
	rreq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/r/docs/get?path=/hello.txt", nil)
	rreq.Header.Set("Range", "bytes=6-12")
	rresp, err := srv.Client().Do(rreq)
	if err != nil {
		t.Fatal(err)
	}
	rbody, _ := io.ReadAll(rresp.Body)
	_ = rresp.Body.Close()
	if rresp.StatusCode != 206 || string(rbody) != "gateway" || rresp.Header.Get("Content-Range") != "bytes 6-12/13" {
		t.Fatalf("range: %d %q %v", rresp.StatusCode, rbody, rresp.Header)
	}
	if code, body, _ := fetch("/r/docs/stat?path=/hello.txt"); code != 200 || !strings.Contains(body, `"type":"file"`) || !strings.Contains(body, `"size":13`) {
		t.Fatalf("stat: %d %q", code, body)
	}
	if code, body, _ := fetch("/r/docs/ls?path=/"); code != 200 || !strings.Contains(body, "/hello.txt") {
		t.Fatalf("ls: %d %q", code, body)
	}
	if code, _, _ := fetch("/r/docs/stat?path=/missing.txt"); code != 404 {
		t.Fatalf("stat missing: %d", code)
	}
	if code, _, _ := fetch("/r/docs/get?path=/missing.txt"); code != 404 {
		t.Fatalf("upstream 404: %d", code)
	}
	if code, _, _ := fetch("/r/nope/get?path=/hello.txt"); code != 404 {
		t.Fatalf("unknown remote: %d", code)
	}
	code, body, _ := fetch("/r/down/get?path=/hello.txt")
	if code != 502 || strings.Contains(body, "127.0.0.1") || strings.Contains(body, "hello.txt") {
		t.Fatalf("unreachable: %d %q", code, body)
	}
	if !strings.Contains(logs.String(), "request_id") {
		t.Fatalf("no correlation id in logs: %s", logs.String())
	}

	// Writes: the read-only remote refuses, the writable one round-trips.
	send := func(method, target, body string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+target, strings.NewReader(body))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := send(http.MethodPut, "/r/docs/put?path=/nope.txt", "x"); code != 403 {
		t.Fatalf("put on read-only remote: %d", code)
	}
	if code, _, _ := fetch("/r/docs/get?path=/nope.txt"); code != 404 {
		t.Fatalf("a refused put must leave nothing behind: %d", code)
	}
	steps := []struct {
		method, target, body string
		want                 int
	}{
		{http.MethodPost, "/r/rw/mkdir?path=/dir", "", 204},
		{http.MethodPut, "/r/rw/put?path=/dir/a.txt", "alpha", 204},
		{http.MethodPut, "/r/rw/put?path=/dir/big.txt", strings.Repeat("x", 21), 413},
		{http.MethodPost, "/r/rw/mv?path=/dir/a.txt&to=/dir/b.txt", "", 204},
		{http.MethodPut, "/r/rw/put?path=/dir/c.txt", "gamma", 204},
		{http.MethodPost, "/r/rw/mv?path=/dir/b.txt&to=/dir/c.txt", "", 409},
		{http.MethodPost, "/r/rw/mv?path=/dir/b.txt&to=/dir/c.txt&overwrite=true", "", 204},
		{http.MethodDelete, "/r/rw/rm?path=/dir/c.txt", "", 204},
		{http.MethodDelete, "/r/rw/rm?path=/dir/c.txt", "", 404},
		{http.MethodDelete, "/r/rw/rm?path=/&recursive=true", "", 400},
		{http.MethodPut, "/r/rw/put?path=/dir/keep.txt", "k", 204},
		{http.MethodPost, "/r/rw/mkdir?path=/dir", "", 204},
		{http.MethodGet, "/r/rw/get?path=/dir", "", 400},
		{http.MethodPut, "/r/rw/put?path=/deep/er/f.txt", "z", 204},
		{http.MethodGet, "/r/rw/stat?path=/deep/er", "", 200},
		{http.MethodPut, "/r/rw/put?path=/dir/keep.txt&overwrite=false", "k2", 409},
		{http.MethodPost, "/r/rw/mv?path=/dir/keep.txt&to=/nodir/x", "", 409},
		{http.MethodPost, "/r/rw/mv?path=/missing&to=/y", "", 404},
		{http.MethodDelete, "/r/rw/rm?path=/deep&recursive=true", "", 204},
		{http.MethodDelete, "/r/rw/rm?path=/dir", "", 409},
		{http.MethodDelete, "/r/rw/rm?path=/dir&recursive=true", "", 204},
	}
	for _, s := range steps {
		if code := send(s.method, s.target, s.body); code != s.want {
			t.Fatalf("%s %s = %d, want %d", s.method, s.target, code, s.want)
		}
	}
	if code, _, _ := fetch("/r/rw/stat?path=/dir"); code != 404 {
		t.Fatalf("directory must be gone after recursive rm: %d", code)
	}
}
