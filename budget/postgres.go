package budget

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/luminyra/errs"
	"github.com/luminyra/toll"
)

// schema creates the tables of a [PostgresStore].
var schema = []string{
	`CREATE TABLE IF NOT EXISTS toll_budget_counters (
	subject TEXT NOT NULL,
	period TEXT NOT NULL,
	bucket TIMESTAMPTZ NOT NULL,
	spent BIGINT NOT NULL DEFAULT 0,
	reserved BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (subject, period, bucket)
)`,
	`CREATE INDEX IF NOT EXISTS toll_budget_counters_period ON toll_budget_counters (period, bucket)`,
	`CREATE TABLE IF NOT EXISTS toll_budget_holds (
	request_id TEXT PRIMARY KEY,
	state TEXT NOT NULL,
	estimate BIGINT NOT NULL,
	reserve JSONB NOT NULL,
	charge JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	finished_at TIMESTAMPTZ
)`,
	`CREATE INDEX IF NOT EXISTS toll_budget_holds_open ON toll_budget_holds (expires_at) WHERE state = 'open'`,
	`CREATE INDEX IF NOT EXISTS toll_budget_holds_ended ON toll_budget_holds (finished_at) WHERE state <> 'open'`,
}

// schemaLock is the advisory lock key that serializes CreateTables calls.
const schemaLock = 0x746f6c6c62756467 // "tollbudg"

// PostgresStore is a [Store] in two PostgreSQL tables, reached through
// database/sql with any driver, such as pgx:
//
//	toll_budget_counters (subject, period, bucket, spent, reserved)
//	toll_budget_holds    (request_id, state, estimate, reserve, charge, created_at, expires_at, finished_at)
//
// Each call runs in one transaction. A reservation takes a transaction
// advisory lock per subject it checks, in subject order, so reservations
// sharing a subject serialize across processes while others run in
// parallel; settlements only add to counters with upserts and take no
// such lock. Put the tables in another schema with the connection's
// search_path. Its statements go straight to database/sql, so a hook that a
// database library such as cask runs around its own statements does not see
// them; use [PostgresStore.WithHook] to trace or measure them. It is safe for
// concurrent use.
type PostgresStore struct {
	db   *sql.DB
	hook SQLHook
}

const (
	holdsTable    = "toll_budget_holds"
	countersTable = "toll_budget_counters"
)

// SQLStatement describes one statement that a [PostgresStore] runs. Its
// fields match those of cask's Statement, so a cask hook, such as the
// OpenTelemetry one in obs/otelcask, can observe it.
type SQLStatement struct {
	Op    string // "begin", "commit", "rollback", "query" or "exec"
	Table string // the table the statement reads or writes, if one
	SQL   string // the statement, without its arguments; empty for begin, commit and rollback
}

// SQLHook observes a statement. It returns the context to run the statement
// with and a function called with the statement's error when it finishes. A
// transaction lives as long as the context of the call, so the context
// returned for begin, commit and rollback is not used. A read that finds no
// row reports no error.
type SQLHook func(ctx context.Context, s SQLStatement) (context.Context, func(error))

// WithHook returns a copy of the store that reports each statement to hook,
// for tracing or metrics. The copy shares the database. A nil hook removes
// the hook.
func (s *PostgresStore) WithHook(hook SQLHook) *PostgresStore {
	c := *s
	c.hook = hook
	return &c
}

// querier is the method set shared by *sql.DB and *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// conn runs statements on a database or a transaction and reports them to
// the hook.
type conn struct {
	q    querier
	hook SQLHook
}

// observe starts reporting a statement. Call the returned function with the
// statement's error.
func (c conn) observe(ctx context.Context, op, table, query string) (context.Context, func(error)) {
	if c.hook != nil {
		if ctx, done := c.hook(ctx, SQLStatement{Op: op, Table: table, SQL: query}); done != nil {
			return ctx, done
		}
	}
	return ctx, func(error) {}
}

func (c conn) exec(ctx context.Context, table, query string, args ...any) error {
	ctx, done := c.observe(ctx, "exec", table, query)
	_, err := c.q.ExecContext(ctx, query, args...)
	done(err)
	return err
}

// row scans the one row of a query into dest. It returns sql.ErrNoRows, but
// does not report it to the hook.
func (c conn) row(ctx context.Context, table, query string, args []any, dest ...any) error {
	ctx, done := c.observe(ctx, "query", table, query)
	err := c.q.QueryRowContext(ctx, query, args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		done(nil)
	} else {
		done(err)
	}
	return err
}

// rows calls scan for each row of a query.
func (c conn) rows(ctx context.Context, table, query string, args []any, scan func(*sql.Rows) error) (err error) {
	ctx, done := c.observe(ctx, "query", table, query)
	defer func() { done(err) }()
	rows, err := c.q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

// NewPostgresStore returns a store on db. Create its tables with
// [PostgresStore.CreateTables], or add [PostgresStore.Schema] to your
// migrations.
func NewPostgresStore(db *sql.DB) (*PostgresStore, error) {
	if db == nil {
		return nil, errs.Wrap(ErrInvalid, "budget: nil database")
	}
	return &PostgresStore{db: db}, nil
}

// Schema returns the idempotent DDL of the store's tables and indexes, one
// statement per element.
func (s *PostgresStore) Schema() []string { return slices.Clone(schema) }

// CreateTables runs the statements of [PostgresStore.Schema] in one
// transaction under an advisory lock, so that processes starting together
// do not race.
func (s *PostgresStore) CreateTables(ctx context.Context) error {
	return s.tx(ctx, "create tables", func(tx conn) error {
		if err := tx.exec(ctx, "", `SELECT pg_advisory_xact_lock($1)`, int64(schemaLock)); err != nil {
			return err
		}
		for _, stmt := range schema {
			if err := tx.exec(ctx, "", stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

// tx runs fn in a transaction. The context passed to the hook for begin,
// commit and rollback is not used: database/sql ends the transaction when
// the context it began with ends.
func (s *PostgresStore) tx(ctx context.Context, op string, fn func(conn) error) error {
	c := conn{hook: s.hook}
	end := func(name string, finish func() error) error {
		_, done := c.observe(ctx, name, "", "")
		err := finish()
		done(err)
		return err
	}
	var tx *sql.Tx
	err := end("begin", func() (err error) {
		tx, err = s.db.BeginTx(ctx, nil)
		return err
	})
	if err != nil {
		return errs.Wrap(err, "budget: "+op)
	}
	c.q = tx
	if err := fn(c); err != nil {
		_ = end("rollback", tx.Rollback)
		return errs.Wrap(err, "budget: "+op)
	}
	return errs.Wrap(end("commit", tx.Commit), "budget: "+op)
}

type jsonCounter struct {
	S string    `json:"s"`
	P string    `json:"p"`
	B time.Time `json:"b"`
}

func encodeCounters(cs []Counter) (string, error) {
	out := make([]jsonCounter, len(cs))
	for i, c := range cs {
		out[i] = jsonCounter{c.Subject, c.Period, c.Bucket.UTC()}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// Reserve implements [Store.Reserve].
func (s *PostgresStore) Reserve(ctx context.Context, r Reservation) (result ReserveResult, refusal *Refusal, err error) {
	reserve, err := encodeCounters(r.Reserve)
	if err != nil {
		return ReserveResult{}, nil, errs.Wrap(err, "budget: reserve")
	}
	charge, err := encodeCounters(r.Charge)
	if err != nil {
		return ReserveResult{}, nil, errs.Wrap(err, "budget: reserve")
	}
	errRefused := errors.New("refused")
	err = s.tx(ctx, "reserve", func(tx conn) error {
		var id string
		err := tx.row(ctx, holdsTable, `INSERT INTO toll_budget_holds (request_id, state, estimate, reserve, charge, created_at, expires_at)
VALUES ($1, 'open', $2, $3::jsonb, $4::jsonb, $5, $6) ON CONFLICT (request_id) DO NOTHING RETURNING request_id`,
			[]any{r.RequestID, r.Estimate, reserve, charge, r.Created, r.Expires}, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.row(ctx, holdsTable, `SELECT state, estimate FROM toll_budget_holds WHERE request_id = $1`, []any{r.RequestID}, &result.State, &result.Estimate)
		}
		if err != nil {
			return err
		}
		result = ReserveResult{State: Open, Created: true, Estimate: r.Estimate}
		if refusal, err = check(ctx, tx, r); err != nil {
			return err
		}
		if refusal != nil {
			return errRefused
		}
		if r.Estimate == 0 || len(r.Reserve) == 0 {
			return nil
		}
		return tx.exec(ctx, countersTable, `INSERT INTO toll_budget_counters AS c (subject, period, bucket, reserved)
SELECT x.s, x.p, x.b, $2 FROM jsonb_to_recordset($1::jsonb) AS x(s text, p text, b timestamptz)
ORDER BY x.s COLLATE "C", x.p COLLATE "C", x.b
ON CONFLICT (subject, period, bucket) DO UPDATE SET reserved = c.reserved + EXCLUDED.reserved`, reserve, r.Estimate)
	})
	if refusal != nil {
		return ReserveResult{}, refusal, nil
	}
	if err != nil {
		return ReserveResult{}, nil, err
	}
	return result, nil, nil
}

type jsonCheck struct {
	N     int       `json:"n"` // index in Reservation.Checks
	S     string    `json:"s"`
	P     string    `json:"p"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// check locks the subjects of r's checks and returns the first check that
// refuses the estimate, or nil. Locking and reading are two statements: in
// READ COMMITTED a statement sees what was committed when it began, so one
// that also waited for the locks would miss what their holders reserved.
func check(ctx context.Context, tx conn, r Reservation) (*Refusal, error) {
	if len(r.Checks) == 0 {
		return nil, nil
	}
	subjects := make([]string, len(r.Checks))
	checks := make([]jsonCheck, len(r.Checks))
	for i, c := range r.Checks {
		subjects[i] = c.Subject
		checks[i] = jsonCheck{i, c.Subject, c.Period, c.First.UTC(), c.Last.UTC()}
	}
	slices.Sort(subjects)
	lock, err := json.Marshal(slices.Compact(subjects))
	if err != nil {
		return nil, err
	}
	read, err := json.Marshal(checks)
	if err != nil {
		return nil, err
	}
	// The subquery's order is the order of the locks.
	if err := tx.exec(ctx, "", `SELECT pg_advisory_xact_lock(hashtextextended(x.subject, 7420)) FROM (
	SELECT subject FROM jsonb_array_elements_text($1::jsonb) WITH ORDINALITY AS a(subject, n) ORDER BY n) AS x`, string(lock)); err != nil {
		return nil, err
	}
	// OFFSET 0 keeps the subquery apart, so that each check is a range scan of
	// the primary key and never a join with the whole table.
	refs := make([]Refusal, len(r.Checks))
	err = tx.rows(ctx, countersTable, `SELECT x.n, c.bucket, c.amount
FROM jsonb_to_recordset($1::jsonb) AS x(n int, s text, p text, first timestamptz, last timestamptz)
CROSS JOIN LATERAL (
	SELECT bucket, spent + reserved AS amount FROM toll_budget_counters
	WHERE subject = x.s AND period = x.p AND bucket BETWEEN x.first AND x.last AND spent + reserved <> 0 OFFSET 0
) AS c ORDER BY x.n, c.bucket`, []any{string(read)}, func(rows *sql.Rows) error {
		var n int
		var b Bucket
		if err := rows.Scan(&n, &b.Start, &b.Amount); err != nil {
			return err
		}
		refs[n].Used += b.Amount
		refs[n].Buckets = append(refs[n].Buckets, b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, c := range r.Checks {
		if refused(refs[i].Used, r.Estimate, c.Max) {
			refs[i].Check = i
			return &refs[i], nil
		}
	}
	return nil, nil
}

// end ends a hold: an open one gives back its estimate; with charge, the
// actual cost is added to its charge counters.
func (s *PostgresStore) end(ctx context.Context, op, requestID string, to State, actual toll.Amount, at time.Time) (found bool, err error) {
	err = s.tx(ctx, op, func(tx conn) error {
		var state State
		var estimate toll.Amount
		var reserve, charge string
		err := tx.row(ctx, holdsTable, `SELECT state, estimate, reserve, charge FROM toll_budget_holds WHERE request_id = $1 FOR UPDATE`,
			[]any{requestID}, &state, &estimate, &reserve, &charge)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if state != Open && state != Expired {
			return nil
		}
		if state == Expired {
			estimate = 0 // given back already
		}
		if to != Settled {
			actual = 0
		}
		if err := adjust(ctx, tx, reserve, estimate, charge, actual); err != nil {
			return err
		}
		return tx.exec(ctx, holdsTable, `UPDATE toll_budget_holds SET state = $2, finished_at = $3 WHERE request_id = $1`, requestID, to, at)
	})
	return found, err
}

// adjust takes estimate off the reserved amount of the reserve counters and
// adds actual to the spent amount of the charge counters. It is one
// statement that locks the rows in the order of their key, as Reserve does:
// transactions that share counters wait for each other and never deadlock.
func adjust(ctx context.Context, tx conn, reserve string, estimate toll.Amount, charge string, actual toll.Amount) error {
	type change struct {
		jsonCounter
		Spent    int64 `json:"spent"` // nano-dollars, as the columns hold
		Returned int64 `json:"returned"`
	}
	var changes []change
	add := func(encoded string, spent, returned toll.Amount) error {
		if spent == 0 && returned == 0 {
			return nil
		}
		var counters []jsonCounter
		if err := json.Unmarshal([]byte(encoded), &counters); err != nil {
			return err
		}
		for _, c := range counters {
			i := slices.IndexFunc(changes, func(o change) bool { return o.S == c.S && o.P == c.P && o.B.Equal(c.B) })
			if i < 0 {
				i = len(changes)
				changes = append(changes, change{jsonCounter: c})
			}
			changes[i].Spent += int64(spent)
			changes[i].Returned += int64(returned)
		}
		return nil
	}
	if err := errors.Join(add(reserve, 0, estimate), add(charge, actual, 0)); err != nil {
		return err
	}
	if len(changes) == 0 {
		return nil
	}
	b, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	// A counter deleted meanwhile has nothing reserved to give back.
	return tx.exec(ctx, countersTable, `INSERT INTO toll_budget_counters AS c (subject, period, bucket, spent)
SELECT x.s, x.p, x.b, x.spent FROM jsonb_to_recordset($1::jsonb) AS x(s text, p text, b timestamptz, spent bigint)
ORDER BY x.s COLLATE "C", x.p COLLATE "C", x.b
ON CONFLICT (subject, period, bucket) DO UPDATE SET spent = c.spent + EXCLUDED.spent, reserved = c.reserved - (
	SELECT y.returned FROM jsonb_to_recordset($1::jsonb) AS y(s text, p text, b timestamptz, returned bigint)
	WHERE y.s = c.subject AND y.p = c.period AND y.b = c.bucket)`, string(b))
}

// Settle implements [Store.Settle].
func (s *PostgresStore) Settle(ctx context.Context, requestID string, actual toll.Amount, at time.Time) (bool, error) {
	return s.end(ctx, "settle", requestID, Settled, actual, at)
}

// Release implements [Store.Release].
func (s *PostgresStore) Release(ctx context.Context, requestID string, at time.Time) (bool, error) {
	return s.end(ctx, "release", requestID, Released, 0, at)
}

// Sweep implements [Store.Sweep]. It expires at most 1,000 holds per call,
// each in a transaction of its own so that requests wait for one at most,
// skipping holds that other transactions have locked, and deletes up to
// 10,000 unreserved buckets per window that have left it. Unlike
// [MemoryStore] it keeps the whole hourly series, the history that
// [Tracker.Report] reads.
func (s *PostgresStore) Sweep(ctx context.Context, now, forgetBefore time.Time) (int, error) {
	var ids []string
	err := conn{s.db, s.hook}.rows(ctx, holdsTable, `SELECT request_id FROM toll_budget_holds
WHERE state = 'open' AND expires_at < $1 ORDER BY expires_at LIMIT 1000`, []any{now}, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	})
	if err != nil {
		return 0, errs.Wrap(err, "budget: sweep")
	}
	n := 0
	for _, id := range ids {
		expired, err := s.expire(ctx, id, now)
		if err != nil {
			return n, err
		}
		if expired {
			n++
		}
	}
	return n, s.tx(ctx, "sweep", func(tx conn) error {
		if err := tx.exec(ctx, holdsTable, `DELETE FROM toll_budget_holds WHERE request_id IN (
	SELECT request_id FROM toll_budget_holds WHERE state <> 'open' AND finished_at < $1 FOR UPDATE SKIP LOCKED)`, forgetBefore); err != nil {
			return err
		}
		return sweepCounters(ctx, tx, now)
	})
}

// expire ends an open hold whose time is up and gives back its estimate. It
// reports false when the hold has ended or another transaction has it.
func (s *PostgresStore) expire(ctx context.Context, requestID string, now time.Time) (expired bool, err error) {
	err = s.tx(ctx, "sweep", func(tx conn) error {
		var estimate toll.Amount
		var reserve string
		err := tx.row(ctx, holdsTable, `SELECT estimate, reserve FROM toll_budget_holds
WHERE request_id = $1 AND state = 'open' FOR UPDATE SKIP LOCKED`, []any{requestID}, &estimate, &reserve)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := adjust(ctx, tx, reserve, estimate, "", 0); err != nil {
			return err
		}
		expired = true
		return tx.exec(ctx, holdsTable, `UPDATE toll_budget_holds SET state = 'expired', finished_at = $2 WHERE request_id = $1`, requestID, now)
	})
	return expired && err == nil, err
}

// sweepCounters deletes unreserved window buckets older than [counterAge],
// keeping the hourly series. It
// finds the periods with a loose scan of the (period, bucket) index, so
// that each delete is an index range scan, and skips rows that are locked
// rather than wait for them while it holds others.
func sweepCounters(ctx context.Context, tx conn, now time.Time) error {
	var periods []string
	err := tx.rows(ctx, countersTable, `WITH RECURSIVE p AS (
	SELECT min(period) AS period FROM toll_budget_counters
	UNION ALL
	SELECT (SELECT min(period) FROM toll_budget_counters WHERE period > p.period) FROM p WHERE p.period IS NOT NULL
)
SELECT period FROM p WHERE period IS NOT NULL`, nil, func(rows *sql.Rows) error {
		var p string
		if err := rows.Scan(&p); err != nil {
			return err
		}
		periods = append(periods, p)
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range periods {
		if p == hourly {
			continue
		}
		if err := tx.exec(ctx, countersTable, `DELETE FROM toll_budget_counters WHERE (subject, period, bucket) IN (
	SELECT subject, period, bucket FROM toll_budget_counters
	WHERE period = $1 AND bucket < $2 AND reserved = 0 LIMIT 10000 FOR UPDATE SKIP LOCKED)`, p, now.Add(-counterAge(p))); err != nil {
			return err
		}
	}
	return nil
}

// Sum implements [Store.Sum].
func (s *PostgresStore) Sum(ctx context.Context, subject, period string, first, last time.Time) (Spend, error) {
	out := Spend{Subject: subject}
	err := conn{s.db, s.hook}.row(ctx, countersTable, `SELECT COALESCE(sum(spent), 0), COALESCE(sum(reserved), 0) FROM toll_budget_counters
WHERE subject = $1 AND period = $2 AND bucket BETWEEN $3 AND $4`, []any{subject, period, first, last}, &out.Spent, &out.Reserved)
	return out, errs.Wrap(err, "budget: sum")
}

// Report implements [Store.Report].
func (s *PostgresStore) Report(ctx context.Context, period string, first, last time.Time, prefix string) ([]Spend, error) {
	out := []Spend{}
	err := conn{s.db, s.hook}.rows(ctx, countersTable, `SELECT subject, sum(spent), sum(reserved) FROM toll_budget_counters
WHERE period = $1 AND bucket BETWEEN $2 AND $3 AND starts_with(subject, $4) GROUP BY subject ORDER BY subject`,
		[]any{period, first, last, prefix}, func(rows *sql.Rows) error {
			var sp Spend
			if err := rows.Scan(&sp.Subject, &sp.Spent, &sp.Reserved); err != nil {
				return err
			}
			out = append(out, sp)
			return nil
		})
	if err != nil {
		return nil, errs.Wrap(err, "budget: report")
	}
	return out, nil
}
