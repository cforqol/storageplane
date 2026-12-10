// SPDX-License-Identifier: AGPL-3.0-or-later

// Package itest is the integration-test harness: it starts real rclone (and
// Garage) processes with throwaway certificates so tests can exercise the
// gateway's upstream layer end to end. It is imported by tests only.
//
// Gating is by environment variable, never by build tag:
//
//	STORAGEPLANE_INTEGRATION unset or 0   every integration test is skipped
//	STORAGEPLANE_INTEGRATION=1            tests run; a missing binary skips that test
//	STORAGEPLANE_INTEGRATION=required     tests run; a missing binary fails (used by CI)
//	STORAGEPLANE_RCLONE_BIN, STORAGEPLANE_GARAGE_BIN  override the binaries on PATH
package itest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Environment variables read by the harness.
const (
	EnvGate      = "STORAGEPLANE_INTEGRATION"
	EnvRcloneBin = "STORAGEPLANE_RCLONE_BIN"
	EnvGarageBin = "STORAGEPLANE_GARAGE_BIN"
)

// Mode says how strictly the integration prerequisites are enforced.
type Mode int

// Gating modes.
const (
	Off Mode = iota
	On
	Required
)

func modeFromEnv(v string) Mode {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false":
		return Off
	case "required":
		return Required
	}
	return On
}

// Require skips the test unless integration tests are enabled.
func Require(t testing.TB) {
	t.Helper()
	if modeFromEnv(os.Getenv(EnvGate)) == Off {
		t.Skipf("integration test: set %s=1 (or required) to run", EnvGate)
	}
}

// checkBinary decides what a missing prerequisite means in the given mode.
// At most one of skip and fail is non-empty.
func checkBinary(mode Mode, name, envVar, path string, err error) (skip, fail string) {
	if mode == Off {
		return fmt.Sprintf("integration disabled (set %s)", EnvGate), ""
	}
	if err == nil && path != "" {
		return "", ""
	}
	msg := fmt.Sprintf("%s not found (put it on PATH or set %s): %v", name, envVar, err)
	if mode == Required {
		return "", msg
	}
	return msg, ""
}

// binary resolves an executable, skipping or failing the test per the mode.
func binary(t testing.TB, name, envVar string) string {
	t.Helper()
	mode := modeFromEnv(os.Getenv(EnvGate))
	path, err := os.Getenv(envVar), error(nil)
	if path == "" {
		path, err = exec.LookPath(name)
	} else if _, err = os.Stat(path); err != nil { //nolint:gosec // path comes from the operator's own test environment
		path = ""
	}
	skip, fail := checkBinary(mode, name, envVar, path, err)
	if fail != "" {
		t.Fatal(fail)
	}
	if skip != "" {
		t.Skip(skip)
	}
	return path
}

var (
	portMu    sync.Mutex
	portsUsed = map[int]bool{}
)

// freePort returns a loopback TCP port that is free now and has not been handed
// out before in this process, so parallel starts do not collide.
func freePort(t testing.TB) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for range 100 {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("allocate port: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if !portsUsed[port] {
			portsUsed[port] = true
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// redact masks every non-empty secret in s.
func redact(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "<REDACTED>")
		}
	}
	return s
}

// outBuf keeps the tail of a process's output.
type outBuf struct {
	mu  sync.Mutex
	b   []byte
	max int
}

func (o *outBuf) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.b = append(o.b, p...)
	if o.max > 0 && len(o.b) > o.max {
		o.b = append([]byte(nil), o.b[len(o.b)-o.max:]...)
	}
	return len(p), nil
}

func (o *outBuf) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(bytes.Clone(o.b))
}

// isolatedEnv is the only environment child processes get: no RCLONE_*
// settings, no proxies, and a private HOME so no user config is read.
func isolatedEnv(home string) []string {
	return []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
}

// proc is a child process that is terminated and reaped on test cleanup.
type proc struct {
	t        testing.TB
	name     string
	cancel   context.CancelFunc
	cmd      *exec.Cmd
	out      *outBuf
	done     chan struct{}
	secrets  []string
	stopOnce sync.Once
}

func startProc(t testing.TB, name, bin string, args, env []string) *proc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out := &outBuf{max: 8 << 10}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // test harness runs operator-supplied binaries with a fixed profile
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start %s: %v", name, err)
	}
	p := &proc{t: t, name: name, cancel: cancel, cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(p.stop)
	return p
}

func (p *proc) pid() int { return p.cmd.Process.Pid }

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop terminates the process, waits for it, and dumps its redacted output if
// the test failed. It is safe to call more than once.
func (p *proc) stop() {
	p.stopOnce.Do(func() {
		p.cancel()
		<-p.done
		if p.t.Failed() {
			p.t.Logf("%s output (tail):\n%s", p.name, redact(p.out.String(), p.secrets...))
		}
	})
}

// waitFor polls fn until it returns nil or the timeout passes.
func waitFor(timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if errors.Is(err, errExited) {
			return err // no point waiting for a process that is gone
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %v: %w", timeout, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func waitTCP(addr string) error {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

var errExited = errors.New("process exited before becoming ready")
