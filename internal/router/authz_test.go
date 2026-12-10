// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// authzServer wires logging, identity and the router with real policies: the
// path a request takes in the gateway, minus the socket.
func authzServer(t *testing.T, logs *bytes.Buffer) http.Handler {
	t.Helper()
	docs := policy.New([]policy.Grant{
		{CN: "device-1", Prefix: "/photos"},
		{CN: "device-1", Prefix: "/inbox", Write: true},
		{CN: "device-2", Prefix: "/", Write: true},
	})
	other := policy.New([]policy.Grant{{CN: "device-2", Prefix: "/", Write: true}})
	var b bytes.Buffer
	if logs == nil {
		logs = &b
	}
	h := router.New(
		router.WithRemote("docs", &fakeBackend{entry: upstream.Entry{IsDir: true}}, router.Writable(), router.Authorize(docs)),
		router.WithRemote("other", &fakeBackend{entry: upstream.Entry{IsDir: true}}, router.Writable(), router.Authorize(other)),
	)
	return logging.Middleware(logging.New(logs, -4))(identity.Middleware(identity.Config{})(h))
}

func asCN(h http.Handler, cn, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(""))
	req.RemoteAddr = "127.0.0.1:4000"
	if cn != "" {
		req.Header.Set("X-Client-CN", cn)
	}
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthorizationMatrix(t *testing.T) {
	h := authzServer(t, nil)
	for _, tc := range []struct {
		name, cn, method, target string
		want                     int
	}{
		{"ro reads under its prefix", "device-1", "GET", "/r/docs/stat?path=/photos/a.jpg", 200},
		{"ro lists its prefix", "device-1", "GET", "/r/docs/ls?path=/photos", 200},
		{"ro cannot read outside", "device-1", "GET", "/r/docs/stat?path=/secret", 403},
		{"ro cannot list the root", "device-1", "GET", "/r/docs/ls?path=/", 403},
		{"ro cannot read a sibling with the same leading letters", "device-1", "GET", "/r/docs/stat?path=/photos-private/a", 403},
		{"ro cannot put", "device-1", "PUT", "/r/docs/put?path=/photos/a.jpg", 403},
		{"ro cannot mkdir", "device-1", "POST", "/r/docs/mkdir?path=/photos/new", 403},
		{"ro cannot rm", "device-1", "DELETE", "/r/docs/rm?path=/photos/a.jpg", 403},
		{"ro cannot mv", "device-1", "POST", "/r/docs/mv?path=/photos/a&to=/photos/b", 403},
		{"rw reads under its prefix", "device-1", "GET", "/r/docs/stat?path=/inbox/a", 200},
		{"rw puts under its prefix", "device-1", "PUT", "/r/docs/put?path=/inbox/a", 204},
		{"rw mkdir under its prefix", "device-1", "POST", "/r/docs/mkdir?path=/inbox/d", 204},
		{"rw rm under its prefix", "device-1", "DELETE", "/r/docs/rm?path=/inbox/a", 204},
		{"rw cannot put outside", "device-1", "PUT", "/r/docs/put?path=/other/a", 403},
		{"rw cannot put at the root", "device-1", "PUT", "/r/docs/put?path=/a", 403},
		{"rw mv inside its prefix", "device-1", "POST", "/r/docs/mv?path=/inbox/a&to=/inbox/b", 204},
		{"mv out of the prefix is refused", "device-1", "POST", "/r/docs/mv?path=/inbox/a&to=/elsewhere/a", 403},
		{"mv into a ro prefix is refused", "device-1", "POST", "/r/docs/mv?path=/inbox/a&to=/photos/a", 403},
		{"mv from a ro prefix is refused", "device-1", "POST", "/r/docs/mv?path=/photos/a&to=/inbox/a", 403},
		{"unlisted CN is denied", "stranger", "GET", "/r/docs/stat?path=/photos/a", 403},
		{"unlisted CN cannot write", "stranger", "PUT", "/r/docs/put?path=/inbox/a", 403},
		{"CN without a grant on this remote", "device-1", "GET", "/r/other/stat?path=/a", 403},
		{"root rw grant", "device-2", "PUT", "/r/other/put?path=/anything/a", 204},
		{"CN match is case sensitive", "Device-1", "GET", "/r/docs/stat?path=/photos/a", 403},
		{"no identity is still 401", "", "GET", "/r/docs/stat?path=/photos/a", 401},
		{"unknown remote is 403 like an ungranted one", "device-1", "GET", "/r/nope/stat?path=/a", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := asCN(h, tc.cn, tc.method, tc.target); rec.Code != tc.want {
				t.Fatalf("%s %s as %q = %d, want %d (%s)", tc.method, tc.target, tc.cn, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// A denied request never reaches the backend, and the refusal says nothing
// about the path or the caller.
func TestDeniedRequestsNeverReachTheBackend(t *testing.T) {
	g := &fakeBackend{}
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/photos"}})
	var logs bytes.Buffer
	h := logging.Middleware(logging.New(&logs, -4))(identity.Middleware(identity.Config{})(
		router.New(router.WithRemote("docs", g, router.Writable(), router.Authorize(pol)))))

	rec := asCN(h, "device-1", http.MethodPut, "/r/docs/put?path=/private/key.pem")
	if rec.Code != http.StatusForbidden || g.calls != 0 {
		t.Fatalf("code %d, backend calls %d", rec.Code, g.calls)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"forbidden","retryable":false}` {
		t.Errorf("body = %s", got)
	}
	out := logs.String()
	for _, want := range []string{`"msg":"access denied"`, `"remote":"docs"`, `"op":"put"`, `"cn_hash":"` + identity.Hash("device-1") + `"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s: %s", want, out)
		}
	}
	for _, secret := range []string{"key.pem", `"device-1"`} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaks %s: %s", secret, out)
		}
	}
}

// Reaching the router without an identity (the middleware missing) must fail
// closed, not open.
func TestMissingIdentityFailsClosed(t *testing.T) {
	g := &fakeBackend{}
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/", Write: true}})
	h := router.New(router.WithRemote("docs", g, router.Writable(), router.Authorize(pol)))
	if rec := do(h, http.MethodGet, "/r/docs/stat?path=/a"); rec.Code != http.StatusForbidden || g.calls != 0 {
		t.Fatalf("code %d, backend calls %d", rec.Code, g.calls)
	}
}

// The read_only ceiling still wins over a rw grant.
func TestReadOnlyRemoteBeatsAWriteGrant(t *testing.T) {
	g := &fakeBackend{}
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/", Write: true}})
	h := logging.Middleware(logging.New(&bytes.Buffer{}, -4))(identity.Middleware(identity.Config{})(
		router.New(router.WithRemote("docs", g, router.Authorize(pol)))))
	if rec := asCN(h, "device-1", http.MethodPut, "/r/docs/put?path=/a"); rec.Code != http.StatusForbidden || g.calls != 0 {
		t.Fatalf("code %d, backend calls %d", rec.Code, g.calls)
	}
}

// A valid-looking identity header from a peer that is not a trusted proxy is
// ignored: every route, reads and writes, answers 401 and reaches no backend.
func TestForgedIdentityFromUntrustedPeerNeverGrantsAccess(t *testing.T) {
	g := &fakeBackend{}
	pol := policy.New([]policy.Grant{{CN: "device-2", Prefix: "/", Write: true}})
	h := logging.Middleware(logging.New(&bytes.Buffer{}, -4))(identity.Middleware(identity.Config{})(
		router.New(router.WithRemote("docs", g, router.Writable(), router.Authorize(pol)))))
	for _, tc := range []struct{ method, target string }{
		{"GET", "/r"},
		{"GET", "/r/docs/stat?path=/a"},
		{"GET", "/r/docs/ls?path=/"},
		{"GET", "/r/docs/get?path=/a"},
		{"PUT", "/r/docs/put?path=/a"},
		{"POST", "/r/docs/mkdir?path=/a"},
		{"POST", "/r/docs/mv?path=/a&to=/b"},
		{"DELETE", "/r/docs/rm?path=/a"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), tc.method, tc.target, strings.NewReader(""))
		req.RemoteAddr = "203.0.113.9:4000"
		req.Header.Set("X-Client-CN", "device-2")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || g.calls != 0 {
			t.Errorf("%s %s = %d, backend calls %d", tc.method, tc.target, rec.Code, g.calls)
		}
	}
}

// Every route refuses an unlisted CN with 403.
func TestUnlistedCNIsRefusedOnEveryRoute(t *testing.T) {
	h := authzServer(t, nil)
	for _, tc := range []struct{ method, target string }{
		{"GET", "/r/docs/stat?path=/photos/a"},
		{"GET", "/r/docs/ls?path=/photos"},
		{"GET", "/r/docs/get?path=/photos/a"},
		{"PUT", "/r/docs/put?path=/inbox/a"},
		{"POST", "/r/docs/mkdir?path=/inbox/a"},
		{"POST", "/r/docs/mv?path=/inbox/a&to=/inbox/b"},
		{"DELETE", "/r/docs/rm?path=/inbox/a"},
	} {
		if rec := asCN(h, "stranger", tc.method, tc.target); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d", tc.method, tc.target, rec.Code)
		}
	}
}

func listRemotes(t *testing.T, h http.Handler, cn string) (int, []string) {
	t.Helper()
	rec := asCN(h, cn, http.MethodGet, "/r")
	if rec.Code != http.StatusOK {
		return rec.Code, nil
	}
	var body struct {
		Remotes []struct {
			Name string `json:"name"`
		} `json:"remotes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	names := []string{}
	for _, r := range body.Remotes {
		names = append(names, r.Name)
	}
	return rec.Code, names
}

// GET /r names only the remotes the caller holds a grant on; an unlisted CN
// sees an empty list, and nothing else is revealed.
func TestRemotesListsOnlyGrantedRemotes(t *testing.T) {
	h := authzServer(t, nil)
	for _, tc := range []struct {
		name, cn string
		want     []string
	}{
		{"single grant", "device-1", []string{"docs"}},
		{"grants on several remotes, sorted", "device-2", []string{"docs", "other"}},
		{"unknown CN", "stranger", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := listRemotes(t, h, tc.cn)
			if code != http.StatusOK || strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("code %d, remotes %v, want %v", code, got, tc.want)
			}
		})
	}
	if code, _ := listRemotes(t, h, ""); code != http.StatusUnauthorized {
		t.Errorf("no identity = %d", code)
	}
}

func TestRemotesBodyIsAnEmptyArrayNotNull(t *testing.T) {
	rec := asCN(authzServer(t, nil), "stranger", http.MethodGet, "/r")
	if got := strings.TrimSpace(rec.Body.String()); got != `{"remotes":[]}` {
		t.Fatalf("body = %s", got)
	}
}

// Without an authorizer there is no per-caller view, so the remote is listed;
// with one but no identity in the context it is not (fail closed).
func TestRemotesWithoutAuthorizerAndWithoutIdentity(t *testing.T) {
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/"}})
	h := router.New(
		router.WithRemote("open", &fakeBackend{}),
		router.WithRemote("guarded", &fakeBackend{}, router.Authorize(pol)),
	)
	rec := do(h, http.MethodGet, "/r")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"open"`) || strings.Contains(rec.Body.String(), "guarded") {
		t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
	}
}

func TestWithinMatchesPolicy(t *testing.T) {
	if !router.Within("/a", "/a/b") || router.Within("/a", "/ab") {
		t.Error("router.Within must keep whole-segment semantics")
	}
}

// withoutRequestID is the response headers minus the per-request ID, which is
// random by design.
func withoutRequestID(rec *httptest.ResponseRecorder) http.Header {
	h := rec.Header().Clone()
	h.Del("X-Request-Id")
	return h
}

// An unknown remote and a remote the caller holds no grant on must be
// indistinguishable: same status, body and headers, on every route, for a
// caller with no grant at all and for one with grants elsewhere.
func TestUnknownAndUngrantedRemoteAnswerIdentically(t *testing.T) {
	h := authzServer(t, nil)
	for _, cn := range []string{"device-1", "stranger"} {
		for _, tc := range []struct{ method, route string }{
			{"GET", "get"}, {"GET", "stat"}, {"GET", "ls"}, {"PUT", "put"},
			{"POST", "mkdir"}, {"POST", "mv"}, {"DELETE", "rm"},
		} {
			query := "?path=/a&to=/b"
			// "other" exists but only device-2 holds a grant on it.
			unknown := asCN(h, cn, tc.method, "/r/nope/"+tc.route+query)
			ungranted := asCN(h, cn, tc.method, "/r/other/"+tc.route+query)
			if unknown.Code != http.StatusForbidden {
				t.Errorf("%s %s as %q: unknown remote = %d, want 403", tc.method, tc.route, cn, unknown.Code)
			}
			if unknown.Code != ungranted.Code || unknown.Body.String() != ungranted.Body.String() ||
				!reflect.DeepEqual(withoutRequestID(unknown), withoutRequestID(ungranted)) {
				t.Errorf("%s %s as %q differ:\nunknown   %d %q %v\nungranted %d %q %v", tc.method, tc.route, cn,
					unknown.Code, unknown.Body.String(), unknown.Header(), ungranted.Code, ungranted.Body.String(), ungranted.Header())
			}
		}
	}
}

// The two refusals are logged at the same level with the same message.
func TestUnknownAndUngrantedRemoteLogAtTheSameLevel(t *testing.T) {
	var logs bytes.Buffer
	h := authzServer(t, &logs)
	level := func(remote string) string {
		logs.Reset()
		asCN(h, "device-1", http.MethodGet, "/r/"+remote+"/stat?path=/a")
		for _, raw := range bytes.Split(logs.Bytes(), []byte("\n")) {
			var line struct {
				Level string `json:"level"`
				Msg   string `json:"msg"`
			}
			if json.Unmarshal(raw, &line) == nil && strings.HasPrefix(line.Msg, "access denied") {
				return line.Level + " " + line.Msg
			}
		}
		t.Fatalf("no refusal logged for %s: %s", remote, logs.String())
		return ""
	}
	if a, b := level("nope"), level("other"); a != b || !strings.HasPrefix(strings.ToUpper(a), "WARN") {
		t.Errorf("unknown %q, ungranted %q", a, b)
	}
}

// The remote name of a refusal is caller-controlled when the remote is
// unknown: it is logged cut to 64 bytes and quoted, so it cannot flood or forge
// log lines. A plain known name is logged as is.
func TestDeniedLogsAnUnknownRemoteNameTruncatedAndQuoted(t *testing.T) {
	var logs bytes.Buffer
	h := authzServer(t, &logs)
	remoteOf := func(name string) string {
		logs.Reset()
		asCN(h, "device-1", http.MethodGet, "/r/"+name+"/stat?path=/a")
		for _, raw := range bytes.Split(logs.Bytes(), []byte("\n")) {
			var line struct {
				Msg    string `json:"msg"`
				Remote string `json:"remote"`
			}
			if json.Unmarshal(raw, &line) == nil && strings.HasPrefix(line.Msg, "access denied") {
				return line.Remote
			}
		}
		t.Fatalf("no refusal logged for %q: %s", name, logs.String())
		return ""
	}
	got := remoteOf("a%0A%22" + strings.Repeat("x", 100)) // a, newline, quote, 100 x
	if strings.ContainsAny(got, "\n\r") || !strings.HasPrefix(got, `"a\n\"x`) || !strings.HasSuffix(got, `"`) {
		t.Errorf("remote not quoted: %q", got)
	}
	if n := strings.Count(got, "x"); n != 61 { // 64 bytes minus the three before the x run
		t.Errorf("%d x kept, want 61 (cut at 64 bytes): %q", n, got)
	}
	if got := remoteOf("other"); got != "other" {
		t.Errorf("known name logged as %q", got)
	}
}

// Read-only refusals are only revealed to callers with a grant on the remote;
// others get the plain 403 of an unknown remote.
func TestReadOnlyRefusalIsOnlyRevealedToGrantedCallers(t *testing.T) {
	pol := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/", Write: true}})
	h := logging.Middleware(logging.New(&bytes.Buffer{}, -4))(identity.Middleware(identity.Config{})(
		router.New(router.WithRemote("ro", &fakeBackend{}, router.Authorize(pol)))))
	granted := asCN(h, "device-1", http.MethodPut, "/r/ro/put?path=/a")
	if !strings.Contains(granted.Body.String(), "remote is read-only") {
		t.Errorf("granted caller: %d %s", granted.Code, granted.Body.String())
	}
	stranger := asCN(h, "stranger", http.MethodPut, "/r/ro/put?path=/a")
	unknown := asCN(h, "stranger", http.MethodPut, "/r/nope/put?path=/a")
	if stranger.Code != http.StatusForbidden || stranger.Body.String() != unknown.Body.String() {
		t.Errorf("stranger %d %s, unknown %d %s", stranger.Code, stranger.Body.String(), unknown.Code, unknown.Body.String())
	}
}
