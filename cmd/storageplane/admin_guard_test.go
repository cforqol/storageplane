// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"net"
	"net/http"
	"strings"
	"testing"
)

func adminConfig(admin string) string {
	return "listeners:\n  admin: " + admin + "\n" + strings.Replace(testRemotes, "9001", "1", 1)
}

// In dev mode the admin listener has the client listener's guard: a loopback Host
// without an Origin is served, a foreign Host or any Origin is refused with the
// same 403 (#95).
func TestRunDevModeGuardsTheAdminListener(t *testing.T) {
	admin := freeAddr(t)
	_, port, _ := net.SplitHostPort(admin)
	_, stop := startDev(t, adminConfig(admin), &lockedBuffer{})
	for _, path := range []string{"/healthz", "/metrics"} {
		for _, host := range []string{"", "localhost:" + port, "[::1]:" + port} {
			if code, body := hostOrigin(t, "http://"+admin+path, host, ""); code != http.StatusOK {
				t.Errorf("host %q %s = %d %s, want 200", host, path, code, body)
			}
		}
		for name, hdr := range map[string][2]string{
			"foreign host": {"evil.example:" + port, ""},
			"origin":       {"", "http://attacker.test"},
			"both":         {"evil.example", "http://attacker.test"},
		} {
			code, body := hostOrigin(t, "http://"+admin+path, hdr[0], hdr[1])
			if code != http.StatusForbidden || !strings.Contains(body, `"retryable":false`) {
				t.Errorf("%s %s = %d %s, want 403", name, path, code, body)
			}
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// Outside dev mode the admin listener is unchanged: the Host and Origin of a
// request are not looked at (#95).
func TestRunNonDevModeAdminListenerIsUnguarded(t *testing.T) {
	admin := freeAddr(t)
	_, stop := startRun(t, adminConfig(admin), nil)
	for _, path := range []string{"/healthz", "/metrics"} {
		if code, body := hostOrigin(t, "http://"+admin+path, "evil.example", "http://attacker.test"); code != http.StatusOK {
			t.Errorf("%s = %d %s, want 200", path, code, body)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
