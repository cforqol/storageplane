// SPDX-License-Identifier: AGPL-3.0-or-later

package config_test

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/testpki"
)

const validYAML = `
remotes:
  - name: files
    owner: team-a
    upstream:
      url: https://127.0.0.1:9001
      ca: ca.pem
      cert: client.crt
      key: client.key
      rclone:
        remote: "s3:bucket"
        config: rclone.conf
        cache_dir: cache
        args: ["--no-modtime"]
    grants:
      - {cn: device-1, prefix: /photos, mode: ro}
`

func parse(t *testing.T, y string, opts ...config.Option) (*config.Config, string, error) {
	t.Helper()
	dir := t.TempDir()
	testpki.Write(t, dir)
	cfg, err := config.Parse(strings.NewReader(y), dir, opts...)
	return cfg, dir, err
}

func TestParseValid(t *testing.T) {
	cfg, dir, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	rs := cfg.Remotes()
	if len(rs) != 1 {
		t.Fatalf("remotes = %d", len(rs))
	}
	r := rs[0]
	if r.Name != "files" || r.Owner != "team-a" {
		t.Errorf("identity: %+v", r)
	}
	if !r.ReadOnly {
		t.Error("read_only must default to true")
	}
	if r.Upstream.URL != "https://127.0.0.1:9001" {
		t.Errorf("url = %q", r.Upstream.URL)
	}
	if r.Upstream.CA != filepath.Join(dir, "ca.pem") || r.Upstream.Key != filepath.Join(dir, "client.key") {
		t.Errorf("relative TLS paths must resolve against baseDir: %+v", r.Upstream)
	}
	if r.Upstream.Rclone.Remote != "s3:bucket" || len(r.Upstream.Rclone.Args) != 1 {
		t.Errorf("rclone: %+v", r.Upstream.Rclone)
	}
	if len(r.Grants) != 1 || r.Grants[0] != (config.Grant{CN: "device-1", Prefix: "/photos", Mode: config.ModeRO}) {
		t.Errorf("grants: %+v", r.Grants)
	}
	if r.Limits.MaxObjectSize != 1<<30 || r.Limits.MaxNameLength != 255 || r.Limits.MaxPathLength != 1024 {
		t.Errorf("limit defaults: %+v", r.Limits)
	}
	if r.Limits.RequestsPerSecond != 0 || r.Limits.Burst != 0 {
		t.Errorf("rate limiting must be off by default: %+v", r.Limits)
	}
	got, ok := cfg.Remote("files")
	if !ok || got.Name != "files" {
		t.Error("Remote lookup failed")
	}
	if _, ok := cfg.Remote("nope"); ok {
		t.Error("Remote lookup must miss unknown names")
	}
}

func TestIdentityDefaultsToUnset(t *testing.T) {
	cfg, _, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	id := cfg.Identity()
	if id.Header != "" || len(id.TrustedProxies) != 0 || id.SecretHeader != "" || id.SecretEnv != "" {
		t.Errorf("unset identity block must leave every field empty so the gateway applies its defaults: %+v", id)
	}
}

func TestIdentityBlock(t *testing.T) {
	y := `identity:
  header: X-Proxy-User
  trusted_proxies: [10.0.0.0/8, "fd00::/8", 192.168.1.7/32]
  secret_header: X-Edge-Key
  secret_env: SP_EDGE_SECRET
` + validYAML
	cfg, _, err := parse(t, y)
	if err != nil {
		t.Fatal(err)
	}
	id := cfg.Identity()
	if id.Header != "X-Proxy-User" || id.SecretHeader != "X-Edge-Key" || id.SecretEnv != "SP_EDGE_SECRET" {
		t.Errorf("identity: %+v", id)
	}
	want := []string{"10.0.0.0/8", "fd00::/8", "192.168.1.7/32"}
	if len(id.TrustedProxies) != len(want) {
		t.Fatalf("proxies = %v", id.TrustedProxies)
	}
	for i, p := range id.TrustedProxies {
		if p.String() != want[i] {
			t.Errorf("proxy %d = %s, want %s", i, p, want[i])
		}
	}
	id.TrustedProxies[0] = id.TrustedProxies[1]
	if cfg.Identity().TrustedProxies[0].String() != "10.0.0.0/8" {
		t.Error("Identity must return a copy")
	}
}

func TestIdentityValidationErrors(t *testing.T) {
	cases := []struct{ name, block, field string }{
		{"header not a token", "header: \"X Bad\"\n", "identity.header"},
		{"header with colon", "header: \"X:Bad\"\n", "identity.header"},
		{"bad cidr", "trusted_proxies: [10.0.0.0/33]\n", "identity.trusted_proxies[0]"},
		{"bare word", "trusted_proxies: [127.0.0.1, nope]\n", "identity.trusted_proxies[1]"},
		{"host bits set", "trusted_proxies: [10.0.0.1/8]\n", "identity.trusted_proxies[0]"},
		{"secret header not a token", "secret_header: \"X Y\"\n  secret_env: SP_S\n", "identity.secret_header"},
		{"secret env not a name", "secret_env: \"1BAD\"\n", "identity.secret_env"},
		{"secret env with equals", "secret_env: \"A=b\"\n", "identity.secret_env"},
		{"same header twice", "header: X-A\n  secret_header: x-a\n  secret_env: SP_S\n", "identity.secret_header"},
		{"secret header without env", "secret_header: X-Edge-Key\n", "identity.secret_env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parse(t, "identity:\n  "+tc.block+validYAML)
			var errs config.Errors
			if !errors.As(err, &errs) {
				t.Fatalf("want config.Errors, got %v", err)
			}
			for _, fe := range errs {
				if fe.Field == tc.field {
					return
				}
			}
			t.Errorf("no error for %s in %v", tc.field, err)
		})
	}
}

func TestListenersDefaultToNone(t *testing.T) {
	cfg, _, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Listeners(); l != (config.Listeners{}) {
		t.Errorf("unset listeners block must configure nothing: %+v", l)
	}
}

func TestListenersBlock(t *testing.T) {
	for _, tc := range []struct {
		name, block string
		want        config.Listeners
	}{
		{"admin ipv4", "admin: 127.0.0.1:9090", config.Listeners{Admin: "127.0.0.1:9090"}},
		{"admin ipv6", "admin: \"[::1]:9090\"", config.Listeners{Admin: "[::1]:9090"}},
		{"admin name", "admin: localhost:9090", config.Listeners{Admin: "localhost:9090"}},
		{"admin port 0", "admin: 127.0.0.1:0", config.Listeners{Admin: "127.0.0.1:0"}},
		{"socket", "unix_socket: /run/sp/gw.sock", config.Listeners{UnixSocket: "/run/sp/gw.sock", UnixSocketMode: 0o600}},
		{"socket mode", "unix_socket: /run/sp/gw.sock\n  unix_socket_mode: \"0660\"", config.Listeners{UnixSocket: "/run/sp/gw.sock", UnixSocketMode: 0o660}},
		{"both", "admin: 127.0.0.1:9090\n  unix_socket: /run/sp/gw.sock", config.Listeners{Admin: "127.0.0.1:9090", UnixSocket: "/run/sp/gw.sock", UnixSocketMode: 0o600}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, err := parse(t, "listeners:\n  "+tc.block+"\n"+validYAML)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Listeners(); got != tc.want {
				t.Errorf("listeners = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestListenersValidationErrors(t *testing.T) {
	long := "/" + strings.Repeat("a", 120)
	for _, tc := range []struct{ name, block, field string }{
		{"admin wildcard", "admin: 0.0.0.0:9090", "listeners.admin"},
		{"admin ipv6 wildcard", "admin: \"[::]:9090\"", "listeners.admin"},
		{"admin no host", "admin: \":9090\"", "listeners.admin"},
		{"admin routable", "admin: 10.0.0.5:9090", "listeners.admin"},
		{"admin hostname", "admin: example.com:9090", "listeners.admin"},
		{"admin no port", "admin: 127.0.0.1", "listeners.admin"},
		{"admin bad port", "admin: 127.0.0.1:99999", "listeners.admin"},
		{"admin text port", "admin: 127.0.0.1:http", "listeners.admin"},
		{"socket relative", "unix_socket: run/gw.sock", "listeners.unix_socket"},
		{"socket too long", "unix_socket: " + long, "listeners.unix_socket"},
		{"socket not clean", "unix_socket: /run/../gw.sock", "listeners.unix_socket"},
		{"mode without socket", "unix_socket_mode: \"0660\"", "listeners.unix_socket_mode"},
		{"mode world access", "unix_socket: /run/gw.sock\n  unix_socket_mode: \"0666\"", "listeners.unix_socket_mode"},
		{"mode no owner access", "unix_socket: /run/gw.sock\n  unix_socket_mode: \"0060\"", "listeners.unix_socket_mode"},
		{"mode not octal", "unix_socket: /run/gw.sock\n  unix_socket_mode: \"rw\"", "listeners.unix_socket_mode"},
		{"mode too wide", "unix_socket: /run/gw.sock\n  unix_socket_mode: \"4770\"", "listeners.unix_socket_mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parse(t, "listeners:\n  "+tc.block+"\n"+validYAML)
			var errs config.Errors
			if !errors.As(err, &errs) {
				t.Fatalf("want config.Errors, got %v", err)
			}
			for _, fe := range errs {
				if fe.Field == tc.field {
					return
				}
			}
			t.Errorf("no error for %s in %v", tc.field, err)
		})
	}
}

func TestLoopbackOnly(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:8080": true, "[::1]:8080": true, "localhost:8080": true, "127.0.0.1:0": true,
		"0.0.0.0:8080": false, ":8080": false, "[::]:8080": false, "10.0.0.5:8080": false,
		"example.com:80": false, "8080": false, "": false,
	} {
		if err := config.LoopbackOnly(addr); (err == nil) != ok {
			t.Errorf("LoopbackOnly(%q) = %v, want ok=%v", addr, err, ok)
		}
	}
}

func TestIdentityRejectsAnInlineSecret(t *testing.T) {
	_, _, err := parse(t, "identity:\n  secret: hunter2\n"+validYAML)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("an inline secret must be an unknown field and must not be echoed: %v", err)
	}
}

func TestTimeoutDefaults(t *testing.T) {
	cfg, _, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Remotes()[0]
	if r.Limits.IdleTimeout != config.DefaultIdleTimeout || config.DefaultIdleTimeout != 60*time.Second {
		t.Errorf("idle timeout = %v", r.Limits.IdleTimeout)
	}
	if r.Upstream.Timeouts != (config.Timeouts{}) {
		t.Errorf("unset upstream timeouts must stay zero so the client applies its defaults: %+v", r.Upstream.Timeouts)
	}
}

func TestTimeoutsFromFile(t *testing.T) {
	y := strings.Replace(validYAML, "      rclone:", "      timeouts: {connect: 2s, tls_handshake: 3s, response: 90s}\n      rclone:", 1) +
		"    limits:\n      idle_timeout: 15s\n"
	cfg, _, err := parse(t, y)
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Remotes()[0]
	want := config.Timeouts{Connect: 2 * time.Second, TLSHandshake: 3 * time.Second, Response: 90 * time.Second}
	if r.Upstream.Timeouts != want || r.Limits.IdleTimeout != 15*time.Second {
		t.Errorf("timeouts = %+v, idle = %v", r.Upstream.Timeouts, r.Limits.IdleTimeout)
	}
}

func TestIdleTimeoutZeroDisables(t *testing.T) {
	cfg, _, err := parse(t, validYAML+"    limits:\n      idle_timeout: 0s\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Remotes()[0].Limits.IdleTimeout; got != 0 {
		t.Errorf("idle = %v, want 0 (disabled)", got)
	}
}

func TestTimeoutValidationErrors(t *testing.T) {
	cases := []struct{ name, yaml, field string }{
		{"connect not a duration", strings.Replace(validYAML, "      rclone:", "      timeouts: {connect: soon}\n      rclone:", 1), "remotes[0].upstream.timeouts.connect"},
		{"handshake zero", strings.Replace(validYAML, "      rclone:", "      timeouts: {tls_handshake: 0s}\n      rclone:", 1), "remotes[0].upstream.timeouts.tls_handshake"},
		{"response negative", strings.Replace(validYAML, "      rclone:", "      timeouts: {response: -5s}\n      rclone:", 1), "remotes[0].upstream.timeouts.response"},
		{"bare number", strings.Replace(validYAML, "      rclone:", "      timeouts: {response: 30}\n      rclone:", 1), "remotes[0].upstream.timeouts.response"},
		{"idle not a duration", validYAML + "    limits:\n      idle_timeout: later\n", "remotes[0].limits.idle_timeout"},
		{"idle negative", validYAML + "    limits:\n      idle_timeout: -1s\n", "remotes[0].limits.idle_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parse(t, tc.yaml)
			var errs config.Errors
			if !errors.As(err, &errs) {
				t.Fatalf("want config.Errors, got %v", err)
			}
			for _, fe := range errs {
				if fe.Field == tc.field {
					return
				}
			}
			t.Errorf("no error for %s in %v", tc.field, err)
		})
	}
}

func TestReadOnlyExplicitFalseWithRWGrant(t *testing.T) {
	y := strings.Replace(validYAML, "    owner: team-a\n", "    owner: team-a\n    read_only: false\n", 1)
	y = strings.Replace(y, "mode: ro", "mode: rw", 1)
	cfg, _, err := parse(t, y)
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Remotes()[0]
	if r.ReadOnly || r.Grants[0].Mode != config.ModeRW {
		t.Errorf("got %+v", r)
	}
}

func TestExplicitLimitsAndRate(t *testing.T) {
	y := validYAML + `    limits:
      max_object_size: 1000
      max_name_length: 100
      max_path_length: 500
      requests_per_second: 5.5
      burst: 10
`
	cfg, _, err := parse(t, y)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Remotes()[0].Limits
	if l.MaxObjectSize != 1000 || l.MaxNameLength != 100 || l.MaxPathLength != 500 || l.RequestsPerSecond != 5.5 || l.Burst != 10 {
		t.Errorf("limits: %+v", l)
	}
}

func TestDepthAndInFlightDefaultsAndOverrides(t *testing.T) {
	cfg, _, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Remotes()[0].Limits; l.MaxDepth != 32 || l.MaxInFlight != 64 {
		t.Errorf("defaults: %+v", l)
	}
	cfg, _, err = parse(t, validYAML+"    limits: {max_depth: 0, max_in_flight: 5}\n")
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Remotes()[0].Limits; l.MaxDepth != 0 || l.MaxInFlight != 5 {
		t.Errorf("explicit: %+v", l)
	}
}

func TestNoGrantsLoadsAndDeniesAll(t *testing.T) {
	y := validYAML[:strings.Index(validYAML, "    grants:")]
	cfg, _, err := parse(t, y)
	if err != nil {
		t.Fatal(err)
	}
	if g := cfg.Remotes()[0].Grants; len(g) != 0 {
		t.Errorf("grants = %+v", g)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name  string
		yaml  string
		field string
	}{
		{"no remotes", "remotes: []\n", "remotes"},
		{"missing name", strings.Replace(validYAML, "name: files", "name: \"\"", 1), "remotes[0].name"},
		{"bad name chars", strings.Replace(validYAML, "name: files", "name: Bad/Name", 1), "remotes[0].name"},
		{"missing owner", strings.Replace(validYAML, "owner: team-a", "owner: \"\"", 1), "remotes[0].owner"},
		{"http url", strings.Replace(validYAML, "https://", "http://", 1), "remotes[0].upstream.url"},
		{"missing url", strings.Replace(validYAML, "url: https://127.0.0.1:9001", "url: \"\"", 1), "remotes[0].upstream.url"},
		{"url without host", strings.Replace(validYAML, "https://127.0.0.1:9001", "https://", 1), "remotes[0].upstream.url"},
		{"missing ca", strings.Replace(validYAML, "ca: ca.pem", "ca: \"\"", 1), "remotes[0].upstream.ca"},
		{"ca file absent", strings.Replace(validYAML, "ca: ca.pem", "ca: absent.pem", 1), "remotes[0].upstream.ca"},
		{"ca not pem", strings.Replace(validYAML, "ca: ca.pem", "ca: garbage.pem", 1), "remotes[0].upstream.ca"},
		{"cert absent", strings.Replace(validYAML, "cert: client.crt", "cert: absent.crt", 1), "remotes[0].upstream.cert"},
		{"key absent", strings.Replace(validYAML, "key: client.key", "key: absent.key", 1), "remotes[0].upstream.key"},
		{"key mismatch", strings.Replace(validYAML, "key: client.key", "key: other.key", 1), "remotes[0].upstream.key"},
		{"missing rclone remote", strings.Replace(validYAML, `remote: "s3:bucket"`, `remote: ""`, 1), "remotes[0].upstream.rclone.remote"},
		{"rclone remote no colon", strings.Replace(validYAML, `"s3:bucket"`, `"bucket"`, 1), "remotes[0].upstream.rclone.remote"},
		{"rclone remote option injection", strings.Replace(validYAML, `"s3:bucket"`, `"--config=x:"`, 1), "remotes[0].upstream.rclone.remote"},
		{"rclone arg rc", strings.Replace(validYAML, `["--no-modtime"]`, `["--rc"]`, 1), "remotes[0].upstream.rclone.args[0]"},
		{"rclone arg rc-addr", strings.Replace(validYAML, `["--no-modtime"]`, `["--rc-addr=0.0.0.0:5572"]`, 1), "remotes[0].upstream.rclone.args[0]"},
		{"rclone arg newline", strings.Replace(validYAML, `["--no-modtime"]`, `["--a\nb"]`, 1), "remotes[0].upstream.rclone.args[0]"},
		{"empty cn", strings.Replace(validYAML, "cn: device-1", `cn: ""`, 1), "remotes[0].grants[0].cn"},
		{"cn with space", strings.Replace(validYAML, "cn: device-1", `cn: "dev ice"`, 1), "remotes[0].grants[0].cn"},
		{"bad mode", strings.Replace(validYAML, "mode: ro", "mode: admin", 1), "remotes[0].grants[0].mode"},
		{"relative prefix", strings.Replace(validYAML, "prefix: /photos", "prefix: photos", 1), "remotes[0].grants[0].prefix"},
		{"dotdot prefix", strings.Replace(validYAML, "prefix: /photos", "prefix: /a/../b", 1), "remotes[0].grants[0].prefix"},
		{"trailing slash prefix", strings.Replace(validYAML, "prefix: /photos", "prefix: /photos/", 1), "remotes[0].grants[0].prefix"},
		{"double slash prefix", strings.Replace(validYAML, "prefix: /photos", "prefix: //photos", 1), "remotes[0].grants[0].prefix"},
		{"control char prefix", strings.Replace(validYAML, "prefix: /photos", `prefix: "/ph\totos"`, 1), "remotes[0].grants[0].prefix"},
		{"duplicate grant", strings.Replace(validYAML, "mode: ro}\n", "mode: ro}\n      - {cn: device-1, prefix: /photos, mode: ro}\n", 1), "remotes[0].grants[1]"},
		{"rw grant on read-only remote", strings.Replace(validYAML, "mode: ro", "mode: rw", 1), "remotes[0].grants[0].mode"},
		{"negative object size", validYAML + "    limits: {max_object_size: -1}\n", "remotes[0].limits.max_object_size"},
		{"negative rate", validYAML + "    limits: {requests_per_second: -1}\n", "remotes[0].limits.requests_per_second"},
		{"negative burst", validYAML + "    limits: {burst: -1}\n", "remotes[0].limits.burst"},
		{"name length zero-invalid", validYAML + "    limits: {max_name_length: -5}\n", "remotes[0].limits.max_name_length"},
		{"path length negative", validYAML + "    limits: {max_path_length: -5}\n", "remotes[0].limits.max_path_length"},
		{"depth negative", validYAML + "    limits: {max_depth: -1}\n", "remotes[0].limits.max_depth"},
		{"in flight negative", validYAML + "    limits: {max_in_flight: -1}\n", "remotes[0].limits.max_in_flight"},
		{"duplicate remote names", validYAML + strings.TrimPrefix(validYAML, "\nremotes:\n"), "remotes[1].name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parse(t, tc.yaml)
			if err == nil {
				t.Fatal("expected an error")
			}
			var errs config.Errors
			if !errors.As(err, &errs) {
				t.Fatalf("error is %T, want config.Errors: %v", err, err)
			}
			for _, fe := range errs {
				if fe.Field == tc.field {
					return
				}
			}
			t.Fatalf("no error for field %q in: %v", tc.field, err)
		})
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	y := strings.Replace(validYAML, "owner: team-a", "owner: team-a\n    ownr: typo", 1)
	if _, _, err := parse(t, y); err == nil {
		t.Fatal("expected error for unknown field")
	}
}

func TestMalformedYAML(t *testing.T) {
	if _, _, err := parse(t, "remotes: [unclosed"); err == nil {
		t.Fatal("expected a parse error")
	}
}

func TestAllErrorsCollected(t *testing.T) {
	y := strings.Replace(validYAML, "owner: team-a", `owner: ""`, 1)
	y = strings.Replace(y, "https://", "http://", 1)
	_, _, err := parse(t, y)
	var errs config.Errors
	if !errors.As(err, &errs) || len(errs) < 2 {
		t.Fatalf("want >= 2 collected errors, got %v", err)
	}
	if !strings.Contains(err.Error(), "remotes[0].owner") || !strings.Contains(err.Error(), "remotes[0].upstream.url") {
		t.Errorf("message must name the fields: %v", err)
	}
}

func TestSnapshotIsImmutable(t *testing.T) {
	y := strings.Replace(validYAML, "mode: ro}", "mode: ro}\n      - {cn: device-2, prefix: /docs, mode: ro}", 1)
	cfg, _, err := parse(t, y)
	if err != nil {
		t.Fatal(err)
	}
	rs := cfg.Remotes()
	rs[0].Name = "mutated"
	rs[0].Grants[0].CN = "mutated"
	rs[0].Upstream.Rclone.Args[0] = "mutated"
	again, _ := cfg.Remote("files")
	again.Grants[1].CN = "mutated"
	fresh := cfg.Remotes()[0]
	if fresh.Name != "files" || fresh.Grants[0].CN != "device-1" || fresh.Grants[1].CN != "device-2" || fresh.Upstream.Rclone.Args[0] != "--no-modtime" {
		t.Errorf("snapshot was mutated through accessors: %+v", fresh)
	}
}

func TestTwoLoadsDoNotInterfere(t *testing.T) {
	a, _, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := parse(t, strings.Replace(validYAML, "name: files", "name: other", 1))
	if err != nil {
		t.Fatal(err)
	}
	if a.Remotes()[0].Name != "files" || b.Remotes()[0].Name != "other" {
		t.Error("loads interfere")
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	testpki.Write(t, dir)
	path := filepath.Join(dir, "remotes.yaml")
	if err := os.WriteFile(path, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remotes()[0].Upstream.Cert != filepath.Join(dir, "client.crt") {
		t.Errorf("paths must resolve against the config file directory")
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := config.Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected an error")
	}
}

func TestLoadRejectsHugeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.yaml")
	if err := os.WriteFile(path, bytes.Repeat([]byte("#"), 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err == nil {
		t.Fatal("expected size-limit error")
	}
}

func TestLoggingAndRedaction(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dir := t.TempDir()
	testpki.Write(t, dir)
	if _, err := config.Parse(strings.NewReader(validYAML), dir, config.WithLogger(log)); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{`"msg":"config loaded"`, `"remotes":1`, `"msg":"remote configured"`, `"remote":"files"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s in %s", want, out)
		}
	}
	keyBytes, _ := os.ReadFile(filepath.Join(dir, "client.key"))
	if strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, strings.TrimSpace(string(keyBytes))) {
		t.Error("key material leaked into logs")
	}
}

// The checked-in example must keep parsing as the schema evolves.
func TestExampleConfigParses(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	testpki.Write(t, dir)
	// The example references these names; map them onto the generated material.
	for from, to := range map[string]string{"example-ca.pem": "ca.pem", "example.crt": "client.crt", "example.key": "client.key"} {
		b, _ := os.ReadFile(filepath.Join(dir, to))
		if err := os.WriteFile(filepath.Join(dir, from), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := config.Parse(bytes.NewReader(src), dir); err != nil {
		t.Fatalf("example config invalid: %v", err)
	}
}

func TestDirMoveTimeoutDefaultAndFromFile(t *testing.T) {
	cfg, _, err := parse(t, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Remotes()[0].Limits.DirMoveTimeout; got != config.DefaultDirMoveTimeout || config.DefaultDirMoveTimeout != 10*time.Minute {
		t.Errorf("default dir move timeout = %v", got)
	}
	cfg, _, err = parse(t, validYAML+"    limits:\n      dir_move_timeout: 45m\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Remotes()[0].Limits.DirMoveTimeout; got != 45*time.Minute {
		t.Errorf("dir move timeout = %v", got)
	}
}

func TestDirMoveTimeoutValidation(t *testing.T) {
	for name, v := range map[string]string{"zero": "0s", "negative": "-1m", "not a duration": "slow", "bare number": "600"} {
		t.Run(name, func(t *testing.T) {
			_, _, err := parse(t, validYAML+"    limits:\n      dir_move_timeout: "+v+"\n")
			var errs config.Errors
			if !errors.As(err, &errs) || !strings.Contains(err.Error(), "remotes[0].limits.dir_move_timeout") {
				t.Fatalf("want an error on limits.dir_move_timeout, got %v", err)
			}
		})
	}
}

// NaN and infinity pass a "< 0" check and would break the limiter: refused.
func TestRequestsPerSecondMustBeFinite(t *testing.T) {
	for _, v := range []string{".nan", ".inf", "-.inf", "-1"} {
		t.Run(v, func(t *testing.T) {
			_, _, err := parse(t, validYAML+"    limits:\n      requests_per_second: "+v+"\n")
			if err == nil || !strings.Contains(err.Error(), "remotes[0].limits.requests_per_second") {
				t.Fatalf("want an error on limits.requests_per_second, got %v", err)
			}
		})
	}
	cfg, _, err := parse(t, validYAML+"    limits:\n      requests_per_second: 2.5\n      burst: 4\n")
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Remotes()[0].Limits; l.RequestsPerSecond != 2.5 || l.Burst != 4 {
		t.Errorf("limits %+v", l)
	}
}

// Trust by source address alone lets anything on a trusted network assert any
// identity: the load says so (#73).
func TestTrustedProxyWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, identity string
		wantNoSecret   bool
		wantWide       bool
	}{
		{"loopback needs no secret", "identity:\n  trusted_proxies: [127.0.0.1/32]\n", false, false},
		{"ipv6 loopback needs no secret", "identity:\n  trusted_proxies: [\"::1/128\"]\n", false, false},
		{"a private network without a secret", "identity:\n  trusted_proxies: [172.28.0.0/16]\n", true, false},
		{"a network with the secret set", "identity:\n  secret_env: SP_SECRET\n  trusted_proxies: [172.28.0.0/16]\n", false, false},
		{"a wide network without a secret", "identity:\n  trusted_proxies: [10.0.0.0/8]\n", true, true},
		{"a wide network even with the secret", "identity:\n  secret_env: SP_SECRET\n  trusted_proxies: [10.0.0.0/8]\n", false, true},
		{"everything", "identity:\n  trusted_proxies: [0.0.0.0/0]\n", true, true},
		{"a wide ipv6 network", "identity:\n  trusted_proxies: [\"fd00::/8\"]\n", true, true},
		{"no trusted proxies", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if _, _, err := parse(t, tc.identity+validYAML, config.WithLogger(logging.New(&buf, 0))); err != nil {
				t.Fatal(err)
			}
			out := buf.String()
			if got := strings.Contains(out, "any identity"); got != tc.wantNoSecret {
				t.Errorf("no-secret warning = %v, want %v\n%s", got, tc.wantNoSecret, out)
			}
			if got := strings.Contains(out, "wide network"); got != tc.wantWide {
				t.Errorf("wide-network warning = %v, want %v\n%s", got, tc.wantWide, out)
			}
			if strings.Contains(out, "SP_SECRET=") {
				t.Errorf("the secret leaked: %s", out)
			}
		})
	}
}

// With TolerateUpstreamFiles an unreadable CA, certificate or key does not fail the
// load: the remote carries the problem and the rest of the file, grants included,
// is still delivered, so one broken remote cannot hold up a revocation (#70).
func TestTolerateUpstreamFilesRecordsTheProblem(t *testing.T) {
	broken := strings.Replace(validYAML, "ca: ca.pem", "ca: absent.pem", 1)
	if _, _, err := parse(t, broken); err == nil {
		t.Fatal("an absent CA file loaded without the option")
	}
	cfg, _, err := parse(t, broken, config.TolerateUpstreamFiles())
	if err != nil {
		t.Fatalf("tolerant load failed: %v", err)
	}
	r := cfg.Remotes()[0]
	if len(r.FileProblems) != 1 || !strings.Contains(r.FileProblems[0], "upstream.ca") {
		t.Errorf("file problems = %v", r.FileProblems)
	}
	if len(r.Grants) != 1 {
		t.Errorf("grants = %v", r.Grants)
	}
	good, _, err := parse(t, validYAML, config.TolerateUpstreamFiles())
	if err != nil || len(good.Remotes()[0].FileProblems) != 0 {
		t.Errorf("a valid file reports problems: %v, %v", err, good)
	}
	// Anything but a file problem still fails the load.
	if _, _, err := parse(t, strings.Replace(broken, "mode: ro", "mode: admin", 1), config.TolerateUpstreamFiles()); err == nil {
		t.Error("a bad grant mode was tolerated")
	}
}
