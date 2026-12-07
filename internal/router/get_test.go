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

type fakeGetter struct {
	obj   *upstream.Object
	err   error
	calls int
	path  string
}

func (f *fakeGetter) Get(_ context.Context, p string, _ *upstream.ByteRange, _ ...upstream.CallOption) (*upstream.Object, error) {
	f.calls++
	f.path = p
	return f.obj, f.err
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), method, target, nil))
	return rec
}

func TestGetStreamsTheObject(t *testing.T) {
	g := &fakeGetter{obj: &upstream.Object{Body: io.NopCloser(strings.NewReader("hello")), Status: 200, Size: 5, ETag: `"e1"`}}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/get?path=/a%20b.txt")
	if rec.Code != 200 || rec.Body.String() != "hello" || g.path != "/a b.txt" {
		t.Fatalf("code %d body %q path %q", rec.Code, rec.Body.String(), g.path)
	}
	if rec.Header().Get("ETag") != `"e1"` || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("headers = %v", rec.Header())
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
		{"unknown remote", "/r/nope/get?path=/a", errors.New("must not be called"), 404, 0},
		{"missing path", "/r/docs/get", errors.New("must not be called"), 400, 0},
		{"invalid path", "/r/docs/get?path=a", &upstream.Error{Kind: upstream.KindInvalid, Err: errors.New(secret)}, 400, 1},
		{"upstream 404", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindNotFound, Status: 404}, 404, 1},
		{"unreachable", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindConnection, Err: errors.New("dial " + secret)}, 502, 1},
		{"timeout", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindTimeout, Err: errors.New(secret)}, 504, 1},
		{"other status", "/r/docs/get?path=/a", &upstream.Error{Kind: upstream.KindStatus, Status: 500}, 502, 1},
		{"unexpected error", "/r/docs/get?path=/a", errors.New(secret), 502, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := &fakeGetter{err: tc.err}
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

func TestOnlyGetIsRouted(t *testing.T) {
	g := &fakeGetter{}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodPost, "/r/docs/get?path=/a")
	if rec.Code != http.StatusMethodNotAllowed || g.calls != 0 {
		t.Fatalf("code %d calls %d", rec.Code, g.calls)
	}
}
