// SPDX-License-Identifier: AGPL-3.0-or-later

package itest_test

import (
	"context"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/itest"
	"github.com/cforqol/storageplane/internal/upstream"
)

// The write probe against real rclone: a writable backend passes and is left
// clean, a read-only one (rclone's http remote reports PutStream yet refuses
// writes) fails.
func TestProbeWriteAgainstRealRclone(t *testing.T) {
	itest.Require(t)

	t.Run("writable", func(t *testing.T) {
		c := itest.StartRclone(t, itest.LocalWebDAV(t)).Client(t)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := upstream.ProbeWrite(ctx, c); err != nil {
			t.Fatal(err)
		}
		entries, err := c.List(ctx, "/")
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("probe left %d entries behind", len(entries))
		}
	})

	t.Run("read-only", func(t *testing.T) {
		c := itest.StartRclone(t, itest.ReadOnlyHTTP(t, map[string]string{"a.txt": "x"})).Client(t)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := upstream.ProbeWrite(ctx, c); err == nil {
			t.Fatal("a read-only backend must fail the probe")
		}
	})
}
