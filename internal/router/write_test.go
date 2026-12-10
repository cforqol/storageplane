// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

func (f *fakeBackend) Put(_ context.Context, p string, body io.Reader, size int64, _ ...upstream.CallOption) error {
	f.calls++
	f.op, f.path, f.size = "put", p, size
	b, err := io.ReadAll(body)
	f.body = string(b)
	if err != nil {
		return &upstream.Error{Kind: upstream.KindConnection, Err: err}
	}
	return f.err
}

func (f *fakeBackend) Mkdir(_ context.Context, p string, _ ...upstream.CallOption) error {
	f.calls++
	f.op, f.path = "mkdir", p
	return f.err
}

func (f *fakeBackend) Delete(_ context.Context, p string, _ ...upstream.CallOption) error {
	f.calls++
	f.op, f.path = "rm", p
	return f.err
}

func (f *fakeBackend) Move(_ context.Context, src, dst string, overwrite bool, _ ...upstream.CallOption) error {
	f.calls++
	f.op, f.path, f.dst, f.overwrite = "mv", src, dst, overwrite
	return f.err
}

func send(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(body)))
	return rec
}

func writable(b router.Backend, opts ...router.RemoteOption) http.Handler {
	return router.New(router.WithRemote("docs", b, append([]router.RemoteOption{router.Writable()}, opts...)...))
}

func TestWriteOperations(t *testing.T) {
	tests := []struct {
		name, method, target, body string
		op, path, dst              string
		overwrite                  bool
	}{
		{"put", http.MethodPut, "/r/docs/put?path=/d/a.txt", "hello", "put", "/d/a.txt", "", false},
		{"mkdir", http.MethodPost, "/r/docs/mkdir?path=/d", "", "mkdir", "/d", "", false},
		{"rm", http.MethodDelete, "/r/docs/rm?path=/d/a.txt", "", "rm", "/d/a.txt", "", false},
		{"mv", http.MethodPost, "/r/docs/mv?path=/a&to=/b", "", "mv", "/a", "/b", false},
		{"mv overwrite", http.MethodPost, "/r/docs/mv?path=/a&to=/b&overwrite=true", "", "mv", "/a", "/b", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{entry: upstream.Entry{IsDir: true}} // parents and the source exist
			rec := send(writable(b), tc.method, tc.target, tc.body)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("code = %d body %s", rec.Code, rec.Body.String())
			}
			if b.op != tc.op || b.path != tc.path || b.dst != tc.dst || b.overwrite != tc.overwrite {
				t.Fatalf("backend saw %+v", b)
			}
			if tc.op == "put" && (b.body != "hello" || b.size != 5) {
				t.Fatalf("put body %q size %d", b.body, b.size)
			}
		})
	}
}

func TestReadOnlyIsTheDefaultAndABlockingCeiling(t *testing.T) {
	routes := [][3]string{
		{http.MethodPut, "/r/docs/put?path=/a", "x"},
		{http.MethodPost, "/r/docs/mkdir?path=/a", ""},
		{http.MethodPost, "/r/docs/mv?path=/a&to=/b", ""},
		{http.MethodDelete, "/r/docs/rm?path=/a", ""},
	}
	for _, r := range routes {
		b := &fakeBackend{}
		h := router.New(router.WithRemote("docs", b)) // no Writable(): read-only
		rec := send(h, r[0], r[1], r[2])
		if rec.Code != http.StatusForbidden || b.calls != 0 {
			t.Errorf("%s %s: code %d, upstream calls %d", r[0], r[1], rec.Code, b.calls)
		}
	}
}

func TestWriteValidationAndErrors(t *testing.T) {
	const secret = "https://10.9.8.7:9443/secret"
	tests := []struct {
		name, method, target string
		err                  error
		want, calls          int
	}{
		{"unknown remote", http.MethodDelete, "/r/none/rm?path=/a", nil, 403, 0},
		{"rm missing path", http.MethodDelete, "/r/docs/rm", nil, 400, 0},
		{"mv missing destination", http.MethodPost, "/r/docs/mv?path=/a", nil, 400, 0},
		{"mv bad overwrite", http.MethodPost, "/r/docs/mv?path=/a&to=/b&overwrite=maybe", nil, 400, 0},
		{"rm not found", http.MethodDelete, "/r/docs/rm?path=/a", &upstream.Error{Kind: upstream.KindNotFound}, 404, 1},
		{"mv conflict", http.MethodPost, "/r/docs/mv?path=/a&to=/b", &upstream.Error{Kind: upstream.KindConflict}, 409, 1},
		{"root protected", http.MethodDelete, "/r/docs/rm?path=/", nil, 400, 0},
		{"unreachable", http.MethodPost, "/r/docs/mkdir?path=/a", &upstream.Error{Kind: upstream.KindConnection, Err: errors.New(secret)}, 502, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{err: tc.err}
			rec := send(writable(b), tc.method, tc.target, "")
			if rec.Code != tc.want || b.calls != tc.calls {
				t.Fatalf("code %d (want %d), calls %d (want %d)", rec.Code, tc.want, b.calls, tc.calls)
			}
			if strings.Contains(rec.Body.String(), "10.9.8.7") || strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("body leaks: %s", rec.Body.String())
			}
		})
	}
}

// rclone deletes a non-empty directory recursively and reports a missing path
// unreliably, so rm checks first (docs/rclone-capabilities.md).
func TestRmDirectoryRules(t *testing.T) {
	dir := upstream.Entry{Path: "/d", IsDir: true}
	tests := []struct {
		name, target string
		entry        upstream.Entry
		children     []upstream.Entry
		want         int
		deleted      bool
	}{
		{"file", "/r/docs/rm?path=/d", upstream.Entry{Path: "/d"}, nil, 204, true},
		{"empty dir", "/r/docs/rm?path=/d", dir, nil, 204, true},
		{"non-empty dir refused", "/r/docs/rm?path=/d", dir, []upstream.Entry{{Path: "/d/a"}}, 409, false},
		{"non-empty dir recursive", "/r/docs/rm?path=/d&recursive=true", dir, []upstream.Entry{{Path: "/d/a"}}, 204, true},
		{"recursive=false is the default", "/r/docs/rm?path=/d&recursive=false", dir, []upstream.Entry{{Path: "/d/a"}}, 409, false},
		{"bad recursive value", "/r/docs/rm?path=/d&recursive=yes", dir, nil, 400, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{entry: tc.entry, entries: tc.children}
			rec := send(writable(b), http.MethodDelete, tc.target, "")
			if rec.Code != tc.want || (b.op == "rm") != tc.deleted {
				t.Fatalf("code %d (want %d), deleted %v (want %v)", rec.Code, tc.want, b.op == "rm", tc.deleted)
			}
		})
	}
}

func TestPutSizeCap(t *testing.T) {
	// Known length over the cap is refused before any upstream call.
	b := &fakeBackend{}
	rec := send(writable(b, router.MaxObjectSize(4)), http.MethodPut, "/r/docs/put?path=/a", "12345")
	if rec.Code != http.StatusRequestEntityTooLarge || b.calls != 0 {
		t.Fatalf("known length: code %d calls %d", rec.Code, b.calls)
	}
	// Exactly at the cap passes.
	b = &fakeBackend{}
	if rec = send(writable(b, router.MaxObjectSize(5)), http.MethodPut, "/r/docs/put?path=/a", "12345"); rec.Code != 204 {
		t.Fatalf("at cap: code %d", rec.Code)
	}
	// Unknown length (chunked) is cut off while streaming.
	b = &fakeBackend{}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/r/docs/put?path=/a", io.NopCloser(strings.NewReader("1234567890")))
	req.ContentLength = -1
	rec = httptest.NewRecorder()
	writable(b, router.MaxObjectSize(4)).ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked: code %d", rec.Code)
	}
	if b.size != -1 {
		t.Fatalf("chunked size = %d, want -1", b.size)
	}
}
