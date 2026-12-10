// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

type fakeBackend struct {
	obj     *upstream.Object
	entry   upstream.Entry
	entries []upstream.Entry
	err     error
	calls   int
	path    string
	rng     *upstream.ByteRange

	// write side
	op        string
	body      string
	size      int64
	dst       string
	overwrite bool
}

func (f *fakeBackend) Get(_ context.Context, p string, rng *upstream.ByteRange, _ ...upstream.CallOption) (*upstream.Object, error) {
	f.calls++
	f.path, f.rng = p, rng
	return f.obj, f.err
}

func (f *fakeBackend) Stat(_ context.Context, p string, _ ...upstream.CallOption) (upstream.Entry, error) {
	f.calls++
	f.path = p
	return f.entry, f.err
}

func (f *fakeBackend) List(_ context.Context, p string, _ ...upstream.CallOption) ([]upstream.Entry, error) {
	f.calls++
	f.path = p
	return f.entries, f.err
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), method, target, nil))
	return rec
}

func TestGetStreamsTheObject(t *testing.T) {
	g := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(strings.NewReader("hello")), Status: 200, Size: 5, ETag: `"e1"`}}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/get?path=/a%20b.txt")
	if rec.Code != 200 || rec.Body.String() != "hello" || g.path != "/a b.txt" {
		t.Fatalf("code %d body %q path %q", rec.Code, rec.Body.String(), g.path)
	}
	if rec.Header().Get("ETag") != `"e1"` || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("headers = %v", rec.Header())
	}
}

// Objects are opaque bytes: a browser must never sniff and render them.
func TestGetIsServedAsOpaqueDownload(t *testing.T) {
	g := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(strings.NewReader("<script>1</script>")), Status: 200, Size: 18}}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/get?path=/x.html")
	h := rec.Header()
	if h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Disposition") != "attachment" {
		t.Fatalf("headers = %v", h)
	}
}

func TestGetErrors(t *testing.T) {
	const secret = "https://10.9.8.7:9443/secret/prefix"
	tests := []struct {
		name   string
		target string
		err    error
		want   int
		calls  int
	}{
		{"unknown remote", "/r/nope/get?path=/a", errors.New("must not be called"), 403, 0},
		{"missing path", "/r/docs/get", errors.New("must not be called"), 400, 0},
		{"invalid path", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindInvalid, Err: errors.New(secret)}, 400, 1},
		{"upstream 404", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindNotFound, Status: 404}, 404, 1},
		{"unreachable", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindConnection, Err: errors.New("dial " + secret)}, 502, 1},
		{"timeout", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindTimeout, Err: errors.New(secret)}, 504, 1},
		{"other status", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindStatus, Status: 500}, 502, 1},
		{"unexpected error", "/r/docs/get?path=/a", errors.New(secret), 502, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := &fakeBackend{err: tc.err}
			rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, tc.target)
			if rec.Code != tc.want || g.calls != tc.calls {
				t.Fatalf("code %d (want %d), calls %d (want %d)", rec.Code, tc.want, g.calls, tc.calls)
			}
			for _, leak := range []string{"10.9.8.7", "secret", "prefix", "dial"} {
				if strings.Contains(rec.Body.String(), leak) {
					t.Fatalf("body leaks %q: %s", leak, rec.Body.String())
				}
			}
		})
	}
}

func TestGetRanges(t *testing.T) {
	tests := []struct {
		header string
		want   *upstream.ByteRange
		code   int
	}{
		{"", nil, 200},
		{"bytes=2-5", &upstream.ByteRange{Start: 2, End: 5}, 206},
		{"bytes=7-", &upstream.ByteRange{Start: 7, End: -1}, 206},
		{"bytes=-5", nil, 416},
		{"bytes=0-1,3-4", nil, 416},
		{"bytes=5-2", nil, 416},
		{"items=1-2", nil, 416},
		{"bytes=x-y", nil, 416},
	}
	for _, tc := range tests {
		t.Run(tc.header, func(t *testing.T) {
			status := 200
			if tc.want != nil {
				status = 206
			}
			g := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(strings.NewReader("xy")), Status: status, Size: 2, ContentRange: "bytes 2-3/9"}}
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/r/docs/get?path=/a", nil)
			if tc.header != "" {
				req.Header.Set("Range", tc.header)
			}
			rec := httptest.NewRecorder()
			router.New(router.WithRemote("docs", g)).ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("code = %d, want %d", rec.Code, tc.code)
			}
			if tc.code == 416 && g.calls != 0 {
				t.Fatal("a rejected range must not reach the upstream")
			}
			if tc.want != nil {
				if g.rng == nil || *g.rng != *tc.want {
					t.Fatalf("range = %v, want %v", g.rng, tc.want)
				}
				if rec.Header().Get("Content-Range") != "bytes 2-3/9" || rec.Header().Get("Accept-Ranges") != "bytes" {
					t.Fatalf("headers = %v", rec.Header())
				}
			}
		})
	}
}

func TestStat(t *testing.T) {
	mt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	g := &fakeBackend{entry: upstream.Entry{Path: "/a.txt", Size: 5, ModTime: mt, ETag: `"e"`}}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/stat?path=/a.txt")
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 {
		t.Fatalf("code %d body %q err %v", rec.Code, rec.Body.String(), err)
	}
	if got["type"] != "file" || got["size"] != float64(5) || got["mtime"] != "2026-01-02T03:04:05Z" || got["path"] != "/a.txt" {
		t.Fatalf("body = %v", got)
	}
	g.entry.IsDir = true
	rec = do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/stat?path=/")
	if !strings.Contains(rec.Body.String(), `"type":"dir"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestList(t *testing.T) {
	g := &fakeBackend{entries: []upstream.Entry{{Path: "/d/a", Size: 1}, {Path: "/d/sub", IsDir: true}}}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/ls?path=/d")
	var got struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 || len(got.Entries) != 2 {
		t.Fatalf("code %d body %q err %v", rec.Code, rec.Body.String(), err)
	}
	if got.Entries[1]["type"] != "dir" {
		t.Fatalf("entries = %v", got.Entries)
	}
	g.entries = nil
	rec = do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/ls?path=/empty")
	if !strings.Contains(rec.Body.String(), `"entries":[]`) {
		t.Fatalf("empty list must be [], got %s", rec.Body.String())
	}
}

func TestStatAndListErrors(t *testing.T) {
	g := &fakeBackend{err: &upstream.Error{Kind: upstream.KindNotFound, Status: 404}}
	h := router.New(router.WithRemote("docs", g))
	for _, route := range []string{"stat", "ls"} {
		if rec := do(h, http.MethodGet, "/r/docs/"+route+"?path=/x"); rec.Code != 404 {
			t.Errorf("%s: code %d", route, rec.Code)
		}
		if rec := do(h, http.MethodGet, "/r/docs/"+route); rec.Code != 400 {
			t.Errorf("%s without path: code %d", route, rec.Code)
		}
		if rec := do(h, http.MethodGet, "/r/none/"+route+"?path=/x"); rec.Code != 403 {
			t.Errorf("%s unknown remote: code %d", route, rec.Code)
		}
	}
	g.err = &upstream.Error{Kind: upstream.KindConnection}
	if rec := do(h, http.MethodGet, "/r/docs/ls?path=/x"); rec.Code != 502 {
		t.Errorf("ls unreachable: code %d", rec.Code)
	}
}

func TestOnlyGetIsRouted(t *testing.T) {
	g := &fakeBackend{}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodPost, "/r/docs/get?path=/a")
	if rec.Code != http.StatusMethodNotAllowed || g.calls != 0 {
		t.Fatalf("code %d calls %d", rec.Code, g.calls)
	}
}
