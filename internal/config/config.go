// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config loads and validates the declarative remotes file.
//
// A loaded Config is an immutable snapshot: nothing in it can be changed
// through the accessors, and the package holds no global state, so two loads
// in one process never interfere (a precondition for atomic hot reload).
package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"go.yaml.in/yaml/v3"
)

// Defaults applied when a limit is omitted.
const (
	DefaultMaxObjectSize = 1 << 30 // 1 GiB
	DefaultMaxNameLength = 255
	DefaultMaxPathLength = 1024

	// DefaultMaxDepth is how many missing parent directories one put may create.
	DefaultMaxDepth = 32

	// DefaultMaxInFlight is how many requests one remote serves at once.
	DefaultMaxInFlight = 64

	// DefaultIdleTimeout aborts an upload that makes no progress for this long.
	DefaultIdleTimeout = 60 * time.Second

	// DefaultDirMoveTimeout is how long a directory move on a remote without
	// atomic moves may wait for the upstream response.
	DefaultDirMoveTimeout = 10 * time.Minute

	maxFileSize = 1 << 20 // config files larger than this are rejected
)

// Mode is the access a grant gives.
type Mode string

// Grant modes.
const (
	ModeRO Mode = "ro"
	ModeRW Mode = "rw"
)

// Rclone describes how the upstream rclone serve process is invoked.
type Rclone struct {
	Remote   string // rclone remote spec, e.g. "s3:bucket"
	Config   string // optional rclone config file path
	CacheDir string // optional vfs cache directory
	Args     []string
}

// Timeouts bound the gateway's calls to one upstream. A zero field leaves the
// upstream client's default in place.
type Timeouts struct {
	Connect      time.Duration
	TLSHandshake time.Duration
	Response     time.Duration // wait for response headers once the request is sent
}

// Upstream is the mTLS WebDAV endpoint served by rclone for one remote.
type Upstream struct {
	URL      string
	CA       string // path to the CA that signed the upstream server cert
	Cert     string // path to the gateway's client certificate
	Key      string // path to the gateway's client key
	Timeouts Timeouts
	Rclone   Rclone
}

// Grant lets a client CN access a prefix of a remote. No grant means deny.
type Grant struct {
	CN     string
	Prefix string
	Mode   Mode
}

// Limits bound what a client can do on one remote.
type Limits struct {
	MaxObjectSize     int64
	MaxNameLength     int
	MaxPathLength     int
	MaxDepth          int     // missing parent directories one put may create; 0 = unlimited
	MaxInFlight       int     // concurrent requests on the remote; 0 = unlimited
	RequestsPerSecond float64 // 0 disables rate limiting
	Burst             int
	IdleTimeout       time.Duration // no-progress limit for request bodies; 0 disables
	DirMoveTimeout    time.Duration // response timeout of a directory move on a non-atomic remote; always positive
}

// Remote is one configured storage remote.
type Remote struct {
	Name     string
	Owner    string
	ReadOnly bool
	Upstream Upstream
	Grants   []Grant
	Limits   Limits
	// FileProblems lists the upstream CA, certificate and key files that cannot be
	// used. It is only ever set when the load used TolerateUpstreamFiles.
	FileProblems []string
}

// Identity describes how the caller identity is taken from the edge proxy.
// Empty fields mean "use the gateway default"; the secret itself is never in
// the file, only the name of the environment variable that holds it.
type Identity struct {
	Header         string
	TrustedProxies []netip.Prefix
	SecretHeader   string
	SecretEnv      string
}

// Listeners are the optional listeners besides the client TCP listener (the
// -listen flag). A zero field means that listener is not configured.
type Listeners struct {
	Admin          string      // loopback host:port serving healthz, no identity
	UnixSocket     string      // absolute path; its peers are trusted as the edge proxy
	UnixSocketMode os.FileMode // permissions of the socket, 0600 unless set
}

// LoopbackOnly returns nil when addr (host:port) binds to loopback only: an IP
// literal in 127.0.0.0/8 or ::1, or "localhost". Wildcard and empty hosts fail.
func LoopbackOnly(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("address %q: %w", addr, err)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("address %q: port must be a number from 0 to 65535", addr)
	}
	if host == "localhost" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("address %q is not loopback", addr)
}

// Config is an immutable snapshot of the remotes file.
type Config struct {
	identity  Identity
	listeners Listeners
	remotes   []Remote
}

// Listeners returns the optional listener settings.
func (c *Config) Listeners() Listeners { return c.listeners }

// Identity returns a copy of the identity settings.
func (c *Config) Identity() Identity {
	id := c.identity
	id.TrustedProxies = append([]netip.Prefix(nil), id.TrustedProxies...)
	return id
}

// Remotes returns a deep copy of all remotes in file order.
func (c *Config) Remotes() []Remote {
	out := make([]Remote, len(c.remotes))
	for i, r := range c.remotes {
		out[i] = r.clone()
	}
	return out
}

// Remote returns a deep copy of the named remote.
func (c *Config) Remote(name string) (Remote, bool) {
	for _, r := range c.remotes {
		if r.Name == name {
			return r.clone(), true
		}
	}
	return Remote{}, false
}

func (r Remote) clone() Remote {
	r.Grants = append([]Grant(nil), r.Grants...)
	r.Upstream.Rclone.Args = append([]string(nil), r.Upstream.Rclone.Args...)
	r.FileProblems = append([]string(nil), r.FileProblems...)
	return r
}

// Option customises Load and Parse.
type Option func(*options)

type options struct {
	log      *slog.Logger
	tolerate bool
}

// TolerateUpstreamFiles lets a file whose upstream CA, certificate or key cannot be
// read load anyway: the problem is listed in Remote.FileProblems and the rest of the
// file, grants included, is kept. A reload uses it so that one remote with a broken
// file cannot hold up the removal of a grant (#70).
func TolerateUpstreamFiles() Option { return func(o *options) { o.tolerate = true } }

// WithLogger sets the logger used for load events. Key material is never logged.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.log = l } }

// Load reads and validates the remotes file at path. Relative paths inside it
// resolve against the file's directory.
func Load(path string, opts ...Option) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // the config path is supplied by the operator on the command line by design
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	defer func() { _ = f.Close() }()
	return Parse(f, filepath.Dir(path), opts...)
}

// Parse reads and validates a remotes file from r. Relative paths resolve
// against baseDir.
func Parse(r io.Reader, baseDir string, opts ...Option) (*Config, error) {
	o := options{log: slog.New(slog.DiscardHandler)}
	for _, opt := range opts {
		opt(&o)
	}

	data, err := io.ReadAll(io.LimitReader(r, maxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("config: read: %w", err)
	}
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("config: file exceeds %d bytes", maxFileSize)
	}

	var raw rawConfig
	dec := yaml.NewDecoder(bytesReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: parse yaml: %w", err)
	}

	cfg, errs := build(raw, baseDir, o.tolerate)
	if len(errs) > 0 {
		return nil, errs
	}

	o.log.Info("config loaded", "remotes", len(cfg.remotes))
	warnTrust(o.log, cfg.identity)
	for _, rm := range cfg.remotes {
		o.log.Debug("remote configured",
			"remote", rm.Name, "owner", rm.Owner, "read_only", rm.ReadOnly,
			"grants", len(rm.Grants), "upstream_url", rm.Upstream.URL)
	}
	return cfg, nil
}

// warnTrust says what a trusted proxy network means. Without a shared secret
// every address in it can assert any identity, so anything else running there
// (another container, a compromised host) can impersonate any CN; a wide network
// makes that reach large. Loopback is the co-located proxy and needs no secret.
func warnTrust(log *slog.Logger, id Identity) {
	for _, pre := range id.TrustedProxies {
		if id.SecretEnv == "" && !pre.Addr().IsLoopback() {
			log.Warn("trusted proxy network can assert any identity without a shared secret: set identity.secret_env",
				"network", pre.String())
		}
		a := pre.Addr()
		if (a.Is4() && pre.Bits() < 16) || (a.Is6() && !a.Is4In6() && pre.Bits() < 48) {
			log.Warn("trusted proxy is a wide network: narrow identity.trusted_proxies to the proxy's own address",
				"network", pre.String())
		}
	}
}

// FieldError names the offending field by its path in the file.
type FieldError struct {
	Field string
	Msg   string
}

// Errors is the full list of validation failures found in one file.
type Errors []FieldError

func (e Errors) Error() string {
	s := fmt.Sprintf("config: %d validation error(s)", len(e))
	for _, fe := range e {
		s += fmt.Sprintf("\n  %s: %s", fe.Field, fe.Msg)
	}
	return s
}
