package budget_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luminyra/toll"
	"github.com/luminyra/toll/budget"
	"github.com/luminyra/toll/internal/budgettest"
)

// fakePG is a database/sql driver that emulates the statements of
// PostgresStore in memory, so that unit tests cover its Go code; make
// integration runs the real SQL. A transaction holds the whole database,
// which also gives the advisory locks their meaning, and a rollback
// restores the state from its start.
type fakePG struct {
	mu       sync.Mutex
	holds    map[string]fakeHold
	counters map[fakeKey]fakeCounter

	failMu sync.Mutex
	fail   string // statements containing it fail; "BEGIN" and "COMMIT" fail those
}

type fakeHold struct {
	state             string
	estimate          int64
	reserve, charge   string
	expires, finished time.Time
	hasFinished       bool
}

type fakeKey struct {
	subject, period string
	bucket          int64
}

type fakeCounter struct{ spent, reserved int64 }

var errFake = errors.New("fake failure")

func (f *fakePG) failing(what string) bool {
	f.failMu.Lock()
	defer f.failMu.Unlock()
	return f.fail != "" && strings.Contains(what, f.fail)
}

func (f *fakePG) setFail(s string) {
	f.failMu.Lock()
	f.fail = s
	f.failMu.Unlock()
}

func (f *fakePG) Connect(context.Context) (driver.Conn, error) { return &fakeConn{db: f}, nil }
func (f *fakePG) Driver() driver.Driver                        { return nil }

type fakeConn struct {
	db *fakePG
	tx *fakeTx
}

type fakeTx struct {
	c        *fakeConn
	holds    map[string]fakeHold
	counters map[fakeKey]fakeCounter
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *fakeConn) Close() error { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	if c.db.failing("BEGIN") {
		return nil, errFake
	}
	c.db.mu.Lock()
	c.tx = &fakeTx{c: c, holds: maps.Clone(c.db.holds), counters: maps.Clone(c.db.counters)}
	return c.tx, nil
}

func (t *fakeTx) Commit() error {
	defer t.c.db.mu.Unlock()
	t.c.tx = nil
	if t.c.db.failing("COMMIT") {
		t.c.db.holds, t.c.db.counters = t.holds, t.counters
		return errFake
	}
	return nil
}

func (t *fakeTx) Rollback() error {
	t.c.db.holds, t.c.db.counters = t.holds, t.counters
	t.c.tx = nil
	t.c.db.mu.Unlock()
	return nil
}

func (c *fakeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	_, err := c.QueryContext(ctx, query, args)
	return driver.RowsAffected(0), err
}

func (c *fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.db.failing(query) {
		return nil, errFake
	}
	if c.tx == nil {
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
	}
	return c.db.run(strings.TrimSpace(query), args)
}

func arg[T any](args []driver.NamedValue, i int) T {
	v, _ := args[i].Value.(T)
	return v
}

func (f *fakePG) init() {
	if f.holds == nil {
		f.holds = map[string]fakeHold{}
		f.counters = map[fakeKey]fakeCounter{}
	}
}

func (f *fakePG) run(q string, args []driver.NamedValue) (driver.Rows, error) {
	f.init()
	switch {
	case strings.Contains(q, "pg_advisory_xact_lock"), strings.HasPrefix(q, "CREATE"), strings.HasPrefix(q, "--"):
		return rows(nil), nil
	case strings.HasPrefix(q, "INSERT INTO toll_budget_holds"):
		id := arg[string](args, 0)
		if _, ok := f.holds[id]; ok {
			return rows(nil), nil
		}
		f.holds[id] = fakeHold{state: "open", estimate: arg[int64](args, 1), reserve: arg[string](args, 2), charge: arg[string](args, 3), expires: arg[time.Time](args, 5)}
		return rows([][]driver.Value{{id}}, "request_id"), nil
	case strings.HasPrefix(q, "SELECT state, estimate FROM"):
		h := f.holds[arg[string](args, 0)]
		return rows([][]driver.Value{{h.state, h.estimate}}, "state", "estimate"), nil
	case strings.HasPrefix(q, "SELECT x.n, c.bucket"):
		var checks []struct {
			N           int64
			S, P        string
			First, Last time.Time
		}
		if err := json.Unmarshal([]byte(arg[string](args, 0)), &checks); err != nil {
			return nil, err
		}
		var out [][]driver.Value
		for _, c := range checks {
			for _, k := range f.sortedKeys() {
				v := f.counters[k]
				if k.subject == c.S && k.period == c.P && k.bucket >= c.First.UnixNano() && k.bucket <= c.Last.UnixNano() && v.spent+v.reserved != 0 {
					out = append(out, []driver.Value{c.N, time.Unix(0, k.bucket), v.spent + v.reserved})
				}
			}
		}
		return rows(out, "n", "bucket", "amount"), nil
	case strings.HasPrefix(q, "INSERT INTO toll_budget_counters"):
		for _, c := range counters(arg[string](args, 0)) {
			v := f.counters[c.key()]
			v.spent += c.Spent
			v.reserved -= c.Returned
			if len(args) > 1 {
				v.reserved += arg[int64](args, 1)
			}
			f.counters[c.key()] = v
		}
		return rows(nil), nil
	case strings.HasPrefix(q, "SELECT state, estimate, reserve, charge"):
		h, ok := f.holds[arg[string](args, 0)]
		if !ok {
			return rows(nil), nil
		}
		return rows([][]driver.Value{{h.state, h.estimate, h.reserve, h.charge}}, "state", "estimate", "reserve", "charge"), nil
	case strings.HasPrefix(q, "UPDATE toll_budget_holds SET state = 'expired'"):
		h := f.holds[arg[string](args, 0)]
		h.state, h.finished, h.hasFinished = "expired", arg[time.Time](args, 1), true
		f.holds[arg[string](args, 0)] = h
		return rows(nil), nil
	case strings.HasPrefix(q, "UPDATE toll_budget_holds SET state = $2"):
		h := f.holds[arg[string](args, 0)]
		h.state, h.finished, h.hasFinished = arg[string](args, 1), arg[time.Time](args, 2), true
		f.holds[arg[string](args, 0)] = h
		return rows(nil), nil
	case strings.HasPrefix(q, "SELECT request_id FROM"):
		var out [][]driver.Value
		for _, id := range slices.Sorted(maps.Keys(f.holds)) {
			h := f.holds[id]
			if h.state == "open" && h.expires.Before(arg[time.Time](args, 0)) {
				out = append(out, []driver.Value{id})
			}
		}
		return rows(out, "request_id"), nil
	case strings.HasPrefix(q, "SELECT estimate, reserve"):
		h, ok := f.holds[arg[string](args, 0)]
		if !ok || h.state != "open" {
			return rows(nil), nil
		}
		return rows([][]driver.Value{{h.estimate, h.reserve}}, "estimate", "reserve"), nil
	case strings.HasPrefix(q, "DELETE FROM toll_budget_holds"):
		for id, h := range f.holds {
			if h.state != "open" && h.hasFinished && h.finished.Before(arg[time.Time](args, 0)) {
				delete(f.holds, id)
			}
		}
		return rows(nil), nil
	case strings.HasPrefix(q, "WITH RECURSIVE p"):
		seen := map[string]bool{}
		for k := range f.counters {
			seen[k.period] = true
		}
		var out [][]driver.Value
		for _, p := range slices.Sorted(maps.Keys(seen)) {
			out = append(out, []driver.Value{p})
		}
		return rows(out, "period"), nil
	case strings.HasPrefix(q, "DELETE FROM toll_budget_counters"):
		for k, v := range f.counters {
			if k.period == arg[string](args, 0) && k.bucket < arg[time.Time](args, 1).UnixNano() && v.reserved == 0 {
				delete(f.counters, k)
			}
		}
		return rows(nil), nil
	case strings.HasPrefix(q, "SELECT COALESCE(sum(spent)"):
		var spent, reserved int64
		for k, v := range f.counters {
			if k.subject == arg[string](args, 0) && k.period == arg[string](args, 1) && f.inRange(k, args[2:]) {
				spent += v.spent
				reserved += v.reserved
			}
		}
		return rows([][]driver.Value{{spent, reserved}}, "spent", "reserved"), nil
	case strings.HasPrefix(q, "SELECT subject, sum(spent)"):
		by := map[string][2]int64{}
		for k, v := range f.counters {
			if k.period == arg[string](args, 0) && f.inRange(k, args[1:]) && strings.HasPrefix(k.subject, arg[string](args, 3)) {
				t := by[k.subject]
				by[k.subject] = [2]int64{t[0] + v.spent, t[1] + v.reserved}
			}
		}
		var out [][]driver.Value
		for _, s := range slices.Sorted(maps.Keys(by)) {
			out = append(out, []driver.Value{s, by[s][0], by[s][1]})
		}
		return rows(out, "subject", "spent", "reserved"), nil
	}
	return nil, errors.New("fake: unexpected statement: " + q)
}

func (f *fakePG) inRange(k fakeKey, bounds []driver.NamedValue) bool {
	return k.bucket >= arg[time.Time](bounds, 0).UnixNano() && k.bucket <= arg[time.Time](bounds, 1).UnixNano()
}

func (f *fakePG) sortedKeys() []fakeKey {
	ks := slices.Collect(maps.Keys(f.counters))
	slices.SortFunc(ks, func(a, b fakeKey) int { return int(a.bucket - b.bucket) })
	return ks
}

type fakeChange struct {
	S        string    `json:"s"`
	P        string    `json:"p"`
	B        time.Time `json:"b"`
	Spent    int64     `json:"spent"`
	Returned int64     `json:"returned"`
}

func (c fakeChange) key() fakeKey { return fakeKey{c.S, c.P, c.B.UnixNano()} }

func counters(js string) (list []fakeChange) {
	_ = json.Unmarshal([]byte(js), &list)
	return list
}

type fakeRows struct {
	cols []string
	data [][]driver.Value
}

func rows(data [][]driver.Value, cols ...string) *fakeRows { return &fakeRows{cols: cols, data: data} }

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(dest, r.data[0])
	r.data = r.data[1:]
	return nil
}

func fakeStore(t *testing.T) (*budget.PostgresStore, *fakePG) {
	t.Helper()
	f := &fakePG{}
	db := sql.OpenDB(f)
	t.Cleanup(func() { db.Close() })
	s, err := budget.NewPostgresStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

func TestPostgresStoreFakeContract(t *testing.T) {
	s, _ := fakeStore(t)
	if err := s.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}
	if ddl := s.Schema(); len(ddl) != 5 {
		t.Fatalf("schema %q", ddl)
	} else if ddl[0] = ""; s.Schema()[0] == "" {
		t.Fatal("Schema returned the store's own slice")
	}
	budgettest.Run(t, s)
	budgettest.RunTrackers(t, s)
}

func TestPostgresStoreFailures(t *testing.T) {
	ctx := t.Context()
	if _, err := budget.NewPostgresStore(nil); !errors.Is(err, budget.ErrInvalid) {
		t.Fatalf("nil db: %v", err)
	}
	s, f := fakeStore(t)
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	c := budget.Counter{Subject: "s", Period: "day", Bucket: at}
	res := func(id string, est int64) budget.Reservation {
		return budget.Reservation{RequestID: id, Estimate: toll.Amount(est), Created: at, Expires: at,
			Checks:  []budget.Check{{Subject: "s", Period: "day", First: at, Last: at, Max: 100}},
			Reserve: []budget.Counter{c}, Charge: []budget.Counter{c}}
	}
	// Seed an open hold and a settled one with spending.
	if _, _, err := s.Reserve(ctx, res("open", 1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, res("done", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settle(ctx, "done", 1, at); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		fail string
		call func() error
	}{
		{"BEGIN", func() error { return s.CreateTables(ctx) }},
		{"pg_advisory_xact_lock($1)", func() error { return s.CreateTables(ctx) }},
		{"CREATE TABLE", func() error { return s.CreateTables(ctx) }},
		{"COMMIT", func() error { _, _, err := s.Reserve(ctx, res("c1", 1)); return err }},
		{"INSERT INTO toll_budget_holds", func() error { _, _, err := s.Reserve(ctx, res("x", 1)); return err }},
		{"SELECT state, estimate FROM", func() error { _, _, err := s.Reserve(ctx, res("open", 1)); return err }},
		{"hashtextextended", func() error { _, _, err := s.Reserve(ctx, res("x", 1)); return err }},
		{"SELECT x.n", func() error { _, _, err := s.Reserve(ctx, res("x", 1)); return err }},
		{"INSERT INTO toll_budget_counters", func() error { _, _, err := s.Reserve(ctx, res("x", 1)); return err }},
		{"SELECT state, estimate", func() error { _, err := s.Settle(ctx, "open", 1, at); return err }},
		{"INSERT INTO toll_budget_counters", func() error { _, err := s.Release(ctx, "open", at); return err }},
		{"INSERT INTO toll_budget_counters", func() error { _, err := s.Settle(ctx, "open", 1, at); return err }},
		{"UPDATE toll_budget_holds SET state = $2", func() error { _, err := s.Release(ctx, "open", at); return err }},
		{"SELECT request_id", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"SELECT estimate, reserve", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"INSERT INTO toll_budget_counters", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"SET state = 'expired'", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"DELETE FROM", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"WITH RECURSIVE", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"DELETE FROM toll_budget_counters", func() error { _, err := s.Sweep(ctx, at.Add(time.Hour), at); return err }},
		{"SELECT COALESCE", func() error { _, err := s.Sum(ctx, "s", "day", at, at); return err }},
		{"SELECT subject", func() error { _, err := s.Report(ctx, "day", at, at, ""); return err }},
	}
	for _, tc := range cases {
		f.setFail(tc.fail)
		if err := tc.call(); !errors.Is(err, errFake) {
			t.Errorf("failing %q: err = %v", tc.fail, err)
		}
		f.setFail("")
	}
	// A refusal is reported, not an error.
	big := res("big", 1000)
	if _, refusal, err := s.Reserve(ctx, big); err != nil || refusal == nil {
		t.Fatalf("refusal %+v %v", refusal, err)
	}
}

func TestPostgresStoreHook(t *testing.T) {
	ctx := t.Context()
	plain, f := fakeStore(t)
	if err := plain.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	type seen struct {
		budget.SQLStatement
		err      error
		finished bool
	}
	var mu sync.Mutex
	var got []*seen
	s := plain.WithHook(func(ctx context.Context, st budget.SQLStatement) (context.Context, func(error)) {
		e := &seen{SQLStatement: st}
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return ctx, func(err error) { e.err, e.finished = err, true }
	})
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	c := budget.Counter{Subject: "s", Period: "day", Bucket: at}
	res := budget.Reservation{RequestID: "r", Estimate: 1, Created: at, Expires: at,
		Checks:  []budget.Check{{Subject: "s", Period: "day", First: at, Last: at, Max: 100}},
		Reserve: []budget.Counter{c}, Charge: []budget.Counter{c}}
	if _, _, err := s.Reserve(ctx, res); err != nil {
		t.Fatal(err)
	}
	type step struct{ op, table, sql string }
	want := []step{
		{"begin", "", ""},
		{"query", "toll_budget_holds", "INSERT INTO toll_budget_holds"},
		{"exec", "", "SELECT pg_advisory_xact_lock"},
		{"query", "toll_budget_counters", "SELECT x.n"},
		{"exec", "toll_budget_counters", "INSERT INTO toll_budget_counters"},
		{"commit", "", ""},
	}
	check := func(want []step) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("hook saw %d statements, want %d", len(got), len(want))
		}
		for i, w := range want {
			g := got[i]
			if g.Op != w.op || g.Table != w.table || !strings.HasPrefix(g.SQL, w.sql) || (w.sql == "") != (g.SQL == "") || !g.finished {
				t.Errorf("statement %d = %+v, want %+v", i, *g, w)
			}
		}
		got = nil
	}
	check(want)

	// A reservation seen before reads its state; the missing row of the
	// insert is no error.
	if _, _, err := s.Reserve(ctx, res); err != nil {
		t.Fatal(err)
	}
	if got[1].err != nil {
		t.Errorf("insert of a seen reservation reported %v", got[1].err)
	}
	check([]step{{"begin", "", ""}, {"query", "toll_budget_holds", "INSERT"}, {"query", "toll_budget_holds", "SELECT state"}, {"commit", "", ""}})

	// A failing statement reports its error and rolls back.
	f.setFail("SELECT state, estimate")
	if _, err := s.Settle(ctx, "r", 1, at); !errors.Is(err, errFake) {
		t.Fatalf("settle: %v", err)
	}
	f.setFail("")
	if !errors.Is(got[1].err, errFake) {
		t.Errorf("failed statement reported %v", got[1].err)
	}
	check([]step{{"begin", "", ""}, {"query", "toll_budget_holds", "SELECT state, estimate"}, {"rollback", "", ""}})

	if _, err := s.Sum(ctx, "s", "day", at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Report(ctx, "day", at, at, ""); err != nil {
		t.Fatal(err)
	}
	check([]step{{"query", "toll_budget_counters", "SELECT COALESCE"}, {"query", "toll_budget_counters", "SELECT subject"}})

	// A hook that returns no finish function, and a nil hook, are fine.
	quiet := plain.WithHook(func(ctx context.Context, _ budget.SQLStatement) (context.Context, func(error)) { return ctx, nil })
	if _, err := quiet.Settle(ctx, "r", 1, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithHook(nil).Sweep(ctx, at, at); err != nil || len(got) != 0 {
		t.Errorf("nil hook: %v, hook saw %d statements", err, len(got))
	}
}

// PostgresStore keeps the whole hourly series, the history Report reads,
// while it deletes window buckets that left their window.
func TestPostgresStoreKeepsHourlyHistory(t *testing.T) {
	ctx := t.Context()
	s, _ := fakeStore(t)
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	old := now.Add(-365 * 24 * time.Hour)
	for _, period := range []string{"hour", "day"} {
		c := budget.Counter{Subject: "s", Period: period, Bucket: old}
		id := "r-" + period
		if _, _, err := s.Reserve(ctx, budget.Reservation{RequestID: id, Estimate: 1, Created: old, Expires: old, Reserve: []budget.Counter{c}, Charge: []budget.Counter{c}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Settle(ctx, id, 1, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Sweep(ctx, now, now); err != nil {
		t.Fatal(err)
	}
	if sp, _ := s.Sum(ctx, "s", "hour", old, now); sp.Spent != 1 {
		t.Errorf("hourly history %+v", sp)
	}
	if sp, _ := s.Sum(ctx, "s", "day", old, now); sp.Spent != 0 {
		t.Errorf("day bucket kept %+v", sp)
	}
}
