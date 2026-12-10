// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type rawConfig struct {
	Identity  rawIdentity  `yaml:"identity"`
	Listeners rawListeners `yaml:"listeners"`
	Remotes   []rawRemote  `yaml:"remotes"`
}

type rawListeners struct {
	Admin          string `yaml:"admin"`
	UnixSocket     string `yaml:"unix_socket"`
	UnixSocketMode string `yaml:"unix_socket_mode"`
}

type rawIdentity struct {
	Header         string   `yaml:"header"`
	TrustedProxies []string `yaml:"trusted_proxies"`
	SecretHeader   string   `yaml:"secret_header"`
	SecretEnv      string   `yaml:"secret_env"`
}

type rawRemote struct {
	Name     string      `yaml:"name"`
	Owner    string      `yaml:"owner"`
	ReadOnly *bool       `yaml:"read_only"`
	Upstream rawUpstream `yaml:"upstream"`
	Grants   []rawGrant  `yaml:"grants"`
	Limits   rawLimits   `yaml:"limits"`
}

type rawUpstream struct {
	URL      string      `yaml:"url"`
	CA       string      `yaml:"ca"`
	Cert     string      `yaml:"cert"`
	Key      string      `yaml:"key"`
	Timeouts rawTimeouts `yaml:"timeouts"`
	Rclone   rawRclone   `yaml:"rclone"`
}

type rawTimeouts struct {
	Connect      string `yaml:"connect"`
	TLSHandshake string `yaml:"tls_handshake"`
	Response     string `yaml:"response"`
}

type rawRclone struct {
	Remote   string   `yaml:"remote"`
	Config   string   `yaml:"config"`
	CacheDir string   `yaml:"cache_dir"`
	Args     []string `yaml:"args"`
}

type rawGrant struct {
	CN     string `yaml:"cn"`
	Prefix string `yaml:"prefix"`
	Mode   string `yaml:"mode"`
}

type rawLimits struct {
	MaxObjectSize     *int64   `yaml:"max_object_size"`
	MaxNameLength     *int     `yaml:"max_name_length"`
	MaxPathLength     *int     `yaml:"max_path_length"`
	MaxDepth          *int     `yaml:"max_depth"`
	MaxInFlight       *int     `yaml:"max_in_flight"`
	RequestsPerSecond *float64 `yaml:"requests_per_second"`
	Burst             *int     `yaml:"burst"`
	IdleTimeout       *string  `yaml:"idle_timeout"`
	DirMoveTimeout    *string  `yaml:"dir_move_timeout"`
}

var (
	headerRE = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	envRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

func build(raw rawConfig, baseDir string, tolerate bool) (*Config, Errors) {
	var errs Errors
	add := func(field, format string, args ...any) {
		errs = append(errs, FieldError{Field: field, Msg: fmt.Sprintf(format, args...)})
	}

	if len(raw.Remotes) == 0 {
		add("remotes", "at least one remote is required")
		return nil, errs
	}

	cfg := &Config{
		identity:  validateIdentity(raw.Identity, "identity", add),
		listeners: validateListeners(raw.Listeners, "listeners", add),
	}
	seen := map[string]bool{}
	for i, rr := range raw.Remotes {
		p := fmt.Sprintf("remotes[%d]", i)
		rm := Remote{Name: rr.Name, Owner: rr.Owner, ReadOnly: true}
		if rr.ReadOnly != nil {
			rm.ReadOnly = *rr.ReadOnly
		}

		switch {
		case !nameRE.MatchString(rr.Name):
			add(p+".name", "must match %s", nameRE)
		case seen[rr.Name]:
			add(p+".name", "duplicate remote name %q", rr.Name)
		}
		seen[rr.Name] = true
		if strings.TrimSpace(rr.Owner) == "" {
			add(p+".owner", "is required")
		}

		fileAdd := add
		if tolerate {
			fileAdd = func(field, format string, args ...any) {
				rm.FileProblems = append(rm.FileProblems, field+": "+fmt.Sprintf(format, args...))
			}
		}
		rm.Upstream = validateUpstream(rr.Upstream, p+".upstream", baseDir, add, fileAdd)
		rm.Grants = validateGrants(rr.Grants, rm.ReadOnly, p+".grants", add)
		rm.Limits = validateLimits(rr.Limits, p+".limits", add)
		cfg.remotes = append(cfg.remotes, rm)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return cfg, nil
}

type adder func(field, format string, args ...any)

func resolve(baseDir, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(baseDir, p)
}

// validateUpstream checks one upstream block. Problems with the CA, certificate
// and key files go to fileAdd, which is add unless the load tolerates them.
func validateUpstream(r rawUpstream, p, baseDir string, add, fileAdd adder) Upstream {
	u := Upstream{
		URL:  r.URL,
		CA:   resolve(baseDir, r.CA),
		Cert: resolve(baseDir, r.Cert),
		Key:  resolve(baseDir, r.Key),
		Rclone: Rclone{
			Remote:   r.Rclone.Remote,
			Config:   resolve(baseDir, r.Rclone.Config),
			CacheDir: resolve(baseDir, r.Rclone.CacheDir),
			Args:     append([]string(nil), r.Rclone.Args...),
		},
	}

	u.Timeouts = Timeouts{
		Connect:      positiveDuration(r.Timeouts.Connect, p+".timeouts.connect", add),
		TLSHandshake: positiveDuration(r.Timeouts.TLSHandshake, p+".timeouts.tls_handshake", add),
		Response:     positiveDuration(r.Timeouts.Response, p+".timeouts.response", add),
	}

	switch parsed, err := url.Parse(r.URL); {
	case r.URL == "":
		add(p+".url", "is required")
	case err != nil || parsed.Scheme != "https":
		add(p+".url", "must be an https URL (the upstream is mTLS)")
	case parsed.Hostname() == "":
		add(p+".url", "must include a host")
	case parsed.User != nil:
		add(p+".url", "must not embed credentials")
	}

	caOK := readable(r.CA, u.CA, p+".ca", add, fileAdd)
	if caOK {
		if pemBytes, err := os.ReadFile(u.CA); err != nil {
			fileAdd(p+".ca", "cannot read: %v", err)
		} else if !x509.NewCertPool().AppendCertsFromPEM(pemBytes) {
			fileAdd(p+".ca", "contains no PEM certificate")
		}
	}

	certOK := readable(r.Cert, u.Cert, p+".cert", add, fileAdd)
	keyOK := readable(r.Key, u.Key, p+".key", add, fileAdd)
	if certOK && keyOK {
		certPEM, _ := os.ReadFile(u.Cert)
		keyPEM, _ := os.ReadFile(u.Key)
		if b, _ := pem.Decode(certPEM); b == nil || b.Type != "CERTIFICATE" {
			fileAdd(p+".cert", "contains no PEM certificate")
		} else if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
			fileAdd(p+".key", "is not a valid key for cert: %v", err)
		}
	}

	rc := r.Rclone
	rp := p + ".rclone"
	switch {
	case rc.Remote == "":
		add(rp+".remote", "is required")
	case strings.HasPrefix(rc.Remote, "-"):
		add(rp+".remote", "must not start with '-'")
	case !strings.Contains(rc.Remote, ":"):
		add(rp+".remote", "must be an rclone remote spec like name:path")
	case hasControl(rc.Remote):
		add(rp+".remote", "must not contain control characters")
	}
	for i, a := range rc.Args {
		switch {
		case hasControl(a):
			add(fmt.Sprintf("%s.args[%d]", rp, i), "must not contain control characters")
		case strings.HasPrefix(a, "--rc"):
			add(fmt.Sprintf("%s.args[%d]", rp, i), "rclone's remote-control API must not be enabled")
		}
	}
	return u
}

// readable reports whether the configured path is set and names a regular file.
// A path that is not set is always an error; one that cannot be used goes to fileAdd.
func readable(raw, resolved, field string, add, fileAdd adder) bool {
	if raw == "" {
		add(field, "is required")
		return false
	}
	st, err := os.Stat(resolved)
	if err != nil {
		fileAdd(field, "cannot access file: %v", err)
		return false
	}
	if !st.Mode().IsRegular() {
		fileAdd(field, "is not a regular file")
		return false
	}
	return true
}

func validateGrants(in []rawGrant, readOnly bool, p string, add adder) []Grant {
	var out []Grant
	seen := map[[2]string]bool{}
	for i, g := range in {
		gp := fmt.Sprintf("%s[%d]", p, i)
		switch {
		case g.CN == "":
			add(gp+".cn", "is required")
		case strings.ContainsFunc(g.CN, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
			add(gp+".cn", "must not contain whitespace or control characters")
		}
		if msg := checkPrefix(g.Prefix); msg != "" {
			add(gp+".prefix", "%s", msg)
		}
		mode := Mode(g.Mode)
		switch mode {
		case ModeRO:
		case ModeRW:
			if readOnly {
				add(gp+".mode", "rw grant on a read_only remote; set read_only: false to allow writes")
			}
		default:
			add(gp+".mode", "must be %q or %q", ModeRO, ModeRW)
		}
		key := [2]string{g.CN, g.Prefix}
		if seen[key] {
			add(gp, "duplicate grant for cn %q and prefix %q", g.CN, g.Prefix)
		}
		seen[key] = true
		out = append(out, Grant{CN: g.CN, Prefix: g.Prefix, Mode: mode})
	}
	return out
}

// checkPrefix requires an absolute, already-clean path ("/" or "/a/b").
func checkPrefix(p string) string {
	if !strings.HasPrefix(p, "/") {
		return "must start with '/'"
	}
	if hasControl(p) || strings.Contains(p, `\`) {
		return "must not contain control characters or backslashes"
	}
	if p == "/" {
		return ""
	}
	if strings.HasSuffix(p, "/") {
		return "must not end with '/'"
	}
	for _, seg := range strings.Split(p[1:], "/") {
		switch seg {
		case "":
			return "must not contain empty segments"
		case ".", "..":
			return "must not contain '.' or '..' segments"
		}
	}
	return ""
}

func validateLimits(r rawLimits, p string, add adder) Limits {
	l := Limits{
		MaxObjectSize: DefaultMaxObjectSize, MaxNameLength: DefaultMaxNameLength, MaxPathLength: DefaultMaxPathLength,
		IdleTimeout: DefaultIdleTimeout, DirMoveTimeout: DefaultDirMoveTimeout,
		MaxDepth: DefaultMaxDepth, MaxInFlight: DefaultMaxInFlight,
	}
	if r.MaxDepth != nil {
		if *r.MaxDepth < 0 {
			add(p+".max_depth", "must not be negative")
		}
		l.MaxDepth = *r.MaxDepth
	}
	if r.MaxInFlight != nil {
		if *r.MaxInFlight < 0 {
			add(p+".max_in_flight", "must not be negative")
		}
		l.MaxInFlight = *r.MaxInFlight
	}
	if r.DirMoveTimeout != nil {
		if d := positiveDuration(*r.DirMoveTimeout, p+".dir_move_timeout", add); d > 0 {
			l.DirMoveTimeout = d
		}
	}
	if r.IdleTimeout != nil {
		d, err := time.ParseDuration(*r.IdleTimeout)
		switch {
		case err != nil:
			add(p+".idle_timeout", "must be a duration such as 60s (0s disables)")
		case d < 0:
			add(p+".idle_timeout", "must not be negative")
		default:
			l.IdleTimeout = d
		}
	}
	if r.MaxObjectSize != nil {
		if *r.MaxObjectSize < 0 {
			add(p+".max_object_size", "must not be negative")
		}
		l.MaxObjectSize = *r.MaxObjectSize
	}
	if r.MaxNameLength != nil {
		if *r.MaxNameLength < 0 {
			add(p+".max_name_length", "must not be negative")
		}
		l.MaxNameLength = *r.MaxNameLength
	}
	if r.MaxPathLength != nil {
		if *r.MaxPathLength < 0 {
			add(p+".max_path_length", "must not be negative")
		}
		l.MaxPathLength = *r.MaxPathLength
	}
	if r.RequestsPerSecond != nil {
		if math.IsNaN(*r.RequestsPerSecond) || math.IsInf(*r.RequestsPerSecond, 0) {
			add(p+".requests_per_second", "must be a finite number")
		} else if *r.RequestsPerSecond < 0 {
			add(p+".requests_per_second", "must not be negative")
		}
		l.RequestsPerSecond = *r.RequestsPerSecond
	}
	if r.Burst != nil {
		if *r.Burst < 0 {
			add(p+".burst", "must not be negative")
		}
		l.Burst = *r.Burst
	}
	return l
}

// positiveDuration parses an optional duration; "" is unset (zero).
func positiveDuration(s, field string, add adder) time.Duration {
	if s == "" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		add(field, "must be a positive duration such as 5s")
		return 0
	}
	return d
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

// maxSocketPath keeps the path under the sun_path limit of the platforms we run on.
const maxSocketPath = 100

func validateListeners(r rawListeners, p string, add adder) Listeners {
	var l Listeners
	if r.Admin != "" {
		if err := LoopbackOnly(r.Admin); err != nil {
			add(p+".admin", "must be a loopback host:port such as 127.0.0.1:9090: %v", err)
		} else {
			l.Admin = r.Admin
		}
	}
	switch {
	case r.UnixSocket == "":
		if r.UnixSocketMode != "" {
			add(p+".unix_socket_mode", "is only valid together with unix_socket")
		}
		return l
	case !filepath.IsAbs(r.UnixSocket) || filepath.Clean(r.UnixSocket) != r.UnixSocket:
		add(p+".unix_socket", "must be an absolute, clean path")
	case len(r.UnixSocket) > maxSocketPath || strings.ContainsRune(r.UnixSocket, 0):
		add(p+".unix_socket", "must be at most %d bytes and contain no NUL", maxSocketPath)
	default:
		l.UnixSocket = r.UnixSocket
	}
	l.UnixSocketMode = 0o600
	if r.UnixSocketMode != "" {
		m, err := strconv.ParseUint(r.UnixSocketMode, 8, 32)
		if err != nil || m&^0o770 != 0 || m&0o600 != 0o600 {
			add(p+".unix_socket_mode", "must be an octal mode such as \"0660\" with owner read/write and no access for others")
		} else {
			l.UnixSocketMode = os.FileMode(m) //nolint:gosec // m is masked to 0o770 above
		}
	}
	return l
}

func validateIdentity(r rawIdentity, p string, add adder) Identity {
	id := Identity{Header: r.Header, SecretHeader: r.SecretHeader, SecretEnv: r.SecretEnv}
	if r.Header != "" && !headerRE.MatchString(r.Header) {
		add(p+".header", "must be an HTTP header name")
	}
	for i, c := range r.TrustedProxies {
		pre, err := netip.ParsePrefix(c)
		switch {
		case err != nil:
			add(fmt.Sprintf("%s.trusted_proxies[%d]", p, i), "must be a CIDR such as 10.0.0.0/8 or 127.0.0.1/32")
		case pre != pre.Masked():
			add(fmt.Sprintf("%s.trusted_proxies[%d]", p, i), "has host bits set; write the network address")
		default:
			id.TrustedProxies = append(id.TrustedProxies, pre)
		}
	}
	if r.SecretHeader != "" && !headerRE.MatchString(r.SecretHeader) {
		add(p+".secret_header", "must be an HTTP header name")
	}
	if r.SecretEnv != "" && !envRE.MatchString(r.SecretEnv) {
		add(p+".secret_env", "must be an environment variable name; the secret itself is never written in the file")
	}
	if r.SecretHeader != "" && r.SecretEnv == "" {
		add(p+".secret_env", "is required when secret_header is set")
	}
	if r.Header != "" && strings.EqualFold(r.Header, r.SecretHeader) {
		add(p+".secret_header", "must differ from header")
	}
	return id
}
