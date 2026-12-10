// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ratelimit is a token bucket: a steady request rate with a burst. It
// holds one counter in memory and keeps nothing per client, so it limits a
// remote as a whole, not a certificate CN (ADR 0004, no accounting counters).
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter admits requests at a steady rate with a burst. A nil Limiter admits
// everything.
type Limiter struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// New returns a limiter for rps requests per second. A rate of zero or less,
// and one that is not a finite number, disables limiting (nil). A burst of zero
// or less defaults to the rate rounded up, and is never below one. A nil now
// uses the wall clock.
func New(rps float64, burst int, now func() time.Time) *Limiter {
	if math.IsNaN(rps) || math.IsInf(rps, 0) || rps <= 0 {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	b := float64(burst)
	if burst <= 0 {
		b = math.Max(1, math.Ceil(rps))
	}
	return &Limiter{rate: rps, burst: b, tokens: b, last: now(), now: now}
}

// Allow takes one token. When none is left it reports how long until one is.
func (l *Limiter) Allow() (ok bool, retryAfter time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// A clock that steps back mints no tokens; it only moves the baseline.
	if elapsed := now.Sub(l.last).Seconds(); elapsed > 0 {
		l.tokens = math.Min(l.burst, l.tokens+elapsed*l.rate)
	}
	l.last = now
	if l.tokens >= 1 {
		l.tokens--
		return true, 0
	}
	return false, time.Duration(math.Ceil((1 - l.tokens) / l.rate * float64(time.Second)))
}
