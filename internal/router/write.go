// SPDX-License-Identifier: AGPL-3.0-or-later

package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"time"

	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/upstream"
)

func done(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

// idleBody slides the connection's read deadline before every read, so a client
// that sends nothing for idle gets a deadline error while a slow one that keeps
// sending is never cut. Where there is no real connection (tests, wrappers
// without deadline support) the deadline cannot be set and reads are unbounded.
type idleBody struct {
	rc   *http.ResponseController
	idle time.Duration
	r    io.Reader
}

func (b *idleBody) Read(p []byte) (int, error) {
	_ = b.rc.SetReadDeadline(time.Now().Add(b.idle))
	return b.r.Read(p)
}

// idleWriter gives every write to the client its own deadline, so only a
// client that stops reading is cut off, never a long transfer that keeps moving.
type idleWriter struct {
	rc   *http.ResponseController
	idle time.Duration
	w    io.Writer
}

func (b *idleWriter) Write(p []byte) (int, error) {
	_ = b.rc.SetWriteDeadline(time.Now().Add(b.idle))
	return b.w.Write(p)
}

// mkdirIdempotent creates p. rclone answers MKCOL of an existing directory with
// 201 on most backends and a refusal on others, so an uninterpreted refusal is
// settled by looking: a directory already there is success, anything else there
// is a conflict, and nothing there leaves the original failure.
func (g *remote) mkdirIdempotent(ctx context.Context, p string) error {
	err := g.Mkdir(ctx, p)
	var ue *upstream.Error
	if err == nil || !errors.As(err, &ue) || ue.Kind != upstream.KindStatus {
		return err
	}
	e, serr := g.Stat(ctx, p)
	switch {
	case serr != nil:
		return err
	case e.IsDir:
		return nil
	}
	return errExistsNotDir
}

// mayWrite reports whether the caller's grant allows writing p.
func (g *remote) mayWrite(ctx context.Context, p string) bool {
	if g.authz == nil {
		return true
	}
	cn, ok := identity.FromContext(ctx)
	return ok && g.authz.Allows(cn, p, true)
}

// mayWriteTree reports whether the caller may write p and everything below it,
// which a directory remove or move does.
func (g *remote) mayWriteTree(ctx context.Context, p string) bool {
	if g.authz == nil {
		return true
	}
	cn, ok := identity.FromContext(ctx)
	return ok && g.authz.AllowsTree(cn, p, true)
}

// ensureDir makes sure dir exists, creating the missing ancestors top first.
// PUT without its parent is 409 on every backend (docs/rclone-capabilities.md),
// and this also keeps backends without empty directories uniform. A directory
// outside the caller's write grant is neither looked at nor created: it is
// assumed to exist, and the upstream refuses if it does not.
func (g *remote) ensureDir(ctx context.Context, dir string, missing int) error {
	if dir == "/" || dir == "." || !g.mayWrite(ctx, dir) {
		return nil
	}
	e, err := g.Stat(ctx, dir)
	switch {
	case err == nil && e.IsDir:
		return nil
	case err == nil:
		return errParentNotDir
	case !errors.Is(err, upstream.ErrNotFound):
		return err
	}
	// The walk up stats before anything is created, so a path that needs too
	// many directories is refused without a single mkdir.
	if missing++; g.maxDepth > 0 && missing > g.maxDepth {
		return errTooDeep
	}
	if err := g.ensureDir(ctx, path.Dir(dir), missing); err != nil {
		return err
	}
	return g.mkdirIdempotent(ctx, dir)
}

// put streams the request body to the upstream. A known Content-Length over the
// remote's cap is refused before any upstream call; an unknown length is cut
// off while streaming. Missing parent directories are created first.
// `overwrite=false` refuses an existing destination with 409: it is a stat
// followed by the write, so two racing writers can both pass (the upstream
// ignores If-None-Match).
func (h *handler) put(w http.ResponseWriter, r *http.Request) {
	g, name, p, ok := h.lookup(w, r, "put")
	if !ok {
		return
	}
	if g.maxObject > 0 && r.ContentLength > g.maxObject {
		writeError(w, http.StatusRequestEntityTooLarge, "object too large")
		return
	}
	if g.free != nil && g.caps.CanAbout && r.ContentLength > 0 {
		if free, known := g.free(r.Context()); known && r.ContentLength > free {
			logging.FromContext(r.Context()).Warn("put refused: insufficient storage", "remote", name, "size", r.ContentLength, "free", free)
			writeError(w, http.StatusInsufficientStorage, "insufficient storage")
			return
		}
	}
	overwrite := true
	switch r.URL.Query().Get("overwrite") {
	case "", "true":
	case "false":
		overwrite = false
	default:
		writeError(w, http.StatusBadRequest, "overwrite must be true or false")
		return
	}
	if !overwrite {
		switch _, err := g.Stat(r.Context(), p); {
		case err == nil:
			logging.FromContext(r.Context()).Debug("put refused: destination exists", "remote", name)
			writeError(w, http.StatusConflict, "destination exists")
			return
		case !errors.Is(err, upstream.ErrNotFound):
			fail(w, r, "put", name, err)
			return
		}
	}
	if err := g.ensureDir(r.Context(), path.Dir(p), 0); err != nil {
		fail(w, r, "put", name, err)
		return
	}
	var body io.Reader = r.Body
	if g.idle > 0 {
		rc := http.NewResponseController(w)
		defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		body = &idleBody{rc: rc, idle: g.idle, r: body}
	}
	if g.maxObject > 0 {
		body = http.MaxBytesReader(w, io.NopCloser(body), g.maxObject)
	}
	if err := g.Put(r.Context(), p, body, r.ContentLength); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			logging.FromContext(r.Context()).Warn("put aborted: client stalled", "remote", name, "idle", g.idle.String())
			writeError(w, http.StatusRequestTimeout, "request body timed out")
			return
		}
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			logging.FromContext(r.Context()).Warn("put refused: object too large", "remote", name, "max", g.maxObject)
			writeError(w, http.StatusRequestEntityTooLarge, "object too large")
			return
		}
		if errors.Is(err, upstream.ErrInvalid) {
			// The path passed validation, so this is the body: shorter than its
			// declared length, or unreadable.
			logging.FromContext(r.Context()).Warn("put refused: invalid request body", "remote", name)
			writeError(w, http.StatusBadRequest, "invalid request body")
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
	if err := g.mkdirIdempotent(r.Context(), p); err != nil {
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
	// A DELETE of the root once emptied a whole local store.
	if p == "/" {
		writeError(w, http.StatusBadRequest, "cannot remove the root")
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
	if e.IsDir && !g.mayWriteTree(r.Context(), p) {
		// A read-only grant below p fences part of what the delete would reach.
		logging.FromContext(r.Context()).Warn("rm refused: a read-only grant lies below the directory", "remote", name)
		writeError(w, http.StatusForbidden, "forbidden")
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

// checkMove looks before moving, because rclone answers a missing source, a
// missing destination parent and a directory moved into itself all with 403. It
// returns the call options: a directory move on a backend without an atomic
// move is a copy and a delete and gets a longer response timeout.
func (g *remote) checkMove(ctx context.Context, src, dst string) ([]upstream.CallOption, error) {
	if src == dst {
		return nil, errSamePath
	}
	e, err := g.Stat(ctx, src)
	if err != nil {
		return nil, err
	}
	if e.IsDir && Within(src, dst) {
		return nil, errIntoItself
	}
	if e.IsDir && !g.mayWriteTree(ctx, src) {
		return nil, errForbidden
	}
	if parent := path.Dir(dst); parent != "/" {
		pe, err := g.Stat(ctx, parent)
		switch {
		case errors.Is(err, upstream.ErrNotFound):
			return nil, errDestParentGone
		case err != nil:
			return nil, err
		case !pe.IsDir:
			return nil, errDestParentNotDir
		}
	}
	if e.IsDir && !g.caps.MoveAtomic {
		return []upstream.CallOption{upstream.WithCallResponseTimeout(g.dirMove)}, nil
	}
	return nil, nil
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
	if !g.validPath(w, r, "mv", to) || !g.authorized(w, r, "mv", name, to) {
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
	if overwrite && !g.mayWriteTree(r.Context(), to) {
		// Replacing a directory removes what is below it.
		logging.FromContext(r.Context()).Warn("mv refused: a read-only grant lies below the destination", "remote", name)
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	opts, err := g.checkMove(r.Context(), p, to)
	if err != nil {
		fail(w, r, "mv", name, err)
		return
	}
	if err := g.Move(r.Context(), p, to, overwrite, opts...); err != nil {
		fail(w, r, "mv", name, err)
		return
	}
	logging.FromContext(r.Context()).Info("path moved", "remote", name, "overwrite", overwrite)
	done(w)
}
