// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cforqol/storageplane/internal/testpki"
)

// The upstream CA rotation through the gateway's own reload path (QA-1.8): upstream.ca
// names a PEM bundle of the old and the new CA, a reload applies it, and requests
// work again once the upstream serves a certificate of the new CA. The real
// rclone version of the four steps is internal/itest/rotation_integration_test.go.
func TestReloadAppliesAnUpstreamCABundleDuringRotation(t *testing.T) {
	root := t.TempDir()
	oldDir, newDir := filepath.Join(root, "old"), filepath.Join(root, "new")
	var certs [2]*tls.Certificate
	for i, d := range []string{oldDir, newDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		certs[i] = &testpki.New(t, d).Server
	}
	oldCA, err := os.ReadFile(filepath.Join(oldDir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	newCA, err := os.ReadFile(filepath.Join(newDir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "bundle.pem")
	if err := os.WriteFile(bundle, append(append([]byte{}, oldCA...), newCA...), 0o600); err != nil {
		t.Fatal(err)
	}

	var current atomic.Pointer[tls.Certificate]
	current.Store(certs[0])
	var hits atomic.Int32
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	up.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		// httptest adds its own certificate, which wins over GetCertificate when
		// the client dials an IP (no server name), so pick it per connection.
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*current.Load()}}, nil
		},
	}
	up.StartTLS()
	defer up.Close()

	withUpstream := func(ca string) string {
		cfg := strings.Replace(writableConfig(), "127.0.0.1:1", strings.TrimPrefix(up.URL, "https://"), 1)
		return strings.Replace(cfg, "ca: ca.pem", "ca: "+ca, 1)
	}
	oldOnly := filepath.Join(oldDir, "ca.pem")
	rig := startReloadable(t, withUpstream(oldOnly))
	// reaches reports whether a request through the gateway got to the upstream.
	reaches := func() bool {
		before := hits.Load()
		got := rig.statOf(t, "files")
		return got != http.StatusBadGateway && hits.Load() > before
	}
	// A connection the test just closed can fail the first request on a stale
	// pooled socket, so a positive check gets a few tries; a refusal is not retried.
	reachesSoon := func() bool {
		for range 3 {
			if reaches() {
				return true
			}
		}
		return false
	}

	if !reachesSoon() {
		t.Fatal("before the rotation: the request did not reach the upstream")
	}
	// Step 2 of the runbook: the upstream now serves a certificate of the new CA.
	current.Store(certs[1])
	up.CloseClientConnections()
	if reaches() {
		t.Fatal("the gateway trusting only the old CA accepted the new certificate")
	}
	// Step 1 as a reload: the bundle of both CAs is applied through the reload path.
	if !rig.reload(t, withUpstream(bundle)) {
		t.Fatalf("reload with the CA bundle failed: %s", rig.logs)
	}
	if !reachesSoon() {
		t.Errorf("after the reload with the bundle the request still does not reach the upstream: %s", rig.logs)
	}
	// The bundle also covers the way back, before the old CA is dropped.
	current.Store(certs[0])
	up.CloseClientConnections()
	if !reachesSoon() {
		t.Error("the bundle no longer trusts the old CA")
	}
	// Step 4: the new CA alone, once the upstream has moved.
	current.Store(certs[1])
	up.CloseClientConnections()
	if !rig.reload(t, withUpstream(filepath.Join(newDir, "ca.pem"))) {
		t.Fatalf("reload with the new CA failed: %s", rig.logs)
	}
	if !reachesSoon() {
		t.Error("after dropping the old CA the request does not reach the upstream")
	}
	_ = rig.stop()
}
