// SPDX-License-Identifier: AGPL-3.0-or-later

package space_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/logging"
	"github.com/cforqol/storageplane/internal/space"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

type runner struct {
	out   string
	err   error
	calls int
	args  []string
}

func (r *runner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.calls++
	r.args = append([]string{name}, args...)
	return []byte(r.out), r.err
}

func newAbout(r *runner, c *clock, buf *bytes.Buffer) *space.About {
	return space.NewAbout(space.Spec{Bin: "rclone", Remote: "docs:bucket", Config: "rclone.conf"}, r.run, c.now, logging.New(buf, -4))
}

func TestFreeReadsTheReportedSpace(t *testing.T) {
	r := &runner{out: `{"total":1000,"used":400,"free":600}`}
	a := newAbout(r, &clock{t: time.Unix(1, 0)}, &bytes.Buffer{})
	free, ok := a.Free(context.Background())
	if !ok || free != 600 {
		t.Fatalf("free = %d, %v", free, ok)
	}
	want := "rclone --config rclone.conf about --json docs:bucket"
	if got := strings.Join(r.args, " "); got != want {
		t.Errorf("command %q, want %q", got, want)
	}
}

func TestAnAnswerIsCachedUntilItsTTLPasses(t *testing.T) {
	r := &runner{out: `{"free":10}`}
	c := &clock{t: time.Unix(1, 0)}
	a := newAbout(r, c, &bytes.Buffer{})
	for range 5 {
		a.Free(context.Background())
	}
	if r.calls != 1 {
		t.Fatalf("%d runs within the ttl, want 1", r.calls)
	}
	c.t = c.t.Add(space.TTL + time.Second)
	r.out = `{"free":99}`
	if free, _ := a.Free(context.Background()); free != 99 || r.calls != 2 {
		t.Errorf("after the ttl: free %d, runs %d", free, r.calls)
	}
}

// Anything unusable means "unknown": the write is let through, because the
// backend still refuses a full disk itself. A failure is cached for the ttl so
// a broken binary is not started for every request, and it is logged.
func TestFailuresAreUnknownCachedAndLogged(t *testing.T) {
	cases := map[string]*runner{
		"command fails":    {err: errors.New("exit status 1")},
		"not json":         {out: "nope"},
		"free missing":     {out: `{"total":5}`},
		"free is null":     {out: `{"free":null}`},
		"free is negative": {out: `{"free":-1}`},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			a := newAbout(r, &clock{t: time.Unix(1, 0)}, &buf)
			for range 3 {
				if free, ok := a.Free(context.Background()); ok {
					t.Fatalf("known free space %d from an unusable report", free)
				}
			}
			if r.calls != 1 {
				t.Errorf("%d runs, a failure must be cached", r.calls)
			}
			if !strings.Contains(buf.String(), "free space unknown") {
				t.Errorf("no warning logged: %q", buf.String())
			}
		})
	}
}

func TestUnusableRemoteSpecIsRefusedAndLoggedOnce(t *testing.T) {
	for _, remote := range []string{"--evil", "-x", ""} {
		r := &runner{out: `{"free":1}`}
		var buf bytes.Buffer
		a := space.NewAbout(space.Spec{Bin: "rclone", Remote: remote}, r.run, time.Now, logging.New(&buf, 0))
		for range 3 {
			if _, ok := a.Free(context.Background()); ok {
				t.Fatalf("remote %q: known free space", remote)
			}
		}
		if r.calls != 0 {
			t.Errorf("remote %q reached the command", remote)
		}
		if n := strings.Count(buf.String(), "free space unknown"); n != 1 {
			t.Errorf("remote %q: warned %d times, want once: %s", remote, n, buf.String())
		}
	}
}

// While one caller refreshes, the others are not held up: they get the last
// answer (or unknown) at once and rclone is started once.
func TestConcurrentCallersDoNotWaitForARefresh(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var runs int32
	var mu sync.Mutex
	run := func(context.Context, string, ...string) ([]byte, error) {
		mu.Lock()
		runs++
		mu.Unlock()
		close(started)
		<-release
		return []byte(`{"free":7}`), nil
	}
	a := space.NewAbout(space.Spec{Bin: "rclone", Remote: "r:"}, run, (&clock{t: time.Unix(1, 0)}).now, logging.New(&bytes.Buffer{}, 0))
	done := make(chan int64)
	go func() { free, _ := a.Free(context.Background()); done <- free }()
	<-started
	if free, ok := a.Free(context.Background()); ok || free != 0 {
		t.Errorf("a caller during the first refresh got %d, %v; want unknown", free, ok)
	}
	close(release)
	if got := <-done; got != 7 {
		t.Errorf("the refreshing caller got %d", got)
	}
	if free, ok := a.Free(context.Background()); !ok || free != 7 {
		t.Errorf("after the refresh: %d, %v", free, ok)
	}
	mu.Lock()
	defer mu.Unlock()
	if runs != 1 {
		t.Errorf("rclone ran %d times", runs)
	}
}

// A caller that gives up does not poison the cache with a failure.
func TestCanceledCallerIsNotCached(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	run := func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			cancel()
			return nil, ctx.Err()
		}
		return []byte(`{"free":3}`), nil
	}
	a := space.NewAbout(space.Spec{Bin: "rclone", Remote: "r:"}, run, (&clock{t: time.Unix(1, 0)}).now, logging.New(&bytes.Buffer{}, 0))
	if _, ok := a.Free(ctx); ok {
		t.Fatal("a canceled ask reported space")
	}
	if free, ok := a.Free(context.Background()); !ok || free != 3 {
		t.Errorf("the next caller got %d, %v; the canceled one must not be cached", free, ok)
	}
}

func TestZeroFreeSpaceIsKnown(t *testing.T) {
	a := newAbout(&runner{out: `{"free":0}`}, &clock{t: time.Unix(1, 0)}, &bytes.Buffer{})
	if free, ok := a.Free(context.Background()); !ok || free != 0 {
		t.Errorf("free = %d, %v", free, ok)
	}
}

// A runner that panics must not leave the refresh flag set: the next caller
// refreshes again.
func TestPanickingRunnerDoesNotBlockLaterRefreshes(t *testing.T) {
	calls := 0
	run := func(context.Context, string, ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			panic("boom")
		}
		return []byte(`{"free":5}`), nil
	}
	a := space.NewAbout(space.Spec{Bin: "rclone", Remote: "r:"}, run, (&clock{t: time.Unix(1, 0)}).now, logging.New(&bytes.Buffer{}, 0))
	func() {
		defer func() { _ = recover() }()
		a.Free(context.Background())
	}()
	if free, ok := a.Free(context.Background()); !ok || free != 5 {
		t.Errorf("after a panic: %d, %v", free, ok)
	}
}
