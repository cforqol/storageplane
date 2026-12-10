// SPDX-License-Identifier: AGPL-3.0-or-later

package licensing_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stalePhrases are passages removed once their features landed (#86). They must
// not come back in the README, the example config or the markdown under docs.
var stalePhrases = []string{
	"Gateway API (first slice)",
	"with #31, metrics",
	"the metrics endpoint\nitself is #31",
	"serves only GET /healthz",
	"serves only healthz",
	"Hot reload is not implemented",
	"arrives with #32",
	"arrives with #3",
	"Revisit trigger: milestone 0.5.0",
	"for milestones 0.1.0 to 0.3.0",
	"documented in the runbook before 1.0",
	"does not spawn rclone in M0 to M3",
}

func TestNoStaleDocPhrases(t *testing.T) {
	root := filepath.Join("..", "..")
	files := []string{filepath.Join(root, "README.md"), filepath.Join(root, "config.example.yaml")}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".md" {
			files = append(files, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, ph := range stalePhrases {
			if strings.Contains(string(b), ph) {
				t.Errorf("%s contains stale phrase %q", f, ph)
			}
		}
	}
}
