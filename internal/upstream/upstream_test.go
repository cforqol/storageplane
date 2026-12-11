// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/testpki"
	"github.com/cforqol/storageplane/internal/upstream"
)

type env struct {
	remote config.Remote
	dir    string
	srv    *httptest.Server
	m      *testpki.Material
	hits   *hitLog
}

type hitLog struct {
	mu sync.Mutex
	n  int
	ms []string
}

func (h *hitLog) add(m string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n++
	h.ms = append(h.ms, m)
}

func (h *hitLog) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func (h *hitLog) methods() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := map[string]bool{}
	for _, m := range h.ms {
		set[m] = true
	}
	var out []string
	for m := range set {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func remoteFor(dir, url string) config.Remote {
	return config.Remote{Name: "files", Upstream: config.Upstream{
		URL:  url,
		CA:   filepath.Join(dir, "ca.pem"),
		Cert: filepath.Join(dir, "client.crt"),
		Key:  filepath.Join(dir, "client.key"),
	}}
}

// start runs a mutual-TLS server whose handler is wrapped by a hit counter.
func start(t *testing.T, base string, h http.HandlerFunc) *env {
	t.Helper()
	dir := t.TempDir()
	testpki.Write(t, dir)
	return startWith(t, dir, testpki.New(t, dir), base, h)
}

func startWith(t *testing.T, dir string, m *testpki.Material, base string, h http.HandlerFunc) *env {
	t.Helper()
	hits := &hitLog{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.add(r.Method)
		h(w, r)
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{m.Server},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    m.CAPool,
		MinVersion:   tls.VersionTLS12,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &env{remote: remoteFor(dir, srv.URL+base), dir: dir, srv: srv, m: m, hits: hits}
}

func (e *env) client(t *testing.T, opts ...upstream.Option) *upstream.Client {
	t.Helper()
	c, err := upstream.New(e.remote, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func kindOf(t *testing.T, err error) upstream.Kind {
	t.Helper()
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		t.Fatalf("want *upstream.Error, got %T: %v", err, err)
	}
	return ue.Kind
}

func statusOf(t *testing.T, err error) int {
	t.Helper()
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		t.Fatalf("want *upstream.Error, got %T: %v", err, err)
	}
	return ue.Status
}

func multistatus(resps ...string) string {
	return `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">` + strings.Join(resps, "") + `</D:multistatus>`
}

func entry(href string, dir bool, size int, etag string) string {
	rt := ""
	if dir {
		rt = "<D:collection/>"
	}
	return fmt.Sprintf(`<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype>%s</D:resourcetype>`+
		`<D:getcontentlength>%d</D:getcontentlength><D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>`+
		`<D:getetag>%s</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, href, rt, size, etag)
}

func write207(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, body)
}

func okHandler(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }

// ---- construction ----------------------------------------------------------

func TestNewErrorsNameTheField(t *testing.T) {
	dir := t.TempDir()
	testpki.Write(t, dir)
	p := func(n string) string { return filepath.Join(dir, n) }
	missing := p("nope.pem")
	cases := []struct {
		name   string
		mut    func(*config.Remote)
		wantIn string
	}{
		{"http scheme", func(r *config.Remote) { r.Upstream.URL = "http://127.0.0.1:1" }, "upstream.url"},
		{"unparseable url", func(r *config.Remote) { r.Upstream.URL = "https://[::1" }, "upstream.url"},
		{"no host", func(r *config.Remote) { r.Upstream.URL = "https:///x" }, "upstream.url"},
		{"ca missing", func(r *config.Remote) { r.Upstream.CA = missing }, "upstream.ca"},
		{"ca not pem", func(r *config.Remote) { r.Upstream.CA = p("garbage.pem") }, "upstream.ca"},
		{"cert missing", func(r *config.Remote) { r.Upstream.Cert = missing }, "upstream.cert"},
		{"cert not pem", func(r *config.Remote) { r.Upstream.Cert = p("garbage.pem") }, "upstream.cert"},
		{"key missing", func(r *config.Remote) { r.Upstream.Key = missing }, "upstream.key"},
		{"key not pem", func(r *config.Remote) { r.Upstream.Key = p("garbage.pem") }, "upstream.key"},
		{"pair mismatch", func(r *config.Remote) { r.Upstream.Key = p("other.key") }, "upstream.key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := remoteFor(dir, "https://127.0.0.1:9001")
			tc.mut(&r)
			c, err := upstream.New(r)
			if err == nil {
				c.Close()
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Errorf("error %q does not name %q", err, tc.wantIn)
			}
		})
	}
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	e := start(t, "", okHandler)
	for name, opt := range map[string]upstream.Option{
		"connect":   upstream.WithConnectTimeout(0),
		"handshake": upstream.WithTLSHandshakeTimeout(-time.Second),
		"response":  upstream.WithResponseTimeout(0),
	} {
		if c, err := upstream.New(e.remote, opt); err == nil {
			c.Close()
			t.Errorf("%s: expected an error", name)
		}
	}
	if c, err := upstream.New(e.remote, nil); err != nil {
		t.Errorf("nil option must be ignored: %v", err)
	} else {
		c.Close()
	}
}

func TestDefaults(t *testing.T) {
	if upstream.DefaultConnectTimeout != 5*time.Second ||
		upstream.DefaultTLSHandshakeTimeout != 5*time.Second ||
		upstream.DefaultResponseTimeout != 30*time.Second {
		t.Fatal("documented defaults changed")
	}
}

func TestExposesExactlySixOperations(t *testing.T) {
	var names []string
	typ := reflect.TypeOf(&upstream.Client{})
	for i := 0; i < typ.NumMethod(); i++ {
		names = append(names, typ.Method(i).Name)
	}
	sort.Strings(names)
	want := []string{"Close", "Delete", "Get", "List", "Mkdir", "Move", "Put", "Stat"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("exported methods = %v, want %v", names, want)
	}
}

func TestTwoClientsDoNotInterfere(t *testing.T) {
	a := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	b := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	ca, cb := a.client(t), b.client(t)
	if err := ca.Mkdir(context.Background(), "/x"); err != nil {
		t.Fatal(err)
	}
	if err := cb.Mkdir(context.Background(), "/x"); err != nil {
		t.Fatal(err)
	}
	if a.hits.count() != 1 || b.hits.count() != 1 {
		t.Fatalf("hits a=%d b=%d", a.hits.count(), b.hits.count())
	}
}

func TestConcurrentUse(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		write207(w, multistatus(entry(r.URL.Path, false, 1, `"e"`)))
	})
	c := e.client(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Stat(context.Background(), "/f"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// ---- paths -----------------------------------------------------------------

func TestInvalidPathsRejectedBeforeNetwork(t *testing.T) {
	e := start(t, "", okHandler)
	c := e.client(t)
	ctx := context.Background()
	for _, p := range []string{"", "x", "a/b", "/a/../b", "/..", "/a//b", "//evil.com/x", "/a/./b", "/a/", "/a\x00b", "/a\nb", "/a\x7f"} {
		if _, err := c.Stat(ctx, p); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("Stat(%q) = %v, want ErrInvalid", p, err)
		}
		if err := c.Mkdir(ctx, p); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("Mkdir(%q) = %v, want ErrInvalid", p, err)
		}
	}
	if err := c.Move(ctx, "/ok", "/a/../b", false); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Move bad dst = %v", err)
	}
	if err := c.Move(ctx, "bad", "/ok", false); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Move bad src = %v", err)
	}
	if _, err := c.Get(ctx, "bad", nil); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Get bad = %v", err)
	}
	if err := c.Put(ctx, "bad", strings.NewReader(""), 0); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Put bad = %v", err)
	}
	if err := c.Delete(ctx, "bad"); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Delete bad = %v", err)
	}
	if _, err := c.List(ctx, "bad"); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("List bad = %v", err)
	}
	if n := e.hits.count(); n != 0 {
		t.Fatalf("%d requests reached the server", n)
	}
}

func TestRootIsProtectedFromMutation(t *testing.T) {
	e := start(t, "", okHandler)
	c := e.client(t)
	ctx := context.Background()
	if err := c.Delete(ctx, "/"); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Delete root = %v", err)
	}
	if err := c.Put(ctx, "/", strings.NewReader(""), 0); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Put root = %v", err)
	}
	if err := c.Mkdir(ctx, "/"); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Mkdir root = %v", err)
	}
	if err := c.Move(ctx, "/", "/x", false); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Move root = %v", err)
	}
	if e.hits.count() != 0 {
		t.Fatal("a mutating call on the root reached the server")
	}
}

func TestPathEncodingAndPrefix(t *testing.T) {
	var gotPath, gotURI string
	e := start(t, "/dav", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotURI = r.URL.Path, r.RequestURI
		w.WriteHeader(http.StatusCreated)
	})
	if err := e.client(t).Mkdir(context.Background(), "/a b/é#?%.txt"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/dav/a b/é#?%.txt" {
		t.Errorf("decoded path = %q", gotPath)
	}
	for _, enc := range []string{"%20", "%23", "%3F", "%25"} {
		if !strings.Contains(gotURI, enc) {
			t.Errorf("request URI %q lacks %s", gotURI, enc)
		}
	}
}

func TestBaseURLTrailingSlashIsTolerated(t *testing.T) {
	var gotPath string
	e := start(t, "/dav/", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusCreated)
	})
	if err := e.client(t).Mkdir(context.Background(), "/x"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/dav/x" {
		t.Errorf("path = %q", gotPath)
	}
}

// ---- mTLS and ambient behaviour -------------------------------------------

func TestMutualTLSSuccessAndNoAuthorizationHeader(t *testing.T) {
	var auth string
	var tlsVersion uint16
	var cn string
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		tlsVersion = r.TLS.Version
		cn = r.TLS.PeerCertificates[0].Subject.CommonName
		w.WriteHeader(http.StatusCreated)
	})
	if err := e.client(t).Mkdir(context.Background(), "/x"); err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		t.Error("an Authorization header was sent")
	}
	if tlsVersion < tls.VersionTLS12 {
		t.Errorf("tls version %x", tlsVersion)
	}
	if cn != "gateway" {
		t.Errorf("client cert CN = %q", cn)
	}
}

func TestServerCertFromAnotherCAIsRejected(t *testing.T) {
	e := start(t, "", okHandler)
	// Trust a different CA than the one that signed the server.
	other := t.TempDir()
	testpki.Write(t, other)
	r := remoteFor(other, e.srv.URL)
	c, err := upstream.New(r)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.Mkdir(context.Background(), "/x")
	if err == nil || kindOf(t, err) != upstream.KindConnection {
		t.Fatalf("want a connection error, got %v", err)
	}
	if e.hits.count() != 0 {
		t.Fatal("request reached an unverified server")
	}
}

func TestClientCertFromUntrustedCAIsRejected(t *testing.T) {
	e := start(t, "", okHandler)
	// Our client cert comes from a CA the server does not trust, while ca.pem
	// still trusts the server.
	foreign := t.TempDir()
	testpki.Write(t, foreign)
	e.remote.Upstream.Cert = filepath.Join(foreign, "client.crt")
	e.remote.Upstream.Key = filepath.Join(foreign, "client.key")
	err := e.client(t).Mkdir(context.Background(), "/x")
	if err == nil || kindOf(t, err) != upstream.KindConnection {
		t.Fatalf("want a connection error, got %v", err)
	}
	if e.hits.count() != 0 {
		t.Fatal("request reached a server that rejected our certificate")
	}
}

func TestProxyEnvIgnoredAndRedirectsNotFollowed(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	var other int
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			other++
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	})
	err := e.client(t).Delete(context.Background(), "/x")
	if err == nil || kindOf(t, err) != upstream.KindStatus || statusOf(t, err) != http.StatusFound {
		t.Fatalf("want a 302 status error, got %v", err)
	}
	if other != 0 {
		t.Fatal("the redirect was followed")
	}
}

// ---- timeouts and cancellation --------------------------------------------

// stalled starts a server whose handler signals started and then blocks on
// release only, never on the request context, so it cannot answer early. The
// cleanup closing release is registered after the server's, so it runs first
// and lets Close return.
func stalled(t *testing.T) (e *env, started <-chan struct{}) {
	t.Helper()
	st := make(chan struct{}, 8)
	release := make(chan struct{})
	e = start(t, "", func(http.ResponseWriter, *http.Request) {
		st <- struct{}{}
		<-release
	})
	t.Cleanup(func() { close(release) })
	return e, st
}

func wantStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the handler: the failure did not come from the stall")
	}
}

func TestStalledUpstreamTimesOut(t *testing.T) {
	e, started := stalled(t)
	c := e.client(t, upstream.WithResponseTimeout(150*time.Millisecond))
	start := time.Now()
	err := c.Mkdir(context.Background(), "/x")
	if err == nil || kindOf(t, err) != upstream.KindTimeout {
		t.Fatalf("want a timeout, got %v", err)
	}
	wantStarted(t, started)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
	if !upstream.Retryable(err) {
		t.Error("timeouts are retryable")
	}
}

func TestPerCallResponseTimeoutOverrides(t *testing.T) {
	// Every request is held until the test lets it go, so the override is
	// proven by the call outliving the 100 ms default, not by a server sleep.
	st := make(chan struct{}, 8)
	proceed := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(proceed) }) }
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		st <- struct{}{}
		<-proceed
		w.WriteHeader(http.StatusCreated)
	})
	t.Cleanup(open)
	c := e.client(t, upstream.WithResponseTimeout(100*time.Millisecond))
	slow := make(chan error, 1)
	go func() {
		slow <- c.Move(context.Background(), "/a", "/b", true, upstream.WithCallResponseTimeout(5*time.Second))
	}()
	wantStarted(t, st)
	// The default call times out while the override call is still waiting.
	if err := c.Move(context.Background(), "/a", "/b", true); err == nil || kindOf(t, err) != upstream.KindTimeout {
		t.Fatalf("default must still time out, got %v", err)
	}
	wantStarted(t, st)
	select {
	case err := <-slow:
		t.Fatalf("the override call ended before the server answered: %v", err)
	default:
	}
	open()
	select {
	case err := <-slow:
		if err != nil {
			t.Fatalf("override should allow a slow move: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the override call did not finish after the server answered")
	}
	if err := c.Move(context.Background(), "/a", "/b", true, upstream.WithCallResponseTimeout(0)); !errors.Is(err, upstream.ErrInvalid) {
		t.Fatalf("zero override must be invalid, got %v", err)
	}
}

func TestContextCancelAbortsPromptly(t *testing.T) {
	e, started := stalled(t)
	c := e.client(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
		}
		cancel()
	}()
	start := time.Now()
	err := c.Mkdir(ctx, "/x")
	if err == nil || kindOf(t, err) != upstream.KindCanceled {
		t.Fatalf("want canceled, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cancel was not prompt")
	}
	if upstream.Retryable(err) {
		t.Error("cancellation is not retryable")
	}
}

func TestCallerDeadlineIsATimeout(t *testing.T) {
	// The first call is answered at once and only opens the connection (TCP and
	// mTLS handshake), so the deadline below measures the stalled response alone.
	st := make(chan struct{}, 8)
	release := make(chan struct{})
	var warmed atomic.Bool
	e := start(t, "", func(http.ResponseWriter, *http.Request) {
		if !warmed.Load() {
			return
		}
		st <- struct{}{}
		<-release
	})
	t.Cleanup(func() { close(release) })
	c := e.client(t)
	_ = c.Mkdir(context.Background(), "/warm")
	warmed.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := c.Mkdir(ctx, "/x")
	if err == nil || kindOf(t, err) != upstream.KindTimeout {
		t.Fatalf("want timeout, got %v", err)
	}
	wantStarted(t, st)
}

func listen() (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
}

func TestHandshakeTimeout(t *testing.T) {
	ln, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var conns []net.Conn
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn) // accepted and never answered
		}
	}()
	defer func() {
		_ = ln.Close()
		<-acceptDone
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	dir := t.TempDir()
	testpki.Write(t, dir)
	c, err := upstream.New(remoteFor(dir, "https://"+ln.Addr().String()), upstream.WithTLSHandshakeTimeout(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Mkdir(context.Background(), "/x"); err == nil || kindOf(t, err) != upstream.KindTimeout {
		t.Fatalf("want a timeout, got %v", err)
	}
}

func TestConnectionRefusedIsRetryableConnectionError(t *testing.T) {
	ln, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	dir := t.TempDir()
	testpki.Write(t, dir)
	c, err := upstream.New(remoteFor(dir, "https://"+addr), upstream.WithConnectTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.Mkdir(context.Background(), "/x")
	if err == nil || kindOf(t, err) != upstream.KindConnection || !upstream.Retryable(err) {
		t.Fatalf("want a retryable connection error, got %v", err)
	}
}

func TestStreamingTransfersAreNotCutByHeaderTimeout(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(400 * time.Millisecond)
			_, _ = io.WriteString(w, "late body")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
	})
	c := e.client(t, upstream.WithResponseTimeout(150*time.Millisecond))

	obj, err := c.Get(context.Background(), "/f", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(obj.Body)
	_ = obj.Body.Close()
	if err != nil || string(b) != "late body" {
		t.Fatalf("slow GET body = %q, %v", b, err)
	}

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("a"))
		time.Sleep(400 * time.Millisecond)
		_, _ = pw.Write([]byte("b"))
		_ = pw.Close()
	}()
	if err := c.Put(context.Background(), "/f", pr, -1); err != nil {
		t.Fatalf("slow PUT upload was cut: %v", err)
	}
}

// ---- operations ------------------------------------------------------------

type rec struct {
	method, uri, depth, rng, overwrite, dest, auth string
	contentLength                                  int64
	chunked                                        bool
	body                                           string
}

func recorder(out *[]rec, mu *sync.Mutex, respond http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		*out = append(*out, rec{
			method: r.Method, uri: r.URL.Path, depth: r.Header.Get("Depth"), rng: r.Header.Get("Range"),
			overwrite: r.Header.Get("Overwrite"), dest: r.Header.Get("Destination"), auth: r.Header.Get("Authorization"),
			contentLength: r.ContentLength, chunked: len(r.TransferEncoding) > 0 && r.TransferEncoding[0] == "chunked",
			body: string(b),
		})
		mu.Unlock()
		respond(w, r)
	}
}

func TestStat(t *testing.T) {
	var recs []rec
	var mu sync.Mutex
	e := start(t, "/dav", recorder(&recs, &mu, func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entry("/dav/a%20b.txt", false, 42, `"abc"`)))
	}))
	got, err := e.client(t).Stat(context.Background(), "/a b.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/a b.txt" || got.IsDir || got.Size != 42 || got.ETag != `"abc"` ||
		!got.ModTime.Equal(time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)) {
		t.Fatalf("entry = %+v", got)
	}
	r := recs[0]
	if r.method != "PROPFIND" || r.depth != "0" || !strings.Contains(r.body, "propfind") {
		t.Fatalf("wire = %+v", r)
	}
}

func TestStatDirectoryTypeComesFromResourceType(t *testing.T) {
	// A directory href without a trailing slash and a file href with one.
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entry("/d", true, 0, `"e"`)))
	})
	got, err := e.client(t).Stat(context.Background(), "/d")
	if err != nil || !got.IsDir || got.Path != "/d" {
		t.Fatalf("got %+v, %v", got, err)
	}
	e2 := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entry("/f/", false, 3, `"e"`)))
	})
	got, err = e2.client(t).Stat(context.Background(), "/f")
	if err != nil || got.IsDir {
		t.Fatalf("a trailing slash must not make a directory: %+v, %v", got, err)
	}
}

func TestStatRoot(t *testing.T) {
	e := start(t, "/dav", func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entry("/dav/", true, 0, `"r"`)))
	})
	got, err := e.client(t).Stat(context.Background(), "/")
	if err != nil || !got.IsDir || got.Path != "/" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestStatAcceptsAbsoluteHref(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entry("https://127.0.0.1:1/f", false, 1, `"e"`)))
	})
	got, err := e.client(t).Stat(context.Background(), "/f")
	if err != nil || got.Path != "/f" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestStatErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		kind   upstream.Kind
		is     error
		retry  bool
	}{
		{"not found", 404, "", upstream.KindNotFound, upstream.ErrNotFound, false},
		{"server error", 500, "", upstream.KindStatus, nil, true},
		{"plain 200 is not multistatus", 200, "ok", upstream.KindStatus, nil, false},
		{"forbidden", 403, "", upstream.KindStatus, nil, false},
		{"malformed xml", 207, "<not-closed", upstream.KindMalformed, upstream.ErrMalformed, false},
		{"empty multistatus", 207, multistatus(), upstream.KindMalformed, nil, false},
		{"other path only", 207, multistatus(entry("/other", false, 1, `"e"`)), upstream.KindMalformed, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := e.client(t).Stat(context.Background(), "/f")
			if err == nil || kindOf(t, err) != tc.kind {
				t.Fatalf("got %v, want kind %v", err, tc.kind)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("errors.Is(%v) false", tc.is)
			}
			if upstream.Retryable(err) != tc.retry {
				t.Errorf("Retryable = %v", !tc.retry)
			}
			if tc.kind == upstream.KindStatus || tc.kind == upstream.KindNotFound {
				if statusOf(t, err) != tc.status {
					t.Errorf("status = %d", statusOf(t, err))
				}
			}
			if !strings.Contains(err.Error(), "PROPFIND") {
				t.Errorf("error %q does not name the method", err)
			}
		})
	}
}

// A response whose properties were all refused carries no usable metadata.
func TestPropfindWithOnlyFailedPropstatIsMalformed(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(`<D:response><D:href>/f</D:href><D:propstat><D:prop/>`+
			`<D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`))
	})
	if _, err := e.client(t).Stat(context.Background(), "/f"); err == nil || kindOf(t, err) != upstream.KindMalformed {
		t.Fatalf("want malformed, got %v", err)
	}
}

func TestPropfindBodyIsSizeCapped(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<D:multistatus xmlns:D="DAV:">`)
		_, _ = w.Write(bytes.Repeat([]byte(" "), 9<<20))
		_, _ = io.WriteString(w, `</D:multistatus>`)
	})
	if _, err := e.client(t).List(context.Background(), "/"); err == nil || kindOf(t, err) != upstream.KindMalformed {
		t.Fatalf("want malformed, got %v", err)
	}
}

func TestList(t *testing.T) {
	var recs []rec
	var mu sync.Mutex
	e := start(t, "/dav", recorder(&recs, &mu, func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(
			entry("/dav/dir/", true, 0, `"d"`),
			entry("/dav/dir/sub", true, 0, `"s"`),
			entry("/dav/dir/x%20y.txt", false, 7, `"x"`),
		))
	}))
	got, err := e.client(t).List(context.Background(), "/dir")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 children (self excluded), got %+v", got)
	}
	if got[0].Path != "/dir/sub" || !got[0].IsDir || got[1].Path != "/dir/x y.txt" || got[1].IsDir || got[1].Size != 7 {
		t.Fatalf("entries = %+v", got)
	}
	if recs[0].method != "PROPFIND" || recs[0].depth != "1" {
		t.Fatalf("wire = %+v", recs[0])
	}
}

func TestListErrors(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	if _, err := e.client(t).List(context.Background(), "/gone"); !errors.Is(err, upstream.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestGet(t *testing.T) {
	var recs []rec
	var mu sync.Mutex
	e := start(t, "", recorder(&recs, &mu, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 2-5/10")
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "2345")
			return
		}
		_, _ = io.WriteString(w, "0123456789")
	}))
	c := e.client(t)
	ctx := context.Background()

	obj, err := c.Get(ctx, "/f", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(obj.Body)
	_ = obj.Body.Close()
	if string(b) != "0123456789" || obj.Status != 200 || obj.Size != 10 || !obj.ModTime.IsZero() {
		t.Fatalf("object = %+v body %q", obj, b)
	}

	obj, err = c.Get(ctx, "/f", &upstream.ByteRange{Start: 2, End: 5})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(obj.Body)
	_ = obj.Body.Close()
	if string(b) != "2345" || obj.Status != 206 || obj.ContentRange != "bytes 2-5/10" || obj.ETag != `"v1"` ||
		!obj.ModTime.Equal(time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)) {
		t.Fatalf("object = %+v body %q", obj, b)
	}
	if recs[1].rng != "bytes=2-5" {
		t.Errorf("Range = %q", recs[1].rng)
	}

	obj, err = c.Get(ctx, "/f", &upstream.ByteRange{Start: 2, End: -1})
	if err != nil {
		t.Fatal(err)
	}
	_ = obj.Body.Close()
	if recs[2].rng != "bytes=2-" {
		t.Errorf("open-ended Range = %q", recs[2].rng)
	}
	for _, rg := range []upstream.ByteRange{{Start: -1, End: 3}, {Start: 5, End: 2}} {
		if _, err := c.Get(ctx, "/f", &rg); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("range %+v: %v", rg, err)
		}
	}
	if len(recs) != 3 {
		t.Errorf("invalid ranges must not reach the server (%d requests)", len(recs))
	}
}

// An unparsable Last-Modified is dropped: the call succeeds, the rest of the
// answer is intact and ModTime stays zero.
func TestGetIgnoresAnUnparsableLastModified(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", "yesterday, around noon")
		w.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(w, "0123456789")
	})
	obj, err := e.client(t).Get(context.Background(), "/f", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(obj.Body)
	_ = obj.Body.Close()
	if string(b) != "0123456789" || obj.Status != 200 || obj.ETag != `"v1"` || !obj.ModTime.IsZero() {
		t.Fatalf("object = %+v body %q", obj, b)
	}
}

func TestGetErrors(t *testing.T) {
	for status, want := range map[int]error{404: upstream.ErrNotFound} {
		e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if _, err := e.client(t).Get(context.Background(), "/f", nil); !errors.Is(err, want) {
			t.Errorf("status %d: %v", status, err)
		}
	}
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	_, err := e.client(t).Get(context.Background(), "/f", nil)
	if kindOf(t, err) != upstream.KindStatus || statusOf(t, err) != 502 || !upstream.Retryable(err) {
		t.Fatalf("got %v", err)
	}
}

func TestPut(t *testing.T) {
	var recs []rec
	var mu sync.Mutex
	e := start(t, "", recorder(&recs, &mu, okHandler))
	c := e.client(t)
	ctx := context.Background()

	if err := c.Put(ctx, "/f", strings.NewReader("hello"), 5); err != nil {
		t.Fatal(err)
	}
	if r := recs[0]; r.method != "PUT" || r.contentLength != 5 || r.chunked || r.body != "hello" {
		t.Fatalf("known size wire = %+v", r)
	}
	if err := c.Put(ctx, "/f", strings.NewReader("stream"), -1); err != nil {
		t.Fatal(err)
	}
	if r := recs[1]; !r.chunked || r.contentLength != -1 || r.body != "stream" {
		t.Fatalf("unknown size wire = %+v", r)
	}
	if err := c.Put(ctx, "/empty", nil, 0); err != nil {
		t.Fatal(err)
	}
	if r := recs[2]; r.contentLength != 0 || r.body != "" {
		t.Fatalf("empty wire = %+v", r)
	}
}

func TestPutShortBodyIsNotSuccess(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
	})
	if err := e.client(t).Put(context.Background(), "/f", strings.NewReader("12345"), 10); err == nil {
		t.Fatal("a body shorter than its declared length must fail")
	}
}

func TestPutBodyReadErrorIsReturned(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
	})
	boom := errors.New("source broke")
	body := io.MultiReader(strings.NewReader("abc"), errReader{boom})
	if err := e.client(t).Put(context.Background(), "/f", body, -1); err == nil {
		t.Fatal("a failing source must not be reported as success")
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestUninterpretedStatuses(t *testing.T) {
	// Upstream codes are unreliable: read-only writes came back as 404, 405 and 409.
	for _, status := range []int{403, 404, 405, 409, 507} {
		e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		err := e.client(t).Put(context.Background(), "/f", strings.NewReader("x"), 1)
		if kindOf(t, err) != upstream.KindStatus || statusOf(t, err) != status {
			t.Errorf("status %d: %v", status, err)
		}
		if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrConflict) {
			t.Errorf("status %d must not be interpreted: %v", status, err)
		}
	}
}

func TestMkdirMoveDelete(t *testing.T) {
	var recs []rec
	var mu sync.Mutex
	e := start(t, "/dav", recorder(&recs, &mu, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	c := e.client(t)
	ctx := context.Background()
	if err := c.Mkdir(ctx, "/new"); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(ctx, "/a", "/x y/b", true); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(ctx, "/a", "/b", false); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "/old"); err != nil {
		t.Fatal(err)
	}
	if recs[0].method != "MKCOL" || recs[0].uri != "/dav/new" {
		t.Errorf("mkdir = %+v", recs[0])
	}
	if recs[1].method != "MOVE" || recs[1].overwrite != "T" || recs[1].uri != "/dav/a" {
		t.Errorf("move T = %+v", recs[1])
	}
	wantDest := e.srv.URL + "/dav/x%20y/b"
	if recs[1].dest != wantDest {
		t.Errorf("Destination = %q, want %q", recs[1].dest, wantDest)
	}
	if recs[2].overwrite != "F" {
		t.Errorf("Overwrite = %q", recs[2].overwrite)
	}
	if recs[3].method != "DELETE" || recs[3].uri != "/dav/old" {
		t.Errorf("delete = %+v", recs[3])
	}
	for _, r := range recs {
		if r.auth != "" {
			t.Error("Authorization sent")
		}
	}
}

func TestMoveConflictOnlyWithoutOverwrite(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusPreconditionFailed) })
	c := e.client(t)
	if err := c.Move(context.Background(), "/a", "/b", false); !errors.Is(err, upstream.ErrConflict) {
		t.Fatalf("412 with Overwrite F must be a conflict, got %v", err)
	}
	err := c.Move(context.Background(), "/a", "/b", true)
	if errors.Is(err, upstream.ErrConflict) || kindOf(t, err) != upstream.KindStatus || statusOf(t, err) != 412 {
		t.Fatalf("412 with Overwrite T is an uninterpreted status, got %v", err)
	}
	e403 := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })
	if err := e403.client(t).Move(context.Background(), "/a", "/b", false); kindOf(t, err) != upstream.KindStatus {
		t.Fatalf("403 = %v", err)
	}
}

func TestOnlyTheSixMethodsAreEverSent(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			write207(w, multistatus(entry(r.URL.Path, false, 1, `"e"`)))
		case "GET":
			_, _ = io.WriteString(w, "x")
		default:
			w.WriteHeader(http.StatusCreated)
		}
	})
	c := e.client(t)
	ctx := context.Background()
	_, _ = c.Stat(ctx, "/f")
	_, _ = c.List(ctx, "/f")
	if o, err := c.Get(ctx, "/f", nil); err == nil {
		_ = o.Body.Close()
	}
	_ = c.Put(ctx, "/f", strings.NewReader("x"), 1)
	_ = c.Mkdir(ctx, "/d")
	_ = c.Move(ctx, "/f", "/g", false)
	_ = c.Delete(ctx, "/g")
	want := []string{"DELETE", "GET", "MKCOL", "MOVE", "PROPFIND", "PUT"}
	if got := e.hits.methods(); !reflect.DeepEqual(got, want) {
		t.Fatalf("methods = %v, want %v", got, want)
	}
}

// ---- logging ---------------------------------------------------------------

func TestDebugLogCarriesRequestIDAndNoSensitiveData(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, r *http.Request) {
		write207(w, multistatus(entry(r.URL.Path, false, 1, `"e"`)))
	})
	var buf bytes.Buffer
	c := e.client(t, upstream.WithLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))

	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = c.Stat(r.Context(), "/very-secret-object/../x")
		_, _ = c.Stat(r.Context(), "/very-secret-object")
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", nil)
	logging.Middleware(slog.New(slog.NewJSONHandler(io.Discard, nil)))(h).ServeHTTP(rec, req)
	id := rec.Header().Get("X-Request-ID")

	out := buf.String()
	if n := strings.Count(out, `"msg":"upstream call"`); n != 1 {
		t.Fatalf("want exactly one record for the one valid call, got %d: %s", n, out)
	}
	for _, want := range []string{`"level":"DEBUG"`, `"remote":"files"`, `"method":"PROPFIND"`, `"status":207`, `"request_id":"` + id + `"`, `"duration_ms"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s: %s", want, out)
		}
	}
	for _, bad := range []string{"very-secret-object", "BEGIN", "PRIVATE KEY", e.dir} {
		if strings.Contains(out, bad) {
			t.Errorf("log leaks %q: %s", bad, out)
		}
	}
}

func TestFailedCallIsLoggedWithKind(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	var buf bytes.Buffer
	c := e.client(t, upstream.WithLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	_ = c.Delete(context.Background(), "/x")
	if out := buf.String(); !strings.Contains(out, `"kind":"status"`) || !strings.Contains(out, `"status":500`) {
		t.Fatalf("log = %s", out)
	}
}

func TestEdgeArguments(t *testing.T) {
	e := start(t, "/dav", func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entry("/davx/f", false, 1, `"e"`)))
	})
	c := e.client(t)
	ctx := context.Background()
	bad := upstream.WithCallResponseTimeout(-1)
	if err := c.Mkdir(ctx, "/x", bad); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Mkdir bad option = %v", err)
	}
	if err := c.Delete(ctx, "/x", bad); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Delete bad option = %v", err)
	}
	if err := c.Put(ctx, "/x", strings.NewReader("a"), 1, bad); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Put bad option = %v", err)
	}
	if _, err := c.Get(ctx, "/x", nil, bad); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Get bad option = %v", err)
	}
	if _, err := c.Stat(ctx, "/x", bad); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Stat bad option = %v", err)
	}
	if err := c.Put(ctx, "/x", nil, 5); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Put nil body with size = %v", err)
	}
	if err := c.Put(ctx, "/x", strings.NewReader("a"), -7); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("Put negative size = %v", err)
	}
	if _, err := c.Stat(ctx, "/bad\xff"); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("invalid UTF-8 = %v", err)
	}
	// A href outside the configured path prefix is a malformed answer.
	if _, err := c.Stat(ctx, "/f"); err == nil || kindOf(t, err) != upstream.KindMalformed {
		t.Errorf("foreign href = %v", err)
	}
	if e.hits.count() != 1 {
		t.Errorf("only the Stat should have reached the server, got %d", e.hits.count())
	}
}

func TestKindStringAndErrorText(t *testing.T) {
	for k, want := range map[upstream.Kind]string{
		upstream.KindInvalid: "invalid", upstream.KindConnection: "connection", upstream.KindTimeout: "timeout",
		upstream.KindCanceled: "canceled", upstream.KindMalformed: "malformed", upstream.KindStatus: "status",
		upstream.KindNotFound: "not_found", upstream.KindConflict: "conflict", upstream.Kind(99): "unknown",
	} {
		if k.String() != want {
			t.Errorf("%d = %q, want %q", int(k), k.String(), want)
		}
	}
	e := &upstream.Error{Kind: upstream.KindStatus, Method: "PUT", Status: 409}
	if !strings.Contains(e.Error(), "409") || !strings.Contains(e.Error(), "PUT") {
		t.Errorf("text = %q", e.Error())
	}
	wrapped := &upstream.Error{Kind: upstream.KindConnection, Method: "GET", Err: io.ErrUnexpectedEOF}
	if !errors.Is(wrapped, io.ErrUnexpectedEOF) {
		t.Error("Unwrap must expose the cause")
	}
	if upstream.Retryable(errors.New("plain")) {
		t.Error("foreign errors are not retryable")
	}
}

func TestMain(m *testing.M) {
	// Keep the real environment from leaking proxies into the suite.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		_ = os.Unsetenv(k)
	}
	os.Exit(m.Run())
}

// Each upstream has its own CA, client certificate and key (#27): two remotes
// with different CAs both work, and neither client trusts the other's server.
func TestTwoUpstreamsWithDifferentCAs(t *testing.T) {
	a := start(t, "", okHandler)
	b := start(t, "", okHandler)
	ctx := context.Background()
	if err := a.client(t).Mkdir(ctx, "/x"); err != nil {
		t.Fatalf("upstream a with its own CA: %v", err)
	}
	if err := b.client(t).Mkdir(ctx, "/x"); err != nil {
		t.Fatalf("upstream b with its own CA: %v", err)
	}
	// a's CA and certificate against b's server, and the reverse.
	for name, pair := range map[string][2]*env{"a to b": {a, b}, "b to a": {b, a}} {
		r := pair[0].remote
		r.Upstream.URL = pair[1].srv.URL
		c, err := upstream.New(r)
		if err != nil {
			t.Fatal(err)
		}
		err = c.Mkdir(ctx, "/y")
		c.Close()
		if err == nil || kindOf(t, err) != upstream.KindConnection {
			t.Errorf("%s: want a connection error, got %v", name, err)
		}
	}
	if a.hits.count() != 1 || b.hits.count() != 1 {
		t.Errorf("a request crossed to the wrong upstream: a=%d b=%d", a.hits.count(), b.hits.count())
	}
}
