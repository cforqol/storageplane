// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cforqol/storageplane/internal/router"
)

func TestValidatePathAccepts(t *testing.T) {
	for _, p := range []string{
		"/", "/a", "/a/b.txt", "/a b", "/é", "/日本語/ファイル", "/.hidden", "/..a", "/a..", "/...", "/a:b", "/a;b?c#d",
		"/%2e%2e", "/%252f", "/a%2fb", "/\u200bzero-width", "/e\u0301", "/\u00e9", "/" + strings.Repeat("a", 255),
		// near misses of the reserved probe prefix and of the .rclonelink suffix
		"/.storageplane-probe", "/.storageplane-probe/x", "/storageplane-probe-1", "/x.storageplane-probe-1",
		"/.Storageplane-probe-1", "/.storageplane-prob-1", "/a.rclonelinks", "/a.rclonelin", "/rclonelink",
		"/a.rclonelink/b", "/a.rclonelink.txt", "/a.rclone-link",
	} {
		if err := router.ValidatePath(p, 0, 0); err != nil {
			t.Errorf("ValidatePath(%q) = %v", p, err)
		}
	}
}

func TestValidatePathRejects(t *testing.T) {
	for name, p := range map[string]string{
		"empty":            "",
		"relative":         "a",
		"relative nested":  "a/b",
		"double slash":     "//",
		"host form":        "//host/x",
		"empty segment":    "/a//b",
		"trailing slash":   "/a/",
		"dot segment":      "/./a",
		"inner dot":        "/a/./b",
		"dot dot":          "/..",
		"trailing dot dot": "/a/..",
		"inner dot dot":    "/a/../b",
		"backslash":        `/a\b`,
		"lead backslash":   `\a`,
		"backslash dotdot": `/..\x`,
		"NUL":              "/a\x00b",
		"newline":          "/a\nb",
		"tab":              "/a\tb",
		"DEL":              "/a\x7f",
		"C1 control":       "/a\u0085b",
		"invalid utf8":     "/a\xffb",
		"RLO override":     "/a\u202eb",
		"LRE embedding":    "/a\u202ab",
		"LRI isolate":      "/a\u2066b",
		"PDI isolate":      "/a\u2069b",
		"LRM mark":         "/a\u200eb",
		"RLM mark":         "/a\u200fb",
		"ALM mark":         "/a\u061cb",

		"probe prefix":      "/.storageplane-probe-",
		"probe prefix id":   "/.storageplane-probe-0123abcd",
		"probe dir":         "/.storageplane-probe-0123abcd/x",
		"probe below dir":   "/a/.storageplane-probe-x",
		"probe middle":      "/a/.storageplane-probe-x/b",
		"rclonelink":        "/a.rclonelink",
		"rclonelink only":   "/.rclonelink",
		"rclonelink nested": "/d/e/f.rclonelink",
		"rclonelink twice":  "/a.rclonelink.rclonelink",
	} {
		err := router.ValidatePath(p, 0, 0)
		if !errors.Is(err, router.ErrInvalidPath) {
			t.Errorf("%s: ValidatePath(%q) = %v, want ErrInvalidPath", name, p, err)
		}
	}
}

// Unicode normal forms are different names: nothing may fold one into the other.
func TestNFCAndNFDStayDistinct(t *testing.T) {
	nfc, nfd := "/\u00e9", "/e\u0301"
	if nfc == nfd {
		t.Fatal("test strings must differ")
	}
	g := &fakeBackend{}
	h := router.New(router.WithRemote("docs", g))
	for _, p := range []string{nfc, nfd} {
		g.path = ""
		rec := do(h, http.MethodGet, "/r/docs/stat?path="+url.QueryEscape(p))
		if rec.Code == http.StatusBadRequest || g.path != p {
			t.Errorf("%q reached the backend as %q (status %d)", p, g.path, rec.Code)
		}
	}
}

func TestValidatePathLimits(t *testing.T) {
	cases := []struct {
		name             string
		p                string
		maxPath, maxName int
		ok               bool
	}{
		{"path at limit", "/aaaaaaaaa", 10, 0, true},
		{"path over limit", "/aaaaaaaaaa", 10, 0, false},
		{"name at limit", "/ab/cdefg", 0, 5, true},
		{"name over limit", "/ab/cdefgh", 0, 5, false},
		{"first name over limit", "/abcdefgh/x", 0, 5, false},
		{"limits count bytes not runes", "/ééé", 0, 5, false},
		{"limits count bytes at limit", "/éé", 0, 4, true},
		{"zero means unlimited", "/" + strings.Repeat("a", 5000), 0, 0, true},
		{"root always fits", "/", 1, 1, true},
	}
	for _, tc := range cases {
		err := router.ValidatePath(tc.p, tc.maxPath, tc.maxName)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, router.ErrInvalidPath) {
			t.Errorf("%s: %v does not wrap ErrInvalidPath", tc.name, err)
		}
	}
}

func TestWithin(t *testing.T) {
	cases := []struct {
		prefix, p string
		want      bool
	}{
		{"/", "/", true},
		{"/", "/a/b", true},
		{"/a", "/a", true},
		{"/a", "/a/b", true},
		{"/a", "/a/b/c", true},
		{"/a", "/ab", false},
		{"/a", "/", false},
		{"/a/b", "/a", false},
		{"/a/b", "/a/bc", false},
		{"/a", "/A", false},
		{"/é", "/e\u0301", false},
	}
	for _, tc := range cases {
		if got := router.Within(tc.prefix, tc.p); got != tc.want {
			t.Errorf("Within(%q, %q) = %v, want %v", tc.prefix, tc.p, got, tc.want)
		}
	}
}

// Every route resolves its path through the one validator, before any upstream call.
func TestRoutesRejectBadPathsBeforeTheBackend(t *testing.T) {
	routes := []struct{ method, route string }{
		{http.MethodGet, "get"}, {http.MethodGet, "stat"}, {http.MethodGet, "ls"},
		{http.MethodPut, "put"}, {http.MethodPost, "mkdir"}, {http.MethodPost, "mv&to=/ok"}, {http.MethodDelete, "rm"},
	}
	bad := []string{"a", "/a/../b", "/..", "/a//b", "/a/", "/a%5Cb", "/a%00b", "/a%0ab", "/%2e%2e/x", "/a%e2%80%aeb", "//host/x"}
	for _, rt := range routes {
		for _, p := range bad {
			g := &fakeBackend{}
			h := router.New(router.WithRemote("docs", g, router.Writable()))
			target := "/r/docs/" + strings.Replace(rt.route, "&", "?path="+p+"&", 1)
			if !strings.Contains(target, "?") {
				target += "?path=" + p
			}
			rec := do(h, rt.method, target)
			if rec.Code != http.StatusBadRequest || g.calls != 0 {
				t.Errorf("%s %s: code %d, backend calls %d", rt.method, target, rec.Code, g.calls)
			}
		}
	}
}

func TestMoveDestinationIsValidatedToo(t *testing.T) {
	for _, to := range []string{"b", "/a/../b", "/b%5Cc", "/b/", "/b%00", "//h/x"} {
		g := &fakeBackend{}
		h := router.New(router.WithRemote("docs", g, router.Writable()))
		rec := do(h, http.MethodPost, "/r/docs/mv?path=/a&to="+to)
		if rec.Code != http.StatusBadRequest || g.calls != 0 {
			t.Errorf("to=%q: code %d, backend calls %d", to, rec.Code, g.calls)
		}
	}
}

// The query is decoded once: %252e%252e is the literal name "%2e%2e", not "..".
func TestQueryIsDecodedExactlyOnce(t *testing.T) {
	g := &fakeBackend{}
	h := router.New(router.WithRemote("docs", g))
	rec := do(h, http.MethodGet, "/r/docs/stat?path=/%252e%252e/%252f")
	if rec.Code == http.StatusBadRequest || g.path != "/%2e%2e/%2f" {
		t.Fatalf("code %d, backend path %q", rec.Code, g.path)
	}
}

func TestPathLimitsPerRemote(t *testing.T) {
	g := &fakeBackend{}
	h := router.New(router.WithRemote("docs", g, router.MaxPathLength(8), router.MaxNameLength(4)))
	for target, want := range map[string]int{
		"/r/docs/stat?path=/abcd":      http.StatusOK,
		"/r/docs/stat?path=/abcde":     http.StatusBadRequest,
		"/r/docs/stat?path=/ab/cd/ef":  http.StatusBadRequest,
		"/r/docs/stat?path=/ab/cd/e":   http.StatusOK,
		"/r/docs/stat?path=/ab/cd/efg": http.StatusBadRequest,
	} {
		calls := g.calls
		rec := do(h, http.MethodGet, target)
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", target, rec.Code, want)
		}
		if want == http.StatusBadRequest && g.calls != calls {
			t.Errorf("%s reached the backend", target)
		}
	}
}

func FuzzValidatePath(f *testing.F) {
	for _, s := range []string{
		"/", "/a", "/a/b", "", "a", "/a/../b", "//", "/a//b", "/./a", `/a\b`, "/a\x00", "/\u202e", "/\xff",
		"/%2e%2e", "/é", "/e\u0301", strings.Repeat("/a", 600), "/" + strings.Repeat("b", 300),
	} {
		f.Add(s, 1024, 255)
	}
	f.Fuzz(func(t *testing.T, p string, maxPath, maxName int) {
		if maxPath < 0 || maxPath > 1<<16 || maxName < 0 || maxName > 1<<16 {
			t.Skip()
		}
		err := router.ValidatePath(p, maxPath, maxName)
		if err != nil {
			if !errors.Is(err, router.ErrInvalidPath) {
				t.Fatalf("%q: error %v does not wrap ErrInvalidPath", p, err)
			}
			return
		}
		// Anything accepted must be absolute, clean and free of what the contract bans.
		if !utf8.ValidString(p) || p == "" || p[0] != '/' {
			t.Fatalf("accepted %q", p)
		}
		if maxPath > 0 && len(p) > maxPath {
			t.Fatalf("accepted %q over the path limit %d", p, maxPath)
		}
		if p == "/" {
			return
		}
		if strings.HasSuffix(p, "/") || strings.Contains(p, `\`) {
			t.Fatalf("accepted %q", p)
		}
		for _, seg := range strings.Split(p[1:], "/") {
			if seg == "" || seg == "." || seg == ".." {
				t.Fatalf("accepted %q with segment %q", p, seg)
			}
			if maxName > 0 && len(seg) > maxName {
				t.Fatalf("accepted %q over the name limit %d", p, maxName)
			}
		}
		for _, r := range p {
			if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x202a || r == 0x202e || (r >= 0x2066 && r <= 0x2069) {
				t.Fatalf("accepted %q containing %U", p, r)
			}
		}
		// Nothing a consumer could confine with Within may escape its own prefix.
		if !router.Within("/", p) {
			t.Fatalf("%q is not within the root", p)
		}
		if strings.HasSuffix(p, ".rclonelink") || strings.Contains(p, "/.storageplane-probe-") {
			t.Fatalf("accepted reserved name %q", p)
		}
	})
}

// The reserved names are refused with 400 on every route, including mv's
// destination, and never reach the backend.
func TestReservedNamesAreRefusedOnEveryRoute(t *testing.T) {
	for _, name := range []string{"/.storageplane-probe-0123", "/a.rclonelink"} {
		q := url.QueryEscape(name)
		g := &fakeBackend{}
		h := router.New(router.WithRemote("docs", g, router.Writable()))
		for _, tc := range []struct{ method, target string }{
			{http.MethodGet, "/r/docs/get?path=" + q},
			{http.MethodGet, "/r/docs/stat?path=" + q},
			{http.MethodGet, "/r/docs/ls?path=" + q},
			{http.MethodPut, "/r/docs/put?path=" + q},
			{http.MethodPost, "/r/docs/mkdir?path=" + q},
			{http.MethodDelete, "/r/docs/rm?path=" + q},
			{http.MethodPost, "/r/docs/mv?path=" + q + "&to=/b"},
			{http.MethodPost, "/r/docs/mv?path=/a&to=" + q},
		} {
			rec := do(h, tc.method, tc.target)
			if rec.Code != http.StatusBadRequest || g.calls != 0 {
				t.Errorf("%s %s = %d, backend calls %d", tc.method, tc.target, rec.Code, g.calls)
			}
		}
	}
}
