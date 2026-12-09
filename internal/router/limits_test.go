// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// readingBackend drains the upload like the real upstream client does and
// reports a failing body as an error.
type readingBackend struct {
	fakeBackend
	got int64
	err error
}

func (b *readingBackend) Put(_ context.Context, _ string, body io.Reader, _ int64, _ ...upstream.CallOption) error {
	n, err := io.Copy(io.Discard, body)
	b.got, b.err = n, err
	if err != nil {
		return fmt.Errorf("request body: %w", err)
	}
	return nil
}

func sendBody(h http.Handler, method, target string, n int) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(strings.Repeat("x", n)))
	h.ServeHTTP(rec, req)
	return rec
}

// Routes that take no body refuse one that announces more than 64 KiB.
func TestBodylessRoutesCapTheRequestBody(t *testing.T) {
	routes := []struct{ method, target string }{
		{http.MethodGet, "/r/docs/get?path=/a"},
		{http.MethodGet, "/r/docs/stat?path=/a"},
		{http.MethodGet, "/r/docs/ls?path=/a"},
		{http.MethodPost, "/r/docs/mkdir?path=/a"},
		{http.MethodPost, "/r/docs/mv?path=/a&to=/b"},
		{http.MethodDelete, "/r/docs/rm?path=/a"},
	}
	for _, rt := range routes {
		t.Run(rt.target, func(t *testing.T) {
			g := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(strings.NewReader("")), Status: 200}}
			h := router.New(router.WithRemote("docs", g, router.Writable()))
			if rec := sendBody(h, rt.method, rt.target, 64<<10+1); rec.Code != http.StatusRequestEntityTooLarge || g.calls != 0 {
				t.Fatalf("over the cap: code %d, backend calls %d", rec.Code, g.calls)
			}
			if rec := sendBody(h, rt.method, rt.target, 64<<10); rec.Code == http.StatusRequestEntityTooLarge {
				t.Fatalf("a body of exactly 64 KiB must pass the cap")
			}
		})
	}
}

func TestPutIsNotSubjectToTheBodylessCap(t *testing.T) {
	b := &readingBackend{}
	h := router.New(router.WithRemote("docs", b, router.Writable()))
	if rec := sendBody(h, http.MethodPut, "/r/docs/put?path=/a", 1<<20); rec.Code != http.StatusNoContent || b.got != 1<<20 {
		t.Fatalf("code %d, read %d", rec.Code, b.got)
	}
}

func idleServer(t *testing.T, b router.Backend, idle time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(router.New(router.WithRemote("docs", b, router.Writable(), router.IdleTimeout(idle))))
	t.Cleanup(srv.Close)
	return srv
}

func upload(t *testing.T, url string, body io.Reader) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url+"/r/docs/put?path=/a", body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// A client that stops sending is cut off with 408; one that keeps sending is not.
func TestStalledUploadIsCutOff(t *testing.T) {
	b := &readingBackend{}
	srv := idleServer(t, b, 150*time.Millisecond)
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	go func() { _, _ = pw.Write([]byte("start")) }() // then nothing

	start := time.Now()
	if got := upload(t, srv.URL, pr); got != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", got)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if b.got != 5 {
		t.Errorf("backend saw %d bytes before the stall", b.got)
	}
}

func TestSlowButProgressingUploadIsNotCutOff(t *testing.T) {
	b := &readingBackend{}
	srv := idleServer(t, b, 300*time.Millisecond)
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < 6; i++ { // 6 x 100 ms is longer than the idle limit in total
			_, _ = pw.Write([]byte("chunk"))
			time.Sleep(100 * time.Millisecond)
		}
		_ = pw.Close()
	}()
	if got := upload(t, srv.URL, pr); got != http.StatusNoContent || b.got != 30 {
		t.Fatalf("status %d, backend read %d bytes", got, b.got)
	}
}

func TestZeroIdleTimeoutDisablesTheLimit(t *testing.T) {
	b := &readingBackend{}
	srv := idleServer(t, b, 0)
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("a"))
		time.Sleep(300 * time.Millisecond)
		_, _ = pw.Write([]byte("b"))
		_ = pw.Close()
	}()
	if got := upload(t, srv.URL, pr); got != http.StatusNoContent || b.got != 2 {
		t.Fatalf("status %d, read %d", got, b.got)
	}
}

// Without a real connection (a recorder) there is no deadline to set; the
// upload must still work.
func TestIdleTimeoutIsIgnoredWithoutAConnection(t *testing.T) {
	b := &readingBackend{}
	h := router.New(router.WithRemote("docs", b, router.Writable(), router.IdleTimeout(time.Second)))
	if rec := sendBody(h, http.MethodPut, "/r/docs/put?path=/a", 10); rec.Code != http.StatusNoContent || b.got != 10 {
		t.Fatalf("code %d, read %d", rec.Code, b.got)
	}
}
