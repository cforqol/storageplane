// Package space asks the backend how much room is left, for the free-space
// check of a put. rclone serve webdav exposes no quota, so the answer comes
// from `rclone about --json`, run without a shell like the feature report
// (ADR 0003, ADR 0007). The gateway keeps no usage counters: it only relays
// what the backend reports.
package space

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
)

const (
	// TTL is how long an answer, or a failure, is reused. About can be slow
	// on remote backends, so it is never asked per request.
	TTL = 30 * time.Second
	// askTimeout bounds one run of the rclone binary.
	askTimeout = 15 * time.Second
)

// Spec names the remote to ask about.
type Spec struct {
	Bin    string // path of the rclone binary
	Remote string // rclone remote spec
	Config string // optional rclone config file
	Name   string // the gateway's name for the remote, for logs
}

// About reports the free space of one remote.
type About struct {
	spec Spec
	run  caps.Runner
	now  func() time.Time
	log  *slog.Logger

	mu    sync.Mutex
	free  int64
	known bool
	at    time.Time
	asked bool
}

// NewAbout returns an About. A nil run executes the binary directly, a nil now
// uses the wall clock.
func NewAbout(spec Spec, run caps.Runner, now func() time.Time, log *slog.Logger) *About {
	if run == nil {
		run = caps.ExecRunner
	}
	if now == nil {
		now = time.Now
	}
	return &About{spec: spec, run: run, now: now, log: log}
}

// Free returns the free bytes the backend reports. known is false when the
// backend reports none or the report failed; the caller then lets the write
// through, because the backend still refuses a full disk itself.
func (a *About) Free(ctx context.Context) (free int64, known bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.asked && a.now().Sub(a.at) < TTL {
		return a.free, a.known
	}
	free, err := a.ask(ctx)
	if err != nil && ctx.Err() != nil {
		return 0, false // the caller gave up; that says nothing about the backend
	}
	a.asked, a.at = true, a.now()
	a.free, a.known = free, err == nil
	if err != nil {
		// The error never carries the remote spec, which can hold credentials.
		a.log.Warn("free space unknown: rclone about failed", "remote", a.spec.Name, "reason", err.Error())
		return 0, false
	}
	a.log.Debug("free space read", "remote", a.spec.Name, "free", free)
	return free, true
}

func (a *About) ask(ctx context.Context) (int64, error) {
	if a.spec.Remote == "" || strings.HasPrefix(a.spec.Remote, "-") {
		return 0, errors.New("not an rclone remote spec")
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	var args []string
	if a.spec.Config != "" {
		args = append(args, "--config", a.spec.Config)
	}
	args = append(args, "about", "--json", a.spec.Remote)
	out, err := a.run(ctx, a.spec.Bin, args...)
	if err != nil {
		return 0, errors.New("command failed")
	}
	var rep struct {
		Free *int64 `json:"free"`
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		return 0, errors.New("report is not JSON")
	}
	if rep.Free == nil || *rep.Free < 0 {
		return 0, errors.New("report has no usable free space")
	}
	return *rep.Free, nil
}
