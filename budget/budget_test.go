package budget

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/luminyra/toll"
)

const usd = toll.Dollar

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func tracker(t *testing.T, s Store, c *clock, cfg Config) *Tracker {
	t.Helper()
	if cfg.SweepInterval == 0 {
		cfg.SweepInterval = -1
	}
	cfg.Logger = quiet()
	tr, err := newTracker(s, cfg, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

func TestWindowSpan(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	at := time.Date(2026, 12, 13, 23, 40, 0, 0, cst) // a Sunday
	cases := []struct {
		w                 Window
		first, last, next time.Time
	}{
		{Rolling(5 * time.Hour), at.Truncate(25 * time.Minute).Add(-11 * 25 * time.Minute), at.Truncate(25 * time.Minute), at.Truncate(25 * time.Minute).Add(25 * time.Minute)},
		{Day, time.Date(2026, 12, 13, 0, 0, 0, 0, cst), time.Date(2026, 12, 13, 0, 0, 0, 0, cst), time.Date(2026, 12, 14, 0, 0, 0, 0, cst)},
		{Week, time.Date(2026, 12, 7, 0, 0, 0, 0, cst), time.Date(2026, 12, 7, 0, 0, 0, 0, cst), time.Date(2026, 12, 14, 0, 0, 0, 0, cst)},
		{Month, time.Date(2026, 12, 1, 0, 0, 0, 0, cst), time.Date(2026, 12, 1, 0, 0, 0, 0, cst), time.Date(2027, 1, 1, 0, 0, 0, 0, cst)},
	}
	for _, c := range cases {
		first, last, next := c.w.span(at, cst)
		if !first.Equal(c.first) || !last.Equal(c.last) || !next.Equal(c.next) {
			t.Errorf("%v: %v %v %v, want %v %v %v", c.w, first, last, next, c.first, c.last, c.next)
		}
	}
	// 23:40 in Shanghai is 15:40 UTC: a UTC day window is still the 13th.
	if first, _, _ := Day.span(at, time.UTC); !first.Equal(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("UTC day %v", first)
	}
	if e := Rolling(time.Hour).expiry(at, cst); !e.Equal(at.Add(time.Hour)) {
		t.Errorf("rolling expiry %v", e)
	}
	if e := Month.expiry(at, cst); !e.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, cst)) {
		t.Errorf("month expiry %v", e)
	}
}

func TestWindowNames(t *testing.T) {
	for w, want := range map[Window]string{Rolling(5 * time.Hour): "5h0m0s", Day: "day", Week: "week", Month: "month", {}: "invalid"} {
		if w.String() != want {
			t.Errorf("String = %q, want %q", w.String(), want)
		}
	}
	if Rolling(time.Hour).Duration() != time.Hour || Day.Duration() != 0 {
		t.Error("Duration")
	}
	if Rolling(5*time.Hour).period() != "r18000" || Week.period() != "week" {
		t.Error("period")
	}
	for _, w := range []Window{{}, Rolling(11 * time.Second), {kind: 9}} {
		if err := w.validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: %v", w, err)
		}
	}
}

func TestReserveSettleRelease(t *testing.T) {
	ctx := t.Context()
	c := &clock{now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}
	tr := tracker(t, &MemoryStore{}, c, Config{})
	budgets := []Budget{
		{Subject: "key:1", Limits: []Limit{{Window: Rolling(5 * time.Hour), Max: 10 * usd}, {Window: Day, Max: 10 * usd}}},
		{Subject: "member:ada", Limits: []Limit{{Window: Month, Max: 100 * usd}}},
		{Subject: "project:x"},
	}
	h, err := tr.Reserve(ctx, "r1", budgets, 2*usd)
	if err != nil {
		t.Fatal(err)
	}
	dup, e := tr.Reserve(ctx, "r1", budgets, 1)
	if e != nil || !h.Created || dup.Created || dup.Estimate() != 2*usd {
		t.Fatalf("duplicate %+v %v", dup, e)
	}
	if h.RequestID() != "r1" || h.Estimate() != 2*usd || h.State() != Open {
		t.Fatalf("hold %v %v %v", h.RequestID(), h.Estimate(), h.State())
	}
	if sp, _ := tr.Spent(ctx, "key:1", Day); sp.Reserved != 2*usd || sp.Subject != "key:1" {
		t.Fatalf("spent %+v", sp)
	}
	if err := h.Settle(ctx, 3*usd); err != nil {
		t.Fatal(err)
	}
	again, err := tr.Reserve(ctx, "r1", budgets, 2*usd)
	if err != nil || again.State() != Settled {
		t.Fatalf("repeat %v %v", again, err)
	}
	for _, subject := range []string{"key:1", "member:ada"} {
		if sp, _ := tr.Spent(ctx, subject, Day); subject == "key:1" && sp.Spent != 3*usd {
			t.Fatalf("%s %+v", subject, sp)
		}
	}
	if sp, _ := tr.Spent(ctx, "member:ada", Month); sp.Spent != 3*usd || sp.Reserved != 0 {
		t.Fatalf("month %+v", sp)
	}
	r2, _ := tr.Reserve(ctx, "r2", budgets, usd)
	if err := r2.Release(ctx); err != nil {
		t.Fatal(err)
	}
	report, err := tr.Report(ctx, c.Now().Add(-30*time.Minute), c.Now().Add(time.Minute), "")
	if err != nil || len(report) != 3 || report[2].Subject != "project:x" || report[2].Spent != 3*usd {
		t.Fatalf("report %+v %v", report, err)
	}
	if report, _ := tr.Report(ctx, c.Now(), c.Now(), ""); report != nil {
		t.Fatalf("empty range %+v", report)
	}
	if err := tr.Settle(ctx, "nope", 1); !errors.Is(err, ErrUnknownHold) {
		t.Fatalf("err = %v", err)
	}
	if err := tr.Release(ctx, "nope"); !errors.Is(err, ErrUnknownHold) {
		t.Fatalf("err = %v", err)
	}
}

func TestExceeded(t *testing.T) {
	ctx := t.Context()
	// Rolling buckets align to multiples of their size; start on one.
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Truncate(25 * time.Minute)
	c := &clock{now: start}
	tr := tracker(t, &MemoryStore{}, c, Config{})
	five := []Budget{{Subject: "key:1", Limits: []Limit{{Window: Rolling(5 * time.Hour), Max: 10 * usd}}}}
	// Spend 4, 3 and 2 dollars 25 minutes apart (one bucket each).
	for i, cost := range []toll.Amount{4 * usd, 3 * usd, 2 * usd} {
		h, err := tr.Reserve(ctx, string(rune('a'+i)), five, cost)
		if err != nil {
			t.Fatal(err)
		}
		h.Settle(ctx, cost)
		c.Add(25 * time.Minute)
	}
	_, err := tr.Reserve(ctx, "big", five, 5*usd)
	var ex *Exceeded
	if !errors.As(err, &ex) || !errors.Is(err, ErrExceeded) {
		t.Fatalf("err = %v", err)
	}
	if ex.Subject != "key:1" || ex.Used != 9*usd || ex.Estimate != 5*usd || ex.Limit.Max != 10*usd {
		t.Fatalf("exceeded %+v", ex)
	}
	// Dropping the first bucket ($4) leaves 5 + 5 = 10: it fits when that
	// bucket leaves the window, five hours after it started.
	if !ex.ResetsAt.Equal(start.Add(5 * time.Hour)) {
		t.Fatalf("resets at %v", ex.ResetsAt)
	}
	if got := ex.RetryAfter(c.Now()); got != start.Add(5*time.Hour).Sub(c.Now()) {
		t.Fatalf("retry after %v", got)
	}
	if !strings.Contains(ex.Error(), "key:1") || !strings.Contains(ex.Error(), "5h0m0s") {
		t.Fatalf("message %q", ex.Error())
	}
	_, err = tr.Reserve(ctx, "huge", five, 11*usd)
	if !errors.As(err, &ex) || !ex.ResetsAt.IsZero() || ex.RetryAfter(c.Now()) != 0 {
		t.Fatalf("estimate above the limit %v", err)
	}
	if (&Exceeded{ResetsAt: c.Now().Add(100 * time.Millisecond)}).RetryAfter(c.Now()) != time.Second {
		t.Fatal("retry after below a second")
	}
	// Calendar windows reset at the next period.
	day := []Budget{{Subject: "member:ada", Limits: []Limit{{Window: Day, Max: usd}}}}
	h, _ := tr.Reserve(ctx, "d1", day, usd)
	h.Settle(ctx, 2*usd) // a settlement may exceed the limit
	_, err = tr.Reserve(ctx, "d2", day, 0)
	if !errors.As(err, &ex) || !ex.ResetsAt.Equal(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)) || ex.Used != 2*usd {
		t.Fatalf("day %v %+v", err, ex)
	}
	c.Add(24 * time.Hour)
	if _, err := tr.Reserve(ctx, "d3", day, usd); err != nil {
		t.Fatalf("next day: %v", err)
	}
}

func TestSweep(t *testing.T) {
	ctx := t.Context()
	c := &clock{now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}
	tr := tracker(t, &MemoryStore{}, c, Config{HoldTTL: time.Minute, Retention: time.Hour})
	b := []Budget{{Subject: "s", Limits: []Limit{{Window: Day, Max: 10 * usd}}}}
	h, _ := tr.Reserve(ctx, "r", b, 4*usd)
	c.Add(2 * time.Minute)
	if n, err := tr.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("sweep %v %v", n, err)
	}
	if sp, _ := tr.Spent(ctx, "s", Day); sp.Reserved != 0 {
		t.Fatalf("reserved %+v", sp)
	}
	if err := h.Settle(ctx, 3*usd); err != nil {
		t.Fatal(err)
	}
	c.Add(2 * time.Hour)
	tr.Sweep(ctx)
	if err := h.Settle(ctx, 3*usd); !errors.Is(err, ErrUnknownHold) {
		t.Fatalf("forgotten hold: %v", err)
	}
	if sp, _ := tr.Spent(ctx, "s", Day); sp.Spent != 3*usd {
		t.Fatalf("spent %+v", sp)
	}
}

type faultStore struct {
	*MemoryStore
	sweeps    atomic.Int64
	failSweep atomic.Bool
	refusal   *Refusal
}

var errFault = errors.New("fault")

func (f *faultStore) Sweep(ctx context.Context, now, forget time.Time) (int, error) {
	f.sweeps.Add(1)
	if f.failSweep.Load() {
		return 0, errFault
	}
	return f.MemoryStore.Sweep(ctx, now, forget)
}

func (f *faultStore) Reserve(ctx context.Context, r Reservation) (ReserveResult, *Refusal, error) {
	if f.refusal != nil {
		return ReserveResult{}, f.refusal, nil
	}
	return f.MemoryStore.Reserve(ctx, r)
}

func TestBackgroundSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &faultStore{MemoryStore: &MemoryStore{}}
		f.failSweep.Store(true)
		tr, err := New(f, Config{SweepInterval: time.Minute, Logger: quiet()})
		if err != nil {
			t.Fatal(err)
		}
		defer tr.Close()
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait()
		if n := f.sweeps.Load(); n != 3 {
			t.Fatalf("failing sweeps = %d, want 3", n)
		}
		f.failSweep.Store(false)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if n := f.sweeps.Load(); n != 5 {
			t.Fatalf("sweeps = %d, want 5", n)
		}
		tr.Close()
	})
}

func TestInvalid(t *testing.T) {
	ctx := t.Context()
	if _, err := New(nil, Config{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil store: %v", err)
	}
	tr, _ := New(&MemoryStore{}, Config{SweepInterval: -1})
	defer tr.Close()
	ok := []Budget{{Subject: "s"}}
	for i, f := range []func() error{
		func() error { _, err := tr.Reserve(ctx, "", ok, 1); return err },
		func() error { _, err := tr.Reserve(ctx, "r", ok, -1); return err },
		func() error { _, err := tr.Reserve(ctx, "r", nil, 1); return err },
		func() error { _, err := tr.Reserve(ctx, "r", []Budget{{}}, 1); return err },
		func() error { _, err := tr.Reserve(ctx, "r", []Budget{{Subject: "s"}, {Subject: "s"}}, 1); return err },
		func() error {
			_, err := tr.Reserve(ctx, "r", []Budget{{Subject: "s", Limits: []Limit{{}}}}, 1)
			return err
		},
		func() error {
			_, err := tr.Reserve(ctx, "r", []Budget{{Subject: "s", Limits: []Limit{{Window: Day, Max: -1}}}}, 1)
			return err
		},
		func() error { return tr.Settle(ctx, "", 1) },
		func() error { return tr.Settle(ctx, "r", -1) },
		func() error { return tr.Release(ctx, "") },
		func() error { _, err := tr.Spent(ctx, "s", Window{}); return err },
	} {
		if err := f(); !errors.Is(err, ErrInvalid) {
			t.Errorf("case %d: %v", i, err)
		}
	}
}

func TestStoreErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tr, _ := New(&MemoryStore{}, Config{SweepInterval: -1})
	defer tr.Close()
	for i, f := range []func() error{
		func() error { _, err := tr.Reserve(ctx, "r", []Budget{{Subject: "s"}}, 1); return err },
		func() error { return tr.Settle(ctx, "r", 1) },
		func() error { return tr.Release(ctx, "r") },
		func() error { _, err := tr.Sweep(ctx); return err },
		func() error { _, err := tr.Spent(ctx, "s", Day); return err },
		func() error { _, err := tr.Report(ctx, time.Now(), time.Now().Add(time.Hour), ""); return err },
	} {
		if err := f(); !errors.Is(err, context.Canceled) {
			t.Errorf("case %d: %v", i, err)
		}
	}
	// A refusal naming no known limit still reports ErrExceeded.
	f := &faultStore{MemoryStore: &MemoryStore{}, refusal: &Refusal{Check: 5}}
	tr2, _ := New(f, Config{SweepInterval: -1})
	defer tr2.Close()
	_, err := tr2.Reserve(t.Context(), "r", []Budget{{Subject: "s"}}, 1)
	var ex *Exceeded
	if !errors.Is(err, ErrExceeded) || errors.As(err, &ex) {
		t.Fatalf("err = %v", err)
	}
}

func TestSweepStaleCounters(t *testing.T) {
	m := new(MemoryStore)
	now := time.Now()
	for _, period := range []string{"r60", "hour", "month"} {
		m.counter(Counter{"s", period, now.Add(-100 * 24 * time.Hour)}).Spent++
	}
	if _, err := m.Sweep(t.Context(), now, now.Add(-24*time.Hour)); err != nil || len(m.counters) != 0 {
		t.Fatalf("stale counters %+v %v", m.counters, err)
	}
}
