// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/upstream"
)

// fixedIdentityHashes returns the cn_hash of every "identity fixed" record in the log.
func fixedIdentityHashes(t *testing.T, logs string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, `"identity fixed"`) {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		h, _ := rec["cn_hash"].(string)
		out = append(out, h)
	}
	return out
}

// namesAs lists the remotes the caller sees on GET /r, with a forged identity
// header when cn is not empty.
func (r *reloadRig) namesAs(t *testing.T, cn string) []string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+r.addr+"/r", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cn != "" {
		req.Header.Set("X-Client-CN", cn)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Remotes []struct {
			Name string `json:"name"`
		} `json:"remotes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, rm := range body.Remotes {
		out = append(out, rm.Name)
	}
	return out
}

// A real dev-mode reload (the SIGHUP path of run) keeps the DevGuard on the client
// listener and the fixed dev identity: the same principal serves requests before
// and after, whatever a forged header says (#94).
func TestDevModeReloadKeepsTheGuardAndTheFixedIdentity(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	rig := startReloadable(t, writableConfig(), "-dev", "-dev-identity", "device-1", "-log-level", "debug")
	_, port, _ := net.SplitHostPort(rig.addr)
	base := "http://" + rig.addr

	// Without a header the fixed identity (device-1, which holds the grant) lists the remote.
	if got := rig.namesAs(t, ""); !slices.Equal(got, []string{"files"}) {
		t.Fatalf("before: %v", got)
	}
	before := fixedIdentityHashes(t, rig.logs.String())
	if len(before) == 0 {
		t.Fatalf("no fixed identity record before the reload: %s", rig.logs)
	}

	if !rig.reload(t, strings.Replace(writableConfig(), "name: files", "name: other", 1)) {
		t.Fatalf("reload failed: %s", rig.logs)
	}

	// The reload took effect, and the same identity still serves, a forged header changing nothing.
	for _, cn := range []string{"", "stranger"} {
		if got := rig.namesAs(t, cn); !slices.Equal(got, []string{"other"}) {
			t.Errorf("after, header %q: %v", cn, got)
		}
	}
	after := fixedIdentityHashes(t, rig.logs.String())
	if len(after) <= len(before) {
		t.Fatalf("no fixed identity record after the reload: %s", rig.logs)
	}
	for _, h := range after {
		if h != identity.Hash("device-1") {
			t.Errorf("principal hash %q, want the hash of device-1", h)
		}
	}

	// The guard is still in front of every route.
	for _, path := range []string{"/healthz", "/r", "/r/other/stat?path=/x"} {
		if code, _ := hostOrigin(t, base+path, "evil.example:"+port, ""); code != http.StatusForbidden {
			t.Errorf("foreign host on %s after the reload = %d, want 403", path, code)
		}
		if code, _ := hostOrigin(t, base+path, "", "http://attacker.test"); code != http.StatusForbidden {
			t.Errorf("origin on %s after the reload = %d, want 403", path, code)
		}
	}
	if code, _ := hostOrigin(t, base+"/healthz", "localhost:"+port, ""); code != http.StatusOK {
		t.Errorf("loopback host after the reload = %d, want 200", code)
	}
	if err := rig.stop(); err != nil {
		t.Fatal(err)
	}
}
