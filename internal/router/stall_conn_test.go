// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// endless yields zero bytes for ever and tells when the router closes it.
type endless struct {
	once   sync.Once
	closed chan struct{}
}

func (e *endless) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func (e *endless) Close() error {
	e.once.Do(func() { close(e.closed) })
	return nil
}

// A reader that stops reading is cut off on a real connection: the handler
// ends and the upstream body is closed once the idle deadline passes (#72).
func TestStalledGetReaderIsCutOff(t *testing.T) {
	body := &endless{closed: make(chan struct{})}
	b := &fakeBackend{obj: &upstream.Object{Body: body, Status: 200, Size: -1}}
	srv := httptest.NewServer(router.New(router.WithRemote("docs", b, router.Writable(), router.IdleTimeout(100*time.Millisecond))))
	defer srv.Close()

	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET /r/docs/get?path=/big HTTP/1.1\r\nHost: gw.test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// The client never reads: the socket buffers fill, a write blocks and its
	// deadline fires.
	select {
	case <-body.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a get reader that stopped reading was never cut off")
	}
}

// A reader that is slow but keeps reading is not cut off, although the whole
// transfer takes longer than the idle timeout (#72). The pace is a 10 ms pause per
// read of at most 64 KiB, so the transfer lasts at least (size/64 KiB - 1) * 10 ms =
// 310 ms whatever the machine does, longer than the 250 ms idle timeout, while the
// longest gap between two reads stays 25 times shorter than it.
func TestSlowButProgressingGetReaderIsNotCutOff(t *testing.T) {
	const size = 2 << 20
	body := &zeros{left: size}
	b := &fakeBackend{obj: &upstream.Object{Body: io.NopCloser(body), Status: 200, Size: size}}
	const idle = 250 * time.Millisecond
	srv := httptest.NewServer(router.New(router.WithRemote("docs", b, router.Writable(), router.IdleTimeout(idle))))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/r/docs/get?path=/big") //nolint:noctx // local test server
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	start := time.Now()
	buf := make([]byte, 64<<10)
	total := 0
	for {
		n, err := resp.Body.Read(buf)
		total += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("cut off after %d of %d bytes: %v", total, size, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if total != size {
		t.Fatalf("read %d of %d bytes", total, size)
	}
	if time.Since(start) < idle {
		t.Fatalf("transfer took %v, shorter than the idle timeout %v: the test proves nothing", time.Since(start), idle)
	}
}
