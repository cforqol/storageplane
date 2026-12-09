// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/metrics"
)

func scrape(t *testing.T, r *metrics.Registry) (string, http.Header) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://admin.test/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d", rec.Code)
	}
	return rec.Body.String(), rec.Header()
}

func TestExpositionFormatAndContentType(t *testing.T) {
	r := metrics.New("1.2.3")
	r.Observe("files", "get", 200, 30*time.Millisecond)
	r.Observe("files", "get", 200, 2*time.Second)
	r.Observe("files", "put", 507, 10*time.Millisecond)
	out, hdr := scrape(t, r)

	if ct := hdr.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("content type %q", ct)
	}
	for _, want := range []string{
		"# HELP storageplane_requests_total ",
		"# TYPE storageplane_requests_total counter",
		`storageplane_requests_total{remote="files",op="get",code="200"} 2`,
		`storageplane_requests_total{remote="files",op="put",code="507"} 1`,
		"# TYPE storageplane_request_duration_seconds histogram",
		`storageplane_request_duration_seconds_bucket{remote="files",op="get",le="0.05"} 1`,
		`storageplane_request_duration_seconds_bucket{remote="files",op="get",le="2.5"} 2`,
		`storageplane_request_duration_seconds_bucket{remote="files",op="get",le="+Inf"} 2`,
		`storageplane_request_duration_seconds_count{remote="files",op="get"} 2`,
		`storageplane_request_duration_seconds_sum{remote="files",op="get"} 2.03`,
		`storageplane_build_info{version="1.2.3"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !strings.HasSuffix(out, "\n") {
		t.Error("the text must end with a newline")
	}
}

// Buckets are cumulative and every sample line is "name{labels} value".
func TestBucketsAreCumulativeAndLinesWellFormed(t *testing.T) {
	r := metrics.New("v")
	for _, d := range []time.Duration{time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, time.Hour} {
		r.Observe("a", "ls", 200, d)
	}
	out, _ := scrape(t, r)
	prev := -1
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			t.Fatalf("malformed line %q", line)
		}
		if strings.HasPrefix(line, "storageplane_request_duration_seconds_bucket") {
			var n int
			for _, c := range line[i+1:] {
				n = n*10 + int(c-'0')
			}
			if n < prev {
				t.Errorf("bucket counts fall: %q after %d", line, prev)
			}
			prev = n
		}
	}
	if prev != 4 {
		t.Errorf("the +Inf bucket holds %d, want 4", prev)
	}
}

// Label values are escaped, so a hostile remote name cannot break the format.
func TestLabelValuesAreEscaped(t *testing.T) {
	r := metrics.New("v")
	r.Observe("a\"b\\c\nd", "get", 200, time.Millisecond)
	out, _ := scrape(t, r)
	if !strings.Contains(out, `remote="a\"b\\c\nd"`) || strings.Contains(out, "c\nd") {
		t.Errorf("not escaped:\n%s", out)
	}
}

// Output is sorted, so a scrape is stable.
func TestOutputIsDeterministic(t *testing.T) {
	r := metrics.New("v")
	for _, remote := range []string{"z", "a", "m"} {
		r.Observe(remote, "get", 200, time.Millisecond)
	}
	a, _ := scrape(t, r)
	b, _ := scrape(t, r)
	if a != b || strings.Index(a, `remote="a"`) > strings.Index(a, `remote="z"`) {
		t.Errorf("unstable or unsorted output:\n%s", a)
	}
}

func TestConcurrentObservations(t *testing.T) {
	r := metrics.New("v")
	done := make(chan struct{})
	for range 8 {
		go func() {
			for range 200 {
				r.Observe("a", "get", 200, time.Millisecond)
			}
			done <- struct{}{}
		}()
	}
	for range 8 {
		<-done
	}
	out, _ := scrape(t, r)
	if !strings.Contains(out, `storageplane_requests_total{remote="a",op="get",code="200"} 1600`) {
		t.Errorf("lost updates:\n%s", out)
	}
}

func TestHandlerRefusesOtherMethods(t *testing.T) {
	rec := httptest.NewRecorder()
	metrics.New("v").Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://admin.test/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d", rec.Code)
	}
}

func TestReloadsAreCountedByResult(t *testing.T) {
	r := metrics.New("v")
	out, _ := scrape(t, r)
	for _, want := range []string{`storageplane_config_reloads_total{result="ok"} 0`, `storageplane_config_reloads_total{result="error"} 0`} {
		if !strings.Contains(out, want) {
			t.Errorf("a fresh registry lacks %q", want)
		}
	}
	r.Reload(true)
	r.Reload(true)
	r.Reload(false)
	out, _ = scrape(t, r)
	for _, want := range []string{`storageplane_config_reloads_total{result="ok"} 2`, `storageplane_config_reloads_total{result="error"} 1`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
