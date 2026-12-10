// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

func memServer(m *memBackend, opts ...router.RemoteOption) http.Handler {
	return router.New(router.WithRemote("docs", m, append([]router.RemoteOption{router.Writable()}, opts...)...))
}

func errMsg(t *testing.T, rec *httptest.ResponseRecorder) (msg string, retryable bool) {
	t.Helper()
	var b struct {
		Error     string `json:"error"`
		Retryable bool   `json:"retryable"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.Error == "" {
		t.Fatalf("code %d body %q: %v", rec.Code, rec.Body.String(), err)
	}
	return b.Error, b.Retryable
}

// ---- get ---------------------------------------------------------------------

// rclone answers GET on a directory with 200 and an HTML listing; the gateway
// stats first and refuses.
func TestGetRefusesADirectory(t *testing.T) {
	m := newMem([]string{"/d"}, nil)
	rec := do(memServer(m), http.MethodGet, "/r/docs/get?path=/d")
	if rec.Code != http.StatusBadRequest || strings.Contains(m.opsString(), "get /d") {
		t.Fatalf("code %d ops %s", rec.Code, m.opsString())
	}
	if msg, retry := errMsg(t, rec); msg != "path is a directory" || retry {
		t.Errorf("body %s", rec.Body.String())
	}
}

func TestGetMissingObjectIsNotFoundBeforeAnyDownload(t *testing.T) {
	m := newMem(nil, nil)
	rec := do(memServer(m), http.MethodGet, "/r/docs/get?path=/nope")
	if rec.Code != http.StatusNotFound || strings.Contains(m.opsString(), "get ") {
		t.Fatalf("code %d ops %s", rec.Code, m.opsString())
	}
}

// A 416 from the upstream is the client's range being wrong: it is passed on
// as 416 and is not retryable.
func TestGetPassesRangeNotSatisfiableThrough(t *testing.T) {
	m := newMem(nil, map[string]string{"/f": "abc"})
	m.getErr = &upstream.Error{Kind: upstream.KindRange, Status: 416}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/r/docs/get?path=/f", nil)
	req.Header.Set("Range", "bytes=100-")
	rec := httptest.NewRecorder()
	memServer(m).ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
	}
	if _, retry := errMsg(t, rec); retry {
		t.Error("416 must not be retryable")
	}
}

// ---- stat and ls --------------------------------------------------------------

func TestStatAndLsCarryTheContentType(t *testing.T) {
	m := newMem([]string{"/d"}, map[string]string{"/d/a.txt": "hi"})
	m.ctype = "text/plain; charset=utf-8"
	h := memServer(m)
	var st map[string]any
	if err := json.Unmarshal(do(h, http.MethodGet, "/r/docs/stat?path=/d/a.txt").Body.Bytes(), &st); err != nil || st["content_type"] != m.ctype {
		t.Fatalf("stat %v, %v", st, err)
	}
	var ls struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(do(h, http.MethodGet, "/r/docs/ls?path=/d").Body.Bytes(), &ls); err != nil || len(ls.Entries) != 1 || ls.Entries[0]["content_type"] != m.ctype {
		t.Fatalf("ls %v, %v", ls, err)
	}
	var dir map[string]any
	_ = json.Unmarshal(do(h, http.MethodGet, "/r/docs/stat?path=/d").Body.Bytes(), &dir)
	if _, has := dir["content_type"]; has {
		t.Errorf("a directory has no content type: %v", dir)
	}
}

// ---- put ----------------------------------------------------------------------

// PUT without an existing parent is 409 on every backend; the gateway creates
// the missing parents itself, top first.
func TestPutCreatesMissingParents(t *testing.T) {
	m := newMem([]string{"/a"}, nil)
	rec := send(memServer(m), http.MethodPut, "/r/docs/put?path=/a/b/c/f.txt", "data")
	if rec.Code != http.StatusNoContent || m.files["/a/b/c/f.txt"] != "data" {
		t.Fatalf("code %d body %s files %v", rec.Code, rec.Body.String(), m.files)
	}
	want := "stat /a/b/c;stat /a/b;stat /a;mkdir /a/b;mkdir /a/b/c;put /a/b/c/f.txt"
	if got := m.opsString(); got != want {
		t.Errorf("ops\n got %s\nwant %s", got, want)
	}
}

func TestPutIntoAnExistingDirectoryCreatesNothing(t *testing.T) {
	m := newMem([]string{"/d"}, nil)
	if rec := send(memServer(m), http.MethodPut, "/r/docs/put?path=/d/f", "x"); rec.Code != 204 {
		t.Fatalf("code %d", rec.Code)
	}
	if strings.Contains(m.opsString(), "mkdir") {
		t.Errorf("ops %s", m.opsString())
	}
}

func TestPutBelowAFileIsAConflict(t *testing.T) {
	m := newMem(nil, map[string]string{"/f": "x"})
	rec := send(memServer(m), http.MethodPut, "/r/docs/put?path=/f/g", "y")
	if rec.Code != http.StatusConflict || strings.Contains(m.opsString(), "put ") {
		t.Fatalf("code %d ops %s", rec.Code, m.opsString())
	}
	if msg, _ := errMsg(t, rec); msg != "parent is not a directory" {
		t.Errorf("msg %q", msg)
	}
}

// overwrite=false is best effort: stat, then put. The race between the two is
// documented, not closed (the upstream ignores If-None-Match).
func TestPutOverwriteFalse(t *testing.T) {
	m := newMem(nil, map[string]string{"/f": "old"})
	h := memServer(m)
	rec := send(h, http.MethodPut, "/r/docs/put?path=/f&overwrite=false", "new")
	if rec.Code != http.StatusConflict || m.files["/f"] != "old" || strings.Contains(m.opsString(), "put ") {
		t.Fatalf("existing: code %d file %q ops %s", rec.Code, m.files["/f"], m.opsString())
	}
	if rec = send(h, http.MethodPut, "/r/docs/put?path=/g&overwrite=false", "new"); rec.Code != 204 || m.files["/g"] != "new" {
		t.Fatalf("absent: code %d", rec.Code)
	}
	for _, v := range []string{"", "true"} {
		if rec = send(h, http.MethodPut, "/r/docs/put?path=/f&overwrite="+v, "new"); rec.Code != 204 || m.files["/f"] != "new" {
			t.Fatalf("overwrite=%q: code %d file %q", v, rec.Code, m.files["/f"])
		}
	}
	if rec = send(h, http.MethodPut, "/r/docs/put?path=/f&overwrite=maybe", "x"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad value: code %d", rec.Code)
	}
}

// Creating parents must not reach above what the caller's grant covers, nor
// probe for what exists there: a directory outside the grant is never stat-ed
// or created, and the upstream's own refusal stands.
func TestPutDoesNotTouchParentsOutsideTheGrant(t *testing.T) {
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/inbox/2026", Write: true}})
	m := newMem(nil, nil)
	h := logging.Middleware(logging.New(&bytes.Buffer{}, -4))(identity.Middleware(identity.Config{})(
		memServer(m, router.Authorize(pol))))
	rec := asCN(h, "device-1", http.MethodPut, "/r/docs/put?path=/inbox/2026/f")
	if rec.Code != http.StatusBadGateway || m.opsString() != "stat /inbox/2026;mkdir /inbox/2026;stat /inbox/2026" {
		t.Fatalf("code %d ops %s", rec.Code, m.opsString())
	}
	m.dirs["/inbox"] = true // the parent above the grant exists: only /inbox/2026 is created
	rec = asCN(h, "device-1", http.MethodPut, "/r/docs/put?path=/inbox/2026/f")
	if rec.Code != http.StatusNoContent || !m.dirs["/inbox/2026"] {
		t.Fatalf("code %d ops %s", rec.Code, m.opsString())
	}
}

// ---- mkdir --------------------------------------------------------------------

func TestMkdirIsIdempotent(t *testing.T) {
	m := newMem([]string{"/d"}, map[string]string{"/f": "x"})
	h := memServer(m)
	if rec := send(h, http.MethodPost, "/r/docs/mkdir?path=/d", ""); rec.Code != 204 {
		t.Errorf("existing directory: code %d", rec.Code)
	}
	if rec := send(h, http.MethodPost, "/r/docs/mkdir?path=/new", ""); rec.Code != 204 || !m.dirs["/new"] {
		t.Errorf("new directory: code %d", rec.Code)
	}
	rec := send(h, http.MethodPost, "/r/docs/mkdir?path=/f", "")
	if rec.Code != http.StatusConflict {
		t.Errorf("a file in the way: code %d", rec.Code)
	}
	if msg, _ := errMsg(t, rec); msg != "path exists and is not a directory" {
		t.Errorf("msg %q", msg)
	}
}

// A refused MKCOL where nothing exists is a real failure, not an existing
// directory.
func TestMkdirRealFailureStaysAFailure(t *testing.T) {
	m := newMem(nil, nil) // /a/b has no parent: the upstream refuses with 409
	if rec := send(memServer(m), http.MethodPost, "/r/docs/mkdir?path=/a/b", ""); rec.Code != http.StatusBadGateway {
		t.Errorf("code %d", rec.Code)
	}
}

// ---- mv -----------------------------------------------------------------------

func TestMvChecksFirst(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		want         int
		msg          string
	}{
		{"missing source", "/r/docs/mv?path=/nope&to=/b", 404, "object not found"},
		{"missing destination parent", "/r/docs/mv?path=/f&to=/no/such/b", 409, "destination parent not found"},
		{"destination parent is a file", "/r/docs/mv?path=/f&to=/g/b", 409, "destination parent is not a directory"},
		{"onto itself", "/r/docs/mv?path=/f&to=/f", 400, "source and destination are the same"},
		{"directory into itself", "/r/docs/mv?path=/d&to=/d/sub/d", 400, "cannot move a directory into itself"},
		{"destination exists", "/r/docs/mv?path=/f&to=/g", 409, "destination exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMem([]string{"/d", "/d/sub"}, map[string]string{"/f": "1", "/g": "2"})
			rec := send(memServer(m), http.MethodPost, tc.target, "")
			if rec.Code != tc.want {
				t.Fatalf("code %d body %s ops %s", rec.Code, rec.Body.String(), m.opsString())
			}
			if msg, _ := errMsg(t, rec); msg != tc.msg {
				t.Errorf("msg %q, want %q", msg, tc.msg)
			}
			if tc.name != "destination exists" && strings.Contains(m.opsString(), "mv ") {
				t.Errorf("the move must not be sent: %s", m.opsString())
			}
		})
	}
}

// A directory move on a backend without an atomic move can take long (copy and
// delete): it gets a longer response timeout. Files and atomic moves do not.
func TestMvDirectoryTimeout(t *testing.T) {
	atomic := router.Capabilities(caps.Capabilities{Writable: true, CanMove: true, MoveAtomic: true})
	for _, tc := range []struct {
		name   string
		opts   []router.RemoteOption
		target string
		want   int
	}{
		{"directory, not atomic", nil, "/r/docs/mv?path=/d&to=/e", 1},
		{"directory, atomic", []router.RemoteOption{atomic}, "/r/docs/mv?path=/d&to=/e", 0},
		{"file, not atomic", nil, "/r/docs/mv?path=/f&to=/e", 0},
		{"custom timeout", []router.RemoteOption{router.DirMoveTimeout(time.Minute)}, "/r/docs/mv?path=/d&to=/e", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMem([]string{"/d"}, map[string]string{"/f": "1"})
			if rec := send(memServer(m, tc.opts...), http.MethodPost, tc.target, ""); rec.Code != 204 {
				t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
			}
			if m.moveOpt != tc.want {
				t.Errorf("call options = %d, want %d", m.moveOpt, tc.want)
			}
		})
	}
}

// ---- rm -----------------------------------------------------------------------

// A DELETE of the root once emptied a whole local store: refused here, before
// anything is sent upstream.
func TestRmRefusesTheRoot(t *testing.T) {
	m := newMem(nil, map[string]string{"/f": "x"})
	for _, target := range []string{"/r/docs/rm?path=/", "/r/docs/rm?path=/&recursive=true"} {
		rec := send(memServer(m), http.MethodDelete, target, "")
		if rec.Code != http.StatusBadRequest || m.opsString() != "" {
			t.Fatalf("%s: code %d ops %s", target, rec.Code, m.opsString())
		}
		if msg, _ := errMsg(t, rec); msg != "cannot remove the root" {
			t.Errorf("msg %q", msg)
		}
	}
}

func TestRmMissingPathIsNotFoundWithoutADelete(t *testing.T) {
	m := newMem(nil, nil)
	rec := send(memServer(m), http.MethodDelete, "/r/docs/rm?path=/nope", "")
	if rec.Code != http.StatusNotFound || strings.Contains(m.opsString(), "rm ") {
		t.Fatalf("code %d ops %s", rec.Code, m.opsString())
	}
}

// ---- put body, get streaming -----------------------------------------------------

// A body the upstream client refuses (shorter than its declared length) is the
// caller's fault: 400 with a fixed message, not a path error and not a 502.
func TestPutBodyRefusedByTheUpstreamClient(t *testing.T) {
	b := &fakeBackend{err: &upstream.Error{Kind: upstream.KindInvalid, Err: errors.New("request body shorter than its declared length")}}
	rec := send(writable(b), http.MethodPut, "/r/docs/put?path=/a", "xx")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code %d", rec.Code)
	}
	if msg, retry := errMsg(t, rec); msg != "invalid request body" || retry {
		t.Errorf("body %s", rec.Body.String())
	}
}

// zeros yields n zero bytes and counts what was read.
type zeros struct{ left, read int }

func (z *zeros) Read(p []byte) (int, error) {
	if z.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), z.left)
	clear(p[:n])
	z.left -= n
	z.read += n
	return n, nil
}

// firstWrite notes how much of the source had been read when the first body
// byte reached the client.
type firstWrite struct {
	*httptest.ResponseRecorder
	src     *zeros
	atFirst int
	seen    bool
}

func (f *firstWrite) Write(p []byte) (int, error) {
	if !f.seen {
		f.seen, f.atFirst = true, f.src.read
	}
	return f.ResponseRecorder.Write(p)
}

// A large object streams: the first byte is out long before the last one is
// read from the upstream, so nothing buffers the whole body.
func TestGetStreamsWithoutBuffering(t *testing.T) {
	const total = 64 << 20
	src := &zeros{left: total}
	g := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(src), Status: 200, Size: total}}
	w := &firstWrite{ResponseRecorder: httptest.NewRecorder(), src: src}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/r/docs/get?path=/big", nil)
	router.New(router.WithRemote("docs", g)).ServeHTTP(w, req)
	if w.Code != http.StatusOK || src.read != total {
		t.Fatalf("code %d, read %d of %d", w.Code, src.read, total)
	}
	if w.atFirst > 1<<20 {
		t.Errorf("%d bytes were read before the first one was written: the body is buffered", w.atFirst)
	}
}
