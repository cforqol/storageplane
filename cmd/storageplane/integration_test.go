// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/itest"
)

func remoteYAML(name string, f *itest.Front, grants ...string) string {
	u := f.Remote.Upstream
	s := fmt.Sprintf("  - name: %s\n    owner: team\n    upstream:\n      url: %s\n      ca: %s\n      cert: %s\n      key: %s\n"+
		"      rclone: {remote: \"local:data\"}\n", name, u.URL, u.CA, u.Cert, u.Key)
	if len(grants) > 0 {
		s += "    grants:\n"
		for _, g := range grants {
			s += "      - " + g + "\n"
		}
	}
	return s
}

// listing is the GET /r body for read-only remotes served without a feature
// report: every capability false.
func listing(names ...string) string {
	const zero = `{"writable":false,"can_move":false,"move_atomic":false,"can_mkdir":false,"has_dirs":false,"can_stream_put":false,"can_about":false}`
	items := make([]string, len(names))
	for i, n := range names {
		items[i] = `{"name":"` + n + `","capabilities":` + zero + `}`
	}
	return `{"remotes":[` + strings.Join(items, ",") + `]}`
}

func getBody(t *testing.T, url, cn string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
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
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

// The whole gateway (config, identity, grants, router) in front of two real
// rclone upstreams, no mocks: each caller sees only the remotes it holds a
// grant on, and cannot use the others.
func TestRemotesListingThroughARealRclone(t *testing.T) {
	itest.Require(t)
	alpha := itest.StartRclone(t, itest.LocalWebDAV(t))
	beta := itest.StartRclone(t, itest.LocalWebDAV(t))
	cfg := "remotes:\n" +
		remoteYAML("alpha", alpha, "{cn: device-1, prefix: /, mode: ro}", "{cn: both, prefix: /, mode: ro}") +
		remoteYAML("beta", beta, "{cn: device-2, prefix: /, mode: ro}", "{cn: both, prefix: /, mode: ro}") +
		remoteYAML("nogrants", beta)
	addr, stop := startRun(t, cfg, nil)
	base := "http://" + addr

	for _, tc := range []struct {
		name, cn string
		code     int
		body     string
	}{
		{"one grant", "device-1", http.StatusOK, listing("alpha")},
		{"other remote", "device-2", http.StatusOK, listing("beta")},
		{"both, sorted", "both", http.StatusOK, listing("alpha", "beta")},
		{"unknown CN", "stranger", http.StatusOK, `{"remotes":[]}`},
		{"no identity", "", http.StatusUnauthorized, `{"error":"unauthenticated","retryable":false}`},
	} {
		code, body := getBody(t, base+"/r", tc.cn)
		if code != tc.code || body != tc.body {
			t.Errorf("%s: %d %s, want %d %s", tc.name, code, body, tc.code, tc.body)
		}
	}

	// Listed means usable: the real upstream answers. Not listed means 403.
	if code, body := getBody(t, base+"/r/alpha/stat?path=/", "device-1"); code != http.StatusOK || !strings.Contains(body, `"type":"dir"`) {
		t.Errorf("granted remote: %d %s", code, body)
	}
	if code, _ := getBody(t, base+"/r/beta/stat?path=/", "device-1"); code != http.StatusForbidden {
		t.Errorf("remote without a grant: %d", code)
	}
	if code, _ := getBody(t, base+"/r/nogrants/stat?path=/", "both"); code != http.StatusForbidden {
		t.Errorf("remote with no grants at all: %d", code)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
