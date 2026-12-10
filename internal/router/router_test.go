// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/version"
)

func TestHealthz(t *testing.T) {
	rec := httptest.NewRecorder()
	router.New().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if body["status"] != "ok" || body["version"] != version.Version {
		t.Fatalf("body = %v, want status ok and version %q", body, version.Version)
	}
}

// With an admin listener, the client handler no longer answers healthz.
func TestWithoutHealthzIs404(t *testing.T) {
	rec := httptest.NewRecorder()
	router.New(router.WithoutHealthz()).ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// The admin handler serves healthz and nothing else.
func TestAdminServesOnlyHealthz(t *testing.T) {
	h := router.Admin()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil))
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || body["version"] != version.Version {
		t.Fatalf("code %d body %q: %v", rec.Code, rec.Body.String(), err)
	}
	for _, target := range []string{"/r", "/r/docs/get?path=/a", "/metrics", "/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", target, rec.Code)
		}
	}
}

func TestUnknownRoute(t *testing.T) {
	rec := httptest.NewRecorder()
	router.New().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
