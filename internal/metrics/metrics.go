// SPDX-License-Identifier: AGPL-3.0-or-later

// Package metrics keeps request counters and latency histograms in memory and
// writes them in the Prometheus text exposition format (version 0.0.4). It
// depends on nothing outside the standard library.
//
// The label set is fixed and carries no caller data: the remote name (set by
// the operator, or "unknown"), the operation (one of a fixed list) and the
// status code. Identities, paths and query strings never appear.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// buckets are the upper bounds, in seconds, of the latency histogram. Transfers
// can be long, so they reach ten minutes.
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300, 600}

type reqKey struct {
	remote, op string
	code       int
}

type durKey struct{ remote, op string }

type hist struct {
	counts []uint64 // per bucket, not cumulative; the last one is +Inf
	sum    float64
	n      uint64
}

// Registry holds the metrics of one gateway process.
type Registry struct {
	version string

	mu       sync.Mutex
	requests map[reqKey]uint64
	reloads  [2]uint64 // [0] failed, [1] succeeded
	durs     map[durKey]*hist
}

// New returns an empty registry. version labels the build_info metric.
func New(version string) *Registry {
	return &Registry{version: version, requests: map[reqKey]uint64{}, durs: map[durKey]*hist{}}
}

// Observe records one finished request.
func (r *Registry) Observe(remote, op string, code int, d time.Duration) {
	secs := d.Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests[reqKey{remote, op, code}]++
	k := durKey{remote, op}
	h := r.durs[k]
	if h == nil {
		h = &hist{counts: make([]uint64, len(buckets)+1)}
		r.durs[k] = h
	}
	i := sort.SearchFloat64s(buckets, secs) // first bound >= secs
	h.counts[i]++
	h.sum += secs
	h.n++
}

// Reload records the outcome of one configuration reload.
func (r *Registry) Reload(ok bool) {
	i := 0
	if ok {
		i = 1
	}
	r.mu.Lock()
	r.reloads[i]++
	r.mu.Unlock()
}

// Handler serves the metrics in the text format. It carries no authentication:
// the gateway mounts it on the loopback admin listener only.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if req.Method == http.MethodHead {
			return
		}
		_ = r.write(w)
	})
}

func (r *Registry) write(w io.Writer) error {
	r.mu.Lock()
	reqs := make([]reqKey, 0, len(r.requests))
	for k := range r.requests {
		reqs = append(reqs, k)
	}
	counts := make(map[reqKey]uint64, len(r.requests))
	for k, v := range r.requests {
		counts[k] = v
	}
	reloads := r.reloads
	durKeys := make([]durKey, 0, len(r.durs))
	hists := make(map[durKey]hist, len(r.durs))
	for k, h := range r.durs {
		durKeys = append(durKeys, k)
		hists[k] = hist{counts: append([]uint64(nil), h.counts...), sum: h.sum, n: h.n}
	}
	r.mu.Unlock()

	sort.Slice(reqs, func(i, j int) bool {
		a, b := reqs[i], reqs[j]
		if a.remote != b.remote {
			return a.remote < b.remote
		}
		if a.op != b.op {
			return a.op < b.op
		}
		return a.code < b.code
	})
	sort.Slice(durKeys, func(i, j int) bool {
		a, b := durKeys[i], durKeys[j]
		if a.remote != b.remote {
			return a.remote < b.remote
		}
		return a.op < b.op
	})

	var b strings.Builder
	b.WriteString("# HELP storageplane_requests_total Requests answered, by remote, operation and status code.\n")
	b.WriteString("# TYPE storageplane_requests_total counter\n")
	for _, k := range reqs {
		fmt.Fprintf(&b, "storageplane_requests_total{remote=%s,op=%s,code=%s} %d\n",
			quote(k.remote), quote(k.op), quote(strconv.Itoa(k.code)), counts[k])
	}
	b.WriteString("# HELP storageplane_request_duration_seconds Time from request start to the end of the response.\n")
	b.WriteString("# TYPE storageplane_request_duration_seconds histogram\n")
	for _, k := range durKeys {
		h := hists[k]
		var cum uint64
		for i, le := range buckets {
			cum += h.counts[i]
			fmt.Fprintf(&b, "storageplane_request_duration_seconds_bucket{remote=%s,op=%s,le=%s} %d\n",
				quote(k.remote), quote(k.op), quote(strconv.FormatFloat(le, 'g', -1, 64)), cum)
		}
		cum += h.counts[len(buckets)]
		fmt.Fprintf(&b, "storageplane_request_duration_seconds_bucket{remote=%s,op=%s,le=\"+Inf\"} %d\n", quote(k.remote), quote(k.op), cum)
		fmt.Fprintf(&b, "storageplane_request_duration_seconds_sum{remote=%s,op=%s} %s\n", quote(k.remote), quote(k.op), strconv.FormatFloat(h.sum, 'g', -1, 64))
		fmt.Fprintf(&b, "storageplane_request_duration_seconds_count{remote=%s,op=%s} %d\n", quote(k.remote), quote(k.op), h.n)
	}
	b.WriteString("# HELP storageplane_config_reloads_total Configuration reloads (SIGHUP), by result.\n")
	b.WriteString("# TYPE storageplane_config_reloads_total counter\n")
	fmt.Fprintf(&b, "storageplane_config_reloads_total{result=\"ok\"} %d\n", reloads[1])
	fmt.Fprintf(&b, "storageplane_config_reloads_total{result=\"error\"} %d\n", reloads[0])
	b.WriteString("# HELP storageplane_build_info Build information; the value is always 1.\n")
	b.WriteString("# TYPE storageplane_build_info gauge\n")
	fmt.Fprintf(&b, "storageplane_build_info{version=%s} 1\n", quote(r.version))
	_, err := io.WriteString(w, b.String())
	return err
}

// quote returns s as a quoted label value: backslash, double quote and newline
// are escaped, as the format requires.
func quote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
	return `"` + s + `"`
}
