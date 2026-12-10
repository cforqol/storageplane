// SPDX-License-Identifier: AGPL-3.0-or-later

package itest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/testpki"
	"github.com/cforqol/storageplane/internal/upstream"
)

// Backend is what an rclone front serves: a remote spec plus the rclone config
// that defines it.
type Backend struct {
	Remote  string // rclone remote spec, e.g. "backend:" or "s3:bucket"
	Config  string // rclone config file text
	Dir     string // data directory when the backend is local files, else empty
	secrets []string
}

// serveArgs is the mandatory rclone invocation profile (docs/rclone-capabilities.md):
// mTLS with a dedicated client CA, loopback only, no user, explicit config,
// no rc, and a write-through VFS cache so partial uploads are never visible.
func serveArgs(remote, cfg, addr, cert, key, clientCA, cacheDir string) []string {
	return []string{
		"serve", "webdav", remote,
		"--config", cfg,
		"--addr", addr,
		"--cert", cert,
		"--key", key,
		"--client-ca", clientCA,
		"--min-tls-version", "tls1.2",
		"--vfs-cache-mode", "writes",
		"--cache-dir", cacheDir,
	}
}

// backendArgs starts the plain loopback WebDAV server used as a backend.
func backendArgs(dir, cfg, addr string) []string {
	return []string{"serve", "webdav", dir, "--config", cfg, "--addr", addr}
}

// LocalWebDAV starts a plain rclone WebDAV server over a temporary directory.
// A front served over it exercises the "WebDAV backend" case.
func LocalWebDAV(t testing.TB) *Backend {
	t.Helper()
	rc := binary(t, "rclone", EnvRcloneBin)
	home := t.TempDir()
	data := filepath.Join(home, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "empty.conf")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	p := startProc(t, "rclone-backend", rc, backendArgs(data, cfg, addr), isolatedEnv(home))
	if err := waitFor(20*time.Second, func() error {
		if p.exited() {
			return errExited
		}
		return waitTCP(addr)
	}); err != nil {
		t.Fatalf("backend not ready: %v\n%s", err, p.out.String())
	}
	return &Backend{
		Remote: "backend:",
		Config: "[backend]\ntype = webdav\nurl = http://" + addr + "\nvendor = rclone\n",
		Dir:    data,
	}
}

// Front is a running `rclone serve webdav` with mutual TLS.
type Front struct {
	// Remote is ready to pass to upstream.New: URL, CA, client cert and key.
	Remote  config.Remote
	Addr    string
	PID     int
	CertDir string // CA, server and client material of this front only
}

// StartRclone starts an mTLS rclone front over the backend with a dedicated
// throwaway CA, and returns once a request with the client certificate works.
func StartRclone(t testing.TB, b *Backend) *Front {
	t.Helper()
	rc := binary(t, "rclone", EnvRcloneBin)
	dir := t.TempDir()
	certDir := filepath.Join(dir, "pki")
	if err := os.Mkdir(certDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testpki.New(t, certDir)
	cfg := filepath.Join(dir, "rclone.conf")
	if err := os.WriteFile(cfg, []byte(b.Config), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	args := serveArgs(b.Remote, cfg, addr,
		filepath.Join(certDir, "server.crt"), filepath.Join(certDir, "server.key"), filepath.Join(certDir, "ca.pem"),
		filepath.Join(dir, "cache"))
	p := startProc(t, "rclone", rc, args, isolatedEnv(dir))
	p.secrets = b.secrets

	f := &Front{
		Addr: addr, PID: p.pid(), CertDir: certDir,
		Remote: config.Remote{Name: "front", Upstream: config.Upstream{
			URL:  "https://" + addr,
			CA:   filepath.Join(certDir, "ca.pem"),
			Cert: filepath.Join(certDir, "client.crt"),
			Key:  filepath.Join(certDir, "client.key"),
		}},
	}
	c, err := upstream.New(f.Remote)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := waitFor(30*time.Second, func() error {
		if p.exited() {
			return errExited
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := c.Stat(ctx, "/")
		return err
	}); err != nil {
		t.Fatalf("rclone front not ready: %v", err)
	}
	return f
}

// FreeAddr returns a loopback address with a currently free port.
func FreeAddr(t testing.TB) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", freePort(t))
}

// StartRcloneAt starts an mTLS rclone front over the backend on addr with the
// given server certificate, key and client CA file, and returns once it accepts
// connections. The returned stop function ends it (also done on cleanup), so a
// test can restart a front on the same address with other certificates.
func StartRcloneAt(t testing.TB, b *Backend, addr, cert, key, clientCA string) (stop func()) {
	t.Helper()
	rc := binary(t, "rclone", EnvRcloneBin)
	dir := t.TempDir()
	args := serveArgs(b.Remote, b.WriteConfig(t), addr, cert, key, clientCA, filepath.Join(dir, "cache"))
	p := startProc(t, "rclone", rc, args, isolatedEnv(dir))
	p.secrets = b.secrets
	if err := waitFor(30*time.Second, func() error {
		if p.exited() {
			return errExited
		}
		return waitTCP(addr)
	}); err != nil {
		t.Fatalf("rclone front not ready: %v\n%s", err, p.out.String())
	}
	return p.stop
}

// Client returns an upstream client authenticated with this front's client
// certificate. It is closed on cleanup.
func (f *Front) Client(t testing.TB, opts ...upstream.Option) *upstream.Client {
	t.Helper()
	c, err := upstream.New(f.Remote, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// Probe sends one PROPFIND to the front, trusting only the front's CA. The
// client certificate comes from certDir (client.crt, client.key); an empty
// certDir sends none. It returns nil only for a 207 answer.
func (f *Front) Probe(t testing.TB, certDir string) error {
	t.Helper()
	caPEM, err := os.ReadFile(f.Remote.Upstream.CA)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if certDir != "" {
		pair, err := tls.LoadX509KeyPair(filepath.Join(certDir, "client.crt"), filepath.Join(certDir, "client.key"))
		if err != nil {
			t.Fatal(err)
		}
		tlsCfg.Certificates = []tls.Certificate{pair}
	}
	hc := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg, DisableKeepAlives: true, DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext},
	}
	defer hc.CloseIdleConnections()
	req, err := http.NewRequestWithContext(context.Background(), "PROPFIND", "https://"+f.Addr+"/", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Depth", "0")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMultiStatus {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// RcloneBinary returns the rclone executable the harness uses, skipping or
// failing the test per the gating mode when there is none.
func RcloneBinary(t testing.TB) string {
	t.Helper()
	return binary(t, "rclone", EnvRcloneBin)
}

// WriteConfig stores the backend's rclone config in a fresh file and returns
// its path.
func (b *Backend) WriteConfig(t testing.TB) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rclone.conf")
	if err := os.WriteFile(path, []byte(b.Config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
