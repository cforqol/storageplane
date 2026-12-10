// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

func TestHeadAnswersFromTheStatWithoutAnUpstreamGet(t *testing.T) {
	m := newMem(nil, map[string]string{"/a.txt": "hello"})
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
	if strings.Contains(m.opsString(), "get ") {
		t.Fatalf("HEAD reached the upstream with a GET: %s", m.opsString())
	}
	get := do(h, http.MethodGet, "/r/docs/get?path=/a.txt")
	for _, k := range []string{"Content-Length", "Content-Type", "X-Content-Type-Options", "Content-Disposition", "Accept-Ranges"} {
		if get.Header().Get(k) != head.Header().Get(k) {
			t.Errorf("%s: GET %q, HEAD %q", k, get.Header().Get(k), head.Header().Get(k))
		}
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, statURL, nil))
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

func TestInFlightZeroIsUnlimited(t *testing.T) {
	b := newGate()
	h := router.New(router.WithRemote("docs", b, router.MaxInFlight(0)))
	d1 := hold(context.Background(), h, b)
	d2 := hold(context.Background(), h, b)
	close(b.gate)
	<-d1
	<-d2
}
