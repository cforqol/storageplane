// Package router builds the gateway HTTP handler.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/upstream"
	"github.com/cforqol/storageplane/internal/version"
)

// Getter downloads one object from a remote's upstream. *upstream.Client
// implements it.
type Getter interface {
	Get(ctx context.Context, p string, rng *upstream.ByteRange, opts ...upstream.CallOption) (*upstream.Object, error)
}

// Option configures New.
type Option func(*handler)

// WithRemote serves the named remote through g.
func WithRemote(name string, g Getter) Option {
	return func(h *handler) { h.remotes[name] = g }
}

type handler struct {
	remotes map[string]Getter
}

// New returns the root handler. Routes: GET /healthz and GET /r/{remote}/get.
func New(opts ...Option) http.Handler {
	h := &handler{remotes: map[string]Getter{}}
	for _, o := range opts {
		o(h)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /r/{remote}/get", h.get)
	return mux
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version.Version})
}

// get streams one object. The object path is the `path` query parameter
// (ADR 0004). Error bodies are fixed strings: they never carry the upstream
// address, the path or the underlying error.
func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	log := logging.FromContext(r.Context())
	name := r.PathValue("remote")
	g, ok := h.remotes[name]
	if !ok {
		log.Debug("get: unknown remote", "remote", name)
		writeError(w, http.StatusNotFound, "remote not found")
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return
	}

	obj, err := g.Get(r.Context(), p, nil)
	if err != nil {
		status, msg := mapError(err)
		log.Warn("get failed", "remote", name, "status", status, "err_kind", kindOf(err))
		writeError(w, status, msg)
		return
	}
	defer func() { _ = obj.Body.Close() }()

	if obj.ETag != "" {
		w.Header().Set("ETag", obj.ETag)
	}
	if obj.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, obj.Body); err != nil {
		// Headers are gone; all that is left is to record the broken stream.
		log.Warn("get stream interrupted", "remote", name)
	}
	log.Debug("get served", "remote", name, "size", obj.Size)
}

func kindOf(err error) string {
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return ue.Kind.String()
	}
	return "unexpected"
}

func mapError(err error) (int, string) {
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return http.StatusBadGateway, "upstream error"
	}
	switch ue.Kind {
	case upstream.KindNotFound:
		return http.StatusNotFound, "object not found"
	case upstream.KindInvalid:
		return http.StatusBadRequest, "invalid path"
	case upstream.KindTimeout:
		return http.StatusGatewayTimeout, "upstream timeout"
	case upstream.KindCanceled:
		return 499, "request canceled"
	default:
		return http.StatusBadGateway, "upstream error"
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
