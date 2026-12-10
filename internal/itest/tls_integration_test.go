// SPDX-License-Identifier: AGPL-3.0-or-later

package itest_test

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/itest"
)

// The mandatory profile sets --min-tls-version=tls1.2 (#84): a TLS 1.1 client is
// refused by the real upstream, while a TLS 1.2 client (the control) is served.
func TestUpstreamRefusesTLS11(t *testing.T) {
	itest.Require(t)
	f := itest.StartRclone(t, itest.LocalWebDAV(t))

	if err := f.Probe(t, f.CertDir); err != nil {
		t.Fatalf("control: a TLS 1.2 client must be served: %v", err)
	}

	d := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 3 * time.Second},
		// Deliberately weak client; only the protocol version is under test.
		Config: &tls.Config{ //nolint:gosec
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS10,
			MaxVersion:         tls.VersionTLS11,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", f.Addr)
	if err == nil {
		_ = conn.Close()
		t.Fatal("a TLS 1.1 client completed the handshake; rclone must set --min-tls-version=tls1.2")
	}
}
