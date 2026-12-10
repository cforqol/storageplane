// SPDX-License-Identifier: AGPL-3.0-or-later

package itest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/testpki"
)

func TestModeFromEnv(t *testing.T) {
	for in, want := range map[string]Mode{
		"": Off, "0": Off, "false": Off, "1": On, "true": On, "yes": On, "required": Required, "REQUIRED": Required,
	} {
		if got := modeFromEnv(in); got != want {
			t.Errorf("modeFromEnv(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestCheckBinary(t *testing.T) {
	missing := errors.New("not found")
	cases := []struct {
		name         string
		mode         Mode
		path         string
		err          error
		skip, failed bool
	}{
		{"off skips", Off, "", nil, true, false},
		{"on, present", On, "/bin/x", nil, false, false},
		{"on, missing skips", On, "", missing, true, false},
		{"required, missing fails", Required, "", missing, false, true},
		{"required, present", Required, "/bin/x", nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			skip, fail := checkBinary(tc.mode, "garage", "STORAGEPLANE_GARAGE_BIN", tc.path, tc.err)
			if (skip != "") != tc.skip || (fail != "") != tc.failed {
				t.Fatalf("skip=%q fail=%q", skip, fail)
			}
			if msg := skip + fail; msg != "" && tc.mode != Off && !strings.Contains(msg, "garage") {
				t.Errorf("message %q must name the binary", msg)
			}
		})
	}
}

func TestServeArgsUseTheMandatoryProfile(t *testing.T) {
	args := serveArgs("s3:bucket", "/c/rclone.conf", "127.0.0.1:9001", "/c/server.crt", "/c/server.key", "/c/ca.pem", "/c/cache")
	joined := " " + strings.Join(args, " ") + " "
	for _, want := range []string{
		" serve webdav s3:bucket ", " --config /c/rclone.conf ", " --addr 127.0.0.1:9001 ",
		" --cert /c/server.crt ", " --key /c/server.key ", " --client-ca /c/ca.pem ",
		" --min-tls-version tls1.2 ", " --vfs-cache-mode writes ", " --cache-dir /c/cache ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q: %v", want, args)
		}
	}
	for _, a := range args {
		if a == "--user" || a == "--pass" || strings.HasPrefix(a, "--rc") || strings.HasPrefix(a, "--htpasswd") {
			t.Errorf("forbidden flag %q", a)
		}
	}
}

func TestPlainBackendArgsAreLoopbackOnly(t *testing.T) {
	args := backendArgs("/data", "/c/empty.conf", "127.0.0.1:9002")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--addr 127.0.0.1:9002") || !strings.Contains(joined, "serve webdav /data") {
		t.Fatalf("args = %v", args)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--rc") {
			t.Errorf("forbidden flag %q", a)
		}
	}
}

func TestFreePortsAreDistinctAndLoopbackFree(t *testing.T) {
	seen := map[int]bool{}
	for i := 0; i < 50; i++ {
		p := freePort(t)
		if p <= 0 || seen[p] {
			t.Fatalf("port %d repeated or invalid", p)
		}
		seen[p] = true
	}
}

func TestRedact(t *testing.T) {
	got := redact("key=ABC secret=XYZ ABC", "ABC", "XYZ", "")
	if strings.Contains(got, "ABC") || strings.Contains(got, "XYZ") || strings.Count(got, "<REDACTED>") != 3 {
		t.Fatalf("redact = %q", got)
	}
}

func TestOutputBufferKeepsTheTail(t *testing.T) {
	b := &outBuf{max: 10}
	if _, err := b.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("XY")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "89abcdefXY" {
		t.Fatalf("tail = %q", got)
	}
}

func TestGarageConfig(t *testing.T) {
	cfg := garageConfig("/m", "/d", "deadbeef", 3901, 3900)
	for _, want := range []string{
		`metadata_dir = "/m"`, `data_dir = "/d"`, `rpc_bind_addr = "127.0.0.1:3901"`, `rpc_public_addr = "127.0.0.1:3901"`,
		`api_bind_addr = "127.0.0.1:3900"`, `rpc_secret = "deadbeef"`, `replication_factor = 1`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "0.0.0.0") {
		t.Error("garage must bind loopback only")
	}
}

func TestParseGarageKey(t *testing.T) {
	out := "==== ACCESS KEY INFORMATION ====\nKey ID:              GKabc123\nKey name:            k\nSecret key:          s3cr3tvalue\nCan create buckets:  false\n"
	id, secret, err := parseGarageKey(out)
	if err != nil || id != "GKabc123" || secret != "s3cr3tvalue" {
		t.Fatalf("got %q %q %v", id, secret, err)
	}
	if _, _, err := parseGarageKey("nothing useful"); err == nil {
		t.Fatal("expected an error for unparseable output")
	}
}

func TestRcloneS3Section(t *testing.T) {
	got := s3Section("AK", "SK", 3900)
	for _, want := range []string{"[s3]", "type = s3", "provider = Other", "access_key_id = AK", "secret_access_key = SK", "endpoint = http://127.0.0.1:3900"} {
		if !strings.Contains(got, want) {
			t.Errorf("section lacks %q", want)
		}
	}
}

func TestProcessLifecycleAndOutput(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	p := startProc(t, "sleeper", sh, []string{"-c", "echo hello; exec sleep 60"}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(p.out.String(), "hello") {
		if time.Now().After(deadline) {
			t.Fatal("output not captured")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.exited() {
		t.Fatal("process should be running")
	}
	pid := p.pid()
	p.stop()
	if !p.exited() {
		t.Fatal("process should have exited after stop")
	}
	if err := syscallKill0(pid); err == nil {
		t.Fatal("process is still alive after stop")
	}
	p.stop() // idempotent
}

func TestProcessEarlyExitIsDetected(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	p := startProc(t, "quick", sh, []string{"-c", "echo boom >&2; exit 3"}, nil)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("exit not observed")
	}
	if !p.exited() || !strings.Contains(p.out.String(), "boom") {
		t.Fatalf("exited=%v out=%q", p.exited(), p.out.String())
	}
}

func TestIsolatedEnvDropsAmbientRcloneSettings(t *testing.T) {
	t.Setenv("RCLONE_CONFIG", "/elsewhere")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	env := isolatedEnv("/home/x")
	for _, e := range env {
		if strings.HasPrefix(e, "RCLONE_") || strings.Contains(e, "PROXY") {
			t.Errorf("ambient setting leaked: %s", e)
		}
	}
	if !contains(env, "HOME=/home/x") {
		t.Errorf("HOME not set: %v", env)
	}
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func syscallKill0(pid int) error { return syscall.Kill(pid, 0) }

// fakeTB records Skip/Fatal instead of ending the test, so the harness's
// failure branches can be exercised. Unimplemented methods panic on the nil
// embedded interface.
type fakeTB struct {
	testing.TB
	skipped, fatal string
	failed         bool
	logs           []string
}

type stopRun struct{}

func (f *fakeTB) Helper()                   {}
func (f *fakeTB) Failed() bool              { return f.failed }
func (f *fakeTB) Cleanup(func())            {}
func (f *fakeTB) Logf(s string, a ...any)   { f.logs = append(f.logs, fmt.Sprintf(s, a...)) }
func (f *fakeTB) Skipf(s string, a ...any)  { f.skipped = fmt.Sprintf(s, a...); panic(stopRun{}) }
func (f *fakeTB) Skip(a ...any)             { f.skipped = fmt.Sprint(a...); panic(stopRun{}) }
func (f *fakeTB) Fatalf(s string, a ...any) { f.fatal = fmt.Sprintf(s, a...); panic(stopRun{}) }
func (f *fakeTB) Fatal(a ...any)            { f.fatal = fmt.Sprint(a...); panic(stopRun{}) }
func (f *fakeTB) TempDir() string           { return os.TempDir() }

func run(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(stopRun); !ok {
				panic(r)
			}
		}
	}()
	fn()
}

func TestRequireHonoursTheGate(t *testing.T) {
	t.Setenv(EnvGate, "")
	f := &fakeTB{}
	run(func() { Require(f) })
	if !strings.Contains(f.skipped, EnvGate) {
		t.Fatalf("skipped = %q", f.skipped)
	}
	t.Setenv(EnvGate, "1")
	f = &fakeTB{}
	run(func() { Require(f) })
	if f.skipped != "" || f.fatal != "" {
		t.Fatalf("enabled gate must not skip: %+v", f)
	}
}

func TestBinaryResolution(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-binary")
	t.Setenv(EnvRcloneBin, missing)

	t.Setenv(EnvGate, "1")
	f := &fakeTB{}
	run(func() { binary(f, "rclone", EnvRcloneBin) })
	if !strings.Contains(f.skipped, "rclone") {
		t.Fatalf("mode On must skip naming the binary, got skip=%q fatal=%q", f.skipped, f.fatal)
	}

	t.Setenv(EnvGate, "required")
	f = &fakeTB{}
	run(func() { binary(f, "rclone", EnvRcloneBin) })
	if !strings.Contains(f.fatal, "rclone") || f.skipped != "" {
		t.Fatalf("mode Required must fail, got skip=%q fatal=%q", f.skipped, f.fatal)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvRcloneBin, self)
	f = &fakeTB{}
	var got string
	run(func() { got = binary(f, "rclone", EnvRcloneBin) })
	if got != self || f.fatal != "" || f.skipped != "" {
		t.Fatalf("got %q %+v", got, f)
	}

	t.Setenv(EnvRcloneBin, "")
	f = &fakeTB{}
	run(func() { binary(f, "definitely-not-a-real-binary-xyz", EnvRcloneBin) })
	if f.fatal == "" {
		t.Fatal("a name that is not on PATH must fail in required mode")
	}
}

func TestEntryPointsFailFastWithoutBinaries(t *testing.T) {
	missing := t.TempDir()
	t.Setenv(EnvGate, "required")
	t.Setenv(EnvRcloneBin, filepath.Join(missing, "rclone"))
	t.Setenv(EnvGarageBin, filepath.Join(missing, "garage"))
	for name, fn := range map[string]func(*fakeTB){
		"LocalWebDAV":   func(f *fakeTB) { LocalWebDAV(f) },
		"StartRclone":   func(f *fakeTB) { StartRclone(f, &Backend{}) },
		"Garage":        func(f *fakeTB) { Garage(f) },
		"RequireGarage": func(f *fakeTB) { RequireGarage(f) },
	} {
		f := &fakeTB{}
		run(func() { fn(f) })
		if f.fatal == "" {
			t.Errorf("%s did not fail without its binary", name)
		}
	}
}

func TestStartupFailuresAreReported(t *testing.T) {
	dir := t.TempDir()
	dies := filepath.Join(dir, "dies")
	if err := os.WriteFile(dies, []byte("#!/bin/sh\necho died >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvGate, "1")
	t.Setenv(EnvRcloneBin, dies)
	t.Setenv(EnvGarageBin, dies)
	for name, fn := range map[string]func(*fakeTB){
		"LocalWebDAV": func(f *fakeTB) { LocalWebDAV(f) },
		"StartRclone": func(f *fakeTB) { StartRclone(f, &Backend{Remote: "x:", Config: "[x]\ntype = memory\n"}) },
		"Garage":      func(f *fakeTB) { Garage(f) },
	} {
		f := &fakeTB{}
		run(func() { fn(f) })
		if f.fatal == "" || f.skipped != "" {
			t.Errorf("%s: fatal=%q skipped=%q; a process that dies must fail the test", name, f.fatal, f.skipped)
		}
	}
}

func TestStartProcMissingBinary(t *testing.T) {
	f := &fakeTB{}
	run(func() { startProc(f, "ghost", filepath.Join(t.TempDir(), "nope"), nil, nil) })
	if !strings.Contains(f.fatal, "start ghost") {
		t.Fatalf("fatal = %q", f.fatal)
	}
}

func TestStopDumpsRedactedOutputOnFailure(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	f := &fakeTB{failed: true}
	p := startProc(f, "leaky", sh, []string{"-c", "echo topsecret123; exec sleep 60"}, nil)
	p.secrets = []string{"topsecret123"}
	if err := waitFor(5*time.Second, func() error {
		if !strings.Contains(p.out.String(), "topsecret123") {
			return errors.New("no output yet")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.stop()
	all := strings.Join(f.logs, "\n")
	if strings.Contains(all, "topsecret123") || !strings.Contains(all, "<REDACTED>") {
		t.Fatalf("logs = %q", all)
	}
}

func TestWaitForAndWaitTCP(t *testing.T) {
	if err := waitFor(time.Second, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(50*time.Millisecond, func() error { return errors.New("nope") }); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := waitTCP(addr); err != nil {
		t.Fatalf("open port: %v", err)
	}
	_ = ln.Close()
	if err := waitTCP(addr); err == nil {
		t.Fatal("closed port must fail")
	}
}

func TestFrontHelpersFailOnBrokenMaterial(t *testing.T) {
	empty := t.TempDir()
	f := &fakeTB{}
	front := &Front{Addr: "127.0.0.1:1"}
	front.Remote.Upstream.CA = filepath.Join(empty, "missing.pem")
	run(func() { _ = front.Probe(f, "") })
	if f.fatal == "" {
		t.Error("Probe must fail on an unreadable CA")
	}

	pki := t.TempDir()
	testpki.Write(t, pki)
	front.Remote.Upstream.CA = filepath.Join(pki, "ca.pem")
	f = &fakeTB{}
	run(func() { _ = front.Probe(f, empty) })
	if f.fatal == "" {
		t.Error("Probe must fail on a missing client certificate")
	}
	f = &fakeTB{}
	var err error
	run(func() { err = front.Probe(f, "") })
	if err == nil {
		t.Error("Probe against a closed port must return an error")
	}
	f = &fakeTB{}
	run(func() { front.Client(f) })
	if f.fatal == "" {
		t.Error("Client must fail without valid remote config")
	}
}
