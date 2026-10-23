package notify

import (
	"encoding/json"
	"fmt"
	"time"
)

// Quiet is a parsed notification_prefs.quiet_hours blob:
// {"start":"22:00","end":"07:00","tz":"Europe/Berlin"}. An empty or invalid blob
// means "never quiet" — failing closed on quiet hours would swallow notifications.
type Quiet struct {
	Start string `json:"start"`
	End   string `json:"end"`
	TZ    string `json:"tz"`
}

// Empty reports whether no window is configured.
func (q Quiet) Empty() bool { return q.Start == "" || q.End == "" }

func parseQuiet(raw json.RawMessage) (Quiet, error) {
	var q Quiet
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return q, nil
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		return q, fmt.Errorf("notify: quiet_hours must be an object: %w", err)
	}
	if q.Empty() {
		return Quiet{}, nil
	}
	if !validClock(q.Start) || !validClock(q.End) {
		return q, fmt.Errorf(`notify: quiet_hours need "HH:MM" values`)
	}
	if q.TZ != "" {
		if _, err := time.LoadLocation(q.TZ); err != nil {
			return q, fmt.Errorf("notify: quiet_hours.tz unknown: %q", q.TZ)
		}
	}
	if q.Start == q.End {
		return q, fmt.Errorf("notify: quiet_hours start and end must differ")
	}
	return q, nil
}

func isJSONArrayNull(raw json.RawMessage) bool {
	s := string(raw)
	return s == "null" || s == "[]"
}

func validClock(s string) bool {
	t, err := time.Parse("15:04", s)
	return err == nil && len(s) == 5 && t.Hour() < 24 && t.Minute() < 60
}

func (q Quiet) loc() *time.Location {
	if q.TZ != "" {
		if l, err := time.LoadLocation(q.TZ); err == nil {
			return l
		}
	}
	return time.UTC
}

func minutes(hhmm string) int {
	t, _ := time.Parse("15:04", hhmm)
	return t.Hour()*60 + t.Minute()
}

// InQuiet reports whether now falls inside the window. A start after end wraps
// midnight (22:00→07:00), which is how humans actually describe sleeping hours.
func (q Quiet) InQuiet(now time.Time) bool {
	if q.Empty() {
		return false
	}
	m := minutesIn(now.In(q.loc()))
	start, end := minutes(q.Start), minutes(q.End)
	if start < end {
		return m >= start && m < end
	}
	return m >= start || m < end
}

// NextActive is when quiet hours end from now's perspective — the moment deferred
// notifications should go out.
func (q Quiet) NextActive(now time.Time) time.Time {
	loc := q.loc()
	local := now.In(loc)
	end, _ := time.Parse("15:04", q.End)
	candidate := time.Date(local.Year(), local.Month(), local.Day(), end.Hour(), end.Minute(), 0, 0, loc)
	if !candidate.After(local) {
		// Calendar-day math, not +24h of real time: on a DST transition day
		// a fixed 24 hours lands at the wrong wall clock (the same drift the
		// SLA calendar fixed — deferred mail must mean "07:00 your time").
		nd := local.AddDate(0, 0, 1)
		candidate = time.Date(nd.Year(), nd.Month(), nd.Day(), end.Hour(), end.Minute(), 0, 0, loc)
	}
	return candidate.UTC()
}

func minutesIn(t time.Time) int { return t.Hour()*60 + t.Minute() }

// NextDigest is the next occurrence of the digest hour in UTC, strictly after now.
func NextDigest(now time.Time, hour int) time.Time {
	return NextDigestIn(now, hour, time.UTC)
}

// NextDigestIn is the next occurrence of hour in loc, strictly after now.
// A nil loc is UTC. The result is UTC. Calendar-day math avoids a DST drift
// that a fixed 24h add would introduce.
func NextDigestIn(now time.Time, hour int, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	if hour < 0 || hour > 23 {
		hour = 8
	}
	local := now.In(loc)
	candidate := time.Date(local.Year(), local.Month(), local.Day(), hour, 0, 0, 0, loc)
	if !candidate.After(local) {
		nd := local.AddDate(0, 0, 1)
		candidate = time.Date(nd.Year(), nd.Month(), nd.Day(), hour, 0, 0, 0, loc)
	}
	return candidate.UTC()
}
