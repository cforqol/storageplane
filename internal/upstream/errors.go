// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// Kind classifies an upstream failure.
type Kind int

// Error kinds. Only 404 on stat, list and get (KindNotFound), 412 on MOVE
// without overwrite (KindConflict) and 416 on a ranged get (KindRange) are
// interpreted; every other non-2xx status is KindStatus, because rclone's
// status codes are unreliable.
const (
	KindInvalid    Kind = iota + 1 // bad argument, rejected before any network I/O
	KindConnection                 // dial, TLS or transport failure
	KindTimeout                    // connect, handshake, response-header or caller deadline
	KindCanceled                   // the caller's context was canceled
	KindMalformed                  // the upstream answered with an unusable body
	KindStatus                     // an uninterpreted non-2xx status
	KindNotFound
	KindConflict
	KindRange // 416 on a ranged get: the range does not fit the object
)

func (k Kind) String() string {
	switch k {
	case KindInvalid:
		return "invalid"
	case KindConnection:
		return "connection"
	case KindTimeout:
		return "timeout"
	case KindCanceled:
		return "canceled"
	case KindMalformed:
		return "malformed"
	case KindStatus:
		return "status"
	case KindNotFound:
		return "not_found"
	case KindConflict:
		return "conflict"
	case KindRange:
		return "range"
	}
	return "unknown"
}

// Error is the only error type the client returns.
type Error struct {
	Kind   Kind
	Method string // HTTP method, empty when nothing was sent
	Status int    // upstream status code, 0 when none was received
	Err    error  // underlying cause, if any
}

// Sentinels for errors.Is; they match any *Error of the same Kind.
var (
	ErrInvalid   = &Error{Kind: KindInvalid}
	ErrNotFound  = &Error{Kind: KindNotFound}
	ErrConflict  = &Error{Kind: KindConflict}
	ErrMalformed = &Error{Kind: KindMalformed}
	ErrRange     = &Error{Kind: KindRange}
)

func (e *Error) Error() string {
	s := "upstream: " + e.Kind.String()
	if e.Method != "" {
		s += " " + e.Method
	}
	if e.Status != 0 {
		s += fmt.Sprintf(" (status %d)", e.Status)
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// Is lets errors.Is(err, ErrNotFound) and friends match by Kind.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Method == "" && t.Status == 0 && t.Err == nil && t.Kind == e.Kind
}

// Retryable reports whether repeating the call could succeed: 5xx statuses,
// timeouts and connection errors.
func Retryable(err error) bool {
	var ue *Error
	if !errors.As(err, &ue) {
		return false
	}
	switch ue.Kind {
	case KindTimeout, KindConnection:
		return true
	case KindStatus:
		return ue.Status >= 500
	}
	return false
}

func invalid(format string, args ...any) error {
	return &Error{Kind: KindInvalid, Err: fmt.Errorf(format, args...)}
}

// classify maps a transport failure to a Kind. parent is the caller's context.
func classify(parent context.Context, cause error, err error) *Error {
	switch {
	case errors.Is(cause, errHeaderTimeout):
		return &Error{Kind: KindTimeout, Err: err}
	case errors.Is(parent.Err(), context.Canceled):
		return &Error{Kind: KindCanceled, Err: err}
	case errors.Is(parent.Err(), context.DeadlineExceeded):
		return &Error{Kind: KindTimeout, Err: err}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &Error{Kind: KindTimeout, Err: err}
	}
	return &Error{Kind: KindConnection, Err: err}
}
