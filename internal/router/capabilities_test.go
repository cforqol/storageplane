// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cforqol/storageplane/internal/caps"
	"github.com/cforqol/storageplane/internal/router"
)

type listedRemote struct {
	Name         string                     `json:"name"`
	Capabilities map[string]json.RawMessage `json:"capabilities"`
}

func listWithCaps(t *testing.T, h http.Handler) []listedRemote {
	t.Helper()
	rec := do(h, http.MethodGet, "/r")
	var body struct {
		Remotes []listedRemote `json:"remotes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("code %d body %q: %v", rec.Code, rec.Body.String(), err)
	}
	return body.Remotes
}

func flag(t *testing.T, r listedRemote, key string) bool {
	t.Helper()
	raw, ok := r.Capabilities[key]
	if !ok {
		t.Fatalf("remote %s lacks capability %s: %v", r.Name, key, r.Capabilities)
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("capability %s is not a boolean: %s", key, raw)
	}
	return b
}

// Each remote reports the capabilities it was given, including a false one.
func TestRemotesListCarriesCapabilities(t *testing.T) {
	h := router.New(
		router.WithRemote("local", &fakeBackend{}, router.Capabilities(caps.Capabilities{
			Writable: true, CanMove: true, MoveAtomic: true, CanMkdir: true, HasDirs: true, CanStreamPut: true, CanAbout: true,
		})),
		router.WithRemote("s3", &fakeBackend{}, router.Capabilities(caps.Capabilities{
			Writable: true, CanMove: true, CanMkdir: true, CanStreamPut: true,
		})),
	)
	got := listWithCaps(t, h)
	if len(got) != 2 || got[0].Name != "local" || got[1].Name != "s3" {
		t.Fatalf("remotes %+v", got)
	}
	for key, want := range map[string][2]bool{
		"writable": {true, true}, "can_move": {true, true}, "move_atomic": {true, false}, "can_mkdir": {true, true},
		"has_dirs": {true, false}, "can_stream_put": {true, true}, "can_about": {true, false},
	} {
		if flag(t, got[0], key) != want[0] || flag(t, got[1], key) != want[1] {
			t.Errorf("%s: local %v s3 %v, want %v", key, flag(t, got[0], key), flag(t, got[1], key), want)
		}
	}
}

// A remote nobody described reports all-false capabilities (fail closed), and
// the capabilities decide whether writes reach it.
func TestCapabilitiesDecideWritability(t *testing.T) {
	h := router.New(
		router.WithRemote("bare", &fakeBackend{}),
		router.WithRemote("ro", &fakeBackend{}, router.Capabilities(caps.Capabilities{HasDirs: true})),
		router.WithRemote("rw", &fakeBackend{}, router.Capabilities(caps.Derive(nil, true))),
	)
	for _, r := range listWithCaps(t, h) {
		if want := r.Name == "rw"; flag(t, r, "writable") != want {
			t.Errorf("%s writable = %v", r.Name, !want)
		}
	}
	for remote, want := range map[string]int{"bare": 403, "ro": 403, "rw": 204} {
		if got := do(h, http.MethodPost, "/r/"+remote+"/mkdir?path=/d").Code; got != want {
			t.Errorf("mkdir on %s = %d, want %d", remote, got, want)
		}
	}
}

// router.Writable stays a shorthand for a writable remote.
func TestWritableOptionReportsWritable(t *testing.T) {
	got := listWithCaps(t, router.New(router.WithRemote("docs", &fakeBackend{}, router.Writable())))
	if !flag(t, got[0], "writable") || !flag(t, got[0], "can_move") {
		t.Fatalf("%+v", got)
	}
}
