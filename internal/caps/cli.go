// SPDX-License-Identifier: AGPL-3.0-or-later

package caps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Runner executes a program and returns its stdout.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// CLI reads the feature report by running `rclone backend features`. The rc API
// is not used: it exposes every remote in the config (ADR 0003).
type CLI struct {
	bin string
	run Runner
}

// NewCLI returns a Source that runs the rclone binary bin. A nil run executes
// the program directly, without a shell.
func NewCLI(bin string, run Runner) *CLI {
	if run == nil {
		run = ExecRunner
	}
	return &CLI{bin: bin, run: run}
}

// ExecRunner runs the program directly, without a shell, and drops stderr.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the binary path is supplied by the operator; args are not shell-interpreted
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		// Stderr is dropped: it can quote the remote spec and credentials.
		return nil, err
	}
	return out.Bytes(), nil
}

// Features implements Source.
func (c *CLI) Features(ctx context.Context, remote, configFile string) (Features, error) {
	if remote == "" || strings.HasPrefix(remote, "-") {
		return nil, errors.New("not an rclone remote spec")
	}
	var args []string
	if configFile != "" {
		args = append(args, "--config", configFile)
	}
	args = append(args, "backend", "features", remote)
	out, err := c.run(ctx, c.bin, args...)
	if err != nil {
		return nil, fmt.Errorf("rclone backend features: %w", err)
	}
	return ParseFeatures(out)
}
