// Package clock provides an injectable clock so time-dependent logic (SLA timers
// especially) is testable without sleeping.
package clock

import "time"

// Clock returns the current time in UTC.
type Clock interface {
	Now() time.Time
}

// Real is the production clock.
type Real struct{}

// Now implements Clock.
func (Real) Now() time.Time { return time.Now().UTC() }

// Fixed returns a clock frozen at t, for deterministic tests.
type Fixed struct{ T time.Time }

// Now implements Clock.
func (f Fixed) Now() time.Time { return f.T.UTC() }
