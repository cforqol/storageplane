// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/testpki"
)

// wiredUpstream is a TLS upstream that answers 404 to everything. While hold is
// set it first keeps each request until open is called, and reports it on entered.
type wiredUpstream struct {
	host    string
	ca      string
	hold    atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (u *wiredUpstream) open() { u.once.Do(func() { close(u.release) }) }

func startWiredUpstream(t *testing.T) *wiredUpstream {
	t.Helper()
	dir := t.TempDir()
	cert := testpki.New(t, dir).Server
	u := &wiredUpstream{ca: filepath.Join(dir, "ca.pem"), entered: make(chan struct{}, 256), release: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if u.hold.Load() {
			select {
			case u.entered <- struct{}{}:
			default:
			}
			<-u.release
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, nil
		},
	}
	srv.StartTLS()
	u.host = strings.TrimPrefix(srv.URL, "https://")
	t.Cleanup(srv.Close)
	t.Cleanup(u.open) // runs first: a blocked handler would keep Close waiting
	return u
}

// wiredGateway starts the gateway on a config whose remote carries limits (the
// text after "limits: ", "" for none) and whose upstream is a wiredUpstream.
func wiredGateway(t *testing.T, limits string) (*wiredUpstream, *reloadRig) {
	t.Helper()
	u := startWiredUpstream(t)
	cfg := strings.Replace(writableConfig(), "127.0.0.1:1", u.host, 1)
	cfg = strings.Replace(cfg, "ca: ca.pem", "ca: "+u.ca, 1)
	if limits != "" {
		cfg = strings.Replace(cfg, "    grants:", "    limits: "+limits+"\n    grants:", 1)
	}
	return u, startReloadable(t, cfg)
}

func wiredCall(addr, method, target string) (int, error) {
	var body io.Reader
	if method == http.MethodPut {
		body = strings.NewReader("x")
	}
	req, err := http.NewRequestWithContext(context.Background(), method, "http://"+addr+target, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Client-CN", "device-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// limits.max_depth reaches the router, and its default is 32: a put needing one
// directory more than the cap is a 400 before anything is created.
func TestMaxDepthFromTheConfigReachesTheRouter(t *testing.T) {
	for _, tc := range []struct {
		name, limits string
		limit        int
	}{
		{"configured", "{max_depth: 2}", 2},
		{"default", "", 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rig := wiredGateway(t, tc.limits)
			deep := func(dirs int) string { return "/r/files/put?path=/" + strings.Repeat("d/", dirs) + "f.txt" }
			over, err := wiredCall(rig.addr, http.MethodPut, deep(tc.limit+1))
			if err != nil || over != http.StatusBadRequest {
				t.Errorf("%d directories: status %d, err %v, want 400", tc.limit+1, over, err)
			}
			within, err := wiredCall(rig.addr, http.MethodPut, deep(tc.limit))
			if err != nil || within == http.StatusBadRequest {
				t.Errorf("%d directories: status %d, err %v, want anything but 400", tc.limit, within, err)
			}
			_ = rig.stop()
		})
	}
}

// limits.max_in_flight reaches the router, and its default is 64: with that many
// requests held at the upstream the next one is a 503.
func TestMaxInFlightFromTheConfigReachesTheRouter(t *testing.T) {
	for _, tc := range []struct {
		name, limits string
		limit        int
	}{
		{"configured", "{max_in_flight: 2}", 2},
		{"default", "", 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, rig := wiredGateway(t, tc.limits)
			u.hold.Store(true)
			var wg sync.WaitGroup
			for range tc.limit {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = wiredCall(rig.addr, http.MethodGet, "/r/files/stat?path=/x")
				}()
			}
			for range tc.limit {
				select {
				case <-u.entered:
				case <-time.After(10 * time.Second):
					t.Fatalf("fewer than %d requests reached the upstream", tc.limit)
				}
			}
			got, err := wiredCall(rig.addr, http.MethodGet, "/r/files/stat?path=/x")
			if err != nil || got != http.StatusServiceUnavailable {
				t.Errorf("request %d: status %d, err %v, want 503", tc.limit+1, got, err)
			}
			u.open()
			wg.Wait()
			_ = rig.stop()
		})
	}
}
