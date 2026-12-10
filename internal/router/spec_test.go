// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/cforqol/storageplane/internal/router"
)

// specOps reads docs/openapi.yaml into "METHOD path" -> documented status codes.
func specOps(t *testing.T) map[string]map[string]bool {
	t.Helper()
	data, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string `yaml:"openapi"`
		Paths   map[string]map[string]struct {
			Responses map[string]any `yaml:"responses"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.") {
		t.Fatalf("openapi = %q", doc.OpenAPI)
	}
	ops := map[string]map[string]bool{}
	for p, methods := range doc.Paths {
		for m, op := range methods {
			codes := map[string]bool{}
			for c := range op.Responses {
				codes[c] = true
			}
			ops[strings.ToUpper(m)+" "+p] = codes
		}
	}
	return ops
}

// The spec documents exactly the routes the gateway serves.
func TestSpecListsEveryRoute(t *testing.T) {
	var got []string
	for k := range specOps(t) {
		got = append(got, k)
	}
	sort.Strings(got)
	want := []string{
		"DELETE /r/{remote}/rm", "GET /healthz", "GET /r", "GET /r/{remote}/get", "GET /r/{remote}/ls",
		"GET /r/{remote}/stat", "HEAD /r/{remote}/get", "POST /r/{remote}/mkdir", "POST /r/{remote}/mv", "PUT /r/{remote}/put",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("spec operations:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Answers the router really gives must be ones the spec documents, with the
// documented error body.
func TestRouterAnswersMatchTheSpec(t *testing.T) {
	h := router.New(router.WithRemote("docs", &fakeBackend{}, router.Writable()))
	call := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader("")))
		return rec
	}
	for key, codes := range specOps(t) {
		method, p, _ := strings.Cut(key, " ")
		if !strings.Contains(p, "{remote}") {
			rec := call(method, p)
			if !codes[strconv.Itoa(rec.Code)] || rec.Code != http.StatusOK {
				t.Errorf("%s answered %d", key, rec.Code)
			}
			continue
		}
		// An invalid path is 400, an unknown remote 403; both must be documented
		// and carry the Error body.
		for _, tc := range []struct {
			remote, query string
			want          int
		}{{"docs", "?path=relative", 400}, {"nope", "?path=/a", 403}} {
			rec := call(method, strings.Replace(p, "{remote}", tc.remote, 1)+tc.query)
			if rec.Code != tc.want || !codes[strconv.Itoa(rec.Code)] {
				t.Errorf("%s (%s) answered %d, want documented %d", key, tc.remote, rec.Code, tc.want)
				continue
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["error"] == nil ||
				!strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
				t.Errorf("%s: error body %q (%s)", key, rec.Body.String(), rec.Header().Get("Content-Type"))
			}
			if _, isBool := body["retryable"].(bool); !isBool {
				t.Errorf("%s: error body %q lacks the boolean retryable the spec requires", key, rec.Body.String())
			}
		}
	}
}
