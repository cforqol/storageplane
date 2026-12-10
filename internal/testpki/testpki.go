// SPDX-License-Identifier: AGPL-3.0-or-later

// Package testpki generates throwaway TLS material for tests. Nothing it
// produces is ever committed or reused outside the given directory.
package testpki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Material is one throwaway CA with a server certificate for 127.0.0.1.
type Material struct {
	// Server is a server certificate signed by the CA, valid for 127.0.0.1.
	Server tls.Certificate
	// CAPool trusts the CA, for servers that verify client certificates.
	CAPool *x509.CertPool
}

// New creates a throwaway CA in dir (ca.pem) with a client cert/key
// (client.crt, client.key) and a server cert/key for 127.0.0.1 (server.crt,
// server.key), and returns the server certificate for in-process servers.
func New(t testing.TB, dir string) *Material {
	t.Helper()
	caKey := genKey(t)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER := issue(t, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	cliKey := genKey(t)
	cliDER := issue(t, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "gateway"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, caCert, &cliKey.PublicKey, caKey)

	srvKey := genKey(t)
	srvDER := issue(t, &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "upstream"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}, caCert, &srvKey.PublicKey, caKey)

	writePEM(t, dir, "ca.pem", "CERTIFICATE", caDER)
	writePEM(t, dir, "client.crt", "CERTIFICATE", cliDER)
	writePEM(t, dir, "client.key", "EC PRIVATE KEY", marshalKey(t, cliKey))
	writePEM(t, dir, "server.crt", "CERTIFICATE", srvDER)
	writePEM(t, dir, "server.key", "EC PRIVATE KEY", marshalKey(t, srvKey))

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return &Material{
		Server: tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey},
		CAPool: pool,
	}
}

// Write creates a throwaway CA and a matching client cert/key in dir, plus a
// key that does not match the cert (other.key) and a non-PEM file (garbage.pem).
func Write(t testing.TB, dir string) {
	t.Helper()
	New(t, dir)
	writePEM(t, dir, "other.key", "EC PRIVATE KEY", marshalKey(t, genKey(t)))
	if err := os.WriteFile(filepath.Join(dir, "garbage.pem"), []byte("not pem"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func genKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func marshalKey(t testing.TB, k *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func issue(t testing.TB, tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, signer *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func writePEM(t testing.TB, dir, name, typ string, der []byte) {
	t.Helper()
	b := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}
