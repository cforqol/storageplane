package space_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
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

func TestRemoteSpecStartingWithDashIsRefused(t *testing.T) {
	r := &runner{out: `{"free":1}`}
	a := space.NewAbout(space.Spec{Bin: "rclone", Remote: "--evil"}, r.run, time.Now, logging.New(&bytes.Buffer{}, 0))
	if _, ok := a.Free(context.Background()); ok || r.calls != 0 {
		t.Errorf("a flag-like remote spec reached the command: ok=%v runs=%d", ok, r.calls)
	}
}

func TestZeroFreeSpaceIsKnown(t *testing.T) {
	a := newAbout(&runner{out: `{"free":0}`}, &clock{t: time.Unix(1, 0)}, &bytes.Buffer{})
	if free, ok := a.Free(context.Background()); !ok || free != 0 {
		t.Errorf("free = %d, %v", free, ok)
	}
}
