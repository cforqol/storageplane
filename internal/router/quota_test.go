// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// stubLimiter admits the first n requests and then asks for a wait.
type stubLimiter struct {
	allow, calls int
	wait         time.Duration
}

func (s *stubLimiter) Allow() (bool, time.Duration) {
	s.calls++
	if s.calls <= s.allow {
		return true, 0
	}
	return false, s.wait
}

// Over the limit: 429 with a retryable body and Retry-After rounded up to whole
// seconds, and nothing reaches the upstream (#30).
func TestRateLimitRefusesWith429(t *testing.T) {
	b := &fakeBackend{entry: upstream.Entry{Path: "/f"}}
	l := &stubLimiter{allow: 1, wait: 1500 * time.Millisecond}
	h := writable(b, router.RateLimit(l))

	if rec := send(h, http.MethodGet, "/r/docs/stat?path=/f", ""); rec.Code != http.StatusOK {
		t.Fatalf("first request: %d %s", rec.Code, rec.Body.String())
	}
	calls := b.calls
	rec := send(h, http.MethodGet, "/r/docs/stat?path=/f", "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code %d: %s", rec.Code, rec.Body.String())
	}
	if msg, retry := errMsg(t, rec); msg != "rate limit exceeded" || !retry {
		t.Errorf("body %s", rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After %q, want 2", got)
	}
	if b.calls != calls {
		t.Error("a limited request reached the upstream")
	}
}

func TestRateLimitAppliesToEveryRoute(t *testing.T) {
	for method, target := range map[string]string{
		http.MethodGet:    "/r/docs/ls?path=/d",
		http.MethodPut:    "/r/docs/put?path=/f",
		http.MethodPost:   "/r/docs/mkdir?path=/d",
		http.MethodDelete: "/r/docs/rm?path=/f",
	} {
		rec := send(writable(&fakeBackend{}, router.RateLimit(&stubLimiter{wait: time.Second})), method, target, "x")
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("%s %s: %d", method, target, rec.Code)
		}
	}
}

// A caller without access must not be able to drain the bucket of legitimate
// callers: the limiter is consulted after authorization.
func TestRateLimitIsNotConsumedByRefusedCallers(t *testing.T) {
	l := &stubLimiter{allow: 100}
	h := writable(&fakeBackend{}, router.RateLimit(l), router.Authorize(denyAll{}))
	if rec := send(h, http.MethodGet, "/r/docs/stat?path=/f", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("code %d", rec.Code)
	}
	if l.calls != 0 {
		t.Errorf("a refused caller consumed %d tokens", l.calls)
	}
}

type denyAll struct{}

func (denyAll) Allows(string, string, bool) bool     { return false }
func (denyAll) AllowsTree(string, string, bool) bool { return false }
func (denyAll) Has(string) bool                      { return false }

func TestRateLimitRefusalIsLoggedWithoutThePath(t *testing.T) {
	var buf bytes.Buffer
	h := logging.Middleware(logging.New(&buf, -4))(writable(&fakeBackend{}, router.RateLimit(&stubLimiter{wait: time.Second})))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/r/docs/stat?path=/secret", nil))
	if !strings.Contains(buf.String(), "rate limit exceeded") || strings.Contains(buf.String(), "secret") {
		t.Errorf("log %q", buf.String())
	}
}

func putCaps(about bool) router.RemoteOption {
	return router.Capabilities(caps.Capabilities{Writable: true, CanStreamPut: true, CanAbout: about, CanMkdir: true})
}

type freeStub struct {
	free  int64
	known bool
	calls int
}

func (f *freeStub) get(context.Context) (int64, bool) { f.calls++; return f.free, f.known }

func putOf(h http.Handler, size int, chunked bool) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/r/docs/put?path=/f", strings.NewReader(strings.Repeat("x", size)))
	if chunked {
		req.ContentLength = -1
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A put larger than the space the backend reports is refused before anything
// is created upstream (#30).
func TestPutRefusedWhenTheBackendHasNoRoom(t *testing.T) {
	b := &fakeBackend{}
	f := &freeStub{free: 50, known: true}
	rec := putOf(router.New(router.WithRemote("docs", b, putCaps(true), router.FreeSpace(f.get))), 100, false)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("code %d: %s", rec.Code, rec.Body.String())
	}
	if msg, retry := errMsg(t, rec); msg != "insufficient storage" || retry {
		t.Errorf("body %s", rec.Body.String())
	}
	if b.calls != 0 || b.op != "" {
		t.Errorf("the upstream was touched: calls %d op %q", b.calls, b.op)
	}
}

func TestPutWithinTheFreeSpaceIsUnaffected(t *testing.T) {
	for name, f := range map[string]*freeStub{
		"exactly the free space": {free: 100, known: true},
		"plenty":                 {free: 1 << 40, known: true},
		"free space unknown":     {free: 0, known: false},
	} {
		b := &fakeBackend{entry: upstream.Entry{IsDir: true}}
		rec := putOf(router.New(router.WithRemote("docs", b, putCaps(true), router.FreeSpace(f.get))), 100, false)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: code %d: %s", name, rec.Code, rec.Body.String())
		}
	}
}

// The check needs a known length and a backend that can report space: S3, FTP,
// HTTP and memory cannot (can_about false), and a chunked body has no length.
func TestFreeSpaceIsOnlyAskedWhereItApplies(t *testing.T) {
	for name, tc := range map[string]struct {
		about   bool
		size    int
		chunked bool
	}{
		"backend without About": {false, 100, false},
		"chunked body":          {true, 100, true},
		"empty body":            {true, 0, false},
	} {
		f := &freeStub{free: 1, known: true}
		b := &fakeBackend{entry: upstream.Entry{IsDir: true}}
		rec := putOf(router.New(router.WithRemote("docs", b, putCaps(tc.about), router.FreeSpace(f.get))), tc.size, tc.chunked)
		if rec.Code != http.StatusNoContent || f.calls != 0 {
			t.Errorf("%s: code %d, free space asked %d times", name, rec.Code, f.calls)
		}
	}
}
