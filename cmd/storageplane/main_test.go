// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/identity"
	"github.com/cforqol/storageplane/internal/testpki"
	"github.com/cforqol/storageplane/internal/version"
)

func TestRunVersion(t *testing.T) {
	oldV, oldC := version.Version, version.Commit
	version.Version, version.Commit = "1.2.3+45", "abc1234"
	defer func() { version.Version, version.Commit = oldV, oldC }()

	var out bytes.Buffer
	if err := run(context.Background(), []string{"-version"}, &out, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1.2.3", "45", "abc1234"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("version output %q missing %q", out.String(), want)
		}
	}
}

func TestRunBadFlag(t *testing.T) {
	if err := run(context.Background(), []string{"-nope"}, io.Discard, io.Discard, nil); err == nil {
		t.Fatal("expected error for unknown flag")
	}
}

func TestRunBadListenAddress(t *testing.T) {
	if err := run(context.Background(), []string{"-listen", "256.0.0.1:99999"}, io.Discard, io.Discard, nil); err == nil {
		t.Fatal("expected error for bad listen address")
	}
}

func TestRunServesHealthzAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logs bytes.Buffer
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0"}, io.Discard, &logs, ready)
	}()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not become ready")
	}

	resp, err := get(ctx, "http://"+addr+"/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned %v after shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
	for _, event := range []string{`"msg":"starting"`, `"msg":"stopped"`, `"version":"` + version.Version + `"`, `"commit":"` + version.Commit + `"`} {
		if !strings.Contains(logs.String(), event) {
			t.Errorf("log missing %s: %s", event, logs.String())
		}
	}
}

func TestServeListenerFailure(t *testing.T) {
	ln, err := listenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close() // Serve on a closed listener fails immediately

	var logs bytes.Buffer
	err = serve(context.Background(), ln, http.NotFoundHandler(), slog.New(slog.NewJSONHandler(&logs, nil)), nil, time.Second)
	if err == nil {
		t.Fatal("expected serve error")
	}
	if !strings.Contains(logs.String(), `"msg":"server failed"`) {
		t.Errorf("missing error log: %s", logs.String())
	}
}

func TestServeShutdownTimeout(t *testing.T) {
	ln, err := listenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release // in-flight request outlives the grace period
	})

	ctx, cancel := context.WithCancel(context.Background())
	var logs bytes.Buffer
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, ln, handler, slog.New(slog.NewJSONHandler(&logs, nil)), ready, 20*time.Millisecond)
	}()
	addr := <-ready
	go func() {
		if resp, err := get(ctx, "http://"+addr); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected shutdown error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	if !strings.Contains(logs.String(), `"msg":"shutdown failed"`) {
		t.Errorf("missing shutdown log: %s", logs.String())
	}
}

func listenLoopback() (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
}

func get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Client-CN", "device-1") // what the trusted edge proxy would add
	return http.DefaultClient.Do(req)
}

func TestMainVersion(t *testing.T) {
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"storageplane-gateway", "-version"}
	main() // returns normally; the os.Exit path is only taken on error
}

const testRemotes = `
remotes:
  - name: files
    owner: team-a
    upstream:
      url: https://127.0.0.1:9001
      ca: ca.pem
      cert: client.crt
      key: client.key
      rclone: {remote: "s3:bucket"}
    grants:
      - {cn: device-1, prefix: /, mode: ro}
`

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	testpki.Write(t, dir)
	path := filepath.Join(dir, "remotes.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunWithConfigLoadsAndServes(t *testing.T) {
	path := writeConfig(t, testRemotes)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logs bytes.Buffer
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", path}, io.Discard, &logs, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"msg":"config loaded"`, `"remotes":1`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %s: %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "PRIVATE KEY") {
		t.Error("key material in logs")
	}
}

func TestRunWithInvalidConfigFailsBeforeListening(t *testing.T) {
	path := writeConfig(t, strings.Replace(testRemotes, "https://", "http://", 1))
	ready := make(chan string, 1)
	err := run(context.Background(), []string{"-listen", "127.0.0.1:0", "-config", path}, io.Discard, io.Discard, ready)
	if err == nil || !strings.Contains(err.Error(), "remotes[0].upstream.url") {
		t.Fatalf("want an error naming the field, got %v", err)
	}
	select {
	case <-ready:
		t.Fatal("server must not start with an invalid config")
	default:
	}
}

func TestRunLogsOneRequestLineWithMatchingID(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logs bytes.Buffer
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"-listen", "127.0.0.1:0"}, io.Discard, &logs, ready) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz?token=QUERYSECRET", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer HEADERSECRET")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	id := resp.Header.Get("X-Request-ID")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	out := logs.String()
	if n := strings.Count(out, `"msg":"request"`); n != 1 {
		t.Fatalf("want 1 request line, got %d: %s", n, out)
	}
	if id == "" || !strings.Contains(out, `"request_id":"`+id+`"`) {
		t.Fatalf("response id %q not in log: %s", id, out)
	}
	for _, secret := range []string{"HEADERSECRET", "QUERYSECRET"} {
		if strings.Contains(out, secret) {
			t.Errorf("%s leaked into logs", secret)
		}
	}
}

func TestRunRejectsBadLogLevel(t *testing.T) {
	err := run(context.Background(), []string{"-log-level", "loud"}, io.Discard, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "log level") {
		t.Fatalf("want a log level error, got %v", err)
	}
}

// A configured remote is routed: an unreachable upstream answers 502, an
// unconfigured remote 404.
func TestRunRoutesConfiguredRemotes(t *testing.T) {
	path := writeConfig(t, strings.Replace(testRemotes, "9001", "1", 1))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", path}, io.Discard, io.Discard, ready)
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	for target, want := range map[string]int{
		"/r/files/get?path=/x": http.StatusBadGateway,
		"/r/other/get?path=/x": http.StatusForbidden,
	} {
		resp, err := get(ctx, "http://"+addr+target)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s = %d, want %d", target, resp.StatusCode, want)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// read_only is the ceiling: a default remote refuses writes (403), while
// read_only: false lets them reach the upstream (502 here, nothing listens).
func TestRunAppliesTheReadOnlyCeiling(t *testing.T) {
	rw := strings.Replace(testRemotes, "- name: files", "- name: files\n    read_only: false", 1)
	rw = strings.Replace(rw, "mode: ro", "mode: rw", 1)
	rw = strings.Replace(rw, "9001", "1", 1)
	ro := strings.Replace(testRemotes, "9001", "1", 1)
	for name, tc := range map[string]struct {
		cfg  string
		want int
	}{"read-only default": {ro, http.StatusForbidden}, "writable": {rw, http.StatusBadGateway}} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, tc.cfg)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready := make(chan string, 1)
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", path}, io.Discard, io.Discard, ready)
			}()
			var addr string
			select {
			case addr = <-ready:
			case err := <-done:
				t.Fatalf("run exited early: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("not ready")
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+addr+"/r/files/put?path=/x", strings.NewReader("data"))
			req.Header.Set("X-Client-CN", "device-1")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("put = %d, want %d", resp.StatusCode, tc.want)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Grants from the file are enforced: default deny, ro cannot write, rw is
// confined to its prefix. 502 means the request passed and the unreachable
// upstream was tried.
func TestRunEnforcesGrants(t *testing.T) {
	cfg := strings.Replace(testRemotes, "- name: files", "- name: files\n    read_only: false", 1)
	cfg = strings.Replace(cfg, "9001", "1", 1)
	cfg = strings.Replace(cfg, "      - {cn: device-1, prefix: /, mode: ro}\n", `      - {cn: reader, prefix: /, mode: ro}
      - {cn: writer, prefix: /inbox, mode: rw}
`, 1)
	addr, stop := startRun(t, cfg, nil)
	base := "http://" + addr + "/r/files/"
	for _, tc := range []struct {
		name, cn, method, target string
		want                     int
	}{
		{"reader reads", "reader", http.MethodGet, "stat?path=/a", http.StatusBadGateway},
		{"reader cannot write", "reader", http.MethodPut, "put?path=/a", http.StatusForbidden},
		{"writer writes in its prefix", "writer", http.MethodPut, "put?path=/inbox/a", http.StatusBadGateway},
		{"writer cannot write elsewhere", "writer", http.MethodPut, "put?path=/a", http.StatusForbidden},
		{"writer cannot read elsewhere", "writer", http.MethodGet, "stat?path=/a", http.StatusForbidden},
		{"unlisted CN", "stranger", http.MethodGet, "stat?path=/a", http.StatusForbidden},
	} {
		if got := status(t, tc.method, base+tc.target, map[string]string{"X-Client-CN": tc.cn}); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyForMapsModes(t *testing.T) {
	p := policyFor([]config.Grant{
		{CN: "a", Prefix: "/x", Mode: config.ModeRW},
		{CN: "b", Prefix: "/y", Mode: config.ModeRO},
	})
	if !p.Allows("a", "/x/f", true) || !p.Allows("b", "/y/f", false) || p.Allows("b", "/y/f", true) {
		t.Error("modes not mapped")
	}
	if policyFor(nil).Allows("a", "/x", false) {
		t.Error("no grants must deny")
	}
}

// A remote with no grants is served but denies everyone; the operator is told.
func TestRunWarnsAboutRemotesWithoutGrants(t *testing.T) {
	cfg := strings.Replace(testRemotes, "    grants:\n      - {cn: device-1, prefix: /, mode: ro}\n", "", 1)
	path := writeConfig(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", path}, io.Discard, &logs, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "remote has no grants") {
		t.Errorf("warning missing: %s", logs.String())
	}
}

func startRun(t *testing.T, cfg string, env map[string]string) (addr string, stop func() error) {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
	path := writeConfig(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", path}, io.Discard, io.Discard, ready)
	}()
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	return addr, func() error { cancel(); return <-done }
}

func status(t *testing.T, method, url string, hdr map[string]string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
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
	_ = resp.Body.Close()
	return resp.StatusCode
}

// Every API route needs the identity header from a trusted peer; healthz does not.
func TestRunRequiresAnIdentityOnTheAPI(t *testing.T) {
	addr, stop := startRun(t, strings.Replace(testRemotes, "9001", "1", 1), nil)
	base := "http://" + addr
	if got := status(t, http.MethodGet, base+"/healthz", nil); got != http.StatusOK {
		t.Errorf("healthz = %d", got)
	}
	if got := status(t, http.MethodGet, base+"/r/files/get?path=/x", nil); got != http.StatusUnauthorized {
		t.Errorf("no identity = %d", got)
	}
	// 502: the identity passed and the unreachable upstream was tried.
	if got := status(t, http.MethodGet, base+"/r/files/get?path=/x", map[string]string{"X-Client-CN": "device-1"}); got != http.StatusBadGateway {
		t.Errorf("with identity = %d", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRunHonoursTheIdentityBlock(t *testing.T) {
	cfg := "identity:\n  header: X-Proxy-User\n  secret_env: SP_TEST_EDGE_SECRET\n" + strings.Replace(testRemotes, "9001", "1", 1)
	addr, stop := startRun(t, cfg, map[string]string{"SP_TEST_EDGE_SECRET": "edge-secret"})
	url := "http://" + addr + "/r/files/get?path=/x"
	for name, tc := range map[string]struct {
		hdr  map[string]string
		want int
	}{
		"default header is ignored":  {map[string]string{"X-Client-CN": "d", "X-Proxy-Secret": "edge-secret"}, http.StatusUnauthorized},
		"secret missing":             {map[string]string{"X-Proxy-User": "d"}, http.StatusUnauthorized},
		"secret wrong":               {map[string]string{"X-Proxy-User": "d", "X-Proxy-Secret": "nope"}, http.StatusUnauthorized},
		"header and secret accepted": {map[string]string{"X-Proxy-User": "device-1", "X-Proxy-Secret": "edge-secret"}, http.StatusBadGateway},
	} {
		if got := status(t, http.MethodGet, url, tc.hdr); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRunFailsWhenTheSecretEnvIsUnset(t *testing.T) {
	cfg := "identity:\n  secret_env: SP_TEST_UNSET_SECRET\n" + testRemotes
	t.Setenv("SP_TEST_UNSET_SECRET", "")
	err := run(context.Background(), []string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, cfg)}, io.Discard, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "SP_TEST_UNSET_SECRET") {
		t.Fatalf("want an error naming the variable, got %v", err)
	}
}

func TestUpstreamOptionsOnlyCarryConfiguredTimeouts(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for name, tc := range map[string]struct {
		in   config.Timeouts
		want int
	}{
		"none set":  {config.Timeouts{}, 1},
		"connect":   {config.Timeouts{Connect: time.Second}, 2},
		"handshake": {config.Timeouts{TLSHandshake: time.Second}, 2},
		"response":  {config.Timeouts{Response: time.Minute}, 2},
		"all":       {config.Timeouts{Connect: time.Second, TLSHandshake: time.Second, Response: time.Minute}, 4},
	} {
		if got := len(upstreamOptions(tc.in, log)); got != tc.want {
			t.Errorf("%s: %d options, want %d", name, got, tc.want)
		}
	}
}

// The timeouts and the idle limit from the file are accepted end to end.
func TestRunAcceptsTimeoutSettings(t *testing.T) {
	cfg := strings.Replace(testRemotes, "      rclone:", "      timeouts: {connect: 1s, tls_handshake: 1s, response: 1s}\n      rclone:", 1) +
		"    limits:\n      idle_timeout: 5s\n"
	_, stop := startRun(t, strings.Replace(cfg, "9001", "1", 1), nil)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityConfigMapsTheFile(t *testing.T) {
	got, err := identityConfig(config.Identity{Header: "H", SecretHeader: "S", SecretEnv: "E"}, func(k string) string {
		if k != "E" {
			t.Errorf("read %q", k)
		}
		return "v"
	})
	if err != nil || got.Header != "H" || got.SecretHeader != "S" || string(got.Secret) != "v" {
		t.Fatalf("%+v, %v", got, err)
	}
	if got, err = identityConfig(config.Identity{}, nil); err != nil || len(got.Secret) != 0 {
		t.Fatalf("no secret_env must not read the environment: %+v, %v", got, err)
	}
}

func devConfig(t *testing.T) string {
	t.Helper()
	return writeConfig(t, strings.Replace(testRemotes, "9001", "1", 1))
}

// Dev mode serves every request as the fixed identity: no header needed, and a
// forged one changes nothing. The grant is for device-1; 502 means it passed.
func TestRunDevModeServesAsTheFixedIdentity(t *testing.T) {
	args := []string{"-listen", "127.0.0.1:0", "-config", devConfig(t), "-dev", "-dev-identity", "device-1"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, args, io.Discard, &logs, ready) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	url := "http://" + addr + "/r/files/stat?path=/x"
	if got := status(t, http.MethodGet, url, nil); got != http.StatusBadGateway {
		t.Errorf("no header = %d", got)
	}
	if got := status(t, http.MethodGet, url, map[string]string{"X-Client-CN": "stranger"}); got != http.StatusBadGateway {
		t.Errorf("forged header = %d", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "dev mode") {
		t.Errorf("no dev mode warning: %s", logs.String())
	}
}

func TestRunDevModeRefusesANonLoopbackBind(t *testing.T) {
	cfg := devConfig(t)
	for _, addr := range []string{"0.0.0.0:0", ":0", "10.0.0.5:8080"} {
		err := run(context.Background(), []string{"-listen", addr, "-config", cfg, "-dev"}, io.Discard, io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("%s: want a loopback error, got %v", addr, err)
		}
	}
}

func TestRunDevIdentityNeedsDevAndMustBeValid(t *testing.T) {
	cfg := devConfig(t)
	for name, args := range map[string][]string{
		"identity without dev": {"-dev-identity", "x"},
		"invalid identity":     {"-dev", "-dev-identity", " bad"},
	} {
		a := append([]string{"-listen", "127.0.0.1:0", "-config", cfg}, args...)
		if err := run(context.Background(), a, io.Discard, io.Discard, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// startDev runs the gateway in dev mode on a config and returns its address.
func startDev(t *testing.T, cfg string, logs io.Writer) (addr string, stop func() error) {
	t.Helper()
	path := writeConfig(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", "127.0.0.1:0", "-config", path, "-dev", "-dev-identity", "device-1"}, io.Discard, logs, ready)
	}()
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	return addr, func() error { cancel(); return <-done }
}

// hostOrigin sends a GET with the given Host and Origin ("" leaves them as they are).
func hostOrigin(t *testing.T, url, host, origin string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// Dev mode refuses a foreign Host and any Origin on every route, healthz
// included; curl-style requests (loopback Host, no Origin) still work.
func TestRunDevModeRefusesForeignHostAndOrigin(t *testing.T) {
	logs := &lockedBuffer{}
	addr, stop := startDev(t, strings.Replace(testRemotes, "9001", "1", 1), logs)
	_, port, _ := net.SplitHostPort(addr)
	for _, path := range []string{"/healthz", "/r", "/r/files/stat?path=/x"} {
		for name, hdr := range map[string][2]string{
			"foreign host": {"evil.example:" + port, ""},
			"origin":       {"", "http://attacker.test"},
		} {
			code, body := hostOrigin(t, "http://"+addr+path, hdr[0], hdr[1])
			if code != http.StatusForbidden || !strings.Contains(body, `"retryable":false`) {
				t.Errorf("%s %s = %d %s", name, path, code, body)
			}
		}
		for _, host := range []string{"", "localhost:" + port, "[::1]:" + port} {
			want := http.StatusOK
			if path == "/r/files/stat?path=/x" {
				want = http.StatusBadGateway // passed the guard; the upstream is unreachable
			}
			if code, body := hostOrigin(t, "http://"+addr+path, host, ""); code != want {
				t.Errorf("host %q %s = %d %s", host, path, code, body)
			}
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "dev mode request refused") || !strings.Contains(out, "evil.example") {
		t.Errorf("refusals not logged: %s", out)
	}
	if strings.Contains(out, "attacker.test") {
		t.Errorf("log carries an Origin value: %s", out)
	}
}

// Outside dev mode the Host and Origin of a request are not looked at.
func TestRunNonDevModeIgnoresHostAndOrigin(t *testing.T) {
	addr, stop := startRun(t, strings.Replace(testRemotes, "9001", "1", 1), nil)
	if code, _ := hostOrigin(t, "http://"+addr+"/healthz", "evil.example", "http://attacker.test"); code != http.StatusOK {
		t.Errorf("healthz = %d", code)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

const unsetSecretVar = "SP_TEST_UNSET_DEV_SECRET"

// secretConfig names an identity secret variable that is not set.
func secretConfig(t *testing.T) string {
	t.Helper()
	t.Setenv(unsetSecretVar, "") // empty counts as unset; restored when the test ends
	return "identity:\n  secret_env: " + unsetSecretVar + "\n" + strings.Replace(testRemotes, "9001", "1", 1)
}

// Dev mode ignores the identity block, so it starts without the secret variable;
// the same file without -dev does not.
func TestRunDevModeNeedsNoSecretVariable(t *testing.T) {
	cfg := secretConfig(t)
	_, stop := startDev(t, cfg, io.Discard)
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	err := run(context.Background(), []string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, cfg)}, io.Discard, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), unsetSecretVar) {
		t.Fatalf("non-dev start with the variable unset: %v", err)
	}
}

// A reload builds through prepare: dev mode must not need the variable there
// either, and a normal build still must.
func TestPrepareReadsTheSecretVariableOutsideDevModeOnly(t *testing.T) {
	path := writeConfig(t, secretConfig(t))
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := identity.Fixed("device-1")
	if err != nil {
		t.Fatal(err)
	}
	dev := &builder{log: slog.New(slog.NewTextHandler(io.Discard, nil)), fixedID: fixed}
	p, err := dev.prepare(cfg, nil)
	if err != nil {
		t.Fatalf("dev prepare: %v", err)
	}
	p.close()

	prod := &builder{log: dev.log}
	if _, err := prod.prepare(cfg, nil); err == nil || !strings.Contains(err.Error(), unsetSecretVar) {
		t.Fatalf("prepare without dev: %v", err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := listenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

func tcpOpen(addr string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// With an admin listener, healthz moves to it: no identity there, 404 on the
// client listener, and the API is not served on the admin one. Stopping the
// gateway stops both.
func TestRunAdminListener(t *testing.T) {
	admin := freeAddr(t)
	cfg := "listeners:\n  admin: " + admin + "\n" + strings.Replace(testRemotes, "9001", "1", 1)
	addr, stop := startRun(t, cfg, nil)
	idHdr := map[string]string{"X-Client-CN": "device-1"}
	for _, tc := range []struct {
		name, url string
		hdr       map[string]string
		want      int
	}{
		{"admin healthz without identity", "http://" + admin + "/healthz", nil, http.StatusOK},
		{"admin does not serve the API", "http://" + admin + "/r/files/stat?path=/x", idHdr, http.StatusNotFound},
		{"admin has no remotes route", "http://" + admin + "/r", idHdr, http.StatusNotFound},
		{"client healthz is gone", "http://" + addr + "/healthz", nil, http.StatusNotFound},
		{"client healthz is gone with identity", "http://" + addr + "/healthz", idHdr, http.StatusNotFound},
		{"client metrics is not served", "http://" + addr + "/metrics", idHdr, http.StatusNotFound},
		{"client API still works", "http://" + addr + "/r/files/stat?path=/x", idHdr, http.StatusBadGateway},
	} {
		if got := status(t, http.MethodGet, tc.url, tc.hdr); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if tcpOpen(admin) || tcpOpen(addr) {
		t.Error("a listener is still open after shutdown")
	}
}

func TestRunRefusesAnUnusableAdminAddress(t *testing.T) {
	busy, err := listenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	for name, tc := range map[string]struct{ admin, want string }{
		"non-loopback": {"0.0.0.0:9090", "listeners.admin"},
		"address busy": {busy.Addr().String(), "admin listen"},
	} {
		cfg := "listeners:\n  admin: " + tc.admin + "\n" + testRemotes
		err := run(context.Background(), []string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, cfg)}, io.Discard, io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
}

func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func unixStatus(t *testing.T, sock, target string, hdr map[string]string) int {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://gateway"+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// Peers of the unix socket are the trusted proxy; TCP peers stay subject to the
// allowlist (here loopback is deliberately not in it).
func TestRunUnixSocketListenerIsTrusted(t *testing.T) {
	sock := filepath.Join(socketDir(t), "gw.sock")
	cfg := "identity:\n  trusted_proxies: [10.0.0.0/8]\nlisteners:\n  unix_socket: " + sock + "\n  unix_socket_mode: \"0660\"\n" +
		strings.Replace(testRemotes, "9001", "1", 1)
	addr, stop := startRun(t, cfg, nil)
	fi, err := os.Stat(sock)
	if err != nil || fi.Mode().Type() != os.ModeSocket || fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket: %v, %v", fi, err)
	}
	hdr := map[string]string{"X-Client-CN": "device-1"}
	target := "/r/files/stat?path=/x"
	if got := unixStatus(t, sock, target, hdr); got != http.StatusBadGateway {
		t.Errorf("unix with identity = %d, want 502 (passed, upstream down)", got)
	}
	if got := unixStatus(t, sock, target, nil); got != http.StatusUnauthorized {
		t.Errorf("unix without identity = %d", got)
	}
	if got := unixStatus(t, sock, "/healthz", nil); got != http.StatusOK {
		t.Errorf("unix healthz = %d", got)
	}
	if got := status(t, http.MethodGet, "http://"+addr+target, hdr); got != http.StatusUnauthorized {
		t.Errorf("tcp from an untrusted peer = %d, want 401", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Errorf("socket file must be removed on shutdown: %v", err)
	}
}

// The default socket permissions are owner only.
func TestRunUnixSocketDefaultsToOwnerOnly(t *testing.T) {
	sock := filepath.Join(socketDir(t), "gw.sock")
	_, stop := startRun(t, "listeners:\n  unix_socket: "+sock+"\n"+testRemotes, nil)
	fi, err := os.Stat(sock)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestListenUnixHandlesStaleAndForeignFiles(t *testing.T) {
	dir := socketDir(t)
	ctx := context.Background()

	// A socket file left by a crashed run does not block startup.
	stale := filepath.Join(dir, "stale.sock")
	var lc net.ListenConfig
	old, err := lc.Listen(ctx, "unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = old.Close()
	if _, err := os.Lstat(stale); err != nil {
		t.Fatalf("setup: %v", err)
	}
	ln, err := listenUnix(ctx, stale, 0o600)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	// ...but a socket another process is serving on is not stolen.
	if _, err := listenUnix(ctx, stale, 0o600); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("live socket: %v", err)
	}
	_ = ln.Close()

	// A regular file is never deleted.
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(ctx, file, 0o600); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("regular file: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file was removed: %v", err)
	}

	// A missing directory is an error, not a panic.
	if _, err := listenUnix(ctx, filepath.Join(dir, "no", "such", "gw.sock"), 0o600); err == nil {
		t.Error("missing directory must fail")
	}
}

func TestRunRefusesAnUnusableSocketPath(t *testing.T) {
	cfg := "listeners:\n  unix_socket: " + filepath.Join(socketDir(t), "no", "gw.sock") + "\n" + testRemotes
	err := run(context.Background(), []string{"-listen", "127.0.0.1:0", "-config", writeConfig(t, cfg)}, io.Discard, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "unix socket") {
		t.Fatalf("got %v", err)
	}
}

// One failing listener takes the others down with it.
func TestServeAllStopsEverythingWhenOneListenerFails(t *testing.T) {
	good, err := listenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	bad, err := listenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	_ = bad.Close()
	goodAddr := good.Addr().String()
	var logs bytes.Buffer
	err = serveAll(context.Background(), []listener{
		{"client", good, http.NotFoundHandler()},
		{"admin", bad, http.NotFoundHandler()},
	}, slog.New(slog.NewJSONHandler(&logs, nil)), nil, time.Second)
	if err == nil {
		t.Fatal("expected an error")
	}
	if tcpOpen(goodAddr) {
		t.Error("the healthy listener must be closed too")
	}
	if !strings.Contains(logs.String(), `"msg":"listener started"`) || !strings.Contains(logs.String(), `"listener":"admin"`) {
		t.Errorf("missing log: %s", logs.String())
	}
}

func TestRunWithMissingConfigFile(t *testing.T) {
	err := run(context.Background(), []string{"-config", filepath.Join(t.TempDir(), "nope.yaml")}, io.Discard, io.Discard, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
}

// Every listener's server bounds idle keep-alive connections and header size,
// on top of the header read timeout (#72). There is no overall write timeout:
// transfers can be long, and a stalled reader is cut by the per-write deadline
// in the router.
func TestNewServerBoundsIdleConnectionsAndHeaders(t *testing.T) {
	s := newServer(http.NotFoundHandler())
	if s.ReadHeaderTimeout <= 0 || s.IdleTimeout <= 0 || s.IdleTimeout > 5*time.Minute {
		t.Errorf("timeouts: read header %v, idle %v", s.ReadHeaderTimeout, s.IdleTimeout)
	}
	if s.MaxHeaderBytes != 16<<10 {
		t.Errorf("MaxHeaderBytes %d", s.MaxHeaderBytes)
	}
	if s.WriteTimeout != 0 {
		t.Errorf("WriteTimeout %v would cut long transfers", s.WriteTimeout)
	}
}
