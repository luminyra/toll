// Package budgettest checks that a budget.Store keeps the contract that
// budget.Tracker relies on. The in-memory store runs it in unit tests and
// the PostgreSQL store in make integration.
package budgettest

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/toll"
	"github.com/luminyra/toll/budget"
)

// unique returns a name no other run uses, so that runs can share a database.
func unique(name string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return name + "-" + hex.EncodeToString(b[:])
}

var base = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// res builds a reservation that checks and reserves the "day" bucket at
// base for each subject with limit max, and charges it plus "hour".
func res(id string, estimate, max toll.Amount, subjects ...string) budget.Reservation {
	r := budget.Reservation{RequestID: id, Estimate: estimate, Created: base, Expires: base.Add(time.Hour)}
	for _, s := range subjects {
		r.Checks = append(r.Checks, budget.Check{Subject: s, Period: "day", First: base, Last: base, Max: max})
		c := budget.Counter{Subject: s, Period: "day", Bucket: base}
		r.Reserve = append(r.Reserve, c)
		r.Charge = append(r.Charge, c, budget.Counter{Subject: s, Period: "hour", Bucket: base})
	}
	return r
}

func sum(t *testing.T, s budget.Store, subject, period string) budget.Spend {
	t.Helper()
	sp, err := s.Sum(t.Context(), subject, period, base, base)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

func reserve(t *testing.T, s budget.Store, r budget.Reservation) (budget.State, *budget.Refusal) {
	t.Helper()
	state, refusal, err := s.Reserve(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	return state.State, refusal
}

func settle(t *testing.T, s budget.Store, id string, actual toll.Amount, at time.Time) {
	t.Helper()
	if found, err := s.Settle(t.Context(), id, actual, at); err != nil || !found {
		t.Fatalf("settle %s: %v %v", id, found, err)
	}
}

func release(t *testing.T, s budget.Store, id string) {
	t.Helper()
	if found, err := s.Release(t.Context(), id, base); err != nil || !found {
		t.Fatalf("release %s: %v %v", id, found, err)
	}
}

// Run runs the contract against the store. The counters subtest sweeps
// far into the future, so it runs last.
func Run(t *testing.T, s budget.Store) {
	t.Run("reserve and settle", func(t *testing.T) { testReserveSettle(t, s) })
	t.Run("idempotent", func(t *testing.T) { testIdempotent(t, s) })
	t.Run("refusal", func(t *testing.T) { testRefusal(t, s) })
	t.Run("first refusal", func(t *testing.T) { testFirstRefusal(t, s) })
	t.Run("huge estimate", func(t *testing.T) { testHugeEstimate(t, s) })
	t.Run("sweep under load", func(t *testing.T) { testSweepUnderLoad(t, s) })
	t.Run("range", func(t *testing.T) { testRange(t, s) })
	t.Run("sweep", func(t *testing.T) { testSweep(t, s) })
	t.Run("report", func(t *testing.T) { testReport(t, s) })
	t.Run("concurrent", func(t *testing.T) { testConcurrent(t, s) })
	t.Run("concurrent limits", func(t *testing.T) { testConcurrentLimits(t, s) })
	t.Run("counters", func(t *testing.T) { testCounters(t, s) })
}

func testReserveSettle(t *testing.T, s budget.Store) {
	ctx := t.Context()
	a, b := unique("a"), unique("b")
	if state, refusal := reserve(t, s, res(unique("r"), 4, 10, a, b)); state != budget.Open || refusal != nil {
		t.Fatalf("reserve %v %+v", state, refusal)
	}
	id := unique("r")
	reserve(t, s, res(id, 3, 10, a, b))
	if sp := sum(t, s, a, "day"); sp.Spent != 0 || sp.Reserved != 7 || sp.Subject != a {
		t.Fatalf("reserved %+v", sp)
	}
	if found, err := s.Settle(ctx, id, 5, base); err != nil || !found {
		t.Fatalf("settle %v %v", found, err)
	}
	for _, subject := range []string{a, b} {
		if sp := sum(t, s, subject, "day"); sp.Spent != 5 || sp.Reserved != 4 {
			t.Fatalf("%s day %+v", subject, sp)
		}
		if sp := sum(t, s, subject, "hour"); sp.Spent != 5 || sp.Reserved != 0 {
			t.Fatalf("%s hour %+v", subject, sp)
		}
	}
	rel := unique("r")
	reserve(t, s, res(rel, 2, 100, a))
	if found, err := s.Release(ctx, rel, base); err != nil || !found {
		t.Fatalf("release %v %v", found, err)
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 4 {
		t.Fatalf("after release %+v", sp)
	}
	// A zero estimate reserves nothing; a reservation without checks
	// passes and still charges.
	zero := unique("z")
	reserve(t, s, res(zero, 0, 100, a))
	free := res(unique("free"), 5, 0)
	free.Charge = []budget.Counter{{Subject: a, Period: "hour", Bucket: base}}
	if state, refusal := reserve(t, s, free); state != budget.Open || refusal != nil {
		t.Fatalf("unchecked %v %+v", state, refusal)
	}
	if _, err := s.Settle(ctx, free.RequestID, 1, base); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settle(ctx, zero, 0, base); err != nil {
		t.Fatal(err)
	}
	if sp := sum(t, s, a, "hour"); sp.Spent != 6 {
		t.Fatalf("hour %+v", sp)
	}
}

func testIdempotent(t *testing.T, s budget.Store) {
	id2 := unique("repeat")
	for _, created := range []bool{true, false} {
		estimate := toll.Amount(7)
		if !created {
			estimate = 10
		}
		result, ref, err := s.Reserve(t.Context(), res(id2, estimate, 20, unique("repeat")))
		if err != nil || ref != nil || result.Created != created || result.Estimate != 7 || result.State != budget.Open {
			t.Fatalf("repeat %+v %+v %v", result, ref, err)
		}
	}
	ctx := t.Context()
	a := unique("a")
	id := unique("r")
	reserve(t, s, res(id, 4, 10, a))
	if state, refusal := reserve(t, s, res(id, 4, 10, a)); state != budget.Open || refusal != nil {
		t.Fatalf("repeat %v %+v", state, refusal)
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 4 {
		t.Fatalf("reserved twice %+v", sp)
	}
	for range 2 {
		if found, err := s.Settle(ctx, id, 4, base); err != nil || !found {
			t.Fatalf("settle %v %v", found, err)
		}
	}
	if found, err := s.Release(ctx, id, base); err != nil || !found {
		t.Fatalf("release after settle %v %v", found, err)
	}
	if sp := sum(t, s, a, "day"); sp.Spent != 4 || sp.Reserved != 0 {
		t.Fatalf("after repeats %+v", sp)
	}
	if state, _ := reserve(t, s, res(id, 4, 10, a)); state != budget.Settled {
		t.Fatalf("state %v", state)
	}
	rel := unique("r")
	reserve(t, s, res(rel, 1, 10, a))
	release(t, s, rel)
	if found, _ := s.Settle(ctx, rel, 9, base); !found {
		t.Fatal("released hold not found")
	}
	if state, _ := reserve(t, s, res(rel, 1, 10, a)); state != budget.Released {
		t.Fatalf("state %v", state)
	}
	if sp := sum(t, s, a, "day"); sp.Spent != 4 {
		t.Fatalf("settled after release %+v", sp)
	}
	if found, err := s.Settle(ctx, unique("none"), 1, base); err != nil || found {
		t.Fatalf("unknown settle %v %v", found, err)
	}
	if found, err := s.Release(ctx, unique("none"), base); err != nil || found {
		t.Fatalf("unknown release %v %v", found, err)
	}
}

func testRefusal(t *testing.T, s budget.Store) {
	ctx := t.Context()
	a, b := unique("a"), unique("b")
	id := unique("r")
	reserve(t, s, res(id, 6, 10, b))
	settle(t, s, id, 6, base)
	if state, refusal := reserve(t, s, res(unique("r"), 4, 10, a)); state != budget.Open || refusal != nil {
		t.Fatal("first reservation refused")
	}
	// b has 6 of 10: 5 more does not fit, and a is not charged either.
	_, refusal := reserve(t, s, res(unique("r"), 5, 10, a, b))
	if refusal == nil || refusal.Check != 1 || refusal.Used != 6 || len(refusal.Buckets) != 1 || refusal.Buckets[0].Amount != 6 || !refusal.Buckets[0].Start.Equal(base) {
		t.Fatalf("refusal %+v", refusal)
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 4 {
		t.Fatalf("partial reservation %+v", sp)
	}
	refusedID := unique("r")
	if _, refusal := reserve(t, s, res(refusedID, 5, 10, a, b)); refusal == nil {
		t.Fatal("not refused")
	}
	// A refused reservation leaves no hold behind.
	if found, _ := s.Settle(ctx, refusedID, 1, base); found {
		t.Fatal("refused reservation recorded a hold")
	}
	// Exactly full fits; then even a zero estimate is refused.
	if _, refusal := reserve(t, s, res(unique("r"), 4, 10, b)); refusal != nil {
		t.Fatalf("exact fit refused %+v", refusal)
	}
	if _, refusal := reserve(t, s, res(unique("r"), 0, 10, b)); refusal == nil || refusal.Used != 10 {
		t.Fatalf("zero estimate at the limit %+v", refusal)
	}
}

// testFirstRefusal checks that the first check in the order of the
// reservation that refuses is the one reported, with only its own buckets,
// whatever the order of the subjects' names.
func testFirstRefusal(t *testing.T, s budget.Store) {
	a, z := unique("a"), unique("z")
	hour := base.Add(-time.Hour)
	for subject, amounts := range map[string][2]toll.Amount{a: {8, 0}, z: {3, 4}} {
		for i, at := range []time.Time{hour, base} {
			c := []budget.Counter{{Subject: subject, Period: "r2h", Bucket: at}}
			id := unique("r")
			reserve(t, s, budget.Reservation{RequestID: id, Estimate: amounts[i], Created: at, Expires: at, Reserve: c, Charge: c})
			settle(t, s, id, amounts[i], at)
		}
	}
	check := func(subject, period string, first time.Time, max toll.Amount) budget.Check {
		return budget.Check{Subject: subject, Period: period, First: first, Last: base, Max: max}
	}
	for _, tc := range []struct {
		name    string
		checks  []budget.Check
		index   int
		used    toll.Amount
		buckets []toll.Amount
	}{
		{"second limit of z before a", []budget.Check{check(z, "r2h", hour, 100), check(z, "r2h", hour, 7), check(a, "r2h", hour, 8)}, 1, 7, []toll.Amount{3, 4}},
		{"a before z", []budget.Check{check(a, "r2h", hour, 8), check(z, "r2h", hour, 7)}, 0, 8, []toll.Amount{8}},
		{"one bucket", []budget.Check{check(a, "r2h", base, 8), check(z, "r2h", base, 4)}, 1, 4, []toll.Amount{4}},
		{"nothing spent", []budget.Check{check(unique("new"), "day", base, 0), check(z, "r2h", hour, 7)}, 0, 0, nil},
	} {
		_, refusal := reserve(t, s, budget.Reservation{RequestID: unique("r"), Estimate: 1, Created: base, Expires: base, Checks: tc.checks})
		if refusal == nil || refusal.Check != tc.index || refusal.Used != tc.used {
			t.Errorf("%s: refusal %+v", tc.name, refusal)
			continue
		}
		var amounts []toll.Amount
		for _, b := range refusal.Buckets {
			amounts = append(amounts, b.Amount)
		}
		if !slices.Equal(amounts, tc.buckets) || !slices.IsSortedFunc(refusal.Buckets, func(x, y budget.Bucket) int { return x.Start.Compare(y.Start) }) {
			t.Errorf("%s: buckets %+v", tc.name, refusal.Buckets)
		}
	}
}

// testHugeEstimate checks that an estimate that overflows together with what
// is used is refused, not let through.
func testHugeEstimate(t *testing.T, s budget.Store) {
	a := unique("a")
	reserve(t, s, res(unique("r"), 1, 10, a))
	for _, estimate := range []toll.Amount{math.MaxInt64, math.MaxInt64 - 1} {
		if _, refusal := reserve(t, s, res(unique("r"), estimate, 10, a)); refusal == nil || refusal.Used != 1 {
			t.Errorf("estimate %d: refusal %+v", estimate, refusal)
		}
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 1 {
		t.Errorf("reserved %+v", sp)
	}
}

// testSweepUnderLoad expires holds while requests that share their subjects,
// in any order, reserve and settle: nothing may fail, and every settled cost
// must count once.
func testSweepUnderLoad(t *testing.T, s budget.Store) {
	ctx := t.Context()
	var subjects []string
	for i := range 8 {
		subjects = append(subjects, unique(fmt.Sprint("s", i)))
	}
	var spent [8]atomic.Int64
	var wg sync.WaitGroup
	for w := range 12 {
		wg.Go(func() {
			for i := range 25 {
				var names []string
				var picked []int
				for j := range 4 {
					k := (w*(j+1) + i*(2*j+1)) % len(subjects)
					if !slices.Contains(picked, k) {
						picked = append(picked, k)
						names = append(names, subjects[k])
					}
				}
				r := res(unique("r"), toll.Amount(i%3), 1_000_000, names...)
				r.Expires = base.Add(-time.Second) // swept at once
				if _, _, err := s.Reserve(ctx, r); err != nil {
					t.Error("reserve", err)
					continue
				}
				if _, err := s.Settle(ctx, r.RequestID, 7, base); err != nil {
					t.Error("settle", err)
					continue
				}
				for _, k := range picked {
					spent[k].Add(7)
				}
			}
		})
	}
	done := make(chan struct{})
	var sweeps sync.WaitGroup
	for range 2 {
		sweeps.Go(func() {
			for {
				if _, err := s.Sweep(ctx, base, base.Add(-1000*time.Hour)); err != nil {
					t.Error("sweep", err)
				}
				select {
				case <-done:
					return
				case <-time.After(time.Millisecond):
				}
			}
		})
	}
	wg.Wait()
	close(done)
	sweeps.Wait()
	for i, subject := range subjects {
		if sp := sum(t, s, subject, "day"); int64(sp.Spent) != spent[i].Load() || sp.Reserved != 0 {
			t.Errorf("%s: %+v, want %d spent", subject, sp, spent[i].Load())
		}
	}
}

func testRange(t *testing.T, s budget.Store) {
	ctx := t.Context()
	a := unique("a")
	for i, at := range []time.Time{base.Add(-2 * time.Hour), base.Add(-time.Hour), base} {
		r := budget.Reservation{RequestID: unique("r"), Estimate: toll.Amount(i + 1), Created: at, Expires: at.Add(time.Hour),
			Reserve: []budget.Counter{{Subject: a, Period: "r3h", Bucket: at}}}
		r.Charge = r.Reserve
		reserve(t, s, r)
		settle(t, s, r.RequestID, toll.Amount(i+1), at)
	}
	check := budget.Check{Subject: a, Period: "r3h", First: base.Add(-time.Hour), Last: base, Max: 5}
	_, refusal := reserve(t, s, budget.Reservation{RequestID: unique("r"), Estimate: 1, Created: base, Expires: base, Checks: []budget.Check{check}})
	if refusal == nil || refusal.Used != 5 || len(refusal.Buckets) != 2 || refusal.Buckets[0].Amount != 2 {
		t.Fatalf("refusal %+v", refusal)
	}
	check.Max = 6
	if _, refusal := reserve(t, s, budget.Reservation{RequestID: unique("r"), Estimate: 1, Created: base, Expires: base, Checks: []budget.Check{check}}); refusal != nil {
		t.Fatalf("refused %+v", refusal)
	}
	sp, err := s.Sum(ctx, a, "r3h", base.Add(-2*time.Hour), base)
	if err != nil || sp.Spent != 6 {
		t.Fatalf("sum %+v %v", sp, err)
	}
}

func testSweep(t *testing.T, s budget.Store) {
	ctx := t.Context()
	a := unique("a")
	stale, fresh, ended := unique("stale"), unique("fresh"), unique("ended")
	r := res(stale, 3, 100, a)
	r.Expires = base.Add(time.Minute)
	reserve(t, s, r)
	r = res(fresh, 2, 100, a)
	r.Expires = base.Add(time.Hour)
	reserve(t, s, r)
	reserve(t, s, res(ended, 1, 100, a))
	settle(t, s, ended, 1, base)
	n, err := s.Sweep(ctx, base.Add(30*time.Minute), base.Add(-time.Hour))
	if err != nil || n < 1 {
		t.Fatalf("sweep %v %v", n, err)
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 2 || sp.Spent != 1 {
		t.Fatalf("after sweep %+v", sp)
	}
	// An expired hold can still be settled, without giving back twice.
	if found, err := s.Settle(ctx, stale, 4, base); err != nil || !found {
		t.Fatalf("settle expired %v %v", found, err)
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 2 || sp.Spent != 5 {
		t.Fatalf("after late settle %+v", sp)
	}
	exp2 := unique("exp2")
	r = res(exp2, 7, 100, a)
	r.Expires = base
	reserve(t, s, r)
	if _, err := s.Sweep(ctx, base.Add(time.Second), base.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if found, _ := s.Release(ctx, exp2, base); !found {
		t.Fatal("expired hold not found")
	}
	if found, _ := s.Settle(ctx, exp2, 7, base); !found {
		t.Fatal("released hold not found")
	}
	if sp := sum(t, s, a, "day"); sp.Reserved != 2 || sp.Spent != 5 {
		t.Fatalf("after release of expired %+v", sp)
	}
	// Ended holds are forgotten after retention.
	if _, err := s.Sweep(ctx, base, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if found, _ := s.Settle(ctx, ended, 1, base); found {
		t.Fatal("ended hold not forgotten")
	}
	if found, _ := s.Settle(ctx, fresh, 2, base); !found {
		t.Fatal("open hold forgotten")
	}
}

// testCounters checks that Sweep deletes unreserved buckets that left their
// window and keeps 90 days of the hourly series, active windows and
// reserved buckets. Whether older hourly buckets go is up to the store.
func testCounters(t *testing.T, s budget.Store) {
	ctx := t.Context()
	a := unique("a")
	charge := func(period string, at time.Time, settled bool) {
		t.Helper()
		id := unique("r")
		c := budget.Counter{Subject: a, Period: period, Bucket: at}
		reserve(t, s, budget.Reservation{RequestID: id, Estimate: 1, Created: at, Expires: at.Add(1000 * time.Hour),
			Reserve: []budget.Counter{c}, Charge: []budget.Counter{c}})
		if settled {
			settle(t, s, id, 1, at)
		}
	}
	old := base.Add(-100 * 24 * time.Hour)
	charge("hour", old, true)                        // past 90 days
	charge("hour", base.Add(-30*24*time.Hour), true) // within 90 days
	charge("day", base.Add(-72*time.Hour), true)     // past the day window
	charge("day", base, true)                        // today
	charge("r60", base.Add(-2*time.Minute), true)    // past the rolling window
	charge("month", base.Add(-40*24*time.Hour), false)
	if _, err := s.Sweep(ctx, base, base.Add(-1000*time.Hour)); err != nil {
		t.Fatal(err)
	}
	span := func(period string, first time.Time) budget.Spend {
		t.Helper()
		sp, err := s.Sum(ctx, a, period, first, base)
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	if sp := span("hour", old.Add(time.Hour)); sp.Spent != 1 {
		t.Fatalf("hourly series %+v", sp)
	}
	if sp := span("day", old); sp.Spent != 1 {
		t.Fatalf("day buckets %+v", sp)
	}
	if sp := span("r60", old); sp.Spent != 0 {
		t.Fatalf("rolling buckets %+v", sp)
	}
	if sp := span("month", old); sp.Reserved != 1 {
		t.Fatalf("reserved bucket deleted %+v", sp)
	}
}

func testReport(t *testing.T, s budget.Store) {
	ctx := t.Context()
	prefix := unique("team") + ":"
	for i, subject := range []string{prefix + "b", prefix + "a", prefix + "c"} {
		for h := range 3 {
			at := base.Add(time.Duration(h) * time.Hour)
			id := unique("r")
			r := budget.Reservation{RequestID: id, Estimate: 1, Created: at, Expires: at.Add(time.Hour),
				Charge: []budget.Counter{{Subject: subject, Period: "hour", Bucket: at}}}
			reserve(t, s, r)
			settle(t, s, id, toll.Amount(10*(i+1)), at)
		}
	}
	other := unique("other")
	reserve(t, s, budget.Reservation{RequestID: unique("r"), Created: base, Expires: base, Charge: []budget.Counter{{Subject: other, Period: "hour", Bucket: base}}})
	got, err := s.Report(ctx, "hour", base.Add(time.Hour), base.Add(2*time.Hour), prefix)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint([]budget.Spend{{Subject: prefix + "a", Spent: 40}, {Subject: prefix + "b", Spent: 20}, {Subject: prefix + "c", Spent: 60}})
	if fmt.Sprint(got) != want {
		t.Fatalf("report %v, want %v", got, want)
	}
	if got, err := s.Report(ctx, "hour", base, base, unique("nobody")); err != nil || len(got) != 0 {
		t.Fatalf("empty report %v %v", got, err)
	}
}

// testConcurrent reserves against one limit from many goroutines and
// checks that the reservations that passed fit in it.
func testConcurrent(t *testing.T, s budget.Store) {
	ctx := t.Context()
	a, b := unique("a"), unique("b")
	const max = 100
	var granted atomic.Int64
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 30 {
				est := toll.Amount(w%3 + 1)
				id := fmt.Sprintf("%s-%d-%d", a, w, i)
				_, refusal, err := s.Reserve(ctx, res(id, est, max, a, b))
				if err != nil {
					t.Error(err)
					return
				}
				if refusal == nil {
					granted.Add(int64(est))
					if i%2 == 0 {
						if _, err := s.Settle(ctx, id, est, base); err != nil {
							t.Error(err)
						}
					}
				}
			}
		})
	}
	wg.Wait()
	sp := sum(t, s, a, "day")
	if granted.Load() > max || int64(sp.Spent+sp.Reserved) != granted.Load() {
		t.Fatalf("granted %d of %d; counters %+v", granted.Load(), max, sp)
	}
	if granted.Load() < max/2 {
		t.Fatalf("granted only %d of %d", granted.Load(), max)
	}
	if got := sum(t, s, b, "day"); got != (budget.Spend{Subject: b, Spent: sp.Spent, Reserved: sp.Reserved}) {
		t.Fatalf("subjects diverged: %+v vs %+v", got, sp)
	}
}

// testConcurrentLimits reserves from many goroutines against a shared
// subject and one of a few others, named in either order, each with a limit
// over the day and one over two hours. All start at once and ask for more
// than fits: exactly what fits must be granted, or the tightest limit was
// overrun.
func testConcurrentLimits(t *testing.T, s budget.Store) {
	ctx := t.Context()
	const shared, own = 60, 25
	project := unique("m-project")
	keys := []string{unique("a-key"), unique("k-key"), unique("z-key")}
	var granted [3]atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 24 {
		wg.Go(func() {
			<-start
			for i := range 10 {
				k := (w + i) % len(keys)
				r := budget.Reservation{RequestID: unique("r"), Estimate: 1, Created: base, Expires: base.Add(time.Hour)}
				add := func(subject string, max toll.Amount) {
					r.Checks = append(r.Checks, budget.Check{Subject: subject, Period: "day", First: base, Last: base, Max: 1000},
						budget.Check{Subject: subject, Period: "r2h", First: base.Add(-time.Hour), Last: base, Max: max})
					r.Reserve = append(r.Reserve, budget.Counter{Subject: subject, Period: "day", Bucket: base},
						budget.Counter{Subject: subject, Period: "r2h", Bucket: base.Add(-time.Duration(i%2) * time.Hour)})
				}
				if w%2 == 0 {
					add(project, shared)
					add(keys[k], own)
				} else {
					add(keys[k], own)
					add(project, shared)
				}
				r.Charge = r.Reserve
				_, refusal, err := s.Reserve(ctx, r)
				if err != nil {
					t.Error(err)
					return
				}
				if refusal != nil {
					continue
				}
				granted[k].Add(1)
				if i%3 == 0 { // settling at the estimate frees nothing
					if _, err := s.Settle(ctx, r.RequestID, 1, base); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	close(start)
	wg.Wait()
	used := func(subject string) int64 {
		sp, err := s.Sum(ctx, subject, "r2h", base.Add(-time.Hour), base)
		if err != nil {
			t.Fatal(err)
		}
		return int64(sp.Spent + sp.Reserved)
	}
	var total int64
	for k, key := range keys {
		n := granted[k].Load()
		total += n
		if n > own || used(key) != n {
			t.Errorf("%s: granted %d of %d, counted %d", key, n, own, used(key))
		}
	}
	if total != shared || used(project) != shared {
		t.Errorf("granted %d of %d, counted %d", total, shared, used(project))
	}
}

// RunTrackers reserves and settles through several trackers sharing the
// store and checks that together they keep within a limit.
func RunTrackers(t *testing.T, s budget.Store) {
	ctx := t.Context()
	subject := unique("key")
	member := unique("member")
	const limit = 5 * toll.Dollar
	budgets := []budget.Budget{
		{Subject: subject, Limits: []budget.Limit{{Window: budget.Rolling(5 * time.Hour), Max: limit}, {Window: budget.Month, Max: 100 * toll.Dollar}}},
		{Subject: member},
	}
	var trackers []*budget.Tracker
	for range 3 {
		tr, err := budget.New(s, budget.Config{SweepInterval: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer tr.Close()
		trackers = append(trackers, tr)
	}
	var spent atomic.Int64
	var wg sync.WaitGroup
	for w := range 12 {
		wg.Go(func() {
			tr := trackers[w%len(trackers)]
			cost := toll.Amount(w%4+1) * toll.Dollar / 10
			for i := range 40 {
				h, err := tr.Reserve(ctx, fmt.Sprintf("%s-%d-%d", subject, w, i), budgets, cost)
				if ex, ok := errors.AsType[*budget.Exceeded](err); ok {
					if ex.Subject != subject || ex.Used+cost <= limit && cost > 0 {
						t.Errorf("refusal %+v", ex)
					}
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if err := h.Settle(ctx, cost); err != nil {
					t.Error(err)
					return
				}
				spent.Add(int64(cost))
			}
		})
	}
	wg.Wait()
	sp, err := trackers[0].Spent(ctx, subject, budget.Rolling(5*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sp.Spent > limit || sp.Reserved != 0 || int64(sp.Spent) != spent.Load() {
		t.Fatalf("spent %+v of %v, settled %v", sp, limit, toll.Amount(spent.Load()))
	}
	if m, _ := trackers[1].Spent(ctx, subject, budget.Month); m.Spent != sp.Spent {
		t.Fatalf("month %+v", m)
	}
	report, err := trackers[2].Report(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), member)
	if err != nil || len(report) != 1 || report[0].Spent != sp.Spent {
		t.Fatalf("report %+v %v", report, err)
	}
}
