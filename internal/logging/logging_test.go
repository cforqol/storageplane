// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line is not JSON: %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "Warn": slog.LevelWarn, "error": slog.LevelError,
	} {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "trace", "verbose", "1"} {
		if _, err := ParseLevel(bad); err == nil {
			t.Errorf("ParseLevel(%q) should fail", bad)
		}
	}
}

func TestNewWritesJSONAndHonoursLevel(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelWarn)
	log.Info("dropped")
	log.Warn("kept", "n", 1)
	ls := lines(t, &buf)
	if len(ls) != 1 {
		t.Fatalf("want 1 line, got %d: %s", len(ls), buf.String())
	}
	for _, k := range []string{"time", "level", "msg"} {
		if _, ok := ls[0][k]; !ok {
			t.Errorf("line lacks %q", k)
		}
	}
}

func TestRedaction(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelDebug)
	log.Info("x",
		"Authorization", "Bearer SECRETVALUE1",
		"cookie", "SECRETVALUE2",
		"Set-Cookie", "SECRETVALUE3",
		"password", "SECRETVALUE4",
		"api_key", "SECRETVALUE5",
		"access-token", "SECRETVALUE6",
		"private_key", "SECRETVALUE7",
		"credentials", "SECRETVALUE8",
		"secret", "SECRETVALUE9",
		slog.Group("upstream", slog.String("token", "SECRETVALUE10")),
		"remote", "files",
	)
	if strings.Contains(buf.String(), "SECRETVALUE") {
		t.Fatalf("secret leaked: %s", buf.String())
	}
	if got := lines(t, &buf)[0]["remote"]; got != "files" {
		t.Errorf("non-sensitive attr changed: %v", got)
	}
	if !strings.Contains(buf.String(), "<REDACTED>") {
		t.Error("expected <REDACTED> marker")
	}
}

func TestRedactionDoesNotOverMask(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, slog.LevelInfo).Info("x", "monkey", "banana", "tokens_seen", 3, "keyboard", "qwerty")
	for _, v := range []string{"banana", "qwerty"} {
		if !strings.Contains(buf.String(), v) {
			t.Errorf("%q was masked: %s", v, buf.String())
		}
	}
}

func TestValidRequestID(t *testing.T) {
	ok := []string{"abc", "A-b_c.1", strings.Repeat("a", 64)}
	bad := []string{"", strings.Repeat("a", 65), "a b", "a/b", "a\nb", "é", "a;b"}
	for _, s := range ok {
		if !validRequestID(s) {
			t.Errorf("%q should be valid", s)
		}
	}
	for _, s := range bad {
		if validRequestID(s) {
			t.Errorf("%q should be invalid", s)
		}
	}
}

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func serve(t *testing.T, h http.Handler, req *http.Request) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	rec := httptest.NewRecorder()
	Middleware(New(&buf, slog.LevelDebug))(h).ServeHTTP(rec, req)
	return rec, lines(t, &buf)
}

func newReq(target string) *http.Request {
	return httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
}

func requestLines(ls []map[string]any) []map[string]any {
	var out []map[string]any
	for _, l := range ls {
		if l["msg"] == "request" {
			out = append(out, l)
		}
	}
	return out
}

func TestMiddlewareGeneratesIDAndLogsOneLine(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })
	rec, ls := serve(t, h, newReq("/healthz?path=/secret/dir&token=tok-zq9"))
	id := rec.Header().Get("X-Request-ID")
	if !hex32.MatchString(id) {
		t.Fatalf("generated id %q is not 32 hex chars", id)
	}
	rl := requestLines(ls)
	if len(rl) != 1 {
		t.Fatalf("want exactly one request line, got %d", len(rl))
	}
	l := rl[0]
	if l["request_id"] != id || l["method"] != "GET" || l["path"] != "/healthz" ||
		l["status"] != float64(200) || l["bytes"] != float64(5) || l["level"] != "INFO" {
		t.Fatalf("unexpected line: %v", l)
	}
	if _, ok := l["duration_ms"]; !ok {
		t.Error("missing duration_ms")
	}
	raw, _ := json.Marshal(ls)
	if strings.Contains(string(raw), "tok-zq9") || strings.Contains(string(raw), "secret/dir") {
		t.Fatalf("query string leaked: %s", raw)
	}
}

func TestMiddlewareReusesValidInboundID(t *testing.T) {
	req := newReq("/x")
	req.Header.Set("X-Request-ID", "client-id.1")
	rec, ls := serve(t, http.NotFoundHandler(), req)
	if rec.Header().Get("X-Request-ID") != "client-id.1" || requestLines(ls)[0]["request_id"] != "client-id.1" {
		t.Fatalf("id not reused: %v %v", rec.Header(), ls)
	}
}

func TestMiddlewareReplacesInvalidInboundID(t *testing.T) {
	req := newReq("/x")
	req.Header.Set("X-Request-ID", "bad id;\r")
	rec, _ := serve(t, http.NotFoundHandler(), req)
	if !hex32.MatchString(rec.Header().Get("X-Request-ID")) {
		t.Fatalf("invalid id was not replaced: %q", rec.Header().Get("X-Request-ID"))
	}
}

func TestMiddlewareLevelsByStatus(t *testing.T) {
	for status, level := range map[int]string{200: "INFO", 302: "INFO", 404: "WARN", 500: "ERROR"} {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		_, ls := serve(t, h, newReq("/x"))
		if got := requestLines(ls)[0]["level"]; got != level {
			t.Errorf("status %d logged at %v, want %s", status, got, level)
		}
	}
}

func TestMiddlewareImplicitStatusAndNoWrite(t *testing.T) {
	_, ls := serve(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), newReq("/x"))
	if l := requestLines(ls)[0]; l["status"] != float64(200) || l["bytes"] != float64(0) {
		t.Fatalf("unexpected: %v", l)
	}
}

func TestMiddlewareRecoversPanic(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom password=hunter2") })
	rec, ls := serve(t, h, newReq("/x"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if raw, _ := json.Marshal(ls); strings.Contains(string(raw), "hunter2") {
		t.Fatal("panic value leaked into the log")
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"internal error","retryable":true}` ||
		rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("body %q (%s): a panic answers with the uniform error body", got, rec.Header().Get("Content-Type"))
	}
	var sawPanic bool
	for _, l := range ls {
		if l["level"] == "ERROR" && l["request_id"] == rec.Header().Get("X-Request-ID") && l["msg"] == "panic recovered" {
			sawPanic = true
		}
	}
	if !sawPanic {
		t.Fatalf("no ERROR panic line with request id: %v", ls)
	}
	if rl := requestLines(ls); len(rl) != 1 || rl[0]["status"] != float64(500) {
		t.Fatalf("want one request line with 500, got %v", rl)
	}
}

func TestPanicAfterWriteKeepsStatus(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		panic("late")
	})
	rec, ls := serve(t, h, newReq("/x"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := requestLines(ls)[0]["status"]; got != float64(202) {
		t.Fatalf("logged status = %v", got)
	}
}

func TestContextHelpers(t *testing.T) {
	if RequestID(context.Background()) != "" {
		t.Error("RequestID without middleware must be empty")
	}
	if FromContext(context.Background()) == nil {
		t.Error("FromContext must fall back to a logger")
	}
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		FromContext(r.Context()).Info("inside")
		if RequestID(r.Context()) == "" {
			t.Error("request id missing in context")
		}
	})
	rec, ls := serve(t, h, newReq("/x"))
	var found bool
	for _, l := range ls {
		if l["msg"] == "inside" && l["request_id"] == rec.Header().Get("X-Request-ID") {
			found = true
		}
	}
	if !found {
		t.Fatalf("scoped logger lacks request_id: %v", ls)
	}
}

func TestFlushPassesThrough(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush through wrapper: %v", err)
		}
	})
	rec, _ := serve(t, h, newReq("/x"))
	if !rec.Flushed {
		t.Error("flush did not reach the underlying writer")
	}
}
