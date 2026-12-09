// SPDX-License-Identifier: AGPL-3.0-or-later

package ratelimit_test

import (
	"math"
	"testing"
	"time"

	"github.com/cforqol/storageplane/internal/ratelimit"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newClock() *clock { return &clock{t: time.Unix(1_700_000_000, 0)} }

func TestDisabledLimiterAllowsEverything(t *testing.T) {
	for _, l := range []*ratelimit.Limiter{nil, ratelimit.New(0, 5, nil), ratelimit.New(-1, 5, nil), ratelimit.New(math.NaN(), 5, nil), ratelimit.New(math.Inf(1), 5, nil)} {
		for range 1000 {
			if ok, wait := l.Allow(); !ok || wait != 0 {
				t.Fatalf("a disabled limiter refused: %v %v", ok, wait)
			}
		}
	}
}

func TestBurstThenRefusalThenRefill(t *testing.T) {
	c := newClock()
	l := ratelimit.New(2, 3, c.now) // two per second, burst of three
	for i := range 3 {
		if ok, _ := l.Allow(); !ok {
			t.Fatalf("request %d within the burst was refused", i)
		}
	}
	ok, wait := l.Allow()
	if ok {
		t.Fatal("request over the burst was allowed")
	}
	if wait != 500*time.Millisecond {
		t.Errorf("retry after %v, want 500ms (one token at 2 per second)", wait)
	}
	c.advance(500 * time.Millisecond)
	if ok, _ := l.Allow(); !ok {
		t.Error("a token should have refilled after 500ms")
	}
	if ok, _ := l.Allow(); ok {
		t.Error("only one token refilled")
	}
}

func TestRefillIsCappedAtTheBurst(t *testing.T) {
	c := newClock()
	l := ratelimit.New(10, 2, c.now)
	c.advance(time.Hour)
	allowed := 0
	for range 10 {
		if ok, _ := l.Allow(); ok {
			allowed++
		}
	}
	if allowed != 2 {
		t.Errorf("allowed %d after a long idle, want the burst of 2", allowed)
	}
}

func TestDefaultBurstIsTheRateRoundedUp(t *testing.T) {
	c := newClock()
	l := ratelimit.New(2.5, 0, c.now)
	allowed := 0
	for range 10 {
		if ok, _ := l.Allow(); ok {
			allowed++
		}
	}
	if allowed != 3 {
		t.Errorf("default burst allowed %d, want 3", allowed)
	}
	slow := ratelimit.New(0.1, 0, c.now)
	if ok, _ := slow.Allow(); !ok {
		t.Error("the burst is at least one")
	}
}

func TestClockGoingBackwardsDoesNotMintTokens(t *testing.T) {
	c := newClock()
	l := ratelimit.New(1, 1, c.now)
	l.Allow()
	c.advance(-time.Hour)
	if ok, _ := l.Allow(); ok {
		t.Error("a backwards clock refilled the bucket")
	}
}
