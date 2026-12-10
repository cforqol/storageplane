// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/upstream"
)

func statusWith(t *testing.T, method, url, body string) (int, http.Header) {
	t.Helper()
	code, hdr, err := send(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	return code, hdr
}

// tryStatus is for goroutines, which must not call t.Fatal.
func tryStatus(method, url string) (int, error) {
	code, _, err := send(method, url, "")
	return code, err
}

func send(method, url, body string) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Client-CN", "device-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	_, _ = io.Copy(io.Discard, resp.Body) // drain so the connection is reused
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header, nil
}

// limits.requests_per_second and burst reach the router: the second request
// within a burst of one is answered 429 with Retry-After (#30).
func TestRunAppliesTheRateLimit(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	addr, _, stop := runWithArgs(t, writableConfig()+"    limits: {requests_per_second: 0.001, burst: 1}\n")
	first, _ := statusWith(t, http.MethodGet, "http://"+addr+"/r/files/stat?path=/x", "")
	second, hdr := statusWith(t, http.MethodGet, "http://"+addr+"/r/files/stat?path=/x", "")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if first != http.StatusBadGateway {
		t.Errorf("first = %d, want 502 (it reached the unreachable upstream)", first)
	}
	if second != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" {
		t.Errorf("second = %d, Retry-After %q, want 429 with a Retry-After", second, hdr.Get("Retry-After"))
	}
}

// With -rclone-bin and a remote that reports About, a put larger than the free
// space is refused with 507 before it reaches the upstream (#30).
func TestRunAppliesTheFreeSpaceCheck(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	withFeatureSource(t, &fakeSource{f: caps.Features{"About": true}})
	old := aboutRunner
	var args []string
	aboutRunner = func(_ context.Context, name string, a ...string) ([]byte, error) {
		args = append([]string{name}, a...)
		return []byte(`{"free":10}`), nil
	}
	t.Cleanup(func() { aboutRunner = old })

	addr, _, stop := runWithArgs(t, writableConfig(), "-rclone-bin", "rclone-x")
	big, _ := statusWith(t, http.MethodPut, "http://"+addr+"/r/files/put?path=/x", strings.Repeat("x", 100))
	small, _ := statusWith(t, http.MethodPut, "http://"+addr+"/r/files/put?path=/x", "tiny")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if big != http.StatusInsufficientStorage {
		t.Errorf("a 100 byte put with 10 free = %d, want 507", big)
	}
	if small != http.StatusBadGateway {
		t.Errorf("a put that fits = %d, want 502 (it reached the unreachable upstream)", small)
	}
	if strings.Join(args, " ") != "rclone-x about --json s3:bucket" {
		t.Errorf("about command %q", args)
	}
}

// Without -rclone-bin no space is asked, so there is no check.
func TestRunDoesNotCheckSpaceWithoutRcloneBin(t *testing.T) {
	withProbe(t, func(context.Context, *upstream.Client) error { return nil })
	old := aboutRunner
	aboutRunner = func(context.Context, string, ...string) ([]byte, error) {
		t.Error("about was run")
		return nil, nil
	}
	t.Cleanup(func() { aboutRunner = old })
	addr, _, stop := runWithArgs(t, writableConfig())
	got, _ := statusWith(t, http.MethodPut, "http://"+addr+"/r/files/put?path=/x", strings.Repeat("x", 100))
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if got != http.StatusBadGateway {
		t.Errorf("put = %d, want 502", got)
	}
}
