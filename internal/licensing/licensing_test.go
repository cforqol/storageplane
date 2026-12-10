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
var skipRoot = map[string]bool{".git": true, ".serena": true, "tmp": true, "bin": true, "dist": true, "vendor": true, "node_modules": true, "certs": true}

// skipPath names generated directories by their path from the root.
var skipPath = map[string]bool{filepath.Join("deploy", "compose", "certs"): true}

// exemptExt and exemptName classify the files that carry no header: prose, data,
// generated or secret material, and dotfiles. A file that is neither source (it has
// a known comment syntax) nor listed here fails the walk, so a new file type must
// be classified before the build passes (QA-1.9).
var exemptExt = map[string]bool{
	".md": true, ".json": true, ".sum": true, ".mod": true, ".txt": true, ".conf": true,
	".gitignore": true, ".dockerignore": true, ".editorconfig": true, ".gitkeep": true,
	".env": true, ".local": true, // .envrc.local
	".pem": true, ".key": true, ".crt": true, ".p12": true, // key material and test certificates
	".out": true, ".test": true, // coverage profiles and test binaries (ignored by git)
}

var exemptName = map[string]bool{"LICENSE": true, "VERSION": true}

// commentPrefix is how a source file starts a comment line, or "" for a file
// that is not source. Go uses "//", everything else listed uses "#".
func commentPrefix(path string) string {
	base := filepath.Base(path)
	switch ext := filepath.Ext(path); {
	case ext == ".go":
		return "// "
	case ext == ".sh", ext == ".yaml", ext == ".yml", ext == ".toml", ext == ".mk",
		base == "Dockerfile", strings.HasPrefix(base, "Dockerfile."), base == "Makefile":
		return "# "
	}
	return ""
}

// exempt reports whether a file without a comment syntax is allowed to lack the header.
func exempt(path string) bool {
	return exemptName[filepath.Base(path)] || exemptExt[strings.ToLower(filepath.Ext(path))]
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

// walkSources checks every source file under root and returns how many it
// looked at, the paths, relative to root, that lack the header, and the paths of
// files that are neither source nor exempt (their type is not classified).
func walkSources(root string) (checked int, missing, unclassified []string, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
			if !exempt(path) {
				unclassified = append(unclassified, rel)
			}
			return nil
		}
		checked++
		ok, err := hasHeader(path)
		if err != nil {
			return err
		}
		if !ok {
			missing = append(missing, rel)
		}
		return nil
	})
	return checked, missing, unclassified, err
}

// Every source file carries the SPDX header (#36, #75); the build fails on a
// file without one.
func TestEverySourceFileHasTheLicenceHeader(t *testing.T) {
	checked, missing, unclassified, err := walkSources(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range missing {
		t.Errorf("%s lacks the header %q", rel, identifier)
	}
	for _, rel := range unclassified {
		t.Errorf("%s has a file type that is neither source nor exempt: add its comment syntax to commentPrefix or its type to the exempt lists", rel)
	}
	if checked < 60 {
		t.Errorf("only %d source files found: the walk is looking in the wrong place", checked)
	}
}

func writeFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A headerless file in a nested directory with a skip-listed name fails; the
// same directory at the root is skipped (#75).
func TestWalkerSkipsOnlyRootLevelDirectories(t *testing.T) {
	for _, name := range []string{"bin", "tmp", "dist", "vendor", "node_modules", "certs"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, filepath.Join(name, "x.go"), "package x\n")
			checked, missing, _, err := walkSources(root)
			if err != nil || checked != 0 || len(missing) != 0 {
				t.Fatalf("root-level %s was not skipped: %d checked, %v, %v", name, checked, missing, err)
			}
			nested := filepath.Join("internal", "foo", name, "x.go")
			writeFixture(t, root, nested, "package x\n")
			checked, missing, _, err = walkSources(root)
			if err != nil || checked != 1 || len(missing) != 1 || missing[0] != nested {
				t.Fatalf("nested %s was not checked: %d checked, %v, %v", name, checked, missing, err)
			}
		})
	}
}

// A new file of each covered type without the header fails through the walker,
// and passes once it has one (#75).
func TestWalkerFailsAHeaderlessFileOfEachType(t *testing.T) {
	files := map[string]string{
		"a.go":       "package x\n",
		"a.sh":       "#!" + "env bash\nset -e\n",
		"a.yaml":     "name: x\n",
		"a.yml":      "name: x\n",
		"Dockerfile": "FROM x\n",
		"Makefile":   "all:\n",
		"a.toml":     "x = 1\n",
		"rules.mk":   "all:\n",

		"Dockerfile.dev": "FROM x\n",
	}
	root := t.TempDir()
	for name, content := range files {
		writeFixture(t, root, filepath.Join("pkg", name), content)
	}
	checked, missing, _, err := walkSources(root)
	if err != nil || checked != len(files) || len(missing) != len(files) {
		t.Fatalf("%d checked, missing %v, %v; want all %d to fail", checked, missing, err, len(files))
	}
	for name := range files {
		writeFixture(t, root, filepath.Join("pkg", name), commentPrefix(name)+identifier+"\n")
	}
	if _, missing, _, err = walkSources(root); err != nil || len(missing) != 0 {
		t.Fatalf("headed files still fail: %v, %v", missing, err)
	}
}

// A tracked file of a type nobody classified fails the walk until its comment
// syntax or its exemption is added; exempt types and names pass (QA-1.9).
func TestWalkerFailsAnUnclassifiedFileType(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"README.md", "data.json", "go.sum", "go.mod", "notes.txt", "x.conf", ".gitignore", ".dockerignore",
		".editorconfig", ".gitkeep", ".envrc.local", "ca.pem", "client.key", "coverage.out", "LICENSE", "VERSION", "README.MD"} {
		writeFixture(t, root, filepath.Join("pkg", name), "x\n")
	}
	checked, missing, unclassified, err := walkSources(root)
	if err != nil || checked != 0 || len(missing) != 0 || len(unclassified) != 0 {
		t.Fatalf("exempt files were flagged: %d checked, %v, %v, %v", checked, missing, unclassified, err)
	}
	for _, name := range []string{"main.py", "style.css", "Taskfile", "NOTICE"} {
		writeFixture(t, root, filepath.Join("pkg", name), "x\n")
	}
	_, _, unclassified, err = walkSources(root)
	if err != nil || len(unclassified) != 4 {
		t.Fatalf("unclassified = %v, %v; want the 4 unknown files", unclassified, err)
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
