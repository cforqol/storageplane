// SPDX-License-Identifier: AGPL-3.0-or-later

package caps_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cforqol/storageplane/internal/caps"
)

func TestCLIRunsBackendFeaturesWithoutAShell(t *testing.T) {
	var gotName string
	var gotArgs []string
	c := caps.NewCLI("/usr/bin/rclone", func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return []byte(localReport), nil
	})
	f, err := c.Features(context.Background(), "s3:bucket", "/etc/rclone.conf")
	if err != nil || !f["Move"] {
		t.Fatalf("features %v, err %v", f, err)
	}
	if gotName != "/usr/bin/rclone" || strings.Join(gotArgs, " ") != "--config /etc/rclone.conf backend features s3:bucket" {
		t.Errorf("ran %s %v", gotName, gotArgs)
	}
}

func TestCLIWithoutAConfigFileOmitsTheFlag(t *testing.T) {
	var gotArgs []string
	c := caps.NewCLI("rclone", func(_ context.Context, _ string, args ...string) ([]byte, error) {
		gotArgs = args
		return []byte(s3Report), nil
	})
	if _, err := c.Features(context.Background(), "s3:bucket", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotArgs, " ") != "backend features s3:bucket" {
		t.Errorf("args %v", gotArgs)
	}
}

func TestCLIErrors(t *testing.T) {
	boom := errors.New("exit status 3")
	for name, tc := range map[string]struct {
		remote string
		run    caps.Runner
	}{
		"run fails":              {"s3:b", func(context.Context, string, ...string) ([]byte, error) { return nil, boom }},
		"unparsable report":      {"s3:b", func(context.Context, string, ...string) ([]byte, error) { return []byte("oops"), nil }},
		"remote looks like flag": {"--rc", func(context.Context, string, ...string) ([]byte, error) { t.Fatal("must not run"); return nil, nil }},
	} {
		if _, err := caps.NewCLI("rclone", tc.run).Features(context.Background(), tc.remote, ""); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The default runner really executes a program and returns its stdout; a
// program that is not there is an error, not a panic.
func TestDefaultRunner(t *testing.T) {
	out, err := caps.NewCLI("echo", nil).Features(context.Background(), "x:y", "")
	if err == nil {
		t.Fatalf("echo printed %v and was accepted as a feature report", out)
	}
	if _, err := caps.NewCLI("/nonexistent/rclone-bin", nil).Features(context.Background(), "x:y", ""); err == nil {
		t.Fatal("missing binary accepted")
	}
}
