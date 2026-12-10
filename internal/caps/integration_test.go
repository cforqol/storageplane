// SPDX-License-Identifier: AGPL-3.0-or-later

package caps_test

import (
	"context"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/itest"
)

// The feature report of real rclone backends, read through the real CLI and
// derived: the facts of docs/rclone-capabilities.md, observed rather than
// assumed.
func TestFeatureReportOfRealRclone(t *testing.T) {
	itest.Require(t)
	cli := caps.NewCLI(itest.RcloneBinary(t), nil)
	for _, tc := range []struct {
		name string
		b    *itest.Backend
		want caps.Capabilities // as a writable remote
	}{
		{"memory: no empty dirs, no atomic move, no about", itest.Memory(t),
			caps.Capabilities{Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true}},
		{"webdav: everything", itest.LocalWebDAV(t),
			caps.Capabilities{Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			f, err := cli.Features(ctx, tc.b.Remote, tc.b.WriteConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			if got := caps.Derive(f, true); got != tc.want {
				t.Errorf("derived %+v from %v, want %+v", got, f, tc.want)
			}
		})
	}

	t.Run("unknown remote fails", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		b := itest.Memory(t)
		if _, err := cli.Features(ctx, "nosuchremote:", b.WriteConfig(t)); err == nil {
			t.Fatal("a remote rclone does not know must fail the report")
		}
	})
}
