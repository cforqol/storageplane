// SPDX-License-Identifier: AGPL-3.0-or-later

package itest_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/testpki"
	"github.com/cforqol/storageplane/internal/upstream"
)

// roundTrip drives all seven client operations through the front.
func roundTrip(t *testing.T, c *upstream.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := c.Mkdir(ctx, "/docs"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := c.Put(ctx, "/docs/a b.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := c.Put(ctx, "/docs/stream.txt", strings.NewReader("chunked body"), -1); err != nil {
		t.Fatalf("put chunked: %v", err)
	}

	st, err := c.Stat(ctx, "/docs/a b.txt")
	if err != nil || st.IsDir || st.Size != 5 {
		t.Fatalf("stat = %+v, %v", st, err)
	}
	if d, err := c.Stat(ctx, "/docs"); err != nil || !d.IsDir {
		t.Fatalf("stat dir = %+v, %v", d, err)
	}
	list, err := c.List(ctx, "/docs")
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}

	obj, err := c.Get(ctx, "/docs/a b.txt", &upstream.ByteRange{Start: 1, End: 3})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	b, _ := io.ReadAll(obj.Body)
	_ = obj.Body.Close()
	if string(b) != "ell" || obj.Status != 206 {
		t.Fatalf("range get = %q status %d", b, obj.Status)
	}

	if err := c.Move(ctx, "/docs/a b.txt", "/docs/moved.txt", false); err != nil {
		t.Fatalf("move: %v", err)
	}
	if _, err := c.Stat(ctx, "/docs/a b.txt"); !errors.Is(err, upstream.ErrNotFound) {
		t.Fatalf("source still there: %v", err)
	}
	if err := c.Delete(ctx, "/docs/moved.txt"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := c.Stat(ctx, "/docs/moved.txt"); !errors.Is(err, upstream.ErrNotFound) {
		t.Fatalf("delete did not remove: %v", err)
	}
}

func TestFrontOverLocalWebDAV(t *testing.T) {
	itest.Require(t)
	b := itest.LocalWebDAV(t)
	f := itest.StartRclone(t, b)
	roundTrip(t, f.Client(t))

	// The write reaches the backend's directory, but only after rclone's VFS
	// write-back delay (5s by default) because of --vfs-cache-mode writes.
	deadline := time.Now().Add(20 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(b.Dir, "docs", "stream.txt"))
		if err == nil && string(data) == "chunked body" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend file = %q, %v", data, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestFrontOverGarageS3(t *testing.T) {
	itest.Require(t)
	itest.RequireGarage(t)
	f := itest.StartRclone(t, itest.Garage(t))
	roundTrip(t, f.Client(t))
}

func TestMutualTLSIsEnforced(t *testing.T) {
	itest.Require(t)
	f := itest.StartRclone(t, itest.LocalWebDAV(t))

	// Correct client certificate.
	if err := f.Client(t).Mkdir(context.Background(), "/ok"); err != nil {
		t.Fatalf("valid cert rejected: %v", err)
	}

	// No client certificate.
	if err := f.Probe(t, ""); err == nil {
		t.Error("a request without a client certificate succeeded")
	}
	// A client certificate from a different CA.
	other := t.TempDir()
	testpki.Write(t, other)
	if err := f.Probe(t, other); err == nil {
		t.Error("a certificate from another CA was accepted")
	}
}

func TestFrontsHaveTheirOwnCAAndPort(t *testing.T) {
	itest.Require(t)
	a := itest.StartRclone(t, itest.LocalWebDAV(t))
	b := itest.StartRclone(t, itest.LocalWebDAV(t))
	if a.Addr == b.Addr {
		t.Fatal("two fronts share an address")
	}
	// a's client certificate must not open b: a dedicated CA per remote.
	if err := b.Probe(t, a.CertDir); err == nil {
		t.Fatal("remote a's client certificate opened remote b")
	}
}

func TestParallelFrontsDoNotCollide(t *testing.T) {
	itest.Require(t)
	for _, name := range []string{"one", "two", "three"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := itest.StartRclone(t, itest.LocalWebDAV(t))
			if err := f.Client(t).Mkdir(context.Background(), "/p"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTeardownLeavesNothingBehind(t *testing.T) {
	itest.Require(t)
	var addr string
	var pid int
	var certDir string
	t.Run("session", func(t *testing.T) {
		f := itest.StartRclone(t, itest.LocalWebDAV(t))
		addr, pid, certDir = f.Addr, f.PID, f.CertDir
		if pid <= 0 {
			t.Fatal("no pid")
		}
	})
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("rclone pid %d is still alive after teardown", pid)
	}
	if conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", addr); err == nil {
		_ = conn.Close()
		t.Errorf("%s is still accepting connections", addr)
	}
	if _, err := os.Stat(certDir); err == nil {
		t.Errorf("%s was not removed", certDir)
	}
}
