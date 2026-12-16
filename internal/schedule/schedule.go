// Package schedule turns cron expressions / fixed intervals into deterministic
// "slots". Every replica computes identical slots from the wall clock, which is
// what lets slots serve as cluster-wide idempotency keys.
package schedule

import (
	"errors"
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

// Schedule yields the latest due slot.
type Schedule interface {
	// Slot returns the most recent scheduled time <= now, provided it is no
	// older than grace (misfire policy "coalesce": older missed slots are skipped).
	Slot(now time.Time, grace time.Duration) (time.Time, bool)
	// Next returns the first slot strictly after now.
	Next(now time.Time) time.Time
	String() string
}

var parser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Parse builds a schedule from exactly one of cronExpr / interval.
// tz applies to cron expressions only ("" = UTC).
func Parse(cronExpr string, interval time.Duration, tz string) (Schedule, error) {
	switch {
	case cronExpr != "" && interval != 0:
		return nil, errors.New("schedule: set exactly one of cron or interval")
	case cronExpr == "" && interval == 0:
		return nil, errors.New("schedule: one of cron or interval is required")
	case interval != 0:
		if interval < time.Second {
			return nil, fmt.Errorf("schedule: interval must be >= 1s, got %s", interval)
		}
		if interval%time.Millisecond != 0 {
			return nil, errors.New("schedule: interval must be a whole number of milliseconds")
		}
		return Interval(interval), nil
	}
	loc := time.UTC
	if tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			return nil, fmt.Errorf("schedule: timezone %q: %w", tz, err)
		}
		loc = l
	}
	s, err := parser.Parse(cronExpr)
	if err != nil {
		return nil, fmt.Errorf("schedule: cron %q: %w", cronExpr, err)
	}
	if _, ok := s.(cron.ConstantDelaySchedule); ok {
		return nil, errors.New("schedule: @every is not slot-aligned; use `interval` instead")
	}
	return &cronSchedule{expr: cronExpr, sched: s, loc: loc}, nil
}

// Interval is an epoch-aligned fixed-rate schedule: slots are multiples of the
// interval since the Unix epoch, so all replicas agree regardless of start time.
type Interval time.Duration

func (iv Interval) Slot(now time.Time, grace time.Duration) (time.Time, bool) {
	ms := now.UnixMilli()
	step := time.Duration(iv).Milliseconds()
	slot := time.UnixMilli(ms - ms%step).UTC()
	if grace > 0 && now.Sub(slot) > grace {
		return time.Time{}, false
	}
	return slot, true
}

func (iv Interval) Next(now time.Time) time.Time {
	ms := now.UnixMilli()
	step := time.Duration(iv).Milliseconds()
	return time.UnixMilli(ms - ms%step + step).UTC()
}

func (iv Interval) String() string { return "every " + time.Duration(iv).String() }

type cronSchedule struct {
	expr  string
	sched cron.Schedule
	loc   *time.Location
}

func (c *cronSchedule) Next(now time.Time) time.Time {
	return c.sched.Next(now.In(c.loc)).UTC()
}

func (c *cronSchedule) String() string { return "cron " + c.expr + " (" + c.loc.String() + ")" }

// Slot searches backwards in growing windows so frequent schedules (seconds)
// and sparse ones (monthly) are both cheap to evaluate.
func (c *cronSchedule) Slot(now time.Time, grace time.Duration) (time.Time, bool) {
	now = now.In(c.loc)
	limit := grace
	if limit <= 0 {
		limit = 366 * 24 * time.Hour
	}
	for w := time.Minute; ; w *= 4 {
		if w > limit {
			w = limit
		}
		if last, ok := c.lastIn(now.Add(-w), now); ok {
			return last.UTC(), true
		}
		if w == limit {
			return time.Time{}, false
		}
	}
}

func (c *cronSchedule) lastIn(from, to time.Time) (time.Time, bool) {
	var last time.Time
	for t := c.sched.Next(from.Add(-time.Second)); !t.IsZero() && !t.After(to); t = c.sched.Next(t) {
		if !t.Before(from) {
			last = t
		}
	}
	return last, !last.IsZero()
}
