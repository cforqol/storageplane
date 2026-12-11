// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

func TestHeadAnswersFromTheStatWithoutAnUpstreamGet(t *testing.T) {
	m := newMem(nil, map[string]string{"/a.txt": "hello"})
	m.mtime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := router.New(router.WithRemote("docs", m))
	head := do(h, http.MethodHead, "/r/docs/get?path=/a.txt")
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("code %d body %q", head.Code, head.Body.String())
	}
	if head.Header().Get("Content-Length") != "5" || head.Header().Get("Content-Type") != "application/octet-stream" ||
		head.Header().Get("X-Content-Type-Options") != "nosniff" || head.Header().Get("Content-Disposition") != "attachment" ||
		head.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("headers = %v", head.Header())
	}
	if got := head.Header().Get("Last-Modified"); got != "Fri, 02 Jan 2026 03:04:05 GMT" {
		t.Errorf("Last-Modified = %q", got)
	}
	if got := m.opsString(); got != "stat /a.txt" {
		t.Fatalf("HEAD must be exactly one stat and no GET, got %q", got)
	}
	get := do(h, http.MethodGet, "/r/docs/get?path=/a.txt")
	for _, k := range []string{"Content-Length", "Content-Type", "X-Content-Type-Options", "Content-Disposition", "Accept-Ranges", "Last-Modified"} {
		if get.Header().Get(k) != head.Header().Get(k) {
			t.Errorf("%s: GET %q, HEAD %q", k, get.Header().Get(k), head.Header().Get(k))
		}
	}
}

func TestLastModifiedIsOmittedWhenTheUpstreamHasNone(t *testing.T) {
	h := router.New(router.WithRemote("docs", newMem(nil, map[string]string{"/a.txt": "hello"})))
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		rec := do(h, method, "/r/docs/get?path=/a.txt")
		if _, ok := rec.Header()["Last-Modified"]; ok || rec.Code != http.StatusOK {
			t.Errorf("%s: code %d headers %v", method, rec.Code, rec.Header())
		}
	}
}

// A GET takes the time from the upstream's own answer when it sends one.
func TestGetLastModifiedComesFromTheUpstreamAnswer(t *testing.T) {
	mt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	g := &fakeBackend{
		entry: upstream.Entry{Path: "/a", Size: 2, ModTime: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		obj:   &upstream.Object{Body: io.NopCloser(strings.NewReader("xy")), Status: 200, Size: 2, ModTime: mt},
	}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/get?path=/a")
	if got := rec.Header().Get("Last-Modified"); got != "Wed, 04 Mar 2026 05:06:07 GMT" {
		t.Errorf("Last-Modified = %q", got)
	}
}

func TestHeadOnADirectoryAndAMissingPath(t *testing.T) {
	m := newMem([]string{"/d"}, nil)
	h := router.New(router.WithRemote("docs", m))
	if rec := do(h, http.MethodHead, "/r/docs/get?path=/d"); rec.Code != http.StatusBadRequest {
		t.Errorf("directory: %d", rec.Code)
	}
	if rec := do(h, http.MethodHead, "/r/docs/get?path=/nope"); rec.Code != http.StatusNotFound {
		t.Errorf("missing: %d", rec.Code)
	}
}

func deepPath(dirs int) string {
	return "/" + strings.Repeat("d/", dirs) + "f.txt"
}

func TestPutRefusesAPathNeedingTooManyDirectories(t *testing.T) {
	m := newMem(nil, nil)
	h := writable(m, router.MaxDepth(32))
	rec := send(h, http.MethodPut, "/r/docs/put?path="+deepPath(33), "x")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"retryable":false`) {
		t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(m.opsString(), "mkdir") || strings.Contains(m.opsString(), "put") {
		t.Fatalf("something was created: %s", m.opsString())
	}
	if n := strings.Count(m.opsString(), "stat"); n > 33 {
		t.Fatalf("%d stat calls", n)
	}
}

func TestPutCreatesUpToTheDepthLimit(t *testing.T) {
	m := newMem(nil, nil)
	h := writable(m, router.MaxDepth(32))
	if rec := send(h, http.MethodPut, "/r/docs/put?path="+deepPath(32), "x"); rec.Code != http.StatusNoContent {
		t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
	}
}

// Existing ancestors are free: only the directories that are missing count.
func TestPutDepthCountsOnlyTheMissingDirectories(t *testing.T) {
	const target = "/r/docs/put?path=/d1/d2/a/b/f.txt"
	for _, tc := range []struct {
		name  string
		depth int
		want  int
	}{
		{"two missing, limit two", 2, http.StatusNoContent},
		{"two missing, limit one", 1, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMem([]string{"/d1", "/d1/d2"}, nil)
			rec := send(writable(m, router.MaxDepth(tc.depth)), http.MethodPut, target, "x")
			if rec.Code != tc.want {
				t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
			}
			created := strings.Contains(m.opsString(), "mkdir") || strings.Contains(m.opsString(), "put")
			if created != (tc.want == http.StatusNoContent) {
				t.Fatalf("ops %s", m.opsString())
			}
		})
	}
}

// overwrite=false looks at the destination first: an existing file is a 409
// before any directory is counted or created.
func TestPutOverwriteFalseRefusesAnExistingFileBeforeTheDepthWalk(t *testing.T) {
	m := newMem([]string{"/x"}, map[string]string{"/x/f.txt": "old"})
	rec := send(writable(m, router.MaxDepth(1)), http.MethodPut, "/r/docs/put?path=/x/f.txt&overwrite=false", "new")
	if rec.Code != http.StatusConflict || m.files["/x/f.txt"] != "old" || m.opsString() != "stat /x/f.txt" {
		t.Fatalf("code %d file %q ops %s", rec.Code, m.files["/x/f.txt"], m.opsString())
	}
}

// With a free destination the depth cap still applies, and nothing is created.
func TestPutOverwriteFalseStillEnforcesTheDepthCap(t *testing.T) {
	m := newMem(nil, nil)
	h := writable(m, router.MaxDepth(32))
	rec := send(h, http.MethodPut, "/r/docs/put?path="+deepPath(33)+"&overwrite=false", "x")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "path too deep") {
		t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(m.opsString(), "mkdir") || strings.Contains(m.opsString(), "put") {
		t.Fatalf("something was created: %s", m.opsString())
	}
	if rec := send(h, http.MethodPut, "/r/docs/put?path="+deepPath(32)+"&overwrite=false", "x"); rec.Code != http.StatusNoContent {
		t.Fatalf("32 directories: code %d body %q", rec.Code, rec.Body.String())
	}
}

func TestPutDepthZeroIsUnlimited(t *testing.T) {
	m := newMem(nil, nil)
	h := writable(m, router.MaxDepth(0))
	if rec := send(h, http.MethodPut, "/r/docs/put?path="+deepPath(40), "x"); rec.Code != http.StatusNoContent {
		t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
	}
}

// gateBackend blocks Stat until gate is closed or the request is canceled, and
// reports each entry on entered. With boom set, the next Stat panics once.
type gateBackend struct {
	*memBackend
	gate    chan struct{}
	entered chan struct{}
	boom    bool
}

func (b *gateBackend) Stat(ctx context.Context, p string, o ...upstream.CallOption) (upstream.Entry, error) {
	if b.boom {
		b.boom = false
		panic("backend exploded")
	}
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.gate:
	case <-ctx.Done():
		return upstream.Entry{}, &upstream.Error{Kind: upstream.KindCanceled, Err: ctx.Err()}
	}
	return b.memBackend.Stat(ctx, p, o...)
}

func newGate() *gateBackend {
	return &gateBackend{
		memBackend: newMem(nil, map[string]string{"/a.txt": "hello"}),
		gate:       make(chan struct{}),
		entered:    make(chan struct{}, 8),
	}
}

const statURL = "/r/docs/stat?path=/a.txt"

// hold starts a request that blocks in the backend and returns a channel that
// is closed when it finished.
func hold(ctx context.Context, h http.Handler, b *gateBackend) <-chan struct{} {
	return holdAs(ctx, h, b, "")
}

// holdAs is hold for the caller cn, behind the identity middleware.
func holdAs(ctx context.Context, h http.Handler, b *gateBackend, cn string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, statURL, nil)
		req.RemoteAddr = "127.0.0.1:4000"
		if cn != "" {
			req.Header.Set("X-Client-CN", cn)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-b.entered
	return done
}

func TestInFlightLimitRefusesWith503AndFreesTheSlot(t *testing.T) {
	b := newGate()
	h := router.New(router.WithRemote("docs", b, router.MaxInFlight(1)))
	done := hold(context.Background(), h, b)

	rec := do(h, http.MethodGet, statURL)
	var body struct {
		Error     string `json:"error"`
		Retryable bool   `json:"retryable"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" ||
		body.Error != "too many requests in flight" || !body.Retryable {
		t.Fatalf("code %d header %v body %q", rec.Code, rec.Header(), rec.Body.String())
	}

	close(b.gate)
	<-done
	if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusOK {
		t.Fatalf("after release: %d %s", rec.Code, rec.Body.String())
	}
}

func TestInFlightSlotIsFreedAfterCancel(t *testing.T) {
	b := newGate()
	h := router.New(router.WithRemote("docs", b, router.MaxInFlight(1)))
	ctx, cancel := context.WithCancel(context.Background())
	done := hold(ctx, h, b)
	cancel()
	<-done
	close(b.gate)
	if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusOK {
		t.Fatalf("after cancel: %d %s", rec.Code, rec.Body.String())
	}
}

func TestInFlightSlotIsFreedAfterPanic(t *testing.T) {
	b := newGate()
	close(b.gate)
	b.boom = true
	h := router.New(router.WithRemote("docs", b, router.MaxInFlight(1)))
	func() {
		defer func() { _ = recover() }()
		do(h, http.MethodGet, statURL)
	}()
	if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusOK {
		t.Fatalf("after panic: %d %s", rec.Code, rec.Body.String())
	}
}

// Authorization comes before the slot: a caller that is refused, whatever the
// reason, is told so with the normal 403 while every slot is taken.
func TestRefusedCallersNeverTakeASlotNorSee503(t *testing.T) {
	b := newGate()
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/"}, {CN: "device-2", Prefix: "/pub"}})
	h := identity.Middleware(identity.Config{})(router.New(router.WithRemote("docs", b, router.MaxInFlight(1), router.Authorize(pol))))
	done := holdAs(context.Background(), h, b, "device-1")

	for _, tc := range []struct {
		name, cn, target string
		want             int
	}{
		{"no grant on the remote", "stranger", statURL, http.StatusForbidden},
		{"grant on another path only", "device-2", statURL, http.StatusForbidden},
		{"unknown remote", "device-1", "/r/nope/stat?path=/a.txt", http.StatusForbidden},
		{"granted and authorized", "device-1", statURL, http.StatusServiceUnavailable},
	} {
		if rec := asCN(h, tc.cn, http.MethodGet, tc.target); rec.Code != tc.want {
			t.Errorf("%s: code %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
	close(b.gate)
	<-done
	if rec := asCN(h, "device-1", http.MethodGet, statURL); rec.Code != http.StatusOK {
		t.Fatalf("after release: %d %s", rec.Code, rec.Body.String())
	}
}

// A request the rate limiter turns away gives its slot back.
func TestRateLimitedRequestReleasesItsSlot(t *testing.T) {
	m := newMem(nil, map[string]string{"/a.txt": "hello"})
	h := router.New(router.WithRemote("docs", m, router.MaxInFlight(1), router.RateLimit(&stubLimiter{wait: time.Second})))
	for i := range 3 {
		if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("request %d: code %d, want 429 (a leaked slot would answer 503)", i, rec.Code)
		}
	}
}

// streamBackend serves its body from a pipe the test controls.
type streamBackend struct {
	*memBackend
	body io.ReadCloser
}

func (b *streamBackend) Get(context.Context, string, *upstream.ByteRange, ...upstream.CallOption) (*upstream.Object, error) {
	return &upstream.Object{Body: b.body, Status: http.StatusOK, Size: -1}, nil
}

func TestStreamingGetHoldsItsSlotUntilTheBodyEnds(t *testing.T) {
	pr, pw := io.Pipe()
	b := &streamBackend{memBackend: newMem(nil, map[string]string{"/a.txt": "hello"}), body: pr}
	h := router.New(router.WithRemote("docs", b, router.MaxInFlight(1)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		do(h, http.MethodGet, "/r/docs/get?path=/a.txt")
	}()
	// The write returns once the handler reads the body: the stream is under way.
	if _, err := pw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("during the stream: %d", rec.Code)
	}
	_ = pw.Close()
	<-done
	if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusOK {
		t.Fatalf("after the stream: %d", rec.Code)
	}
}

func TestStreamingPutHoldsItsSlotUntilTheBodyEnds(t *testing.T) {
	pr, pw := io.Pipe()
	m := newMem(nil, map[string]string{"/a.txt": "hello"})
	h := writable(m, router.MaxInFlight(1))
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/r/docs/put?path=/up.txt", pr))
	}()
	if _, err := pw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if rec := send(h, http.MethodGet, statURL, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("during the upload: %d", rec.Code)
	}
	_ = pw.Close()
	<-done
	if rec := send(h, http.MethodGet, statURL, ""); rec.Code != http.StatusOK || m.files["/up.txt"] != "x" {
		t.Fatalf("after the upload: %d file %q", rec.Code, m.files["/up.txt"])
	}
}

func TestInFlightZeroIsUnlimited(t *testing.T) {
	b := newGate()
	h := router.New(router.WithRemote("docs", b, router.MaxInFlight(0)))
	d1 := hold(context.Background(), h, b)
	d2 := hold(context.Background(), h, b)
	close(b.gate)
	<-d1
	<-d2
}

// Every route that takes a slot gives it back: with one slot, two requests in
// a row on the same route both reach the backend and get the route's success
// status. A refusal before acquire (400, 403, 404) or a panic fails too.
func TestEveryRouteReleasesItsInFlightSlot(t *testing.T) {
	routes := []struct {
		method  string
		targets [2]string
		body    string
		want    int
	}{
		{http.MethodGet, [2]string{"/r/docs/get?path=/a.txt", "/r/docs/get?path=/a.txt"}, "", http.StatusOK},
		{http.MethodGet, [2]string{"/r/docs/stat?path=/a.txt", "/r/docs/stat?path=/a.txt"}, "", http.StatusOK},
		{http.MethodGet, [2]string{"/r/docs/ls?path=/", "/r/docs/ls?path=/"}, "", http.StatusOK},
		{http.MethodPut, [2]string{"/r/docs/put?path=/u1.txt", "/r/docs/put?path=/u2.txt"}, "x", http.StatusNoContent},
		{http.MethodPost, [2]string{"/r/docs/mkdir?path=/d1", "/r/docs/mkdir?path=/d2"}, "", http.StatusNoContent},
		{http.MethodPost, [2]string{"/r/docs/mv?path=/m1.txt&to=/n1.txt", "/r/docs/mv?path=/m2.txt&to=/n2.txt"}, "", http.StatusNoContent},
		{http.MethodDelete, [2]string{"/r/docs/rm?path=/r1.txt", "/r/docs/rm?path=/r2.txt"}, "", http.StatusNoContent},
	}
	files := map[string]string{"/a.txt": "hello", "/m1.txt": "m", "/m2.txt": "m", "/r1.txt": "r", "/r2.txt": "r"}
	h := writable(newMem(nil, files), router.MaxInFlight(1))
	for _, r := range routes {
		for i, target := range r.targets {
			if rec := send(h, r.method, target, r.body); rec.Code != r.want {
				t.Errorf("%s %s, request %d: code %d, want %d (503 is a leaked slot)", r.method, target, i, rec.Code, r.want)
			}
		}
	}
}

// A route registered without slots has no holder in its context. acquire must
// not take a slot it can never give back: the request carries on unlimited, so
// with one slot two requests in a row both succeed.
func TestRouteWithoutSlotsLeaksNoSlot(t *testing.T) {
	var logs lockedBuf
	h := logging.Middleware(logging.New(&logs, -4))(router.NewWithoutSlots(
		router.WithRemote("docs", newMem(nil, map[string]string{"/a.txt": "hello"}), router.MaxInFlight(1))))
	for i := range 3 {
		if rec := do(h, http.MethodGet, statURL); rec.Code != http.StatusOK {
			t.Fatalf("request %d: code %d, want 200", i, rec.Code)
		}
	}
	out := logs.String()
	if n := strings.Count(out, "in-flight slot not tracked"); n != 3 {
		t.Fatalf("want 3 ERROR logs for the untracked slot, got %d in %q", n, out)
	}
	if !strings.Contains(out, `"level":"ERROR"`) || !strings.Contains(out, `"remote":"docs"`) {
		t.Fatalf("the log must be an ERROR naming the remote: %q", out)
	}
}

// lockedBuf is a log sink safe for a handler goroutine and the test to share.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
