// SPDX-License-Identifier: AGPL-3.0-or-later

// Package caps derives what each remote can do, from rclone's own feature
// report and the gateway's write probe (docs/rclone-capabilities.md).
//
// Everything fails closed: when the facts cannot be had, a remote is read-only
// and cannot move.
package caps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Capabilities is what one remote supports, as reported in the remotes listing.
type Capabilities struct {
	Writable     bool `json:"writable"`       // config allows writes and the write probe passed
	CanMove      bool `json:"can_move"`       // mv works (by copy and delete where the backend cannot move)
	MoveAtomic   bool `json:"move_atomic"`    // files and directories move in one step
	CanMkdir     bool `json:"can_mkdir"`      // mkdir is accepted; virtual when HasDirs is false
	HasDirs      bool `json:"has_dirs"`       // an empty directory persists
	CanStreamPut bool `json:"can_stream_put"` // put streams without knowing the size up front
	CanAbout     bool `json:"can_about"`      // free space can be asked of the backend
}

// Features is the "Features" map of `rclone backend features`.
type Features map[string]bool

// ParseFeatures reads the JSON report of `rclone backend features`. A report
// without a usable Features object is an error: it cannot be trusted.
func ParseFeatures(data []byte) (Features, error) {
	var rep struct {
		Features Features `json:"Features"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, fmt.Errorf("feature report: %w", err)
	}
	if rep.Features == nil {
		return nil, errors.New("feature report: no Features object")
	}
	return rep.Features, nil
}

// Derive applies the rules of docs/rclone-capabilities.md. writable already
// folds in config and the write probe; features say nothing about it, because
// a read-only backend reports write features as true. f may be nil.
func Derive(f Features, writable bool) Capabilities {
	return Capabilities{
		Writable:     writable,
		CanMove:      writable,
		MoveAtomic:   writable && f["Move"] && f["DirMove"],
		CanMkdir:     writable,
		HasDirs:      f["CanHaveEmptyDirectories"],
		CanStreamPut: writable,
		CanAbout:     f["About"],
	}
}

// Source gives the feature report of one rclone remote.
type Source interface {
	Features(ctx context.Context, remote, configFile string) (Features, error)
}

// Spec names the remote to resolve.
type Spec struct {
	Name     string // gateway name, for logs
	ReadOnly bool   // config says read_only
	Remote   string // rclone remote spec, e.g. "s3:bucket"
	Config   string // rclone config file, may be empty
}

// stepTimeout bounds the feature report and the write probe of one remote.
const stepTimeout = 30 * time.Second

// Resolve derives the capabilities of one remote at startup. src may be nil
// (no feature report is attempted); probe is the write probe. A failed feature
// report fails closed to the zero Capabilities; a failed write probe leaves the
// remote read-only. Startup always continues.
func Resolve(ctx context.Context, log *slog.Logger, s Spec, probe func(context.Context) error, src Source) Capabilities {
	var feats Features
	if src != nil {
		fctx, cancel := context.WithTimeout(ctx, stepTimeout)
		f, err := src.Features(fctx, s.Remote, s.Config)
		cancel()
		if err != nil {
			log.Warn("feature report failed: remote is served read-only, no move", "remote", s.Name, "err", err)
			return Capabilities{}
		}
		feats = f
	}
	writable := false
	if !s.ReadOnly {
		pctx, cancel := context.WithTimeout(ctx, stepTimeout)
		err := probe(pctx)
		cancel()
		if err != nil {
			log.Warn("write probe failed: remote is served read-only", "remote", s.Name, "err", err)
		} else {
			log.Info("write probe passed", "remote", s.Name)
			writable = true
		}
	}
	c := Derive(feats, writable)
	log.Info("capabilities derived", "remote", s.Name, "features_known", src != nil,
		"writable", c.Writable, "can_move", c.CanMove, "move_atomic", c.MoveAtomic, "can_mkdir", c.CanMkdir,
		"has_dirs", c.HasDirs, "can_stream_put", c.CanStreamPut, "can_about", c.CanAbout)
	return c
}
