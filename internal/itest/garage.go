// SPDX-License-Identifier: AGPL-3.0-or-later

package itest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	garageBucket  = "storageplane-it"
	garageKeyName = "storageplane-it-key"
)

// RequireGarage skips (or, in required mode, fails) unless Garage is available.
func RequireGarage(t testing.TB) {
	t.Helper()
	Require(t)
	binary(t, "garage", EnvGarageBin)
}

func garageConfig(metaDir, dataDir, secret string, rpcPort, apiPort int) string {
	return fmt.Sprintf(`metadata_dir = %q
data_dir = %q
db_engine = "sqlite"
replication_factor = 1
rpc_bind_addr = "127.0.0.1:%d"
rpc_public_addr = "127.0.0.1:%d"
rpc_secret = %q

[s3_api]
s3_region = "garage"
api_bind_addr = "127.0.0.1:%d"
`, metaDir, dataDir, rpcPort, rpcPort, secret, apiPort)
}

var (
	keyIDRe     = regexp.MustCompile(`(?m)^Key ID:\s*(\S+)`)
	keySecretRe = regexp.MustCompile(`(?m)^Secret key:\s*(\S+)`)
)

func parseGarageKey(out string) (id, secret string, err error) {
	i, s := keyIDRe.FindStringSubmatch(out), keySecretRe.FindStringSubmatch(out)
	if i == nil || s == nil {
		return "", "", errors.New("could not parse the key id and secret from garage output")
	}
	return i[1], s[1], nil
}

func s3Section(accessKey, secretKey string, port int) string {
	return fmt.Sprintf("[s3]\ntype = s3\nprovider = Other\naccess_key_id = %s\nsecret_access_key = %s\nendpoint = http://127.0.0.1:%d\nregion = garage\n",
		accessKey, secretKey, port)
}

// Garage starts a single-node Garage S3 server on loopback with a fresh bucket
// and key, and returns the backend for an rclone front. Credentials exist only
// in this instance and the test-local rclone config.
func Garage(t testing.TB) *Backend {
	t.Helper()
	RequireGarage(t)
	bin := binary(t, "garage", EnvGarageBin)
	dir := t.TempDir()
	meta, data := filepath.Join(dir, "meta"), filepath.Join(dir, "data")
	for _, d := range []string{meta, data} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rpcPort, apiPort := freePort(t), freePort(t)
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	rpcSecret := hex.EncodeToString(raw[:])
	cfg := filepath.Join(dir, "garage.toml")
	if err := os.WriteFile(cfg, []byte(garageConfig(meta, data, rpcSecret, rpcPort, apiPort)), 0o600); err != nil {
		t.Fatal(err)
	}

	p := startProc(t, "garage", bin, []string{"-c", cfg, "server"}, isolatedEnv(dir))
	p.secrets = []string{rpcSecret}

	// admin runs one garage CLI command against the running server.
	admin := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append([]string{"-c", cfg}, args...)...) //nolint:gosec // test harness runs the operator-supplied garage binary
		cmd.Env = isolatedEnv(dir)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	step := func(what string, args ...string) string {
		t.Helper()
		var out string
		err := waitFor(30*time.Second, func() error {
			if p.exited() {
				return errExited
			}
			var e error
			out, e = admin(args...)
			return e
		})
		if err != nil {
			t.Fatalf("garage %s: %v", what, err)
		}
		return out
	}

	nodeOut := step("node id", "node", "id", "-q")
	node, _, _ := strings.Cut(strings.TrimSpace(nodeOut), "@")
	step("layout assign", "layout", "assign", "-z", "dc1", "-c", "1G", node)
	step("layout apply", "layout", "apply", "--version", "1")
	if err := waitFor(30*time.Second, func() error { return waitTCP(fmt.Sprintf("127.0.0.1:%d", apiPort)) }); err != nil {
		t.Fatalf("garage s3 api not up: %v", err)
	}
	step("bucket create", "bucket", "create", garageBucket)
	keyOut := step("key create", "key", "create", garageKeyName)
	ak, sk, err := parseGarageKey(keyOut)
	if err != nil {
		t.Fatal(err)
	}
	p.secrets = append(p.secrets, ak, sk)
	step("bucket allow", "bucket", "allow", "--read", "--write", "--owner", garageBucket, "--key", garageKeyName)

	return &Backend{
		Remote:  "s3:" + garageBucket,
		Config:  s3Section(ak, sk, apiPort),
		secrets: []string{ak, sk, rpcSecret},
	}
}
