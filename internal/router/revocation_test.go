// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/identity"
)

// What an operator sees after revoking a CN (docs/runbooks/revocation.md): a CN
// without grants gets 403 on every path route, decided before the path is looked
// at, and the same 403 as an unknown remote; GET /r answers 200 with an empty list.
func TestCNWithoutGrantsSeesTheDocumentedResponses(t *testing.T) {
	const forbidden = `{"error":"forbidden","retryable":false}`
	routes := []struct{ method, route, rest string }{
		{"GET", "stat", "path=/photos/a"},
		{"GET", "ls", "path=/photos"},
		{"GET", "get", "path=/photos/a"},
		{"PUT", "put", "path=/inbox/a"},
		{"POST", "mkdir", "path=/inbox/a"},
		{"POST", "mv", "path=/inbox/a&to=/inbox/b"},
		{"DELETE", "rm", "path=/inbox/a"},
	}
	h := authzServer(t, nil)
	for _, rt := range routes {
		// A missing path, an invalid one, a valid one, and a remote that does not exist:
		// all the same refusal for a CN without grants.
		for name, target := range map[string]string{
			"valid path":      "/r/docs/" + rt.route + "?" + rt.rest,
			"missing path":    "/r/docs/" + rt.route,
			"invalid path":    "/r/docs/" + rt.route + "?path=relative",
			"unknown remote":  "/r/nope/" + rt.route + "?" + rt.rest,
			"ungranted":       "/r/other/" + rt.route + "?" + rt.rest,
			"unknown, no arg": "/r/nope/" + rt.route,
		} {
			rec := asCN(h, "stranger", rt.method, target)
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusForbidden || got != forbidden {
				t.Errorf("%s %s (%s) = %d %s", rt.method, target, name, rec.Code, got)
			}
		}
	}

	// The contrast: a CN that holds a grant on the remote gets the validation answers.
	if rec := asCN(h, "device-1", "GET", "/r/docs/stat"); rec.Code != http.StatusBadRequest {
		t.Errorf("missing path with a grant = %d", rec.Code)
	}
	if rec := asCN(h, "device-1", "GET", "/r/docs/stat?path=relative"); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid path with a grant = %d", rec.Code)
	}
}

func TestCNWithoutGrantsGetsAnEmptyRemoteList(t *testing.T) {
	var logs bytes.Buffer
	h := authzServer(t, &logs)
	rec := asCN(h, "stranger", "GET", "/r")
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != `{"remotes":[]}` {
		t.Fatalf("GET /r = %d %s", rec.Code, got)
	}
	// No denial and nothing from the router above DEBUG: the listing leaves nothing for
	// the operator to find. The generic one-line "request" record is not the router's.
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, `"msg":"request"`) {
			continue
		}
		for _, level := range []string{`"level":"INFO"`, `"level":"WARN"`, `"level":"ERROR"`, "access denied"} {
			if strings.Contains(line, level) {
				t.Errorf("GET /r logged %s: %s", level, line)
			}
		}
	}
}

// Path routes log the denial at WARN with the hash of the CN, the one place an
// operator finds a revoked CN still trying.
func TestCNWithoutGrantsIsLoggedOnPathRoutes(t *testing.T) {
	var logs bytes.Buffer
	h := authzServer(t, &logs)
	if rec := asCN(h, "stranger", "GET", "/r/docs/stat"); rec.Code != http.StatusForbidden {
		t.Fatalf("code %d", rec.Code)
	}
	out := logs.String()
	for _, want := range []string{`"level":"WARN"`, `"msg":"access denied"`, `"cn_hash":"` + identity.Hash("stranger") + `"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s: %s", want, out)
		}
	}
	if strings.Contains(out, "stranger") {
		t.Errorf("log carries the CN: %s", out)
	}
}
