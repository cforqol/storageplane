// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// retryable is set by the gateway: repeating may succeed for server-side
// failures and timeouts, never for something the caller got wrong.
func TestRetryableByStatusClass(t *testing.T) {
	for status, want := range map[int]bool{
		400: false, 401: false, 403: false, 404: false, 409: false, 413: false, 416: false, 499: false,
		408: true, 500: true, 502: true, 503: true, 504: true,
	} {
		if got := router.Retryable(status); got != want {
			t.Errorf("Retryable(%d) = %v, want %v", status, got, want)
		}
	}
}

type errBody struct {
	Error     string `json:"error"`
	Retryable *bool  `json:"retryable"`
}

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) errBody {
	t.Helper()
	var b errBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.Error == "" {
		t.Fatalf("status %d body %q: %v", rec.Code, rec.Body.String(), err)
	}
	return b
}

// Every error body the router writes carries the boolean, and it agrees with
// the status, for each way a request can fail.
func TestEveryErrorBodyCarriesRetryable(t *testing.T) {
	up := func(k upstream.Kind) error { return &upstream.Error{Kind: k} }
	for _, tc := range []struct {
		name         string
		backend      *fakeBackend
		method, path string
		opts         []router.RemoteOption
		want         int
		retryable    bool
	}{
		{"invalid path", &fakeBackend{}, "GET", "/r/docs/stat?path=rel", nil, 400, false},
		{"missing path", &fakeBackend{}, "GET", "/r/docs/stat", nil, 400, false},
		{"unknown remote", &fakeBackend{}, "GET", "/r/nope/stat?path=/a", nil, 403, false},
		{"upstream not found", &fakeBackend{err: up(upstream.KindNotFound)}, "GET", "/r/docs/stat?path=/a", nil, 404, false},
		{"upstream conflict", &fakeBackend{err: up(upstream.KindConflict)}, "POST", "/r/docs/mv?path=/a&to=/b", []router.RemoteOption{router.Writable()}, 409, false},
		{"read-only remote", &fakeBackend{}, "PUT", "/r/docs/put?path=/a", []router.RemoteOption{}, 403, false},
		{"bad range", &fakeBackend{}, "GET", "/r/docs/get?path=/a", nil, 416, false},
		{"body too large", &fakeBackend{}, "PUT", "/r/docs/put?path=/a", []router.RemoteOption{router.Writable(), router.MaxObjectSize(1)}, 413, false},
		{"canceled", &fakeBackend{err: up(upstream.KindCanceled)}, "GET", "/r/docs/stat?path=/a", nil, 499, false},
		{"upstream timeout", &fakeBackend{err: up(upstream.KindTimeout)}, "GET", "/r/docs/stat?path=/a", nil, 504, true},
		{"upstream connection", &fakeBackend{err: up(upstream.KindConnection)}, "GET", "/r/docs/stat?path=/a", nil, 502, true},
		{"upstream status", &fakeBackend{err: up(upstream.KindStatus)}, "GET", "/r/docs/stat?path=/a", nil, 502, true},
		{"unexpected error", &fakeBackend{err: errors.New("boom")}, "GET", "/r/docs/stat?path=/a", nil, 502, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := router.New(router.WithRemote("docs", tc.backend, tc.opts...))
			req := httptest.NewRequestWithContext(context.Background(), tc.method, tc.path, strings.NewReader("xx"))
			if tc.want == 416 {
				req.Header.Set("Range", "bytes=-5") // suffix ranges are refused
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if b := decodeErr(t, rec); b.Retryable == nil || *b.Retryable != tc.retryable {
				t.Fatalf("retryable = %v, want %v (%s)", b.Retryable, tc.retryable, rec.Body.String())
			}
		})
	}
}

// A stalled upload is a timeout the client may repeat.
func TestStalledUploadBodyIsRetryable(t *testing.T) {
	rec := httptest.NewRecorder()
	router.WriteError(rec, http.StatusRequestTimeout, "request body timed out")
	if b := decodeErr(t, rec); b.Retryable == nil || !*b.Retryable {
		t.Fatalf("body %s", rec.Body.String())
	}
}
