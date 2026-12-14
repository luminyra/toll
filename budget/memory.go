package budget

import (
	"cmp"
	"context"
	"slices"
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
	counters map[counterKey]*Spend
	holds    map[string]*memHold
}

// counterKey is a Counter with a comparable time.
type counterKey struct {
	subject, period string
	bucket          int64 // Unix nanoseconds
}

func keyOf(c Counter) counterKey { return counterKey{c.Subject, c.Period, c.Bucket.UnixNano()} }

type memHold struct {
	r        Reservation
	state    State
	finished time.Time
}

func (m *MemoryStore) counter(c Counter) *Spend {
	k := keyOf(c)
	s := m.counters[k]
	if s == nil {
		if m.counters == nil {
			m.counters = map[counterKey]*Spend{}
		}
		s = &Spend{Subject: c.Subject}
		m.counters[k] = s
	}
	return s
}

// Reserve implements [Store.Reserve].
func (m *MemoryStore) Reserve(ctx context.Context, r Reservation) (State, *Refusal, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := m.holds[r.RequestID]; h != nil {
		return h.state, nil, nil
	}
	for i, c := range r.Checks {
		ref := &Refusal{Check: i}
		for k, s := range m.counters {
			b := time.Unix(0, k.bucket)
			if k.subject == c.Subject && k.period == c.Period && !b.Before(c.First) && !b.After(c.Last) {
				amount := s.Spent + s.Reserved
				ref.Used += amount
				if amount != 0 {
					ref.Buckets = append(ref.Buckets, Bucket{Start: b, Amount: amount})
				}
			}
		}
		if refused(ref.Used, r.Estimate, c.Max) {
			slices.SortFunc(ref.Buckets, func(a, b Bucket) int { return a.Start.Compare(b.Start) })
			return "", ref, nil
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
	return Open, nil, nil
}

// refused reports whether a check with used of max refuses estimate.
func refused(used, estimate, max toll.Amount) bool {
	return used+estimate > max || estimate == 0 && used >= max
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
	for k, s := range m.counters {
		if k.subject == subject && k.period == period && k.bucket >= first.UnixNano() && k.bucket <= last.UnixNano() {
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
	by := map[string]*Spend{}
	for k, s := range m.counters {
		if k.period == period && strings.HasPrefix(k.subject, prefix) && k.bucket >= first.UnixNano() && k.bucket <= last.UnixNano() {
			t := by[k.subject]
			if t == nil {
				t = &Spend{Subject: k.subject}
				by[k.subject] = t
			}
			t.Spent += s.Spent
			t.Reserved += s.Reserved
		}
	}
	out := make([]Spend, 0, len(by))
	for _, s := range by {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Spend) int { return cmp.Compare(a.Subject, b.Subject) })
	return out, nil
}
