// SPDX-License-Identifier: AGPL-3.0-or-later

package itest_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/itest"
)

// One round trip through every writable backend behind the same mTLS front.
func TestFrontOverEveryWritableBackend(t *testing.T) {
	itest.Require(t)
	backends := map[string]func(testing.TB) *itest.Backend{
		"sftp":   itest.SFTP,
		"ftp":    itest.FTP,
		"crypt":  itest.Crypt,
		"memory": itest.Memory,
	}
	for name, start := range backends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			roundTrip(t, itest.StartRclone(t, start(t)).Client(t))
		})
	}
}

func TestCryptBackendReallyEncrypts(t *testing.T) {
	itest.Require(t)
	b := itest.Crypt(t)
	f := itest.StartRclone(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := f.Client(t).Put(ctx, "/secret-name.txt", strings.NewReader("plaintext-marker"), 16); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, err := os.ReadDir(b.Dir)
		if err == nil && len(entries) > 0 {
			for _, e := range entries {
				if strings.Contains(e.Name(), "secret-name") {
					t.Fatalf("file name stored in clear: %s", e.Name())
				}
				raw, _ := os.ReadFile(filepath.Join(b.Dir, e.Name()))
				if strings.Contains(string(raw), "plaintext-marker") {
					t.Fatal("content stored in clear")
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing reached the crypt directory: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestReadOnlyHTTPServesButRefusesWrites(t *testing.T) {
	itest.Require(t)
	b := itest.ReadOnlyHTTP(t, map[string]string{"pub/readme.txt": "read me"})
	c := itest.StartRclone(t, b).Client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	obj, err := c.Get(ctx, "/pub/readme.txt", nil)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	body, _ := io.ReadAll(obj.Body)
	_ = obj.Body.Close()
	if string(body) != "read me" {
		t.Fatalf("body = %q", body)
	}
	if list, err := c.List(ctx, "/pub"); err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	// Finding: with --vfs-cache-mode writes rclone ACCEPTS a PUT on a read-only
	// backend (the upload fails later, during write-back), so the status of a
	// PUT proves nothing about writability. The data must never reach the
	// backend, which is why read_only is a configured ceiling and writability
	// is probed by reading back after the write-back delay.
	if err := c.Put(ctx, "/pub/new.txt", strings.NewReader("x"), 1); err != nil {
		t.Logf("put refused immediately: %v", err)
	}
	time.Sleep(8 * time.Second) // past the 5 s write-back delay
	if _, err := os.Stat(filepath.Join(b.Dir, "pub", "new.txt")); err == nil {
		t.Error("a write reached the backend directory")
	}
	if err := c.Mkdir(ctx, "/newdir"); err == nil {
		t.Error("mkdir succeeded on a read-only backend")
	}
	if err := c.Delete(ctx, "/pub/readme.txt"); err == nil {
		t.Error("delete succeeded on a read-only backend")
	}
	if err := c.Move(ctx, "/pub/readme.txt", "/pub/other.txt", false); err == nil {
		t.Error("move succeeded on a read-only backend")
	}
	if _, err := c.Stat(ctx, "/pub/readme.txt"); err != nil {
		t.Errorf("the file must still be there: %v", err)
	}
}
