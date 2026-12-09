// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func fetchWith(t *testing.T, url string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// The metrics are on the admin listener, readable without identity, count the
// requests of the client listener, and are not on the client listener (#31).
func TestRunServesMetricsOnTheAdminListenerOnly(t *testing.T) {
	admin := freeAddr(t)
	cfg := "listeners:\n  admin: " + admin + "\n" + strings.Replace(testRemotes, "9001", "1", 1)
	addr, stop := startRun(t, cfg, nil)
	idHdr := map[string]string{"X-Client-CN": "device-1"}
	if got, _, _ := fetchWith(t, "http://"+addr+"/r/files/stat?path=/x", idHdr); got != http.StatusBadGateway {
		t.Fatalf("client request = %d", got)
	}
	code, body, hdr := fetchWith(t, "http://"+admin+"/metrics", nil)
	if code != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("admin metrics: %d %q", code, hdr.Get("Content-Type"))
	}
	for _, want := range []string{
		`storageplane_requests_total{remote="files",op="stat",code="502"} 1`,
		`storageplane_request_duration_seconds_count{remote="files",op="stat"} 1`,
		"storageplane_build_info{version=",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	for _, leak := range []string{"/x", "device-1"} {
		if strings.Contains(body, leak) {
			t.Errorf("%q leaked into the metrics", leak)
		}
	}
	if got, _, _ := fetchWith(t, "http://"+addr+"/metrics", idHdr); got != http.StatusNotFound {
		t.Errorf("client listener /metrics = %d, want 404", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// The counters live across a reload: the registry is not part of a snapshot.
func TestMetricsSurviveAReload(t *testing.T) {
	admin := freeAddr(t)
	yaml := "listeners:\n  admin: " + admin + "\n" + writableConfig()
	rig := startReloadable(t, yaml)
	idHdr := map[string]string{"X-Client-CN": "device-1"}
	fetchWith(t, "http://"+rig.addr+"/r/files/stat?path=/x", idHdr)
	if !rig.reload(t, yaml) {
		t.Fatalf("reload failed: %s", rig.logs)
	}
	fetchWith(t, "http://"+rig.addr+"/r/files/stat?path=/x", idHdr)
	_, body, _ := fetchWith(t, "http://"+admin+"/metrics", nil)
	if !strings.Contains(body, `storageplane_requests_total{remote="files",op="stat",code="502"} 2`) {
		t.Errorf("the count did not carry over:\n%s", body)
	}
	if !strings.Contains(body, `storageplane_config_reloads_total{result="ok"} 1`) {
		t.Errorf("the reload was not counted:\n%s", body)
	}
	_ = rig.stop()
}
