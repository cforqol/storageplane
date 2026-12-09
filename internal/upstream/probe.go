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

// ProbeWrite checks that the upstream really accepts writes: it PUTs a random
// object under a gateway-owned name, GETs it back and compares the bytes, then
// DELETEs it. Rclone's feature report cannot tell a read-only backend from a
// writable one, so only an actual write can. Every step must succeed; the error
// names the step and never the object path. The delete is attempted even when
// an earlier step failed or ctx has expired.
func (c *Client) ProbeWrite(ctx context.Context) (err error) {
	id := make([]byte, probeIDSize)
	payload := make([]byte, probeSize)
	for _, b := range [][]byte{id, payload} {
		if _, rerr := rand.Read(b); rerr != nil {
			return fmt.Errorf("probe: random: %w", rerr)
		}
	}
	p := "/" + ProbePrefix + hex.EncodeToString(id)

	if perr := c.Put(ctx, p, bytes.NewReader(payload), int64(len(payload))); perr != nil {
		return fmt.Errorf("probe put: %w", perr)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanup)
		defer cancel()
		if derr := c.Delete(dctx, p); derr != nil {
			err = errors.Join(err, fmt.Errorf("probe delete: %w", derr))
		}
	}()

	obj, gerr := c.Get(ctx, p, nil)
	if gerr != nil {
		return fmt.Errorf("probe get: %w", gerr)
	}
	defer func() { _ = obj.Body.Close() }()
	got, rerr := io.ReadAll(io.LimitReader(obj.Body, probeSize+1))
	if rerr != nil {
		return fmt.Errorf("probe get: read: %w", rerr)
	}
	if !bytes.Equal(got, payload) {
		return errors.New("probe get: content differs from what was written")
	}
	return nil
}
