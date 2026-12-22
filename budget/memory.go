package budget

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luminyra/toll"
)

// MemoryStore is a [Store] in memory, for tests and single-process
// programs that need no records across restarts. The zero value is ready
// to use. It is safe for concurrent use.
type MemoryStore struct {
	mu       sync.Mutex
	counters map[string]map[string]map[int64]*Spend // period -> subject -> bucket
	holds    map[string]*memHold
}

type memHold struct {
	r        Reservation
	state    State
	finished time.Time
}

func (m *MemoryStore) counter(c Counter) *Spend {
	if m.counters == nil {
		m.counters = make(map[string]map[string]map[int64]*Spend)
	}
	subjects := m.counters[c.Period]
	if subjects == nil {
		subjects = make(map[string]map[int64]*Spend)
		m.counters[c.Period] = subjects
	}
	buckets := subjects[c.Subject]
	if buckets == nil {
		buckets = make(map[int64]*Spend)
		subjects[c.Subject] = buckets
	}
	k := c.Bucket.UnixNano()
	if buckets[k] == nil {
		buckets[k] = &Spend{Subject: c.Subject}
	}
	return buckets[k]
}

// Reserve implements [Store.Reserve].
func (m *MemoryStore) Reserve(ctx context.Context, r Reservation) (ReserveResult, *Refusal, error) {
	if err := ctx.Err(); err != nil {
		return ReserveResult{}, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := m.holds[r.RequestID]; h != nil {
		return ReserveResult{State: h.state, Estimate: h.r.Estimate}, nil, nil
	}
	for i, c := range r.Checks {
		ref := &Refusal{Check: i}
		for k, s := range m.counters[c.Period][c.Subject] {
			b := time.Unix(0, k)
			if !b.Before(c.First) && !b.After(c.Last) {
				amount := s.Spent + s.Reserved
				ref.Used += amount
				if amount != 0 {
					ref.Buckets = append(ref.Buckets, Bucket{Start: b, Amount: amount})
				}
			}
		}
		if refused(ref.Used, r.Estimate, c.Max) {
			slices.SortFunc(ref.Buckets, func(a, b Bucket) int { return a.Start.Compare(b.Start) })
			return ReserveResult{}, ref, nil
		}
	}
	for _, c := range r.Reserve {
		m.counter(c).Reserved += r.Estimate
	}
	if m.holds == nil {
		m.holds = map[string]*memHold{}
	}
	r.Checks = nil
	m.holds[r.RequestID] = &memHold{r: r, state: Open}
	return ReserveResult{State: Open, Estimate: r.Estimate, Created: true}, nil, nil
}

// refused reports whether a check with used of max refuses estimate.
// It subtracts, since used and estimate can add up to more than an Amount.
func refused(used, estimate, max toll.Amount) bool {
	return used > max || estimate > max-used || estimate == 0 && used == max
}

// Settle implements [Store.Settle].
func (m *MemoryStore) Settle(ctx context.Context, requestID string, actual toll.Amount, at time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.holds[requestID]
	if h == nil {
		return false, nil
	}
	switch h.state {
	case Open:
		m.giveBack(h)
	case Expired:
	default:
		return true, nil
	}
	for _, c := range h.r.Charge {
		m.counter(c).Spent += actual
	}
	h.state, h.finished = Settled, at
	return true, nil
}

func (m *MemoryStore) giveBack(h *memHold) {
	for _, c := range h.r.Reserve {
		m.counter(c).Reserved -= h.r.Estimate
	}
}

// Release implements [Store.Release].
func (m *MemoryStore) Release(ctx context.Context, requestID string, at time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.holds[requestID]
	if h == nil {
		return false, nil
	}
	if h.state == Open {
		m.giveBack(h)
		h.state, h.finished = Released, at
	} else if h.state == Expired {
		h.state, h.finished = Released, at
	}
	return true, nil
}

// Sweep implements [Store.Sweep].
func (m *MemoryStore) Sweep(ctx context.Context, now, forgetBefore time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, h := range m.holds {
		switch {
		case h.state == Open && h.r.Expires.Before(now):
			m.giveBack(h)
			h.state, h.finished = Expired, now
			n++
		case h.state != Open && h.finished.Before(forgetBefore):
			delete(m.holds, id)
		}
	}
	for period, subjects := range m.counters {
		age := counterAge(period)
		cutoff := now.Add(-age)
		for subject, buckets := range subjects {
			for k, s := range buckets {
				if s.Reserved == 0 && time.Unix(0, k).Before(cutoff) {
					delete(buckets, k)
				}
			}
			if len(buckets) == 0 {
				delete(subjects, subject)
			}
		}
		if len(subjects) == 0 {
			delete(m.counters, period)
		}
	}
	return n, nil
}

// Sum implements [Store.Sum].
func (m *MemoryStore) Sum(ctx context.Context, subject, period string, first, last time.Time) (Spend, error) {
	if err := ctx.Err(); err != nil {
		return Spend{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := Spend{Subject: subject}
	for k, s := range m.counters[period][subject] {
		if k >= first.UnixNano() && k <= last.UnixNano() {
			out.Spent += s.Spent
			out.Reserved += s.Reserved
		}
	}
	return out, nil
}

// Report implements [Store.Report].
func (m *MemoryStore) Report(ctx context.Context, period string, first, last time.Time, prefix string) ([]Spend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Spend
	for subject, buckets := range m.counters[period] {
		if !strings.HasPrefix(subject, prefix) {
			continue
		}
		total := Spend{Subject: subject}
		found := false
		for k, s := range buckets {
			if k >= first.UnixNano() && k <= last.UnixNano() {
				found = true
				total.Spent += s.Spent
				total.Reserved += s.Reserved
			}
		}
		if found {
			out = append(out, total)
		}
	}
	slices.SortFunc(out, func(a, b Spend) int { return cmp.Compare(a.Subject, b.Subject) })
	return out, nil
}

// counterAge is how long a store keeps the unreserved buckets of a period:
// 90 days of the hourly series for reports, and a window's length plus room
// for calendar boundaries in other time zones and DST changes for the
// rest. Active windows are kept even when hold retention is shorter.
func counterAge(period string) time.Duration {
	switch period {
	case hourly:
		return 90 * 24 * time.Hour
	case "day":
		return 48 * time.Hour
	case "week":
		return 8 * 24 * time.Hour
	}
	if seconds, ok := strings.CutPrefix(period, "r"); ok {
		if d, err := strconv.ParseInt(seconds, 10, 64); err == nil && d > 0 {
			return time.Duration(min(d, math.MaxInt64/int64(time.Second))) * time.Second
		}
	}
	return 32 * 24 * time.Hour
}
