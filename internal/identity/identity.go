// SPDX-License-Identifier: AGPL-3.0-or-later

// Package identity extracts the caller identity set by the trusted edge proxy.
//
// The proxy terminates mTLS and writes the verified CN into a header (ADR 0002,
// ADR 0004). The gateway believes that header only when the TCP peer is in the
// trusted-proxy allowlist and, when configured, a shared secret matches. This
// package only produces the identity; what it may do is decided by policy.
package identity

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"unicode/utf8"

	"github.com/cforqol/storageplane/internal/logging"
)

// Defaults for unset Config fields.
const (
	DefaultHeader       = "X-Client-CN"
	DefaultSecretHeader = "X-Proxy-Secret"

	maxIdentityLen = 128
	hashLen        = 12
)

// Config configures Middleware. The zero value trusts loopback peers and reads
// the identity from DefaultHeader without a shared secret.
type Config struct {
	Header       string         // identity header, DefaultHeader when empty
	Trusted      []netip.Prefix // trusted proxy peers, loopback when empty
	SecretHeader string         // shared-secret header, DefaultSecretHeader when empty
	Secret       []byte         // shared secret; empty disables the check
}

func (c Config) withDefaults() Config {
	if c.Header == "" {
		c.Header = DefaultHeader
	}
	if c.SecretHeader == "" {
		c.SecretHeader = DefaultSecretHeader
	}
	if len(c.Trusted) == 0 {
		c.Trusted = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	}
	return c
}

type ctxKey struct{}

type listenerKey struct{}

// TrustListener marks every request served through next as arriving from a
// trusted proxy peer, which is how a unix-socket listener is trusted: its peers
// have no IP address to match against the allowlist. Only the peer check is
// waived; the shared secret and the identity header are still required. Wrap
// only handlers of listeners the operator has configured as the proxy's.
func TrustListener(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), listenerKey{}, true)))
	})
}

// FromContext returns the caller identity set by Middleware.
func FromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctxKey{}).(string)
	return v, ok
}

// Hash is a short, stable digest of an identity for log correlation. Raw
// identities are never logged.
func Hash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:hashLen]
}

// Middleware rejects requests without a trusted identity (401) and stores the
// identity in the request context. It must run inside logging.Middleware so
// its records carry the request ID. GET /healthz needs no identity.
func Middleware(cfg Config) func(http.Handler) http.Handler {
	cfg = cfg.withDefaults()
	secretSum := sha256.Sum256(cfg.Secret)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				next.ServeHTTP(w, r)
				return
			}
			id, reason := authenticate(cfg, secretSum, r)
			log := logging.FromContext(r.Context())
			if reason != "" {
				log.Warn("identity rejected", "reason", reason)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthenticated","retryable":false}` + "\n"))
				return
			}
			log.Debug("identity accepted", "cn_hash", Hash(id))
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
		})
	}
}

// Fixed returns a middleware that serves every request as id, whatever the peer
// or the headers say. It exists for dev mode, where the caller must make sure
// the listener is loopback-only; it must never front a reachable listener.
func Fixed(id string) (func(http.Handler) http.Handler, error) {
	if !validIdentity(id) {
		return nil, errors.New("identity must be 1 to 128 printable ASCII characters without leading or trailing space")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logging.FromContext(r.Context()).Debug("identity fixed", "cn_hash", Hash(id))
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
		})
	}, nil
}

// maxLoggedHost caps the caller-controlled Host header in a refusal log.
const maxLoggedHost = 64

// DevGuard refuses, with 403, a request whose Host is not loopback and any
// request that carries an Origin header, on every route. Dev mode serves all
// requests as one identity, so without it a web page in the developer's browser
// could reach the API: blindly with a simple cross-origin POST, or fully through
// DNS rebinding (the Host is then the attacker's name). Command-line clients
// send no Origin and a loopback Host, so they pass. The log carries the reason
// and a truncated Host, never an Origin value.
func DevGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log := logging.FromContext(r.Context())
		switch {
		case !loopbackHost(r.Host):
			log.Warn("dev mode request refused", "reason", "host_not_loopback", "host", truncate(r.Host, maxLoggedHost))
			devRefused(w, "dev mode accepts loopback hosts only")
		case len(r.Header.Values("Origin")) > 0:
			log.Warn("dev mode request refused", "reason", "origin_present")
			devRefused(w, "dev mode refuses requests with an Origin header")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func devRefused(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":"` + msg + `","retryable":false}` + "\n"))
}

// loopbackHost reports whether a Host header names "localhost" or a loopback IP
// literal, with or without a numeric port. It is strict: an IPv6 literal must
// be in brackets, nothing else may be, a zone is refused, and so is a trailing
// dot, an empty or non-numeric port and an empty Host.
func loopbackHost(h string) bool {
	host, bracketed := h, false
	if strings.HasPrefix(h, "[") {
		end := strings.IndexByte(h, ']')
		if end < 0 {
			return false
		}
		host, bracketed = h[1:end], true
		if rest := h[end+1:]; rest != "" && (rest[0] != ':' || !validPort(rest[1:])) {
			return false
		}
	} else if i := strings.LastIndexByte(h, ':'); i >= 0 {
		if !validPort(h[i+1:]) {
			return false
		}
		host = h[:i]
	}
	if !bracketed && strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.Zone() != "" || a.Is6() != bracketed {
		return false
	}
	return a.IsLoopback()
}

// validPort reports whether p is 1 to 5 ASCII digits.
func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// authenticate returns the identity, or a short machine-readable reason when
// the request must be refused. Trust comes from the TCP peer address only:
// forwarding headers are never consulted.
func authenticate(cfg Config, secretSum [sha256.Size]byte, r *http.Request) (id, reason string) {
	if viaTrusted, _ := r.Context().Value(listenerKey{}).(bool); !viaTrusted {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !trusted(cfg.Trusted, peer.Addr().Unmap()) {
			return "", "untrusted_peer"
		}
	}
	if len(cfg.Secret) > 0 {
		vals := r.Header.Values(cfg.SecretHeader)
		if len(vals) != 1 {
			return "", "bad_secret"
		}
		// Compare fixed-length digests so neither content nor length leaks.
		got := sha256.Sum256([]byte(vals[0]))
		if subtle.ConstantTimeCompare(got[:], secretSum[:]) != 1 {
			return "", "bad_secret"
		}
	}
	vals := r.Header.Values(cfg.Header)
	switch {
	case len(vals) == 0:
		return "", "missing_identity"
	case len(vals) > 1:
		return "", "repeated_identity"
	case !validIdentity(vals[0]):
		return "", "invalid_identity"
	}
	return vals[0], ""
}

func trusted(prefixes []netip.Prefix, a netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// validIdentity accepts 1 to 128 printable ASCII characters with no leading or
// trailing space.
func validIdentity(s string) bool {
	if s == "" || len(s) > maxIdentityLen || s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
