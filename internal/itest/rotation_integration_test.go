// SPDX-License-Identifier: AGPL-3.0-or-later

package itest_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/testpki"
	"github.com/cforqol/storageplane/internal/upstream"
)

// The four-step rotation of docs/runbooks/revocation.md against a real rclone:
// requests succeed before, between and after the steps because upstream.ca and
// --client-ca carry a PEM bundle of the old and the new CA, and only step 4
// stops rclone accepting the old gateway certificate.
func TestUpstreamCARotationKeepsRequestsWorking(t *testing.T) {
	itest.Require(t)
	b := itest.LocalWebDAV(t)

	root := t.TempDir()
	oldDir, newDir := filepath.Join(root, "old"), filepath.Join(root, "new")
	for _, d := range []string{oldDir, newDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		testpki.New(t, d)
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

	addr := itest.FreeAddr(t)
	// gateway is the upstream settings of one remote after a reload.
	gateway := func(ca, certDir string) config.Remote {
		return config.Remote{Name: "front", Upstream: config.Upstream{
			URL:  "https://" + addr,
			CA:   ca,
			Cert: filepath.Join(certDir, "client.crt"),
			Key:  filepath.Join(certDir, "client.key"),
		}}
	}
	n := 0
	// try builds a client the way a reload does and makes one write through it.
	try := func(r config.Remote) error {
		c, err := upstream.New(r)
		if err != nil {
			return err
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		n++
		return c.Mkdir(ctx, fmt.Sprintf("/rot-%d", n))
	}
	works := func(step string, r config.Remote) {
		t.Helper()
		if err := try(r); err != nil {
			t.Errorf("%s: request failed: %v", step, err)
		}
	}
	fails := func(step string, r config.Remote) {
		t.Helper()
		if err := try(r); err == nil {
			t.Errorf("%s: request succeeded, want a TLS failure", step)
		}
	}

	oldCert, newCert := filepath.Join(oldDir, "server.crt"), filepath.Join(newDir, "server.crt")
	oldKey, newKey := filepath.Join(oldDir, "server.key"), filepath.Join(newDir, "server.key")
	oldCAFile := filepath.Join(oldDir, "ca.pem")
	newCAFile := filepath.Join(newDir, "ca.pem")

	// Before: everything on the old CA.
	stop := itest.StartRcloneAt(t, b, addr, oldCert, oldKey, oldCAFile)
	works("before", gateway(oldCAFile, oldDir))

	// Step 1: the gateway trusts old and new CA (reload).
	works("step 1", gateway(bundle, oldDir))

	// Step 2: rclone serves the new certificate and accepts both client CAs.
	stop()
	stop = itest.StartRcloneAt(t, b, addr, newCert, newKey, bundle)
	works("between 2 and 3", gateway(bundle, oldDir))
	// Switching rclone before step 1 is the outage the order avoids.
	fails("old CA only after step 2", gateway(oldCAFile, oldDir))

	// Step 3: the gateway switches to the new client certificate and key.
	works("step 3", gateway(bundle, newDir))
	works("step 3, new CA only", gateway(newCAFile, newDir))
	// Steps 1 to 3 revoke nothing: the old gateway certificate still works.
	works("old certificate before step 4", gateway(bundle, oldDir))

	// Step 4: rclone drops the old CA.
	stop()
	_ = itest.StartRcloneAt(t, b, addr, newCert, newKey, newCAFile)
	works("after step 4", gateway(newCAFile, newDir))
	works("after step 4, bundle", gateway(bundle, newDir))
	fails("old certificate after step 4", gateway(bundle, oldDir))
}
