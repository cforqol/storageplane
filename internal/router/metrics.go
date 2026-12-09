// SPDX-License-Identifier: AGPL-3.0-or-later

package router

import (
	"net/http"
	"strings"
	"time"
)

// Recorder receives one observation for every request the router finished.
// *metrics.Registry implements it.
type Recorder interface {
	Observe(remote, op string, code int, d time.Duration)
}

// Metrics reports every request to rec. The labels are the operation (a fixed
// list), the status and the remote: only a configured remote name is ever used,
// "unknown" stands for any other, and "" for routes that name no remote. No
// path, query or identity is passed on.
func Metrics(rec Recorder) Option { return func(h *handler) { h.rec = rec } }

// AdminWith is Admin plus GET /metrics served by metrics, which has no
// authentication of its own: it is mounted on the loopback admin listener only,
// never on the client one. A nil metrics leaves /metrics unserved.
func AdminWith(metrics http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	if metrics != nil {
		mux.Handle("/metrics", metrics)
	}
	return mux
}

// instrument wraps next, which must be the ServeMux that fills in the request's
// matched pattern and path values.
func (h *handler) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		finished := false
		defer func() {
			code := sw.code
			if code == 0 {
				code = http.StatusOK
				if !finished {
					code = http.StatusInternalServerError // next panicked; the recovery in front answers 500
				}
			}
			remote, op := h.labels(r)
			h.rec.Observe(remote, op, code, time.Since(start))
		}()
		next.ServeHTTP(sw, r)
		finished = true
	})
}

// labels names the route the mux matched.
func (h *handler) labels(r *http.Request) (remote, op string) {
	_, route, ok := strings.Cut(r.Pattern, " ")
	if !ok {
		return "", "other"
	}
	switch route {
	case "/healthz":
		return "", "healthz"
	case "/r":
		return "", "remotes"
	}
	if name, found := strings.CutPrefix(route, "/r/{remote}/"); found {
		remote = r.PathValue("remote")
		if _, known := h.remotes[remote]; !known {
			remote = "unknown"
		}
		return remote, name
	}
	return "", "other"
}

// statusWriter remembers the first status written. Unwrap lets
// http.ResponseController reach the real writer for deadlines and flushing.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusWriter) Flush() {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	_ = http.NewResponseController(s.ResponseWriter).Flush()
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
