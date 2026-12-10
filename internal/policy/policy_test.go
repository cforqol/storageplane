// SPDX-License-Identifier: AGPL-3.0-or-later

package policy_test

import (
	"testing"

	"github.com/cforqol/storageplane/internal/policy"
)

func TestNoGrantMeansDeny(t *testing.T) {
	p := policy.New(nil)
	for _, write := range []bool{false, true} {
		if p.Allows("device-1", "/a", write) {
			t.Errorf("empty policy allowed (write=%v)", write)
		}
	}
	if p.Has("device-1") {
		t.Error("empty policy reports a grant")
	}
}

func TestNilPolicyDenies(t *testing.T) {
	var p *policy.Policy
	if p.Allows("device-1", "/a", false) || p.Has("device-1") {
		t.Error("nil policy must deny")
	}
}

func TestUnlistedCNIsDenied(t *testing.T) {
	p := policy.New([]policy.Grant{{CN: "device-1", Prefix: "/", Write: true}})
	if p.Allows("device-2", "/a", false) || p.Has("device-2") {
		t.Error("an unlisted CN got access")
	}
	if p.Allows("", "/a", false) {
		t.Error("an empty CN got access")
	}
}

func TestReadOnlyGrantReadsButCannotWrite(t *testing.T) {
	p := policy.New([]policy.Grant{{CN: "d", Prefix: "/photos"}})
	if !p.Allows("d", "/photos", false) || !p.Allows("d", "/photos/2024/a.jpg", false) {
		t.Error("ro grant must allow reads under the prefix")
	}
	if p.Allows("d", "/photos/a.jpg", true) {
		t.Error("ro grant must not allow writes")
	}
	if p.Allows("d", "/docs/a", false) || p.Allows("d", "/", false) {
		t.Error("reads outside the prefix must be denied")
	}
}

func TestReadWriteGrantIsConfinedToItsPrefix(t *testing.T) {
	p := policy.New([]policy.Grant{{CN: "d", Prefix: "/inbox", Write: true}})
	if !p.Allows("d", "/inbox/x", true) || !p.Allows("d", "/inbox/x", false) || !p.Allows("d", "/inbox", true) {
		t.Error("rw grant must allow reads and writes under the prefix")
	}
	if p.Allows("d", "/other/x", true) || p.Allows("d", "/other/x", false) {
		t.Error("rw grant must not reach outside the prefix")
	}
}

// Whole segments only: a grant on /a says nothing about /ab.
func TestPrefixMatchesWholeSegments(t *testing.T) {
	p := policy.New([]policy.Grant{{CN: "d", Prefix: "/a", Write: true}})
	if p.Allows("d", "/ab", false) || p.Allows("d", "/ab/c", true) {
		t.Error("/ab must not match the prefix /a")
	}
}

func TestRootGrantCoversEverything(t *testing.T) {
	p := policy.New([]policy.Grant{{CN: "d", Prefix: "/"}})
	if !p.Allows("d", "/", false) || !p.Allows("d", "/x/y", false) || p.Allows("d", "/x", true) {
		t.Error("root ro grant")
	}
}

// The longest matching prefix decides, so a narrower grant can both widen and
// narrow what a broader one gives.
func TestLongestPrefixWins(t *testing.T) {
	p := policy.New([]policy.Grant{
		{CN: "d", Prefix: "/", Write: false},
		{CN: "d", Prefix: "/work", Write: true},
		{CN: "d", Prefix: "/work/frozen", Write: false},
	})
	for _, tc := range []struct {
		path  string
		write bool
		want  bool
	}{
		{"/readme", false, true},
		{"/readme", true, false},
		{"/work/a", true, true},
		{"/work/frozen/a", false, true},
		{"/work/frozen/a", true, false},
		{"/work/frozen", true, false},
	} {
		if got := p.Allows("d", tc.path, tc.write); got != tc.want {
			t.Errorf("Allows(%q, write=%v) = %v, want %v", tc.path, tc.write, got, tc.want)
		}
	}
}

// Grant order in the file must not matter.
func TestGrantOrderDoesNotMatter(t *testing.T) {
	a := policy.Grant{CN: "d", Prefix: "/work/frozen"}
	b := policy.Grant{CN: "d", Prefix: "/work", Write: true}
	for _, gs := range [][]policy.Grant{{a, b}, {b, a}} {
		p := policy.New(gs)
		if p.Allows("d", "/work/frozen/x", true) || !p.Allows("d", "/work/x", true) {
			t.Errorf("order %v changed the outcome", gs)
		}
	}
}

func TestGrantsAreScopedPerCN(t *testing.T) {
	p := policy.New([]policy.Grant{
		{CN: "a", Prefix: "/x", Write: true},
		{CN: "b", Prefix: "/y"},
	})
	if p.Allows("a", "/y", false) || p.Allows("b", "/x", false) || p.Allows("b", "/y", true) {
		t.Error("one CN's grant leaked to another")
	}
	if !p.Has("a") || !p.Has("b") || p.Has("c") {
		t.Error("Has")
	}
}

func TestCNComparisonIsExact(t *testing.T) {
	p := policy.New([]policy.Grant{{CN: "Device-1", Prefix: "/"}})
	if p.Allows("device-1", "/a", false) || p.Allows("Device-1 ", "/a", false) {
		t.Error("CN match must be exact")
	}
}

func TestNewCopiesItsInput(t *testing.T) {
	gs := []policy.Grant{{CN: "d", Prefix: "/a"}}
	p := policy.New(gs)
	gs[0].CN = "other"
	if !p.Allows("d", "/a", false) {
		t.Error("policy must not alias the caller's slice")
	}
}

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		prefix, p string
		want      bool
	}{
		{"/", "/", true}, {"/", "/a", true}, {"/a", "/a", true}, {"/a", "/a/b", true},
		{"/a", "/ab", false}, {"/a/b", "/a", false}, {"/A", "/a", false},
	} {
		if got := policy.Within(tc.prefix, tc.p); got != tc.want {
			t.Errorf("Within(%q, %q) = %v", tc.prefix, tc.p, got)
		}
	}
}

// A directory operation reaches everything below the path, so a narrower
// read-only grant fences it (#69).
func TestAllowsTreeHonoursNarrowerReadOnlyGrants(t *testing.T) {
	p := policy.New([]policy.Grant{
		{CN: "a", Prefix: "/", Write: true},
		{CN: "a", Prefix: "/shared/ro"},
		{CN: "a", Prefix: "/deep/er/fence"},
		{CN: "b", Prefix: "/open", Write: true},
		{CN: "b", Prefix: "/open/also", Write: true},
		{CN: "c", Prefix: "/x"},
	})
	for _, tc := range []struct {
		name, cn, path string
		write, want    bool
	}{
		{"above a fence", "a", "/shared", true, false},
		{"far above a fence", "a", "/", true, false},
		{"on the fence itself", "a", "/shared/ro", true, false},
		{"below the fence", "a", "/shared/ro/x", true, false},
		{"a sibling of the fence", "a", "/shared/rw", true, true},
		{"unrelated tree", "a", "/photos", true, true},
		{"a segment-wise lookalike is not below", "a", "/shared/ro2", true, true},
		{"ancestor of a deeper fence", "a", "/deep", true, false},
		{"reading is never fenced", "a", "/shared", false, true},
		{"rw below rw is fine", "b", "/open", true, true},
		{"read only grant cannot write at all", "c", "/x", true, false},
		{"no grant", "d", "/open", false, false},
	} {
		if got := p.AllowsTree(tc.cn, tc.path, tc.write); got != tc.want {
			t.Errorf("%s: AllowsTree(%s, %s, %v) = %v, want %v", tc.name, tc.cn, tc.path, tc.write, got, tc.want)
		}
	}
	if (*policy.Policy)(nil).AllowsTree("a", "/", false) {
		t.Error("a nil policy must deny")
	}
}
