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

func TestUnknownRoute(t *testing.T) {
	rec := httptest.NewRecorder()
	router.New().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
