package router

import (
	"errors"
	"net/http"

	"github.com/cforqol/storageplane/internal/logging"
)

func done(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

// put streams the request body to the upstream. A known Content-Length over the
// remote's cap is refused before any upstream call; an unknown length is cut
// off while streaming.
func (h *handler) put(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "put")
	if !ok {
		return
	}
	if g.maxObject > 0 && r.ContentLength > g.maxObject {
		writeError(w, http.StatusRequestEntityTooLarge, "object too large")
		return
	}
	body := r.Body
	if g.maxObject > 0 {
		body = http.MaxBytesReader(w, r.Body, g.maxObject)
	}
	if err := g.Put(r.Context(), p, body, r.ContentLength); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			logging.FromContext(r.Context()).Warn("put refused: object too large", "remote", name, "max", g.maxObject)
			writeError(w, http.StatusRequestEntityTooLarge, "object too large")
			return
		}
		fail(w, r, "put", name, err)
		return
	}
	log := logging.FromContext(r.Context())
	if r.ContentLength >= 0 {
		log.Info("object written", "remote", name, "size", r.ContentLength)
	} else {
		log.Info("object written", "remote", name, "size", "unknown")
	}
	done(w)
}

func (h *handler) mkdir(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "mkdir")
	if !ok {
		return
	}
	if err := g.Mkdir(r.Context(), p); err != nil {
		fail(w, r, "mkdir", name, err)
		return
	}
	logging.FromContext(r.Context()).Info("directory created", "remote", name)
	done(w)
}

// rm removes a file or directory. The path is stat-ed first because rclone
// reports a missing path unreliably, and it deletes a directory recursively
// without asking: a non-empty directory needs `recursive=true`, else 409. The
// check and the delete are not atomic: a child created in between is deleted
// without the 409.
func (h *handler) rm(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "rm")
	if !ok {
		return
	}
	recursive := false
	switch r.URL.Query().Get("recursive") {
	case "", "false":
	case "true":
		recursive = true
	default:
		writeError(w, http.StatusBadRequest, "recursive must be true or false")
		return
	}
	e, err := g.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, "rm", name, err)
		return
	}
	if e.IsDir && !recursive {
		children, err := g.List(r.Context(), p)
		if err != nil {
			fail(w, r, "rm", name, err)
			return
		}
		if len(children) > 0 {
			logging.FromContext(r.Context()).Warn("rm refused: directory not empty", "remote", name)
			writeError(w, http.StatusConflict, "directory not empty")
			return
		}
	}
	if err := g.Delete(r.Context(), p); err != nil {
		fail(w, r, "rm", name, err)
		return
	}
	logging.FromContext(r.Context()).Info("path removed", "remote", name)
	done(w)
}

// mv renames path to the `to` query parameter. `overwrite=true` replaces an
// existing destination; the default refuses (409).
func (h *handler) mv(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "mv")
	if !ok {
		return
	}
	q := r.URL.Query()
	to := q.Get("to")
	if to == "" {
		writeError(w, http.StatusBadRequest, "to is required")
		return
	}
	if !g.validPath(w, r, "mv", to) {
		return
	}
	overwrite := false
	switch q.Get("overwrite") {
	case "", "false":
	case "true":
		overwrite = true
	default:
		writeError(w, http.StatusBadRequest, "overwrite must be true or false")
		return
	}
	if err := g.Move(r.Context(), p, to, overwrite); err != nil {
		fail(w, r, "mv", name, err)
		return
	}
	logging.FromContext(r.Context()).Info("path moved", "remote", name, "overwrite", overwrite)
	done(w)
}
