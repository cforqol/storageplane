// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cforqol/storageplane/internal/config"
	"github.com/cforqol/storageplane/internal/logging"
)

// Defaults for the timeouts that can be set with options. The overall deadline
// of a call always comes from the caller's context.
const (
	DefaultConnectTimeout      = 5 * time.Second
	DefaultTLSHandshakeTimeout = 5 * time.Second
	DefaultResponseTimeout     = 30 * time.Second // from the end of the request to the response headers
)

const maxErrorDrain = 4096

var errHeaderTimeout = errors.New("response header timeout")

type settings struct {
	connect, handshake, response time.Duration
	log                          *slog.Logger
}

// Option configures New.
type Option func(*settings) error

func positive(name string, d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("%s timeout must be positive, got %v", name, d)
	}
	return nil
}

// WithConnectTimeout bounds the TCP dial.
func WithConnectTimeout(d time.Duration) Option {
	return func(s *settings) error { s.connect = d; return positive("connect", d) }
}

// WithTLSHandshakeTimeout bounds the TLS handshake.
func WithTLSHandshakeTimeout(d time.Duration) Option {
	return func(s *settings) error { s.handshake = d; return positive("TLS handshake", d) }
}

// WithResponseTimeout bounds the wait for response headers once the request
// has been fully written. It does not limit streaming bodies.
func WithResponseTimeout(d time.Duration) Option {
	return func(s *settings) error { s.response = d; return positive("response", d) }
}

// WithLogger sets the logger for the per-call DEBUG records.
func WithLogger(l *slog.Logger) Option {
	return func(s *settings) error {
		if l != nil {
			s.log = l
		}
		return nil
	}
}

// CallOption tunes a single call.
type CallOption func(*callSettings)

type callSettings struct{ response time.Duration }

// WithCallResponseTimeout overrides the response-header timeout for one call,
// e.g. a MOVE of a large S3 directory.
func WithCallResponseTimeout(d time.Duration) CallOption {
	return func(cs *callSettings) { cs.response = d }
}

// Client talks WebDAV with mutual TLS to one rclone serve remote. It holds no
// package-level state and is safe for concurrent use.
type Client struct {
	name     string
	base     *url.URL
	hc       *http.Client
	tr       *http.Transport
	response time.Duration
	log      *slog.Logger
}

// New builds a client from one configured remote. Errors name the offending
// config field, e.g. "upstream.ca".
func New(r config.Remote, opts ...Option) (*Client, error) {
	s := settings{
		connect: DefaultConnectTimeout, handshake: DefaultTLSHandshakeTimeout,
		response: DefaultResponseTimeout, log: slog.Default(),
	}
	for _, o := range opts {
		if o == nil {
			continue
		}
		if err := o(&s); err != nil {
			return nil, err
		}
	}

	u, err := url.Parse(r.Upstream.URL)
	if err != nil {
		return nil, errors.New("upstream.url: not a valid URL")
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("upstream.url: must be an https URL with a host")
	}
	base := &url.URL{Scheme: "https", Host: u.Host, Path: strings.TrimRight(u.Path, "/")}

	tlsCfg, err := tlsConfig(r.Upstream)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		Proxy:               nil, // never honour proxy environment variables
		DialContext:         (&net.Dialer{Timeout: s.connect}).DialContext,
		TLSClientConfig:     tlsCfg,
		TLSHandshakeTimeout: s.handshake,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		name: r.Name, base: base, tr: tr, response: s.response, log: s.log,
		hc: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func tlsConfig(u config.Upstream) (*tls.Config, error) {
	caPEM, err := os.ReadFile(u.CA)
	if err != nil {
		return nil, fmt.Errorf("upstream.ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("upstream.ca: no PEM certificates found")
	}
	certPEM, err := os.ReadFile(u.Cert)
	if err != nil {
		return nil, fmt.Errorf("upstream.cert: %w", err)
	}
	keyPEM, err := os.ReadFile(u.Key)
	if err != nil {
		return nil, fmt.Errorf("upstream.key: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		field := "upstream.cert and upstream.key"
		switch {
		case strings.Contains(err.Error(), "certificate input"):
			field = "upstream.cert"
		case strings.Contains(err.Error(), "key input"):
			field = "upstream.key"
		}
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}

// Close releases idle connections. The client stays usable.
func (c *Client) Close() { c.tr.CloseIdleConnections() }

// validatePath requires an absolute, clean path: no empty, "." or ".."
// segments, no trailing slash (except the root), no control characters.
func validatePath(p string) error {
	if p == "" || p[0] != '/' {
		return invalid("path must be absolute")
	}
	if !utf8.ValidString(p) {
		return invalid("path is not valid UTF-8")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return invalid("path contains a control character")
		}
	}
	if p == "/" {
		return nil
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return invalid("path is not clean")
		}
	}
	return nil
}

// validateMutating additionally refuses the root, which a DELETE, PUT, MKCOL or
// MOVE must never touch (rclone's DELETE on the local root emptied the store).
func validateMutating(p string) error {
	if err := validatePath(p); err != nil {
		return err
	}
	if p == "/" {
		return invalid("operation not allowed on the root")
	}
	return nil
}

// target builds the absolute URL for p. The scheme and host always come from
// the configuration; p only ever contributes path segments.
func (c *Client) target(p string) string {
	t := url.URL{Scheme: c.base.Scheme, Host: c.base.Host, Path: c.base.Path + p}
	return t.String()
}

func (c *Client) callSettings(opts []CallOption) (callSettings, error) {
	cs := callSettings{response: c.response}
	for _, o := range opts {
		if o != nil {
			o(&cs)
		}
	}
	if cs.response <= 0 {
		return cs, invalid("response timeout must be positive")
	}
	return cs, nil
}

type policy struct {
	notFound      bool // 404 is KindNotFound
	conflictOn412 bool // 412 is KindConflict
	rangeOn416    bool // 416 is KindRange
}

type spec struct {
	method string
	path   string // validated
	hdr    http.Header
	body   io.Reader
	length int64 // -1 when unknown
	exact  int   // required status, 0 for any 2xx
	pol    policy
	rt     time.Duration
}

// countingReader records progress of the request body. The transport reads it
// from its own goroutine, so access is guarded.
type countingReader struct {
	r   io.Reader
	mu  sync.Mutex
	n   int64
	eof bool
	err error
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.mu.Lock()
	c.n += int64(n)
	if err == io.EOF {
		c.eof = true
	} else if err != nil {
		c.err = err
	}
	c.mu.Unlock()
	return n, err
}

func (c *countingReader) state() (n int64, eof bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n, c.eof, c.err
}

// exec sends one request and returns a 2xx response. The caller must close the
// body and call the returned cancel func (via release or cancelBody).
func (c *Client) exec(ctx context.Context, s spec) (*http.Response, context.CancelCauseFunc, error) {
	start := time.Now()
	rctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(s.rt, func() { cancel(errHeaderTimeout) })
	timer.Stop() // armed by WroteRequest, so uploads are not cut
	rctx = httptrace.WithClientTrace(rctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { timer.Reset(s.rt) },
	})

	var src *countingReader
	var rdr io.Reader = http.NoBody
	if s.body != nil && s.length != 0 {
		src = &countingReader{r: s.body}
		rdr = io.NopCloser(src)
	}
	req, err := http.NewRequestWithContext(rctx, s.method, c.target(s.path), rdr)
	if err != nil {
		cancel(nil)
		return nil, nil, &Error{Kind: KindInvalid, Method: s.method, Err: errors.New("cannot build request")}
	}
	if src != nil {
		req.ContentLength = s.length
	}
	for k, v := range s.hdr {
		req.Header[k] = v
	}

	resp, err := c.hc.Do(req)
	timer.Stop()
	if err != nil {
		cause := context.Cause(rctx)
		cancel(nil)
		ue := classify(ctx, cause, err)
		ue.Method = s.method
		if ue.Kind == KindConnection && src != nil {
			n, eof, srcErr := src.state()
			switch {
			case srcErr != nil:
				ue.Kind, ue.Err = KindInvalid, fmt.Errorf("request body: %w", srcErr)
			case eof && s.length >= 0 && n != s.length:
				ue.Kind, ue.Err = KindInvalid, errors.New("request body shorter than its declared length")
			}
		}
		c.logCall(ctx, s.method, 0, start, ue)
		return nil, nil, ue
	}

	if src != nil && s.length >= 0 && shortBody(src, s.length) {
		drainClose(resp)
		cancel(nil)
		ue := &Error{Kind: KindInvalid, Method: s.method, Err: errors.New("request body shorter than its declared length")}
		c.logCall(ctx, s.method, resp.StatusCode, start, ue)
		return nil, nil, ue
	}

	st := resp.StatusCode
	if (s.exact == 0 && st/100 != 2) || (s.exact != 0 && st != s.exact) {
		drainClose(resp)
		cancel(nil)
		kind := KindStatus
		switch {
		case st == http.StatusNotFound && s.pol.notFound:
			kind = KindNotFound
		case st == http.StatusPreconditionFailed && s.pol.conflictOn412:
			kind = KindConflict
		case st == http.StatusRequestedRangeNotSatisfiable && s.pol.rangeOn416:
			kind = KindRange
		}
		ue := &Error{Kind: kind, Method: s.method, Status: st}
		c.logCall(ctx, s.method, st, start, ue)
		return nil, nil, ue
	}
	c.logCall(ctx, s.method, st, start, nil)
	return resp, cancel, nil
}

func shortBody(src *countingReader, want int64) bool {
	n, eof, _ := src.state()
	return eof && n != want
}

func drainClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
	_ = resp.Body.Close()
}

// simple runs a call whose response body is not needed.
func (c *Client) simple(ctx context.Context, s spec) error {
	resp, cancel, err := c.exec(ctx, s)
	if err != nil {
		return err
	}
	drainClose(resp)
	cancel(nil)
	return nil
}

// logCall emits the single DEBUG record per upstream call. It never includes
// the object path, query, certificates or keys.
func (c *Client) logCall(ctx context.Context, method string, status int, start time.Time, ue *Error) {
	attrs := []any{"remote", c.name, "method", method, "status", status, "duration_ms", time.Since(start).Milliseconds()}
	if id := logging.RequestID(ctx); id != "" {
		attrs = append(attrs, "request_id", id)
	}
	if ue != nil {
		attrs = append(attrs, "kind", ue.Kind.String())
	}
	c.log.Debug("upstream call", attrs...)
}

func (c *Client) newSpec(method, p string, opts []CallOption) (spec, error) {
	cs, err := c.callSettings(opts)
	if err != nil {
		return spec{}, err
	}
	return spec{method: method, path: p, hdr: http.Header{}, length: 0, rt: cs.response}, nil
}

// Mkdir creates a collection (MKCOL).
func (c *Client) Mkdir(ctx context.Context, p string, opts ...CallOption) error {
	if err := validateMutating(p); err != nil {
		return err
	}
	s, err := c.newSpec("MKCOL", p, opts)
	if err != nil {
		return err
	}
	return c.simple(ctx, s)
}

// Delete removes a file or collection (DELETE). The root is refused.
func (c *Client) Delete(ctx context.Context, p string, opts ...CallOption) error {
	if err := validateMutating(p); err != nil {
		return err
	}
	s, err := c.newSpec("DELETE", p, opts)
	if err != nil {
		return err
	}
	return c.simple(ctx, s)
}

// Move renames src to dst (MOVE). With overwrite false a 412 is reported as
// ErrConflict. The Destination header is built here and always targets the
// configured host.
func (c *Client) Move(ctx context.Context, src, dst string, overwrite bool, opts ...CallOption) error {
	if err := validateMutating(src); err != nil {
		return err
	}
	if err := validateMutating(dst); err != nil {
		return err
	}
	s, err := c.newSpec("MOVE", src, opts)
	if err != nil {
		return err
	}
	ow := "F"
	if overwrite {
		ow = "T"
	}
	s.hdr.Set("Destination", c.target(dst))
	s.hdr.Set("Overwrite", ow)
	s.pol.conflictOn412 = !overwrite
	return c.simple(ctx, s)
}

// Put uploads body to p (PUT). size is the exact length, or -1 when unknown
// (the body is then sent chunked). A body that ends before size bytes fails.
func (c *Client) Put(ctx context.Context, p string, body io.Reader, size int64, opts ...CallOption) error {
	if err := validateMutating(p); err != nil {
		return err
	}
	if size < -1 || (size != 0 && body == nil) {
		return invalid("size does not match the body")
	}
	s, err := c.newSpec("PUT", p, opts)
	if err != nil {
		return err
	}
	if size < 0 {
		size = -1
	}
	s.body, s.length = body, size
	return c.simple(ctx, s)
}

// ByteRange is an inclusive byte range. End -1 means "to the end".
type ByteRange struct{ Start, End int64 }

// Object is an open download. The caller must close Body.
type Object struct {
	Body         io.ReadCloser
	Status       int    // 200 or 206
	Size         int64  // Content-Length of this response, -1 if unknown
	ContentRange string // as sent by the upstream, for 206
	ETag         string
	ModTime      time.Time // Last-Modified, zero when absent or unparsable
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (b cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

// Get downloads p (GET), optionally a single byte range, streaming the body.
func (c *Client) Get(ctx context.Context, p string, rng *ByteRange, opts ...CallOption) (*Object, error) {
	if err := validatePath(p); err != nil {
		return nil, err
	}
	s, err := c.newSpec("GET", p, opts)
	if err != nil {
		return nil, err
	}
	s.pol.notFound = true
	if rng != nil {
		if rng.Start < 0 || (rng.End != -1 && rng.End < rng.Start) {
			return nil, invalid("invalid byte range")
		}
		if rng.End == -1 {
			s.pol.rangeOn416 = true
			s.hdr.Set("Range", fmt.Sprintf("bytes=%d-", rng.Start))
		} else {
			s.pol.rangeOn416 = true
			s.hdr.Set("Range", fmt.Sprintf("bytes=%d-%d", rng.Start, rng.End))
		}
	}
	resp, cancel, err := c.exec(ctx, s) //nolint:bodyclose // handed to the caller as Object.Body
	if err != nil {
		return nil, err
	}
	mod, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return &Object{
		Body:         cancelBody{resp.Body, cancel},
		Status:       resp.StatusCode,
		Size:         resp.ContentLength,
		ContentRange: resp.Header.Get("Content-Range"),
		ETag:         resp.Header.Get("ETag"),
		ModTime:      mod,
	}, nil
}
