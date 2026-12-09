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

// skipDir names directories that hold no project source.
var skipDir = map[string]bool{".git": true, "tmp": true, "bin": true, "dist": true, "vendor": true, "node_modules": true, "certs": true}

// A header names the licence on a line of its own: the first line of a Go
// file, the first line after the shebang of a shell script.
func hasHeader(path string) (bool, error) {
	f, err := os.Open(path) //nolint:gosec // walks the repository's own files
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	prefix := "// "
	if strings.HasSuffix(path, ".sh") {
		prefix = "# "
	}
	for line := 0; sc.Scan() && line < 3; line++ {
		text := sc.Text()
		if line == 0 && strings.HasPrefix(text, "#!") {
			continue
		}
		return text == prefix+identifier, nil
	}
	return false, sc.Err()
}

// Every source file carries the SPDX header (#36); the build fails on a file
// without one.
func TestEverySourceFileHasTheLicenceHeader(t *testing.T) {
	root := filepath.Join("..", "..")
	checked := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir[d.Name()] && path != root {
				return fs.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); ext != ".go" && ext != ".sh" {
			return nil
		}
		checked++
		ok, err := hasHeader(path)
		if err != nil {
			return err
		}
		if !ok {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s lacks the header %q", rel, identifier)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 50 {
		t.Errorf("only %d source files found: the walk is looking in the wrong place", checked)
	}
}

func TestHasHeaderRecognisesGoAndShell(t *testing.T) {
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
}
