// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// deadlineRecorder is a ResponseWriter that supports write deadlines, as the
// net/http server's does, and remembers them.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadlines = append(d.deadlines, t)
	return nil
}

func getWith(t *testing.T, idle time.Duration, size int) *deadlineRecorder {
	t.Helper()
	b := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(&zeros{left: size}), Status: 200, Size: int64(size)}}
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	h := router.New(router.WithRemote("docs", b, router.Writable(), router.IdleTimeout(idle)))
	h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://gw.test/r/docs/get?path=/big", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("code %d", w.Code)
	}
	return w
}

// A reader that stops reading must not hold a connection and an upstream
// stream forever: every write of a get body has an idle deadline, cleared when
// the response is done (#72).
func TestGetBodyWritesCarryAnIdleDeadline(t *testing.T) {
	const idle = 30 * time.Second
	start := time.Now()
	w := getWith(t, idle, 1<<20)
	if len(w.deadlines) < 3 {
		t.Fatalf("%d deadlines set for a 1 MiB body, want one per write and a final clear", len(w.deadlines))
	}
	for _, d := range w.deadlines[:len(w.deadlines)-1] {
		if d.Before(start.Add(idle)) || d.After(time.Now().Add(idle)) {
			t.Errorf("deadline %v is not about %v from the write", d, idle)
		}
	}
	if last := w.deadlines[len(w.deadlines)-1]; !last.IsZero() {
		t.Errorf("the deadline is not cleared at the end: %v", last)
	}
}

func TestGetWithoutAnIdleTimeoutSetsNoDeadline(t *testing.T) {
	if w := getWith(t, 0, 1<<20); len(w.deadlines) != 0 {
		t.Errorf("%d deadlines set although idle_timeout is 0", len(w.deadlines))
	}
}
