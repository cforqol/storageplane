// SPDX-License-Identifier: AGPL-3.0-or-later

// Package router builds the gateway HTTP handler.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/upstream"
	"github.com/cforqol/storageplane/internal/version"
)

// Backend is a remote's upstream. *upstream.Client implements it.
type Backend interface {
	Get(ctx context.Context, p string, rng *upstream.ByteRange, opts ...upstream.CallOption) (*upstream.Object, error)
	Stat(ctx context.Context, p string, opts ...upstream.CallOption) (upstream.Entry, error)
	List(ctx context.Context, p string, opts ...upstream.CallOption) ([]upstream.Entry, error)
	Put(ctx context.Context, p string, body io.Reader, size int64, opts ...upstream.CallOption) error
	Mkdir(ctx context.Context, p string, opts ...upstream.CallOption) error
	Delete(ctx context.Context, p string, opts ...upstream.CallOption) error
	Move(ctx context.Context, src, dst string, overwrite bool, opts ...upstream.CallOption) error
}

// Option configures New.
type Option func(*handler)

// RemoteOption tunes one remote registered with WithRemote.
type RemoteOption func(*remote)

// Capabilities sets what the remote can do, as derived by package caps. Its
// Writable flag is what lets the write routes reach the remote: remotes are
// read-only by default, which is the hard ceiling, and a remote nobody
// described reports no capability at all (fail closed).
func Capabilities(c caps.Capabilities) RemoteOption {
	return func(r *remote) { r.caps, r.writable = c, c.Writable }
}

// Writable is shorthand for Capabilities of a writable remote whose features are
// unknown.
func Writable() RemoteOption { return Capabilities(caps.Derive(nil, true)) }

// Authorizer decides what a caller may do on one remote. *policy.Policy
// implements it.
type Authorizer interface {
	// Allows reports whether cn may read, or write when write is true, path.
	Allows(cn, path string, write bool) bool
	// AllowsTree is Allows for the path and everything below it: a directory
	// remove or move must not reach a part the caller may only read.
	AllowsTree(cn, path string, write bool) bool
	// Has reports whether cn holds any grant, which makes the remote visible.
	Has(cn string) bool
}

// Authorize puts a per-caller policy in front of the remote: every request must
// carry an identity (see package identity) and be allowed by a. Without this
// option the router performs no per-caller check, so the gateway always sets
// it; a remote with no grants gets an empty policy that denies everything.
func Authorize(a Authorizer) RemoteOption { return func(r *remote) { r.authz = a } }

// RateLimiter admits requests at a steady rate. When it refuses, it says how
// long until one would be admitted. *ratelimit.Limiter implements it.
type RateLimiter interface {
	Allow() (ok bool, retryAfter time.Duration)
}

// RateLimit limits the requests the remote serves as a whole, not per caller.
// It is consulted after authorization, so a caller without access cannot use
// up the allowance of the others.
func RateLimit(l RateLimiter) RemoteOption { return func(r *remote) { r.limiter = l } }

// FreeSpace gives the free bytes the backend reports, known=false when it
// reports none. A put with a declared length above it is refused with 507. The
// check applies only to a remote that advertises can_about.
func FreeSpace(f func(ctx context.Context) (free int64, known bool)) RemoteOption {
	return func(r *remote) { r.free = f }
}

// MaxPathLength caps the byte length of a whole path; 0 means no cap.
func MaxPathLength(n int) RemoteOption { return func(r *remote) { r.maxPath = n } }

// MaxNameLength caps the byte length of each path segment; 0 means no cap.
func MaxNameLength(n int) RemoteOption { return func(r *remote) { r.maxName = n } }

// MaxDepth caps how many missing parent directories one put creates; a deeper
// path is refused with 400 before anything is created. 0 means no cap.
func MaxDepth(n int) RemoteOption { return func(r *remote) { r.maxDepth = n } }

// MaxInFlight caps the requests the remote serves at once; the next one is
// answered 503 with Retry-After until one finishes. 0 means no cap.
func MaxInFlight(n int) RemoteOption {
	return func(r *remote) {
		r.sem = nil
		if n > 0 {
			r.sem = make(chan struct{}, n)
		}
	}
}

// IdleTimeout aborts a put whose client sends nothing for d; 0 disables it.
// Every received byte restarts the clock, so slow uploads keep going.
func IdleTimeout(d time.Duration) RemoteOption { return func(r *remote) { r.idle = d } }

// DefaultDirMoveTimeout is how long a directory move may wait for the
// upstream's answer on a remote without an atomic move: rclone copies and
// deletes, and 300 objects on S3 took 6.6 s.
const DefaultDirMoveTimeout = 10 * time.Minute

// DirMoveTimeout sets the response timeout of a directory move on a remote
// whose move is not atomic.
func DirMoveTimeout(d time.Duration) RemoteOption { return func(r *remote) { r.dirMove = d } }

// MaxObjectSize caps the body of one put in bytes; 0 means no cap.
func MaxObjectSize(n int64) RemoteOption { return func(r *remote) { r.maxObject = n } }

type remote struct {
	Backend
	writable  bool
	caps      caps.Capabilities
	maxObject int64
	maxPath   int
	maxName   int
	maxDepth  int
	sem       chan struct{} // in-flight slots; nil = unlimited
	idle      time.Duration
	dirMove   time.Duration
	authz     Authorizer
	limiter   RateLimiter
	free      func(context.Context) (int64, bool)
}

// maxBodylessBody bounds the body of routes that never read one.
const maxBodylessBody = 64 << 10

// WithRemote serves the named remote through b.
func WithRemote(name string, b Backend, opts ...RemoteOption) Option {
	return func(h *handler) {
		r := &remote{Backend: b, dirMove: DefaultDirMoveTimeout}
		for _, o := range opts {
			o(r)
		}
		h.remotes[name] = r
	}
}

type handler struct {
	remotes   map[string]*remote
	noHealthz bool
	rec       Recorder
}

// WithoutHealthz leaves healthz off this handler, for deployments whose admin
// listener serves it (see Admin); the route then answers 404.
func WithoutHealthz() Option { return func(h *handler) { h.noHealthz = true } }

// Admin returns the handler of the loopback admin listener: healthz only, no
// identity. Everything else is 404.
func Admin() http.Handler { return AdminWith(nil) }

// New returns the root handler: healthz plus the /r/{remote}/ routes get, stat
// and ls (GET), put (PUT), mkdir and mv (POST) and rm (DELETE).
func New(opts ...Option) http.Handler {
	h := &handler{remotes: map[string]*remote{}}
	for _, o := range opts {
		o(h)
	}
	mux := http.NewServeMux()
	if !h.noHealthz {
		mux.HandleFunc("GET /healthz", healthz)
	}
	mux.HandleFunc("GET /r", h.remotesList)
	mux.HandleFunc("GET /r/{remote}/get", slots(h.get))
	mux.HandleFunc("GET /r/{remote}/stat", slots(h.stat))
	mux.HandleFunc("GET /r/{remote}/ls", slots(h.ls))
	mux.HandleFunc("PUT /r/{remote}/put", slots(h.put))
	mux.HandleFunc("POST /r/{remote}/mkdir", slots(h.mkdir))
	mux.HandleFunc("POST /r/{remote}/mv", slots(h.mv))
	mux.HandleFunc("DELETE /r/{remote}/rm", slots(h.rm))
	if h.rec != nil {
		return h.instrument(mux)
	}
	return mux
}

// remotesList names the remotes the caller can use: those with at least one
// grant for its identity. Default deny, so an unknown CN gets an empty list.
func (h *handler) remotesList(w http.ResponseWriter, r *http.Request) {
	cn, hasID := identity.FromContext(r.Context())
	type item struct {
		Name         string            `json:"name"`
		Capabilities caps.Capabilities `json:"capabilities"`
	}
	out := []item{}
	for name, g := range h.remotes {
		if g.authz == nil || (hasID && g.authz.Has(cn)) {
			out = append(out, item{name, g.caps})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	logging.FromContext(r.Context()).Debug("remotes listed", "count", len(out))
	writeJSON(w, map[string]any{"remotes": out})
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version.Version})
}

// lookup resolves the remote and the required path parameter, writing the
// error response itself when either is unusable.
func (h *handler) lookup(w http.ResponseWriter, r *http.Request, op string) (g *remote, name, p string, ok bool) {
	name = r.PathValue("remote")
	g, ok = h.remotes[name]
	// Authorization comes first: an unknown remote and one the caller holds no
	// grant on answer identically, so remote names and capabilities stay hidden.
	if !ok || !g.granted(r) {
		denied(w, r, op, name)
		return nil, "", "", false
	}
	if isWrite(op) && !g.writable {
		logging.FromContext(r.Context()).Warn(op+" refused: remote is read-only", "remote", name)
		writeError(w, http.StatusForbidden, "remote is read-only")
		return nil, "", "", false
	}
	if !g.supports(op) {
		logging.FromContext(r.Context()).Warn(op+" refused: not supported by the remote", "remote", name)
		writeError(w, http.StatusForbidden, "operation not supported by this remote")
		return nil, "", "", false
	}
	if op != "put" && r.ContentLength > maxBodylessBody {
		logging.FromContext(r.Context()).Warn(op+" refused: request body too large", "remote", name, "size", r.ContentLength)
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return nil, "", "", false
	}
	p = r.URL.Query().Get("path")
	if p == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return nil, "", "", false
	}
	if !g.validPath(w, r, op, p) {
		return nil, "", "", false
	}
	if !g.authorized(w, r, op, name, p) {
		return nil, "", "", false
	}
	if !g.acquire(w, r, op, name) {
		return nil, "", "", false
	}
	if g.limiter == nil {
		return g, name, p, true
	}
	if ok, wait := g.limiter.Allow(); !ok {
		logging.FromContext(r.Context()).Warn(op+" refused: rate limit exceeded", "remote", name, "retry_after", wait.String())
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return nil, "", "", false
	}
	return g, name, p, true
}

// slotKey carries the request's in-flight slot holder in its context.
type slotKey struct{}

// slotHolder remembers the slot a request took, so the wrapper can give it
// back once the handler returned, whatever the route and however it ended.
type slotHolder struct{ sem chan struct{} }

// slots gives back the in-flight slot lookup took, when the handler returns,
// panics or the request is canceled.
func slots(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := &slotHolder{}
		defer func() {
			if s.sem != nil {
				<-s.sem
			}
		}()
		next(w, r.WithContext(context.WithValue(r.Context(), slotKey{}, s)))
	}
}

// acquire takes one in-flight slot or answers 503 itself. It runs after
// authorization, so a caller without access cannot use the slots up.
func (g *remote) acquire(w http.ResponseWriter, r *http.Request, op, name string) bool {
	if g.sem == nil {
		return true
	}
	select {
	case g.sem <- struct{}{}:
		// Every route that reaches lookup is wrapped by slots, which sets the
		// holder. Without one nobody would give the slot back: release it now
		// and let the request through unlimited, rather than leak or panic.
		s, ok := r.Context().Value(slotKey{}).(*slotHolder)
		if !ok {
			<-g.sem
			logging.FromContext(r.Context()).Error("in-flight slot not tracked: route registered without slots", "remote", name)
			return true
		}
		s.sem = g.sem
		return true
	default:
	}
	logging.FromContext(r.Context()).Warn(op+" refused: too many requests in flight", "remote", name, "max_in_flight", cap(g.sem))
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, "too many requests in flight")
	return false
}

// authorized answers 403 itself when the caller may not use p on this remote.
// A request without an identity is refused too: fail closed. The refusal body
// is fixed, and the log carries a hash of the identity, never the path.
func (g *remote) authorized(w http.ResponseWriter, r *http.Request, op, name, p string) bool {
	if g.authz == nil {
		return true
	}
	cn, ok := identity.FromContext(r.Context())
	if ok && g.authz.Allows(cn, p, isWrite(op)) {
		return true
	}
	denied(w, r, op, name)
	return false
}

// granted reports whether the caller holds any grant on the remote. A remote
// without an authorizer is open to everyone.
func (g *remote) granted(r *http.Request) bool {
	if g.authz == nil {
		return true
	}
	cn, ok := identity.FromContext(r.Context())
	return ok && g.authz.Has(cn)
}

// denied is the one refusal for "not allowed here", whatever the reason: no
// identity, no grant, an unknown remote or a path outside the grants. Status,
// body, headers and log level never differ.
func denied(w http.ResponseWriter, r *http.Request, op, name string) {
	log := logging.FromContext(r.Context())
	name = logName(name)
	if cn, ok := identity.FromContext(r.Context()); ok {
		log.Warn("access denied", "remote", name, "op", op, "cn_hash", identity.Hash(cn))
	} else {
		log.Warn("access denied: no identity", "remote", name, "op", op)
	}
	writeError(w, http.StatusForbidden, "forbidden")
}

// maxLoggedName caps the caller-controlled remote name in a refusal log.
const maxLoggedName = 64

// logName makes a remote name safe to log: cut to maxLoggedName bytes on a
// rune boundary and, unless it is plain printable text, quoted and escaped.
func logName(name string) string {
	cut := name
	if len(cut) > maxLoggedName {
		cut = cut[:maxLoggedName]
		for len(cut) > 0 && !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
	}
	q := strconv.Quote(cut)
	if cut == name && q == `"`+cut+`"` {
		return name
	}
	return q
}

// validPath answers 400 itself when p is not an acceptable path. The reason is
// logged without the path, which may be sensitive.
func (g *remote) validPath(w http.ResponseWriter, r *http.Request, op, p string) bool {
	if err := ValidatePath(p, g.maxPath, g.maxName); err != nil {
		logging.FromContext(r.Context()).Debug(op+": path refused", "reason", err.Error())
		writeError(w, http.StatusBadRequest, "invalid path")
		return false
	}
	return true
}

// supports reports whether the remote advertises what op needs. Reads and rm
// need nothing beyond what lookup already checked.
func (g *remote) supports(op string) bool {
	switch op {
	case "put":
		return g.caps.CanStreamPut
	case "mkdir":
		return g.caps.CanMkdir
	case "mv":
		return g.caps.CanMove
	}
	return true
}

func isWrite(op string) bool {
	switch op {
	case "put", "mkdir", "mv", "rm":
		return true
	}
	return false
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

	// rclone answers GET on a directory with 200 and an HTML listing, so look first.
	e, err := g.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, "get", name, err)
		return
	}
	if e.IsDir {
		logging.FromContext(r.Context()).Debug("get refused: path is a directory", "remote", name)
		writeError(w, http.StatusBadRequest, "path is a directory")
		return
	}

	if r.Method == http.MethodHead {
		// Answered from the stat: the headers of a whole-object GET, no upstream
		// transfer. A Range header is ignored, as the full object is described.
		setObjectHeaders(w, e.ETag, e.Size, e.ModTime)
		w.WriteHeader(http.StatusOK)
		logging.FromContext(r.Context()).Debug("head served", "remote", name, "size", e.Size)
		return
	}

	log := logging.FromContext(r.Context())
	obj, err := g.Get(r.Context(), p, rng)
	if err != nil {
		fail(w, r, "get", name, err)
		return
	}
	defer func() { _ = obj.Body.Close() }()

	mod := obj.ModTime
	if mod.IsZero() {
		mod = e.ModTime // the stat above already knows it
	}
	setObjectHeaders(w, obj.ETag, obj.Size, mod)
	status := http.StatusOK
	if rng != nil && obj.Status == http.StatusPartialContent {
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", obj.ContentRange)
	}
	w.WriteHeader(status)
	var dst io.Writer = w
	if g.idle > 0 {
		// A reader that stops reading must not hold the connection and the upstream stream
		// for ever: each write gets an idle deadline, cleared when the response is done.
		rc := http.NewResponseController(w)
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
		dst = &idleWriter{rc: rc, idle: g.idle, w: w}
	}
	if _, err := io.Copy(dst, obj.Body); err != nil {
		// Headers are gone; all that is left is to record the broken stream.
		log.Warn("get stream interrupted", "remote", name)
	}
	log.Debug("get served", "remote", name, "size", obj.Size)
}

// setObjectHeaders sets the headers of an object answer. Objects are opaque
// bytes: without these a browser would sniff the body and render uploaded HTML
// on the gateway origin. Last-Modified is sent only when the upstream knows it.
func setObjectHeaders(w http.ResponseWriter, etag string, size int64, mod time.Time) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Accept-Ranges", "bytes")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if !mod.IsZero() {
		w.Header().Set("Last-Modified", mod.UTC().Format(http.TimeFormat))
	}
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
}

type entryJSON struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	MTime string `json:"mtime,omitempty"`
	ETag  string `json:"etag,omitempty"`

	ContentType string `json:"content_type,omitempty"`
}

func toJSON(e upstream.Entry) entryJSON {
	j := entryJSON{Path: e.Path, Type: "file", Size: e.Size, ETag: e.ETag, ContentType: e.ContentType}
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
		if strings.HasPrefix(path.Base(e.Path), upstream.ProbePrefix) {
			continue // gateway-owned write-probe leftover
		}
		out = append(out, toJSON(e))
	}
	writeJSON(w, map[string]any{"entries": out})
}

// apiError is a refusal the gateway decided itself, with the status and fixed
// message to answer.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

var (
	errParentNotDir     = &apiError{http.StatusConflict, "parent is not a directory"}
	errExistsNotDir     = &apiError{http.StatusConflict, "path exists and is not a directory"}
	errDestParentGone   = &apiError{http.StatusConflict, "destination parent not found"}
	errDestParentNotDir = &apiError{http.StatusConflict, "destination parent is not a directory"}
	errSamePath         = &apiError{http.StatusBadRequest, "source and destination are the same"}
	errIntoItself       = &apiError{http.StatusBadRequest, "cannot move a directory into itself"}
	errForbidden        = &apiError{http.StatusForbidden, "forbidden"}
	errTooDeep          = &apiError{http.StatusBadRequest, "path too deep"}
)

func kindOf(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return "gateway"
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return ue.Kind.String()
	}
	return "unexpected"
}

// mapError turns a failure into the answer. Upstream status codes are never
// passed on (rclone's are unreliable); only the Kind the client interpreted is
// used, and only these outcomes are told apart:
//
//	not found (stat, list, get)       404 object not found
//	invalid argument                  400 invalid path
//	move onto an existing destination 409 destination exists
//	range not satisfiable (get)       416 range not satisfiable
//	upstream timeout                  504 upstream timeout
//	request canceled by the caller    499 request canceled
//	anything else (connection, malformed or uninterpreted status) 502 upstream error
//
// Refusals the gateway decides itself (apiError) keep their own status.
func mapError(err error) (int, string) {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status, ae.msg
	}
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return http.StatusBadGateway, "upstream error"
	}
	switch ue.Kind {
	case upstream.KindNotFound:
		return http.StatusNotFound, "object not found"
	case upstream.KindInvalid:
		return http.StatusBadRequest, "invalid path"
	case upstream.KindConflict:
		return http.StatusConflict, "destination exists"
	case upstream.KindRange:
		return http.StatusRequestedRangeNotSatisfiable, "range not satisfiable"
	case upstream.KindTimeout:
		return http.StatusGatewayTimeout, "upstream timeout"
	case upstream.KindCanceled:
		return 499, "request canceled"
	default:
		return http.StatusBadGateway, "upstream error"
	}
}

// retryable tells a client whether repeating the request unchanged may
// succeed: server-side failures and timeouts yes, anything the caller got
// wrong (4xx, a canceled request) no.
func retryable(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	case http.StatusInsufficientStorage:
		return false // repeating the same request does not make room
	}
	return status >= http.StatusInternalServerError
}

// writeError answers with the one error body: a fixed message and the
// gateway's own retryable verdict.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error     string `json:"error"`
		Retryable bool   `json:"retryable"`
	}{msg, retryable(status)})
}
