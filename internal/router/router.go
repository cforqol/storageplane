// Package router builds the gateway HTTP handler.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/upstream"
	"github.com/cforqol/storageplane/internal/version"
)

// Getter is the read side of a remote's upstream. *upstream.Client implements it.
type Getter interface {
	Get(ctx context.Context, p string, rng *upstream.ByteRange, opts ...upstream.CallOption) (*upstream.Object, error)
	Stat(ctx context.Context, p string, opts ...upstream.CallOption) (upstream.Entry, error)
	List(ctx context.Context, p string, opts ...upstream.CallOption) ([]upstream.Entry, error)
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

// New returns the root handler. Routes: GET /healthz and
// GET /r/{remote}/{get,stat,ls}.
func New(opts ...Option) http.Handler {
	h := &handler{remotes: map[string]Getter{}}
	for _, o := range opts {
		o(h)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /r/{remote}/get", h.get)
	mux.HandleFunc("GET /r/{remote}/stat", h.stat)
	mux.HandleFunc("GET /r/{remote}/ls", h.ls)
	return mux
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version.Version})
}

// lookup resolves the remote and the required path parameter, writing the
// error response itself when either is unusable.
func (h *handler) lookup(w http.ResponseWriter, r *http.Request, op string) (g Getter, remote, p string, ok bool) {
	remote = r.PathValue("remote")
	g, ok = h.remotes[remote]
	if !ok {
		logging.FromContext(r.Context()).Debug(op+": unknown remote", "remote", remote)
		writeError(w, http.StatusNotFound, "remote not found")
		return nil, "", "", false
	}
	p = r.URL.Query().Get("path")
	if p == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return nil, "", "", false
	}
	return g, remote, p, true
}

func fail(w http.ResponseWriter, r *http.Request, op, remote string, err error) {
	status, msg := mapError(err)
	logging.FromContext(r.Context()).Warn(op+" failed", "remote", remote, "status", status, "err_kind", kindOf(err))
	writeError(w, status, msg)
}

// parseRange accepts one `bytes=start-end` or `bytes=start-` range. Suffix and
// multi-range forms are rejected rather than guessed at.
func parseRange(h string) (*upstream.ByteRange, bool) {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return nil, false
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok || a == "" {
		return nil, false
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return nil, false
	}
	if b == "" {
		return &upstream.ByteRange{Start: start, End: -1}, true
	}
	end, err := strconv.ParseInt(b, 10, 64)
	if err != nil || end < start {
		return nil, false
	}
	return &upstream.ByteRange{Start: start, End: end}, true
}

// get streams one object. The object path is the `path` query parameter
// (ADR 0004). Error bodies are fixed strings: they never carry the upstream
// address, the path or the underlying error.
func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "get")
	if !ok {
		return
	}
	var rng *upstream.ByteRange
	if rh := r.Header.Get("Range"); rh != "" {
		if rng, ok = parseRange(rh); !ok {
			writeError(w, http.StatusRequestedRangeNotSatisfiable, "unsupported range")
			return
		}
	}

	log := logging.FromContext(r.Context())
	obj, err := g.Get(r.Context(), p, rng)
	if err != nil {
		fail(w, r, "get", name, err)
		return
	}
	defer func() { _ = obj.Body.Close() }()

	w.Header().Set("Accept-Ranges", "bytes")
	if obj.ETag != "" {
		w.Header().Set("ETag", obj.ETag)
	}
	if obj.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	status := http.StatusOK
	if rng != nil && obj.Status == http.StatusPartialContent {
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", obj.ContentRange)
	}
	w.WriteHeader(status)
	if _, err := io.Copy(w, obj.Body); err != nil {
		// Headers are gone; all that is left is to record the broken stream.
		log.Warn("get stream interrupted", "remote", name)
	}
	log.Debug("get served", "remote", name, "size", obj.Size)
}

type entryJSON struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	MTime string `json:"mtime,omitempty"`
	ETag  string `json:"etag,omitempty"`
}

func toJSON(e upstream.Entry) entryJSON {
	j := entryJSON{Path: e.Path, Type: "file", Size: e.Size, ETag: e.ETag}
	if e.IsDir {
		j.Type = "dir"
	}
	if !e.ModTime.IsZero() {
		j.MTime = e.ModTime.UTC().Format(time.RFC3339)
	}
	return j
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// stat returns type, size and mtime of one path.
func (h *handler) stat(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "stat")
	if !ok {
		return
	}
	e, err := g.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, "stat", name, err)
		return
	}
	writeJSON(w, toJSON(e))
}

// ls lists the children of one directory.
func (h *handler) ls(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "ls")
	if !ok {
		return
	}
	es, err := g.List(r.Context(), p)
	if err != nil {
		fail(w, r, "ls", name, err)
		return
	}
	out := make([]entryJSON, 0, len(es))
	for _, e := range es {
		out = append(out, toJSON(e))
	}
	writeJSON(w, map[string]any{"entries": out})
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
