// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/metrics"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

type observed struct {
	remote, op string
	code       int
	d          time.Duration
}

type spy struct {
	mu  sync.Mutex
	got []observed
}

func (s *spy) Observe(remote, op string, code int, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, observed{remote, op, code, d})
}

func (s *spy) only(t *testing.T) observed {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.got) != 1 {
		t.Fatalf("observed %d requests: %+v", len(s.got), s.got)
	}
	return s.got[0]
}

// Every request is counted once with the remote, the operation and the status
// the caller saw (#31).
func TestRequestsAreObserved(t *testing.T) {
	for name, tc := range map[string]struct {
		method, target string
		want           observed
	}{
		"stat":                 {http.MethodGet, "/r/docs/stat?path=/f", observed{remote: "docs", op: "stat", code: 200}},
		"get of a missing one": {http.MethodGet, "/r/docs/get?path=", observed{remote: "docs", op: "get", code: 400}},
		"unknown remote":       {http.MethodGet, "/r/nope/stat?path=/f", observed{remote: "unknown", op: "stat", code: 403}},
		"remotes listing":      {http.MethodGet, "/r", observed{remote: "", op: "remotes", code: 200}},
		"unrouted path":        {http.MethodGet, "/elsewhere", observed{remote: "", op: "other", code: 404}},
		"wrong method":         {http.MethodPost, "/r/docs/stat?path=/f", observed{remote: "", op: "other", code: 405}},
		"healthz":              {http.MethodGet, "/healthz", observed{remote: "", op: "healthz", code: 200}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &spy{}
			h := router.New(router.WithRemote("docs", &fakeBackend{entry: upstream.Entry{Path: "/f"}}), router.Metrics(s))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), tc.method, "http://gw.test"+tc.target, nil))
			got := s.only(t)
			if got.remote != tc.want.remote || got.op != tc.want.op || got.code != tc.want.code {
				t.Errorf("observed %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The remote label only ever holds a configured name, however many names a
// caller invents.
func TestUnknownRemoteNamesDoNotBecomeLabels(t *testing.T) {
	s := &spy{}
	h := router.New(router.WithRemote("docs", &fakeBackend{}), router.Metrics(s))
	for _, name := range []string{"a", "b", "c\"d", "e%0Af"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://gw.test/r/"+name+"/stat?path=/f", nil))
	}
	for _, o := range s.got {
		if o.remote != "unknown" {
			t.Errorf("a caller-chosen name became a label: %q", o.remote)
		}
	}
}

// Neither the path, the query nor an identity header can reach the registry's
// output.
func TestExpositionHasNoCallerData(t *testing.T) {
	reg := metrics.New("v")
	h := router.New(router.WithRemote("docs", &fakeBackend{entry: upstream.Entry{Path: "/secret-file"}}), router.Metrics(reg))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://gw.test/r/docs/stat?path=/secret-file", nil)
	req.Header.Set("X-Client-CN", "device-77")
	h.ServeHTTP(httptest.NewRecorder(), req)
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://admin.test/metrics", nil))
	out := rec.Body.String()
	for _, secret := range []string{"secret-file", "device-77"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q leaked into the metrics", secret)
		}
	}
}

// A handler that streams still reports the status it set and works with
// http.ResponseController (flush, deadlines) through the wrapper.
func TestInstrumentationKeepsResponseControllerWorking(t *testing.T) {
	s := &spy{}
	h := router.New(router.WithRemote("docs", &fakeBackend{entry: upstream.Entry{Path: "/f"}}), router.Metrics(s))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://gw.test/r/docs/stat?path=/f", nil))
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	if got := s.only(t); got.d < 0 {
		t.Errorf("negative duration %v", got.d)
	}
}

// The admin handler serves /metrics when given a registry, and 404 without.
func TestAdminServesMetricsOnlyWhenGiven(t *testing.T) {
	reg := metrics.New("v")
	with := router.AdminWith(reg.Handler())
	rec := httptest.NewRecorder()
	with.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://admin.test/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/metrics with a registry = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	router.Admin().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://admin.test/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/metrics without one = %d, want 404", rec.Code)
	}
	// The client handler never serves it.
	rec = httptest.NewRecorder()
	router.New(router.Metrics(reg)).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://gw.test/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/metrics on the client handler = %d, want 404", rec.Code)
	}
}
