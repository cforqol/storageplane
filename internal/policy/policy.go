// SPDX-License-Identifier: AGPL-3.0-or-later

package policy

import (
	"sort"
	"strings"
)

// Grant gives one CN access to a prefix. Write false means read only.
type Grant struct {
	CN     string
	Prefix string
	Write  bool
}

// Policy is the immutable grant set of one remote. A nil *Policy denies all.
type Policy struct {
	byCN map[string][]Grant // each slice ordered longest prefix first
}

// New builds a policy from grants. The input is copied.
func New(grants []Grant) *Policy {
	p := &Policy{byCN: map[string][]Grant{}}
	for _, g := range grants {
		p.byCN[g.CN] = append(p.byCN[g.CN], g)
	}
	for _, gs := range p.byCN {
		sort.SliceStable(gs, func(i, j int) bool { return len(gs[i].Prefix) > len(gs[j].Prefix) })
	}
	return p
}

// Allows reports whether cn may read, or write when write is true, the path.
// The longest grant containing the path decides; with none, the answer is no.
func (p *Policy) Allows(cn, path string, write bool) bool {
	if p == nil {
		return false
	}
	for _, g := range p.byCN[cn] {
		if Within(g.Prefix, path) {
			return !write || g.Write
		}
	}
	return false
}

// AllowsTree reports whether cn may act on path and on everything below it. A
// directory operation (remove, move) reaches the whole subtree, so for a write
// every grant of cn that lies below path must allow writing too: a narrower
// read-only grant fences its part off from a wider read-write one. Reading is
// never fenced.
func (p *Policy) AllowsTree(cn, path string, write bool) bool {
	if !p.Allows(cn, path, write) {
		return false
	}
	if !write {
		return true
	}
	for _, g := range p.byCN[cn] {
		if !g.Write && g.Prefix != path && Within(path, g.Prefix) {
			return false
		}
	}
	return true
}

// Has reports whether cn holds at least one grant, which is what makes the
// remote visible to it.
func (p *Policy) Has(cn string) bool {
	return p != nil && len(p.byCN[cn]) > 0
}

// Within reports whether p is prefix or lies below it, comparing whole
// segments: "/ab" is not within "/a".
func Within(prefix, p string) bool {
	if prefix == "/" {
		return true
	}
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}
