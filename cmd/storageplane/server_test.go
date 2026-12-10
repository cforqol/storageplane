// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serveLocal runs a server made by newServer on a loopback listener and returns
// its address. tune may shorten the timeouts before it starts.
func serveLocal(t *testing.T, tune func(*http.Server)) string {
	t.Helper()
	s := newServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	if tune != nil {
		tune(s)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	return ln.Addr().String()
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

func TestNewServerCapsHeadersAt16KiB(t *testing.T) {
	if got := newServer(http.NotFoundHandler()).MaxHeaderBytes; got != 16<<10 {
		t.Errorf("MaxHeaderBytes = %d, want %d", got, 16<<10)
	}
}

// A keep-alive connection with no request is closed by the server once the
// idle timeout passes (#72).
func TestIdleKeepAliveConnectionIsClosed(t *testing.T) {
	addr := serveLocal(t, func(s *http.Server) { s.IdleTimeout = 100 * time.Millisecond })
	c := dial(t, addr)
	br := bufio.NewReader(c)
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: gw.test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	// Nothing more is sent: the next thing the client sees is the server hanging up.
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("read after idle = %v, want EOF (the connection was not closed)", err)
	}
}

// Oversized headers are refused with 431 and ordinary ones pass (#72).
func TestOversizedHeadersAreRefused(t *testing.T) {
	addr := serveLocal(t, nil)
	status := func(size int) int {
		c := dial(t, addr)
		req := "GET / HTTP/1.1\r\nHost: gw.test\r\nConnection: close\r\nX-Pad: " + strings.Repeat("a", size) + "\r\n\r\n"
		// The server may answer and close before the whole request is written.
		_, _ = io.WriteString(c, req)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%d byte header: %v", size, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := status(8 << 10); got != http.StatusOK {
		t.Errorf("8 KiB header: status %d, want 200", got)
	}
	if got := status(64 << 10); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("64 KiB header: status %d, want 431", got)
	}
}
