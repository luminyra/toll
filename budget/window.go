package budget

import (
	"log/slog"
	"strconv"
	"time"

	"github.com/luminyra/errs"
)

type windowKind uint8

const (
	rolling windowKind = iota + 1
	day
	week
	month
)

// Window is the period a [Limit] counts spending over: a rolling duration
// or a calendar day, week or month. The zero Window is invalid.
type Window struct {
	kind windowKind
	d    time.Duration
}

// RollingBuckets is the number of buckets a rolling window keeps.
const RollingBuckets = 12

// Rolling returns a window of the last d, such as five hours. It counts
// spending in [RollingBuckets] buckets of d/12, truncated to a second, and
// sums the current bucket and the eleven before it, so it covers between
// 11/12 of d and all of it: spending leaves the window up to d/12 early.
// d must be at least 12 seconds.
func Rolling(d time.Duration) Window { return Window{kind: rolling, d: d} }

// Calendar windows, in the Location of the [Tracker]. A week starts on
// Monday.
var (
	Day   = Window{kind: day}
	Week  = Window{kind: week}
	Month = Window{kind: month}
)

// String describes the window, such as "5h0m0s" or "month".
func (w Window) String() string {
	switch w.kind {
	case rolling:
		return w.d.String()
	case day:
		return "day"
	case week:
		return "week"
	case month:
		return "month"
	}
	return "invalid"
}

// Duration returns the length of a rolling window, or zero for a calendar
// window.
func (w Window) Duration() time.Duration {
	if w.kind == rolling {
		return w.d
	}
	return 0
}

func (w Window) validate() error {
	switch {
	case w.kind == rolling && w.size() > 0, w.kind >= day && w.kind <= month:
		return nil
	}
	return errs.Wrap(ErrInvalid, "budget: window", slog.String("window", w.String()))
}

// size is the bucket length of a rolling window.
func (w Window) size() time.Duration { return (w.d / RollingBuckets).Truncate(time.Second) }

// period names the window's counters in a store.
func (w Window) period() string {
	if w.kind == rolling {
		return "r" + strconv.FormatInt(int64(w.d/time.Second), 10)
	}
	return w.String()
}

// span returns the first and last bucket that the window counts at t, and
// the start of the bucket after the last.
func (w Window) span(t time.Time, loc *time.Location) (first, last, next time.Time) {
	if w.kind == rolling {
		size := w.size()
		last = t.Truncate(size)
		return last.Add(-(RollingBuckets - 1) * size), last, last.Add(size)
	}
	t = t.In(loc)
	y, m, d := t.Date()
	switch w.kind {
	case day:
		last = time.Date(y, m, d, 0, 0, 0, 0, loc)
		next = time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	case week:
		back := (int(t.Weekday()) + 6) % 7
		last = time.Date(y, m, d-back, 0, 0, 0, 0, loc)
		next = time.Date(y, m, d-back+7, 0, 0, 0, 0, loc)
	default:
		last = time.Date(y, m, 1, 0, 0, 0, 0, loc)
		next = time.Date(y, m+1, 1, 0, 0, 0, 0, loc)
	}
	return last, last, next
}

// expiry returns when spending in the bucket starting at b leaves the window.
func (w Window) expiry(b time.Time, loc *time.Location) time.Time {
	if w.kind == rolling {
		return b.Add(RollingBuckets * w.size())
	}
	_, _, next := w.span(b, loc)
	return next
}

// hourly is the period of the hourly series that reports read.
const hourly = "hour"
