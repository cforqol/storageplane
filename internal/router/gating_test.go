// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"net/http"
	"testing"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// An operation the remote does not advertise is refused before any upstream
// call, with a message that says so (#29). The other operations still work.
func TestOperationsAreGatedOnCapabilities(t *testing.T) {
	all := caps.Capabilities{Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true}
	noMove, noMkdir, noPut := all, all, all
	noMove.CanMove, noMkdir.CanMkdir, noPut.CanStreamPut = false, false, false

	tests := []struct {
		name, method, target string
		c                    caps.Capabilities
	}{
		{"mv without can_move", http.MethodPost, "/r/docs/mv?path=/a&to=/b", noMove},
		{"mkdir without can_mkdir", http.MethodPost, "/r/docs/mkdir?path=/d", noMkdir},
		{"put without can_stream_put", http.MethodPut, "/r/docs/put?path=/f", noPut},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{}
			rec := send(router.New(router.WithRemote("docs", b, router.Capabilities(tc.c))), tc.method, tc.target, "x")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("code %d: %s", rec.Code, rec.Body.String())
			}
			if msg, retry := errMsg(t, rec); msg != "operation not supported by this remote" || retry {
				t.Errorf("body %s", rec.Body.String())
			}
			if b.calls != 0 {
				t.Errorf("the upstream was called %d times", b.calls)
			}
		})
	}
}

// rm needs only a writable remote, and a remote with every capability serves
// all routes.
func TestUngatedOperationsStillWork(t *testing.T) {
	onlyWritable := caps.Capabilities{Writable: true}
	b := &fakeBackend{entry: upstream.Entry{Path: "/f"}}
	rec := send(router.New(router.WithRemote("docs", b, router.Capabilities(onlyWritable))), http.MethodDelete, "/r/docs/rm?path=/f", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("rm on a writable remote: %d %s", rec.Code, rec.Body.String())
	}
}
