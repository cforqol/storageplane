// SPDX-License-Identifier: AGPL-3.0-or-later

package itest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The backends below need no tool beyond rclone itself: rclone serves the
// SFTP, FTP and HTTP test servers and provides the crypt and memory remotes.

func serveUserArgs(kind, dir, cfg, addr, user, pass string) []string {
	args := []string{"serve", kind, dir, "--config", cfg, "--addr", addr, "--user", user, "--pass", pass}
	if kind == "ftp" {
		args = append(args, "--public-ip", "127.0.0.1")
	}
	return args
}

func httpServeArgs(dir, cfg, addr string) []string {
	return []string{"serve", "http", dir, "--config", cfg, "--addr", addr}
}

func sftpSection(host string, port int, user, obscuredPass string) string {
	return fmt.Sprintf("[backend]\ntype = sftp\nhost = %s\nport = %d\nuser = %s\npass = %s\n", host, port, user, obscuredPass)
}

func ftpSection(host string, port int, user, obscuredPass string) string {
	return fmt.Sprintf("[backend]\ntype = ftp\nhost = %s\nport = %d\nuser = %s\npass = %s\n", host, port, user, obscuredPass)
}

func cryptSection(dir, obscuredPass string) string {
	return fmt.Sprintf("[backend]\ntype = crypt\nremote = %s\npassword = %s\nfilename_encryption = standard\n", dir, obscuredPass)
}

func httpSection(url string) string {
	return fmt.Sprintf("[backend]\ntype = http\nurl = %s\n", url)
}

func memorySection() string { return "[backend]\ntype = memory\n" }

func randomSecret(t testing.TB) string {
	t.Helper()
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw[:])
}

// obscure runs `rclone obscure` (password on stdin), as rclone configs need.
func obscure(t testing.TB, rc, home, secret string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rc, "obscure", "-") //nolint:gosec // operator-supplied rclone binary
	cmd.Env = isolatedEnv(home)
	cmd.Stdin = strings.NewReader(secret)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rclone obscure: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// dataDir creates the empty data directory and an empty rclone config.
func dataDir(t testing.TB) (home, data, cfg string) {
	t.Helper()
	home = t.TempDir()
	data = filepath.Join(home, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg = filepath.Join(home, "empty.conf")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return home, data, cfg
}

// serveLoopback starts an rclone server and waits for its port.
func serveLoopback(t testing.TB, name, rc, home string, args []string, addr string, secrets ...string) {
	t.Helper()
	p := startProc(t, name, rc, args, isolatedEnv(home))
	p.secrets = secrets
	if err := waitFor(20*time.Second, func() error {
		if p.exited() {
			return errExited
		}
		return waitTCP(addr)
	}); err != nil {
		t.Fatalf("%s not ready: %v\n%s", name, err, redact(p.out.String(), secrets...))
	}
}

// userServer starts `rclone serve sftp|ftp` with a random credential.
func userServer(t testing.TB, kind string) *Backend {
	t.Helper()
	rc := binary(t, "rclone", EnvRcloneBin)
	home, data, cfg := dataDir(t)
	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	user, pass := "it-user", randomSecret(t)
	serveLoopback(t, "rclone-"+kind, rc, home, serveUserArgs(kind, data, cfg, addr, user, pass), addr, pass)
	section := sftpSection
	if kind == "ftp" {
		section = ftpSection
	}
	return &Backend{
		Remote:  "backend:",
		Config:  section("127.0.0.1", port, user, obscure(t, rc, home, pass)),
		Dir:     data,
		secrets: []string{pass},
	}
}

// SFTP starts a throwaway `rclone serve sftp` over a temp directory.
func SFTP(t testing.TB) *Backend { return userServer(t, "sftp") }

// FTP starts a throwaway `rclone serve ftp` over a temp directory.
func FTP(t testing.TB) *Backend { return userServer(t, "ftp") }

// Crypt is an rclone crypt remote over a local directory (Dir holds the
// encrypted bytes). No server process is involved.
func Crypt(t testing.TB) *Backend {
	t.Helper()
	rc := binary(t, "rclone", EnvRcloneBin)
	home, data, _ := dataDir(t)
	pass := randomSecret(t)
	return &Backend{
		Remote:  "backend:",
		Config:  cryptSection(data, obscure(t, rc, home, pass)),
		Dir:     data,
		secrets: []string{pass},
	}
}

// Memory is rclone's in-memory remote, held by the front's own process.
func Memory(t testing.TB) *Backend {
	t.Helper()
	Require(t)
	return &Backend{Remote: "backend:", Config: memorySection()}
}

// ReadOnlyHTTP serves the given files (slash-separated relative paths) with
// `rclone serve http`; rclone's http remote has no write support.
func ReadOnlyHTTP(t testing.TB, files map[string]string) *Backend {
	t.Helper()
	rc := binary(t, "rclone", EnvRcloneBin)
	home, data, cfg := dataDir(t)
	for name, content := range files {
		path := filepath.Join(data, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	serveLoopback(t, "rclone-http", rc, home, httpServeArgs(data, cfg, addr), addr)
	return &Backend{Remote: "backend:", Config: httpSection("http://" + addr), Dir: data}
}
