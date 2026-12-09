// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/upstream"
)

// memDAV is a tiny in-memory PUT/GET/DELETE store.
type memDAV struct {
	mu    sync.Mutex
	files map[string]string
}

func (m *memDAV) handler(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		m.files[r.URL.Path] = string(b)
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet:
		v, ok := m.files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, v)
	case "MKCOL":
		m.files[r.URL.Path+"/"] = ""
		w.WriteHeader(http.StatusCreated)
	case http.MethodDelete:
		for k := range m.files {
			if k == r.URL.Path || strings.HasPrefix(k, r.URL.Path+"/") {
				delete(m.files, k)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func probeCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestProbeWriteSucceedsAndCleansUp(t *testing.T) {
	m := &memDAV{files: map[string]string{}}
	e := start(t, "", m.handler)
	if err := upstream.ProbeWrite(probeCtx(t), e.client(t)); err != nil {
		t.Fatal(err)
	}
	if len(m.files) != 0 {
		t.Errorf("probe object left behind: %v", m.files)
	}
	if got := strings.Join(e.hits.methods(), ","); got != "DELETE,GET,MKCOL,PUT" {
		t.Errorf("methods = %s", got)
	}
}

func TestProbeWriteUsesADifferentObjectEachTime(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	m := &memDAV{files: map[string]string{}}
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			mu.Lock()
			seen[r.URL.Path] = true
			mu.Unlock()
		}
		m.handler(w, r)
	})
	c := e.client(t)
	for i := 0; i < 3; i++ {
		if err := upstream.ProbeWrite(probeCtx(t), c); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 3 {
		t.Errorf("object names repeated: %v", seen)
	}
	for p := range seen {
		if !strings.HasPrefix(p, "/"+upstream.ProbePrefix) {
			t.Errorf("probe name %q lacks the gateway-owned prefix", p)
		}
	}
}

// A read-only upstream refuses the PUT: the probe fails, and says nothing about the path.
func TestProbeWriteFailsOnReadOnlyUpstream(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusMethodNotAllowed) })
	err := upstream.ProbeWrite(probeCtx(t), e.client(t))
	if err == nil || strings.Contains(err.Error(), upstream.ProbePrefix) {
		t.Fatalf("err = %v", err)
	}
}

// An upstream that accepts the PUT but serves other bytes back is not writable.
func TestProbeWriteFailsWhenContentDiffers(t *testing.T) {
	deleted := false
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			_, _ = io.WriteString(w, "something else")
		case http.MethodDelete:
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		}
	})
	err := upstream.ProbeWrite(probeCtx(t), e.client(t))
	if err == nil || !strings.Contains(err.Error(), "content") {
		t.Fatalf("err = %v", err)
	}
	if !deleted {
		t.Error("the probe object must still be removed")
	}
}

func TestProbeWriteFailsWhenTheObjectIsNotThere(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	if err := upstream.ProbeWrite(probeCtx(t), e.client(t)); err == nil {
		t.Fatal("want an error")
	}
}

func TestProbeWriteFailsWhenDeleteIsRefused(t *testing.T) {
	m := &memDAV{files: map[string]string{}}
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		m.handler(w, r)
	})
	if err := upstream.ProbeWrite(probeCtx(t), e.client(t)); err == nil {
		t.Fatal("a store that cannot clean up after itself must not count as writable")
	}
}

// The probe cleans up even when the caller's deadline has run out meanwhile.
func TestProbeWriteDeletesAfterTheCallerGaveUp(t *testing.T) {
	m := &memDAV{files: map[string]string{}}
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			time.Sleep(300 * time.Millisecond)
		}
		m.handler(w, r)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := upstream.ProbeWrite(ctx, e.client(t)); err == nil {
		t.Fatal("want a timeout error")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		n := len(m.files)
		m.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("probe object left behind: %v", m.files)
}
