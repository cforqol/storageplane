// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

// ProbePrefix starts the name of every object the write probe creates, so the
// gateway can recognise (and hide) them.
const ProbePrefix = ".storageplane-probe-"

const (
	probeSize    = 32
	probeIDSize  = 16
	probeCleanup = 10 * time.Second
)

// ProbeWrite checks that the upstream really accepts writes. Under a random
// gateway-owned directory name it creates the directory (MKCOL), PUTs a random
// object into it, GETs it back and compares the bytes, then DELETEs the
// directory with the object in it.
//
// The directory comes first because rclone's write cache acknowledges a PUT on
// a read-only backend and serves it back until the upload fails later, whereas
// MKCOL is refused at once (docs/rclone-capabilities.md). Every step must
// succeed; the error names the step and never the path. Cleanup is attempted
// even when a later step failed or ctx has expired.
//
// It is a function, not a Client method: the client exposes only the six
// storage operations.
func ProbeWrite(ctx context.Context, c *Client) (err error) {
	id := make([]byte, probeIDSize)
	payload := make([]byte, probeSize)
	for _, b := range [][]byte{id, payload} {
		if _, rerr := rand.Read(b); rerr != nil {
			return fmt.Errorf("probe: random: %w", rerr)
		}
	}
	dir := "/" + ProbePrefix + hex.EncodeToString(id)
	obj := dir + "/probe"

	if merr := c.Mkdir(ctx, dir); merr != nil {
		return fmt.Errorf("probe mkdir: %w", merr)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanup)
		defer cancel()
		if derr := c.Delete(dctx, dir); derr != nil {
			err = errors.Join(err, fmt.Errorf("probe delete: %w", derr))
		}
	}()

	if perr := c.Put(ctx, obj, bytes.NewReader(payload), int64(len(payload))); perr != nil {
		return fmt.Errorf("probe put: %w", perr)
	}
	o, gerr := c.Get(ctx, obj, nil)
	if gerr != nil {
		return fmt.Errorf("probe get: %w", gerr)
	}
	defer func() { _ = o.Body.Close() }()
	got, rerr := io.ReadAll(io.LimitReader(o.Body, probeSize+1))
	if rerr != nil {
		return fmt.Errorf("probe get: read: %w", rerr)
	}
	if !bytes.Equal(got, payload) {
		return errors.New("probe get: content differs from what was written")
	}
	return nil
}
