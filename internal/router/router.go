// Package router builds the gateway HTTP handler.
package router

import (
	"encoding/json"
	"net/http"

	"github.com/cforqol/storageplane/internal/version"
)

// New returns the root handler. M0: healthz only.
func New() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	return mux
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version.Version})
}
