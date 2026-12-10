// SPDX-License-Identifier: AGPL-3.0-or-later

package identity_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/logging"
)

const secretValue = "s3cr3t-shared-value"

type result struct {
	code int
	body string
	cn   string
	ok   bool
	hit  bool
	logs string
}

// call sends one request through logging and identity middleware.
func call(t *testing.T, cfg identity.Config, peer string, hdr map[string][]string, path string) result {
	t.Helper()
	var res result
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res.hit = true
		res.cn, res.ok = identity.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	var buf bytes.Buffer
	log := logging.New(&buf, slog.LevelDebug)
	h := logging.Middleware(log)(identity.Middleware(cfg)(next))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	req.RemoteAddr = peer
	for k, v := range hdr {
		req.Header[http.CanonicalHeaderKey(k)] = v
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res.code, res.body, res.logs = rec.Code, rec.Body.String(), buf.String()
	return res
}

func cn(v string) map[string][]string { return map[string][]string{"X-Client-CN": {v}} }

func TestTrustedPeerWithValidHeaderPasses(t *testing.T) {
	for _, peer := range []string{"127.0.0.1:5000", "[::1]:5000", "[::ffff:127.0.0.1]:5000"} {
		r := call(t, identity.Config{}, peer, cn("device-1"), "/r/files/ls?path=/")
		if r.code != http.StatusNoContent || !r.hit || !r.ok || r.cn != "device-1" {
			t.Errorf("peer %s: %+v", peer, r)
		}
	}
}

func TestUntrustedPeerIsRejectedEvenWithHeader(t *testing.T) {
	r := call(t, identity.Config{}, "10.1.2.3:5000", cn("device-1"), "/r/files/ls?path=/")
	if r.code != http.StatusUnauthorized || r.hit {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains(r.body, `"error":"unauthenticated","retryable":false`) {
		t.Errorf("body = %q", r.body)
	}
}

func TestForwardedForCannotMakeAPeerTrusted(t *testing.T) {
	h := cn("device-1")
	h["X-Forwarded-For"] = []string{"127.0.0.1"}
	h["Forwarded"] = []string{"for=127.0.0.1"}
	h["X-Real-Ip"] = []string{"127.0.0.1"}
	if r := call(t, identity.Config{}, "10.1.2.3:5000", h, "/r/files/ls?path=/"); r.code != http.StatusUnauthorized || r.hit {
		t.Fatalf("%+v", r)
	}
}

func TestUnparseablePeerIsRejected(t *testing.T) {
	for _, peer := range []string{"", "@", "not-an-addr"} {
		if r := call(t, identity.Config{}, peer, cn("device-1"), "/r/files/ls?path=/"); r.code != http.StatusUnauthorized || r.hit {
			t.Errorf("peer %q: %+v", peer, r)
		}
	}
}

func TestConfiguredTrustedProxies(t *testing.T) {
	cfg := identity.Config{Trusted: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")}}
	if r := call(t, cfg, "10.1.2.3:5000", cn("device-1"), "/x"); r.code != http.StatusNoContent {
		t.Errorf("configured proxy range must be trusted: %+v", r)
	}
	if r := call(t, cfg, "127.0.0.1:5000", cn("device-1"), "/x"); r.code != http.StatusUnauthorized {
		t.Errorf("a configured list replaces the loopback default: %+v", r)
	}
}

func TestCustomHeaderName(t *testing.T) {
	cfg := identity.Config{Header: "X-Proxy-User"}
	r := call(t, cfg, "127.0.0.1:1", map[string][]string{"X-Proxy-User": {"dev-9"}}, "/x")
	if r.code != http.StatusNoContent || r.cn != "dev-9" {
		t.Fatalf("%+v", r)
	}
	if r := call(t, cfg, "127.0.0.1:1", cn("dev-9"), "/x"); r.code != http.StatusUnauthorized {
		t.Errorf("the default header must be ignored when another name is set: %+v", r)
	}
}

func TestInvalidIdentityValuesAreRejected(t *testing.T) {
	cases := map[string]map[string][]string{
		"missing":       {},
		"empty":         cn(""),
		"blank":         cn("   "),
		"leading space": cn(" device-1"),
		"trailing":      cn("device-1 "),
		"control char":  cn("dev\x01ice"),
		"newline":       cn("dev\nice"),
		"non ascii":     cn("dév"),
		"too long":      cn(strings.Repeat("a", 129)),
		"repeated":      {"X-Client-CN": {"a", "b"}},
		"repeated same": {"X-Client-CN": {"a", "a"}},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			r := call(t, identity.Config{}, "127.0.0.1:1", h, "/r/files/ls?path=/")
			if r.code != http.StatusUnauthorized || r.hit {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestValidBoundaryValues(t *testing.T) {
	for _, v := range []string{"a", "device 1", "CN=device-1,O=Team", strings.Repeat("a", 128)} {
		if r := call(t, identity.Config{}, "127.0.0.1:1", cn(v), "/x"); r.code != http.StatusNoContent || r.cn != v {
			t.Errorf("%q: %+v", v, r)
		}
	}
}

func TestSharedSecret(t *testing.T) {
	cfg := identity.Config{Secret: []byte(secretValue)}
	with := func(vals ...string) map[string][]string {
		h := cn("device-1")
		h["X-Proxy-Secret"] = vals
		return h
	}
	if r := call(t, cfg, "127.0.0.1:1", with(secretValue), "/x"); r.code != http.StatusNoContent {
		t.Errorf("correct secret: %+v", r)
	}
	for name, h := range map[string]map[string][]string{
		"missing":    cn("device-1"),
		"wrong":      with("nope"),
		"prefix":     with(secretValue[:5]),
		"longer":     with(secretValue + "x"),
		"empty":      with(""),
		"repeated":   with(secretValue, secretValue),
		"one wrong":  with("nope", secretValue),
		"case moved": with(strings.ToUpper(secretValue)),
	} {
		if r := call(t, cfg, "127.0.0.1:1", h, "/x"); r.code != http.StatusUnauthorized || r.hit {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestCustomSecretHeaderName(t *testing.T) {
	cfg := identity.Config{Secret: []byte(secretValue), SecretHeader: "X-Edge-Key"}
	h := cn("device-1")
	h["X-Edge-Key"] = []string{secretValue}
	if r := call(t, cfg, "127.0.0.1:1", h, "/x"); r.code != http.StatusNoContent {
		t.Fatalf("%+v", r)
	}
}

func TestSecretIsCheckedBeforeTheIdentity(t *testing.T) {
	cfg := identity.Config{Secret: []byte(secretValue)}
	if r := call(t, cfg, "127.0.0.1:1", map[string][]string{}, "/x"); r.code != http.StatusUnauthorized {
		t.Fatalf("%+v", r)
	}
}

func TestHealthzNeedsNoIdentity(t *testing.T) {
	cfg := identity.Config{Secret: []byte(secretValue)}
	r := call(t, cfg, "10.9.9.9:1", map[string][]string{}, "/healthz")
	if r.code != http.StatusNoContent || !r.hit || r.ok {
		t.Fatalf("%+v", r)
	}
	// Only the exact path is exempt.
	if r := call(t, cfg, "10.9.9.9:1", map[string][]string{}, "/healthz/x"); r.code != http.StatusUnauthorized {
		t.Errorf("%+v", r)
	}
}

func TestFromContextWithoutMiddleware(t *testing.T) {
	if v, ok := identity.FromContext(context.Background()); ok || v != "" {
		t.Fatalf("got %q, %v", v, ok)
	}
}

func TestLogsCarryReasonAndHashButNeverTheIdentityOrSecret(t *testing.T) {
	cfg := identity.Config{Secret: []byte(secretValue)}
	h := cn("very-secret-device")
	h["X-Proxy-Secret"] = []string{secretValue}
	ok := call(t, cfg, "127.0.0.1:1", h, "/r/files/ls?path=/")
	for _, want := range []string{`"cn_hash":"`, `"request_id":"`} {
		if !strings.Contains(ok.logs, want) {
			t.Errorf("accepted request log lacks %s: %s", want, ok.logs)
		}
	}

	bad := cn("very-secret-device")
	bad["X-Proxy-Secret"] = []string{"wrong-" + secretValue}
	rej := call(t, cfg, "10.1.1.1:1", bad, "/r/files/ls?path=/")
	for _, want := range []string{`"level":"WARN"`, `identity rejected`, `"reason":"untrusted_peer"`} {
		if !strings.Contains(rej.logs, want) {
			t.Errorf("rejection log lacks %s: %s", want, rej.logs)
		}
	}
	rej2 := call(t, cfg, "127.0.0.1:1", bad, "/r/files/ls?path=/")
	if !strings.Contains(rej2.logs, `"reason":"bad_secret"`) {
		t.Errorf("log = %s", rej2.logs)
	}
	for _, out := range []string{ok.logs, rej.logs, rej2.logs} {
		for _, leak := range []string{"very-secret-device", secretValue} {
			if strings.Contains(out, leak) {
				t.Errorf("log leaks %q: %s", leak, out)
			}
		}
	}
}

func TestHashIsStableAndShort(t *testing.T) {
	a := identity.Hash("device-1")
	if a != identity.Hash("device-1") || a == identity.Hash("device-2") || len(a) != 12 {
		t.Fatalf("hash = %q", a)
	}
}

// TrustListener makes every peer of that listener a trusted proxy (the unix
// socket has no IP address), while the shared secret still applies. Without it
// the same request is refused.
func TestTrustListenerTrustsPeersWithoutAnAddress(t *testing.T) {
	run := func(cfg identity.Config, trust bool, hdr map[string][]string) (code int, cn string) {
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cn, _ = identity.FromContext(r.Context())
			w.WriteHeader(http.StatusNoContent)
		})
		h := identity.Middleware(cfg)(next)
		if trust {
			h = identity.TrustListener(h)
		}
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", nil)
		req.RemoteAddr = "@"
		for k, v := range hdr {
			req.Header[http.CanonicalHeaderKey(k)] = v
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, cn
	}
	if code, cn := run(identity.Config{}, true, cn("device-1")); code != http.StatusNoContent || cn != "device-1" {
		t.Errorf("trusted listener: %d %q", code, cn)
	}
	if code, _ := run(identity.Config{}, false, cn("device-1")); code != http.StatusUnauthorized {
		t.Errorf("untrusted listener: %d", code)
	}
	if code, _ := run(identity.Config{}, true, nil); code != http.StatusUnauthorized {
		t.Errorf("trusted listener still needs the identity header: %d", code)
	}
	withSecret := identity.Config{Secret: []byte(secretValue)}
	if code, _ := run(withSecret, true, cn("device-1")); code != http.StatusUnauthorized {
		t.Errorf("trusted listener still needs the secret: %d", code)
	}
	hdr := cn("device-1")
	hdr["X-Proxy-Secret"] = []string{secretValue}
	if code, _ := run(withSecret, true, hdr); code != http.StatusNoContent {
		t.Errorf("trusted listener with secret: %d", code)
	}
}

// Fixed serves every request as one identity and ignores whatever the client
// or a proxy sent: it is for the loopback-only dev mode.
func TestFixedServesEveryRequestAsTheGivenIdentity(t *testing.T) {
	mw, err := identity.Fixed("dev-user")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	var ok bool
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok = identity.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, hdr := range []string{"", "someone-else"} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", nil)
		req.RemoteAddr = "203.0.113.9:1"
		if hdr != "" {
			req.Header.Set("X-Client-CN", hdr)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent || !ok || got != "dev-user" {
			t.Fatalf("header %q: code %d, identity %q (%v)", hdr, rec.Code, got, ok)
		}
	}
}

// DevGuard lets curl-style requests through and refuses a foreign Host or any
// Origin, on every path, without calling the handler behind it.
func TestDevGuard(t *testing.T) {
	for _, tc := range []struct {
		name, host, origin string
		want               int
	}{
		{"ipv4 with port", "127.0.0.1:8080", "", http.StatusNoContent},
		{"other loopback address", "127.1.2.3:8080", "", http.StatusNoContent},
		{"localhost", "localhost:8080", "", http.StatusNoContent},
		{"localhost without port", "LocalHost", "", http.StatusNoContent},
		{"ipv6 with port", "[::1]:8080", "", http.StatusNoContent},
		{"ipv6 without port", "[::1]", "", http.StatusNoContent},
		{"foreign name", "evil.example:8080", "", http.StatusForbidden},
		{"foreign ip", "203.0.113.9:8080", "", http.StatusForbidden},
		{"name that only starts with localhost", "localhost.evil.example", "", http.StatusForbidden},
		{"two ports", "127.0.0.1:80:90", "", http.StatusForbidden},
		{"localhost trailing dot", "localhost.", "", http.StatusForbidden},
		{"localhost trailing dot with port", "localhost.:8080", "", http.StatusForbidden},
		{"ipv4 trailing dot", "127.0.0.1.", "", http.StatusForbidden},
		{"ipv4 trailing dot with port", "127.0.0.1.:8080", "", http.StatusForbidden},
		{"bracketed name", "[localhost]", "", http.StatusForbidden},
		{"bracketed name with port", "[localhost]:8080", "", http.StatusForbidden},
		{"bracketed ipv4", "[127.0.0.1]", "", http.StatusForbidden},
		{"bare ipv6", "::1", "", http.StatusForbidden},
		{"bare ipv6 with port", "::1:8080", "", http.StatusForbidden},
		{"ipv6 zone", "[::1%x]", "", http.StatusForbidden},
		{"ipv6 escaped zone", "[::1%25x]:8080", "", http.StatusForbidden},
		{"ipv6 unclosed bracket", "[::1", "", http.StatusForbidden},
		{"ipv6 junk after bracket", "[::1]x", "", http.StatusForbidden},
		{"ipv6 empty port", "[::1]:", "", http.StatusForbidden},
		{"ipv4 empty port", "127.0.0.1:", "", http.StatusForbidden},
		{"name empty port", "localhost:", "", http.StatusForbidden},
		{"name non-numeric port", "localhost:http", "", http.StatusForbidden},
		{"ipv6 non-numeric port", "[::1]:http", "", http.StatusForbidden},
		{"port too long", "127.0.0.1:123456", "", http.StatusForbidden},
		{"port with sign", "127.0.0.1:+80", "", http.StatusForbidden},
		{"empty host", "", "", http.StatusForbidden},
		{"origin on a loopback host", "127.0.0.1:8080", "http://evil.example", http.StatusForbidden},
		{"null origin", "127.0.0.1:8080", "null", http.StatusForbidden},
		{"empty origin", "127.0.0.1:8080", "-", http.StatusForbidden},
	} {
		for _, path := range []string{"/healthz", "/r", "/r/files/stat?path=/x"} {
			t.Run(tc.name+" "+path, func(t *testing.T) {
				var hit bool
				var buf bytes.Buffer
				h := logging.Middleware(logging.New(&buf, slog.LevelDebug))(identity.DevGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hit = true
					w.WriteHeader(http.StatusNoContent)
				})))
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, nil)
				req.Host = tc.host
				switch tc.origin {
				case "":
				case "-":
					req.Header["Origin"] = []string{""}
				default:
					req.Header.Set("Origin", tc.origin)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.want || hit != (tc.want == http.StatusNoContent) {
					t.Fatalf("code %d, reached handler %v", rec.Code, hit)
				}
				if tc.want != http.StatusForbidden {
					return
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" || !strings.Contains(rec.Body.String(), `"retryable":false`) {
					t.Errorf("content type %q, body %q", ct, rec.Body.String())
				}
				if !strings.Contains(buf.String(), `"level":"WARN"`) || !strings.Contains(buf.String(), "dev mode request refused") {
					t.Errorf("no WARN log: %s", buf.String())
				}
				if tc.origin != "" && tc.origin != "-" && strings.Contains(buf.String(), tc.origin) {
					t.Errorf("log carries the Origin value: %s", buf.String())
				}
			})
		}
	}
}

// A hostile Host is logged cut short, never whole.
func TestDevGuardTruncatesTheLoggedHost(t *testing.T) {
	var buf bytes.Buffer
	h := logging.Middleware(logging.New(&buf, slog.LevelDebug))(identity.DevGuard(http.NotFoundHandler()))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil)
	req.Host = strings.Repeat("h", 200) + ".example"
	h.ServeHTTP(httptest.NewRecorder(), req)
	if strings.Contains(buf.String(), strings.Repeat("h", 65)) || !strings.Contains(buf.String(), strings.Repeat("h", 64)) {
		t.Errorf("host not cut to 64 bytes: %s", buf.String())
	}
}

func TestFixedRejectsAnInvalidIdentity(t *testing.T) {
	for _, id := range []string{"", " lead", "trail ", "ctl\x01", "café", strings.Repeat("a", 129)} {
		if _, err := identity.Fixed(id); err == nil {
			t.Errorf("Fixed(%q) accepted", id)
		}
	}
}
