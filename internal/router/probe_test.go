// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// A probe object left behind by a crash is gateway-owned: ls never shows it.
func TestLsHidesLeftoverProbeObjects(t *testing.T) {
	g := &fakeBackend{entries: []upstream.Entry{
		{Path: "/a.txt", Size: 1},
		{Path: "/" + upstream.ProbePrefix + "0123", Size: 32},
		{Path: "/d/" + upstream.ProbePrefix + "4567", Size: 32},
		{Path: "/d/real", IsDir: true},
	}}
	rec := do(router.New(router.WithRemote("docs", g)), http.MethodGet, "/r/docs/ls?path=/")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, upstream.ProbePrefix) {
		t.Fatalf("code %d body %s", rec.Code, body)
	}
	if !strings.Contains(body, "/a.txt") || !strings.Contains(body, "/d/real") {
		t.Fatalf("real entries lost: %s", body)
	}
}
