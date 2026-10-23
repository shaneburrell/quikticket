// Package sla is the SLA engine: business calendars, matched policies, and the
// per-ticket timers the worker watches.
//
// Design bet: timers do not "count". A timer holds its anchor and a due_at computed
// by advancing the anchor through the calendar; pausing freezes the calendar-time
// budget between now and due, resuming re-anchors from now. The worker only
// compares clocks, so a crash mid-tick cannot make a timer drift — a re-run of the
// same tick sees the same state.
package sla

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // calendars must resolve anywhere, even distroless images
)

// interval is a working window in minutes from local midnight, [start, end).
type interval struct {
	start int // minutes
	end   int
}

func (iv interval) seconds() int64 { return int64(iv.end-iv.start) * 60 }

// DayHours maps lowercase weekday names (mon…sun) to their working windows.
type DayHours map[string][]interval

var weekdayKeys = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// Exception overrides one calendar day: kind "off" closes a working day
// (holiday), "work" opens a rest day, optionally with its own hours.
type Exception struct {
	Day   string    `json:"day"` // YYYY-MM-DD
	Name  string    `json:"name,omitempty"`
	Kind  string    `json:"kind,omitempty"` // off (default) | work
	Hours *DayHours `json:"hours,omitempty"`
}

// Calendar is a parsed, validated working-hours definition.
type Calendar struct {
	Name string
	Loc  *time.Location
	Week [7][]interval // indexed by time.Weekday
	Excs map[string]*Exception
}

// AlwaysCalendar is the 24x7 calendar (no calendar chosen).
func AlwaysCalendar() *Calendar {
	c := &Calendar{Name: "always", Loc: time.UTC}
	all := []interval{{0, 1440}}
	for i := range c.Week {
		c.Week[i] = all
	}
	c.Excs = map[string]*Exception{}
	return c
}

// ParseCalendar builds a Calendar from stored columns. An empty hours map means
// the caller should treat this as 24x7 (policies without a calendar do exactly that).
func ParseCalendar(name, tzname string, raw json.RawMessage, excs []Exception) (*Calendar, error) {
	loc := time.UTC
	if tzname != "" {
		l, err := time.LoadLocation(tzname)
		if err != nil {
			return nil, fmt.Errorf("sla: unknown timezone %q", tzname)
		}
		loc = l
	}
	hours, err := parseDayHours(raw)
	if err != nil {
		return nil, fmt.Errorf("calendar %s: %w", name, err)
	}
	c := &Calendar{Name: name, Loc: loc, Excs: map[string]*Exception{}}
	empty := true
	for _, key := range weekdayKeys {
		if len(hours[key]) > 0 {
			empty = false
			break
		}
	}
	if empty {
		// No hours at all means 24x7 in the named timezone, matching the
		// comment above. A map that names some weekdays stays a real schedule.
		all := []interval{{0, 1440}}
		for i := range c.Week {
			c.Week[i] = all
		}
	} else {
		for i, key := range weekdayKeys {
			c.Week[i] = hours[key] // nil allowed: that weekday is rest
		}
	}
	for i := range excs {
		e := excs[i]
		day := e.Day
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return nil, fmt.Errorf("calendar %s: bad exception day %q", name, day)
		}
		if e.Kind == "" {
			e.Kind = "off"
		}
		if e.Kind != "off" && e.Kind != "work" {
			return nil, fmt.Errorf("calendar %s: exception %s has bad kind %q", name, day, e.Kind)
		}
		if e.Kind == "work" && (e.Hours == nil || !dayHoursOpen(*e.Hours)) {
			return nil, fmt.Errorf("calendar %s: exception %s needs working hours", name, day)
		}
		if e.Hours != nil {
			if err := validateDayHours(*e.Hours); err != nil {
				return nil, fmt.Errorf("calendar %s: exception %s: %w", name, day, err)
			}
		}
		copied := e
		c.Excs[day] = &copied
	}
	return c, nil
}

func dayHoursOpen(h DayHours) bool {
	for _, spans := range h {
		if len(spans) > 0 {
			return true
		}
	}
	return false
}

func parseDayHours(raw json.RawMessage) (DayHours, error) {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return DayHours{}, nil
	}
	// Wire form keeps times as strings for humans editing jsonb.
	var wire map[string][]struct {
		Start string `json:"start"`
		End   string `json:"end"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("hours must be {\"mon\":[{\"start\":\"08:00\",\"end\":\"17:00\"}]}: %w", err)
	}
	out := DayHours{}
	for k, list := range wire {
		if !validDay(k) {
			return nil, fmt.Errorf("bad weekday key %q (use mon, tue, …)", k)
		}
		var ivs []interval
		for _, w := range list {
			iv, err := parseHM(w.Start, w.End)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			ivs = append(ivs, iv)
		}
		sort.Slice(ivs, func(i, j int) bool { return ivs[i].start < ivs[j].start })
		for i := 1; i < len(ivs); i++ {
			if ivs[i].start < ivs[i-1].end {
				return nil, fmt.Errorf("%s: overlapping intervals", k)
			}
		}
		out[k] = ivs
	}
	return out, nil
}

func validateDayHours(dh DayHours) error {
	for k, ivs := range dh {
		if !validDay(k) {
			return fmt.Errorf("bad weekday key %q", k)
		}
		for _, iv := range ivs {
			if iv.start < 0 || iv.end > 1440 || iv.start >= iv.end {
				return fmt.Errorf("%s: bad interval bounds", k)
			}
		}
	}
	return nil
}

func validDay(k string) bool {
	for _, d := range weekdayKeys {
		if k == d {
			return true
		}
	}
	return false
}

func parseHM(start, end string) (interval, error) {
	s, err := hmToMin(start)
	if err != nil {
		return interval{}, fmt.Errorf("start: %w", err)
	}
	e, err := hmToMin(end)
	if err != nil {
		return interval{}, fmt.Errorf("end: %w", err)
	}
	if s >= e {
		return interval{}, fmt.Errorf("start %s must precede end %s", start, end)
	}
	return interval{s, e}, nil
}

func hmToMin(hm string) (int, error) {
	var h, m int
	if _, err := fmt.Sscanf(hm, "%d:%d", &h, &m); err != nil || h < 0 || h > 24 || m < 0 || m > 59 {
		return 0, fmt.Errorf("bad time %q (want HH:MM)", hm)
	}
	return h*60 + m, nil
}

// dayIntervals returns the effective working windows for the local date of t,
// after applying any exception. A nil/empty slice means "no working minutes".
func (c *Calendar) dayIntervals(t time.Time) []interval {
	day := t.In(c.Loc).Format("2006-01-02")
	if e, ok := c.Excs[day]; ok {
		if e.Kind == "off" {
			return nil
		}
		if e.Hours != nil {
			return (*e.Hours)[strings.ToLower(weekdayKeys[t.In(c.Loc).Weekday()])]
		}
		return nil // kind=work without hours is meaningless; treat as rest
	}
	return c.Week[int(t.In(c.Loc).Weekday())]
}

// at returns the local instant on t's date at m minutes from midnight.
func (c *Calendar) at(t time.Time, m int) time.Time {
	lt := t.In(c.Loc)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, c.Loc).
		Add(time.Duration(m) * time.Minute)
}

// wall materializes seconds-from-local-midnight as a wall-clock commitment:
// time.Date maps the local civil time to the right instant even across DST
// transitions, where day-start + fixed offset would drift an hour (a
// fall-back day is 25 real hours; day.Add overshoots/undershoots after the
// transition). This is the only safe wall→instant conversion; never Add
// offsets onto dayStart.
func (c *Calendar) wall(t time.Time, secs int64) time.Time {
	lt := t.In(c.Loc)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, int(secs), 0, c.Loc)
}

func (c *Calendar) dayStart(t time.Time) time.Time {
	lt := t.In(c.Loc)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, c.Loc)
}

// IsWorking reports whether t falls inside a working window.
func (c *Calendar) IsWorking(t time.Time) bool {
	m := int(secondsOfDay(t.In(c.Loc)) / 60)
	for _, iv := range c.dayIntervals(t) {
		if m >= iv.start && m < iv.end {
			return true
		}
	}
	return false
}

func secondsOfDay(t time.Time) int64 {
	return int64(t.Hour()*3600 + t.Minute()*60 + t.Second())
}

// NextWork returns the first working instant at or after t.
func (c *Calendar) NextWork(t time.Time) time.Time {
	for i := 0; i < 1462; i++ { // four years covers any sane holiday scheme
		day := c.dayStart(t)
		sec := secondsOfDay(t.In(c.Loc))
		for _, iv := range c.dayIntervals(day) {
			start := int64(iv.start) * 60
			if start >= sec {
				return c.wall(t, start)
			}
			if sec < int64(iv.end)*60 { // t is inside the window
				return t
			}
		}
		t = day.AddDate(0, 0, 1)
	}
	return t
}

// Advance returns the instant at which ms of working time have elapsed since
// from. Non-working time never counts: anchored from a Sunday night, a 4h target
// on an 8x5 calendar lands Monday afternoon. ms must be > 0.
func (c *Calendar) Advance(from time.Time, ms int64) time.Time {
	if ms <= 0 {
		return c.NextWork(from)
	}
	cur := c.NextWork(from)
	for i := 0; i < 1462; i++ { // four years covers any sane holiday scheme
		day := c.dayStart(cur)
		lower := secondsOfDay(cur.In(c.Loc)) * 1000
		for _, iv := range c.dayIntervals(day) {
			s, e := int64(iv.start)*60_000, int64(iv.end)*60_000
			lo := max(s, lower)
			if lo >= e {
				continue
			}
			if ms <= e-lo {
				return c.wall(cur, (lo+ms)/1000)
			}
			ms -= e - lo
		}
		cur = c.NextWork(day.AddDate(0, 0, 1))
	}
	return cur
}

// Between returns the working milliseconds inside (a, b]; 0 if b <= a.
// Boundaries need not be working instants — only the overlap counts.
func (c *Calendar) Between(a, b time.Time) int64 {
	if !b.After(a) {
		return 0
	}
	var totalMs int64
	day := c.dayStart(a)
	for day.Before(b) {
		lower := int64(0)
		if day.Before(a) {
			lower = secondsOfDay(a.In(c.Loc))
		}
		upper := int64(24 * 3600)
		if b.Before(day.AddDate(0, 0, 1)) {
			upper = secondsOfDay(b.In(c.Loc))
		}
		for _, iv := range c.dayIntervals(day) {
			s, e := int64(iv.start)*60, int64(iv.end)*60
			lo, hi := max64(s, lower), min64(e, upper)
			if hi > lo {
				totalMs += (hi - lo) * 1000
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return totalMs
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// ErrNoCalendar is returned when a policy names a calendar that cannot be parsed.
var ErrNoCalendar = errors.New("sla: calendar unavailable")
