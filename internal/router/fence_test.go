// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// A narrower read-only grant fences its subtree against operations on an
// ancestor, which reach everything below it (#69).
func TestReadOnlyGrantFencesItsSubtreeAgainstAncestorOperations(t *testing.T) {
	pol := policy.New([]policy.Grant{
		{CN: "dev", Prefix: "/", Write: true},
		{CN: "dev", Prefix: "/shared/ro"},
	})
	build := func(entry upstream.Entry) (http.Handler, *fakeBackend) {
		b := &fakeBackend{entry: entry}
		h := router.New(router.WithRemote("docs", b, router.Writable(), router.Authorize(pol)))
		return logging.Middleware(logging.New(&bytes.Buffer{}, -4))(identity.Middleware(identity.Config{})(h)), b
	}
	dir, file := upstream.Entry{IsDir: true}, upstream.Entry{}
	for _, tc := range []struct {
		name, method, target string
		entry                upstream.Entry
		want                 int
	}{
		{"rm -r of the ancestor", "DELETE", "/r/docs/rm?path=/shared&recursive=true", dir, 403},
		{"rm of the ancestor directory", "DELETE", "/r/docs/rm?path=/shared", dir, 403},
		{"rm -r of an unrelated directory", "DELETE", "/r/docs/rm?path=/other&recursive=true", dir, 204},
		{"rm of a file named like the ancestor", "DELETE", "/r/docs/rm?path=/shared", file, 204},
		{"rm inside the fence", "DELETE", "/r/docs/rm?path=/shared/ro/x", file, 403},
		{"mv of the ancestor directory", "POST", "/r/docs/mv?path=/shared&to=/moved", dir, 403},
		{"mv of an unrelated directory", "POST", "/r/docs/mv?path=/other&to=/moved", dir, 204},
		{"mv over the ancestor with overwrite", "POST", "/r/docs/mv?path=/f&to=/shared&overwrite=true", file, 403},
		{"mv of a file named like the ancestor", "POST", "/r/docs/mv?path=/shared&to=/moved", file, 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, b := build(tc.entry)
			rec := asCN(h, "dev", tc.method, tc.target)
			if rec.Code != tc.want {
				t.Fatalf("code %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusForbidden && b.op != "" {
				t.Errorf("the upstream was asked to %q", b.op)
			}
		})
	}
}
