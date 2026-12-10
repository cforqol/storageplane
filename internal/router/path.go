// SPDX-License-Identifier: AGPL-3.0-or-later

package router

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cforqol/storageplane/internal/policy"
	"github.com/cforqol/storageplane/internal/upstream"
)

// rcloneLinkSuffix is what rclone's --links turns into a real symlink; the
// profile forbids that flag, and the gateway refuses the name as well.
const rcloneLinkSuffix = ".rclonelink"

// ErrInvalidPath is wrapped by every ValidatePath failure.
var ErrInvalidPath = errors.New("invalid path")

func badPath(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidPath, fmt.Sprintf(format, args...))
}

// ValidatePath is the single gate every object path passes before it reaches a
// backend. The query string has already been decoded exactly once, so "%252e"
// arrives as the literal name "%2e".
//
// A path is accepted only if it is already in its one canonical form, so
// nothing is rewritten and two different strings are never folded together
// (NFC and NFD spellings stay distinct). It must:
//   - start with "/" and have no empty, "." or ".." segment, no trailing "/"
//     (except the root itself), so "//host/x" cannot be read as a host form;
//   - be valid UTF-8 with no control character and no backslash;
//   - contain no bidirectional control (U+200E, U+200F, U+061C, U+202A..202E,
//     U+2066..2069), which can disguise a name;
//   - be at most maxPath bytes, with every segment at most maxName bytes;
//   - have no segment starting with the gateway's reserved write-probe prefix
//     (upstream.ProbePrefix), and no final segment ending in ".rclonelink".
//
// A limit of 0 means unlimited.
func ValidatePath(p string, maxPath, maxName int) error {
	if p == "" || p[0] != '/' {
		return badPath("must start with /")
	}
	if !utf8.ValidString(p) {
		return badPath("not valid UTF-8")
	}
	if maxPath > 0 && len(p) > maxPath {
		return badPath("longer than %d bytes", maxPath)
	}
	for _, r := range p {
		switch {
		case unicode.IsControl(r):
			return badPath("control character")
		case r == '\\':
			return badPath("backslash")
		case isBidi(r):
			return badPath("bidirectional control character")
		}
	}
	if p == "/" {
		return nil
	}
	for _, seg := range strings.Split(p[1:], "/") {
		switch {
		case seg == "":
			return badPath("empty segment or trailing slash")
		case seg == "." || seg == "..":
			return badPath("dot segment")
		case maxName > 0 && len(seg) > maxName:
			return badPath("name longer than %d bytes", maxName)
		case strings.HasPrefix(seg, upstream.ProbePrefix):
			return badPath("reserved name")
		}
	}
	if strings.HasSuffix(p, rcloneLinkSuffix) {
		return badPath("reserved suffix")
	}
	return nil
}

func isBidi(r rune) bool {
	switch {
	case r == 0x200e, r == 0x200f, r == 0x061c:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// Within reports whether p is prefix or lies below it, comparing whole
// segments: "/ab" is not within "/a". Both arguments must already have passed
// ValidatePath; the comparison is exact, byte for byte.
func Within(prefix, p string) bool { return policy.Within(prefix, p) }
