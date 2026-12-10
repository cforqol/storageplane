// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// The conformance suite: the same behaviour of the HTTP API on every writable
// backend rclone serves, through the whole gateway path (router, upstream
// client, mTLS, real rclone, real storage) with the capabilities derived by the
// real feature report and write probe. No mocks. Every answer's status must be
// one the OpenAPI document lists for the route, and every error body must have
// the documented shape.

// wantCaps is what docs/rclone-capabilities.md says each backend derives to
// when it is writable.
var wantCaps = map[string]caps.Capabilities{
	"webdav": {Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true},
	"crypt":  {Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true},
	"sftp":   {Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true},
	"ftp":    {Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true},
	"memory": {Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true},
	"s3":     {Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true},
}

func TestConformance(t *testing.T) {
	itest.Require(t)
	backends := []struct {
		name  string
		start func(testing.TB) *itest.Backend
	}{
		{"webdav", itest.LocalWebDAV},
		{"crypt", itest.Crypt},
		{"sftp", itest.SFTP},
		{"ftp", itest.FTP},
		{"memory", itest.Memory},
		{"s3", itest.Garage},
	}
	for _, be := range backends {
		t.Run(be.name, func(t *testing.T) {
			t.Parallel()
			if be.name == "s3" {
				itest.RequireGarage(t)
			}
			conform(t, be.name, be.start(t))
		})
	}
}

func conform(t *testing.T, name string, b *itest.Backend) {
	t.Helper()
	front := itest.StartRclone(t, b)
	client := front.Client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	got := caps.Resolve(ctx, logging.New(io.Discard, 0), caps.Spec{Name: "docs", Remote: b.Remote, Config: b.WriteConfig(t)},
		func(ctx context.Context) error { return upstream.ProbeWrite(ctx, client) }, caps.NewCLI(itest.RcloneBinary(t), nil))
	if got != wantCaps[name] {
		t.Errorf("derived capabilities %+v, want %+v", got, wantCaps[name])
	}

	h := router.New(router.WithRemote("docs", client, router.Capabilities(got)))
	spec := specOps(t)

	// step sends one request, checks the status against the expectation and
	// against the spec, checks an error body's shape, and returns the answer.
	step := func(method, target, body string, want int, hdr ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, target, rec.Code, want, rec.Body.String())
		}
		op := strings.TrimPrefix(target, "/r/docs/")
		key := method + " /r/{remote}/" + op[:strings.IndexByte(op, '?')]
		if !spec[key]["200"] && !spec[key]["204"] && !spec[key]["206"] {
			t.Fatalf("spec has no route %q", key)
		}
		if !spec[key][strconv.Itoa(rec.Code)] {
			t.Errorf("%s answered %d, which the spec does not list", key, rec.Code)
		}
		if rec.Code >= 400 {
			var e struct {
				Error     string `json:"error"`
				Retryable *bool  `json:"retryable"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Error == "" || e.Retryable == nil {
				t.Errorf("%s %s: error body %q does not match the spec", method, target, rec.Body.String())
			}
		}
		return rec
	}
	entry := func(rec *httptest.ResponseRecorder) (typ string, size int64) {
		t.Helper()
		var e struct {
			Type string `json:"type"`
			Size int64  `json:"size"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatalf("entry %q: %v", rec.Body.String(), err)
		}
		return e.Type, e.Size
	}

	// put creates the missing parents on every backend (PUT alone is 409).
	step("PUT", "/r/docs/put?path=/a/b/c.txt", "hello", 204)
	if typ, _ := entry(step("GET", "/r/docs/stat?path=/a/b", "", 200)); typ != "dir" {
		t.Errorf("parent created as %q", typ)
	}
	if typ, size := entry(step("GET", "/r/docs/stat?path=/a/b/c.txt", "", 200)); typ != "file" || size != 5 {
		t.Errorf("stat file: %s %d", typ, size)
	}

	// get: whole, ranged, unsatisfiable, directory (never rclone's HTML listing).
	if rec := step("GET", "/r/docs/get?path=/a/b/c.txt", "", 200); rec.Body.String() != "hello" {
		t.Errorf("get body %q", rec.Body.String())
	}
	if rec := step("GET", "/r/docs/get?path=/a/b/c.txt", "", 206, "Range", "bytes=1-3"); rec.Body.String() != "ell" ||
		!strings.HasPrefix(rec.Header().Get("Content-Range"), "bytes 1-3/") {
		t.Errorf("range: %q %v", rec.Body.String(), rec.Header())
	}
	step("GET", "/r/docs/get?path=/a/b/c.txt", "", 416, "Range", "bytes=100-")
	step("GET", "/r/docs/get?path=/a", "", 400)
	step("GET", "/r/docs/get?path=/nope.txt", "", 404)

	// ls reports the children with types.
	var ls struct {
		Entries []struct {
			Path, Type string
		} `json:"entries"`
	}
	if err := json.Unmarshal(step("GET", "/r/docs/ls?path=/a/b", "", 200).Body.Bytes(), &ls); err != nil ||
		len(ls.Entries) != 1 || ls.Entries[0].Path != "/a/b/c.txt" || ls.Entries[0].Type != "file" {
		t.Errorf("ls: %+v, %v", ls, err)
	}
	step("GET", "/r/docs/stat?path=/nope", "", 404)

	// mkdir is idempotent; a file in the way is 409.
	step("POST", "/r/docs/mkdir?path=/m", "", 204)
	step("POST", "/r/docs/mkdir?path=/m", "", 204)
	step("POST", "/r/docs/mkdir?path=/a/b/c.txt", "", 409)

	// A directory made by mkdir lists as empty, also where the backend has no
	// directories of its own (has_dirs false: mkdir is virtual there); one never
	// made stays 404 (#28).
	step("POST", "/r/docs/mkdir?path=/empty", "", 204)
	var empty struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(step("GET", "/r/docs/ls?path=/empty", "", 200).Body.Bytes(), &empty); err != nil || len(empty.Entries) != 0 {
		t.Errorf("ls of an empty directory: %+v, %v", empty, err)
	}
	if typ, _ := entry(step("GET", "/r/docs/stat?path=/empty", "", 200)); typ != "dir" {
		t.Errorf("stat of an empty directory: %q", typ)
	}
	step("GET", "/r/docs/ls?path=/never-made", "", 404)
	step("DELETE", "/r/docs/rm?path=/empty", "", 204)

	// put overwrite semantics.
	step("PUT", "/r/docs/put?path=/a/b/c.txt&overwrite=false", "again", 409)
	step("PUT", "/r/docs/put?path=/a/b/new.txt&overwrite=false", "n", 204)
	step("PUT", "/r/docs/put?path=/a/b/c.txt", "HELLO", 204)
	if rec := step("GET", "/r/docs/get?path=/a/b/c.txt", "", 200); rec.Body.String() != "HELLO" {
		t.Errorf("overwritten body %q", rec.Body.String())
	}
	step("PUT", "/r/docs/put?path=/a/b/c.txt/under", "x", 409) // below a file

	// mv: files, conflicts, overwrite, and the checks made before moving.
	step("POST", "/r/docs/mv?path=/a/b/c.txt&to=/a/b/d.txt", "", 204)
	step("GET", "/r/docs/stat?path=/a/b/c.txt", "", 404)
	step("POST", "/r/docs/mv?path=/a/b/d.txt&to=/a/b/new.txt", "", 409)
	step("POST", "/r/docs/mv?path=/a/b/d.txt&to=/a/b/new.txt&overwrite=true", "", 204)
	step("POST", "/r/docs/mv?path=/nope&to=/x", "", 404)
	step("POST", "/r/docs/mv?path=/a/b/new.txt&to=/no/such/parent/x", "", 409)
	step("POST", "/r/docs/mv?path=/a&to=/a/b/inside", "", 400)

	// mv of a directory: every remote advertising can_move passes.
	if !got.CanMove {
		t.Fatal("the remote does not advertise can_move")
	}
	step("POST", "/r/docs/mv?path=/a&to=/z", "", 204)
	step("GET", "/r/docs/stat?path=/a", "", 404)
	if rec := step("GET", "/r/docs/get?path=/z/b/new.txt", "", 200); rec.Body.String() != "HELLO" {
		t.Errorf("moved body %q", rec.Body.String())
	}

	// rm: a non-empty directory needs recursive, a missing path is 404 (not
	// rclone's unreliable status), the root is refused.
	step("DELETE", "/r/docs/rm?path=/z", "", 409)
	step("DELETE", "/r/docs/rm?path=/z&recursive=true", "", 204)
	step("GET", "/r/docs/stat?path=/z", "", 404)
	step("DELETE", "/r/docs/rm?path=/z", "", 404)
	step("DELETE", "/r/docs/rm?path=/&recursive=true", "", 400)
}
