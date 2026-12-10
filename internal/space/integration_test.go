// SPDX-License-Identifier: AGPL-3.0-or-later

package space_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/space"
)

// The real rclone reports the free space of a local disk, and nothing for a
// backend without About (memory), which stays unknown and is logged.
func TestFreeAgainstRealRclone(t *testing.T) {
	itest.Require(t)
	bin := itest.RcloneBinary(t)

	cfg := filepath.Join(t.TempDir(), "empty.conf")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	a := space.NewAbout(space.Spec{Bin: bin, Remote: ":local:" + t.TempDir(), Config: cfg, Name: "local"}, nil, nil, logging.New(&buf, 0))
	free, ok := a.Free(context.Background())
	if !ok || free <= 0 {
		t.Fatalf("local disk: free %d, known %v, log %s", free, ok, buf.String())
	}

	mem := itest.Memory(t)
	buf.Reset()
	b := space.NewAbout(space.Spec{Bin: bin, Remote: mem.Remote, Config: mem.WriteConfig(t), Name: "mem"}, nil, nil, logging.New(&buf, 0))
	if free, ok := b.Free(context.Background()); ok {
		t.Errorf("a backend without About reported %d free", free)
	}
	if !bytes.Contains(buf.Bytes(), []byte("free space unknown")) {
		t.Errorf("no warning logged: %s", buf.String())
	}
}
