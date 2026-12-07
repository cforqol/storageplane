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
}
