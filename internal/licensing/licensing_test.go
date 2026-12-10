// SPDX-License-Identifier: AGPL-3.0-or-later

package licensing_test

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const identifier = "SPDX-License-Identifier: AGPL-3.0-or-later"

// skipRoot names top-level directories that hold no project source (build
// output, scratch space, the VCS). Only the repository root is skipped this way:
// a directory of the same name deeper down is checked like any other.
var skipRoot = map[string]bool{".git": true, ".serena": true, "tmp": true, "bin": true, "dist": true, "vendor": true, "node_modules": true}

// skipPath names generated directories by their path from the root.
var skipPath = map[string]bool{filepath.Join("deploy", "compose", "certs"): true}

// commentPrefix is how a source file starts a comment line, or "" for a file
// that is not source. Go uses "//", everything else listed uses "#".
func commentPrefix(path string) string {
	base := filepath.Base(path)
	switch {
	case filepath.Ext(path) == ".go":
		return "// "
	case filepath.Ext(path) == ".sh", filepath.Ext(path) == ".yaml", filepath.Ext(path) == ".yml", base == "Dockerfile", base == "Makefile":
		return "# "
	}
	return ""
}

// hasHeader reports whether the licence line comes first: the first line of the
// file, or the first after a shebang or a Dockerfile "# syntax=" directive, which
// must stay on line one.
func hasHeader(path string) (bool, error) {
	f, err := os.Open(path) //nolint:gosec // walks the repository's own files
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	prefix := commentPrefix(path)
	for line := 0; sc.Scan(); line++ {
		text := sc.Text()
		if line == 0 && (strings.HasPrefix(text, "#!") || strings.HasPrefix(text, "# syntax=")) {
			continue
		}
		return text == prefix+identifier, nil
	}
	return false, sc.Err()
}

// Every source file carries the SPDX header (#36, #75); the build fails on a
// file without one.
func TestEverySourceFileHasTheLicenceHeader(t *testing.T) {
	root := filepath.Join("..", "..")
	checked := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if (filepath.Dir(rel) == "." && skipRoot[d.Name()]) || skipPath[rel] {
				return fs.SkipDir
			}
			return nil
		}
		if commentPrefix(path) == "" {
			return nil
		}
		checked++
		ok, err := hasHeader(path)
		if err != nil {
			return err
		}
		if !ok {
			t.Errorf("%s lacks the header %q", rel, identifier)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 60 {
		t.Errorf("only %d source files found: the walk is looking in the wrong place", checked)
	}
}

func TestHasHeaderRecognisesEachKind(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]struct {
		content string
		want    bool
	}{
		"ok.go":         {"// " + identifier + "\n\npackage x\n", true},
		"missing.go":    {"package x\n", false},
		"late.go":       {"package x\n// " + identifier + "\n", false},
		"wrong.go":      {"// SPDX-License-Identifier: MIT\npackage x\n", false},
		"ok.sh":         {"#!/usr/bin/env bash\n# " + identifier + "\nset -e\n", true},
		"missing.sh":    {"#!/usr/bin/env bash\nset -e\n", false},
		"no-shebang.sh": {"# " + identifier + "\n", true},
		"empty.go":      {"", false},
		"ok.yaml":       {"# " + identifier + "\nname: x\n", true},
		"missing.yml":   {"name: x\n", false},
		"slashes.yaml":  {"// " + identifier + "\nname: x\n", false},
		"Makefile":      {"# " + identifier + "\nall:\n", true},
		"Dockerfile":    {"# syntax=docker/dockerfile:1\n# " + identifier + "\nFROM x\n", true},
	}
	for name, tc := range cases {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := hasHeader(p)
		if err != nil || got != tc.want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, tc.want)
		}
	}
	// A Dockerfile whose first line is not the syntax directive must carry the
	// header on line one.
	p := filepath.Join(dir, "other", "Dockerfile")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("FROM x\n# "+identifier+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := hasHeader(p); got {
		t.Error("a header after the first instruction was accepted")
	}
}

// The skip list applies to the repository root only: a "bin" or "tmp" directory
// lower down is source like any other.
func TestOnlyRootLevelDirectoriesAreSkipped(t *testing.T) {
	if !skipRoot["bin"] || !skipRoot["tmp"] || !skipRoot[".git"] {
		t.Fatal("the root skip list lost an entry")
	}
	if skipPath[filepath.Join("internal", "bin")] {
		t.Error("a nested bin directory is skipped")
	}
}
