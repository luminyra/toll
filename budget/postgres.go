package budget

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/luminyra/errs"
	"github.com/luminyra/toll"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrations holds the SQL files that create the [PostgresStore] tables,
// named like "0001_toll_budget.sql". Their statements are idempotent. Run
// them with [PostgresStore.Migrate], or copy them into your own migrations
// (for cask, under versions of your own).
var Migrations fs.FS = mustSub(migrationFiles, "migrations")

func mustSub(f embed.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

// migrateLock is the advisory lock key that serializes Migrate calls.
const migrateLock = 0x746f6c6c62756467 // "tollbudg"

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
// search_path. It is safe for concurrent use.
type PostgresStore struct {
	db *sql.DB
}

// NewPostgresStore returns a store on db. Create its tables with
// [PostgresStore.Migrate] or from [Migrations].
func NewPostgresStore(db *sql.DB) (*PostgresStore, error) {
	if db == nil {
		return nil, errs.Wrap(ErrInvalid, "budget: nil database")
	}
	return &PostgresStore{db: db}, nil
}

// Migrate runs the files of [Migrations] in one transaction under an
// advisory lock, so that processes starting together do not race.
func (s *PostgresStore) Migrate(ctx context.Context) error {
	return s.tx(ctx, "migrate", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(migrateLock)); err != nil {
			return err
		}
		names, err := fs.Glob(Migrations, "*.sql")
		if err != nil {
			return err
		}
		slices.Sort(names)
		for _, name := range names {
			data, err := fs.ReadFile(Migrations, name)
			if err != nil {
				return err
			}
			for _, stmt := range strings.Split(string(data), ";") {
				if strings.TrimSpace(stripComments(stmt)) == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return errs.Wrap(err, name)
				}
			}
		}
		return nil
	})
}

func stripComments(s string) string {
	var b strings.Builder
	for line := range strings.Lines(s) {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			b.WriteString(line)
		}
	}
	return b.String()
}

func (s *PostgresStore) tx(ctx context.Context, op string, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errs.Wrap(err, "budget: "+op)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return errs.Wrap(err, "budget: "+op)
	}
	return errs.Wrap(tx.Commit(), "budget: "+op)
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
func (s *PostgresStore) Reserve(ctx context.Context, r Reservation) (state State, refusal *Refusal, err error) {
	reserve, err := encodeCounters(r.Reserve)
	if err != nil {
		return "", nil, errs.Wrap(err, "budget: reserve")
	}
	charge, err := encodeCounters(r.Charge)
	if err != nil {
		return "", nil, errs.Wrap(err, "budget: reserve")
	}
	errRefused := errors.New("refused")
	err = s.tx(ctx, "reserve", func(tx *sql.Tx) error {
		var id string
		err := tx.QueryRowContext(ctx, `INSERT INTO toll_budget_holds (request_id, state, estimate, reserve, charge, created_at, expires_at)
VALUES ($1, 'open', $2, $3::jsonb, $4::jsonb, $5, $6) ON CONFLICT (request_id) DO NOTHING RETURNING request_id`,
			r.RequestID, r.Estimate, reserve, charge, r.Created, r.Expires).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.QueryRowContext(ctx, `SELECT state FROM toll_budget_holds WHERE request_id = $1`, r.RequestID).Scan(&state)
		}
		if err != nil {
			return err
		}
		state = Open
		var subjects []string
		for _, c := range r.Checks {
			subjects = append(subjects, c.Subject)
		}
		slices.Sort(subjects)
		for _, subject := range slices.Compact(subjects) {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 7420))`, subject); err != nil {
				return err
			}
		}
		for i, c := range r.Checks {
			ref, err := s.check(ctx, tx, c)
			if err != nil {
				return err
			}
			if refused(ref.Used, r.Estimate, c.Max) {
				ref.Check = i
				refusal = ref
				return errRefused
			}
		}
		if r.Estimate == 0 || len(r.Reserve) == 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO toll_budget_counters AS c (subject, period, bucket, reserved)
SELECT x.s, x.p, x.b, $2 FROM jsonb_to_recordset($1::jsonb) AS x(s text, p text, b timestamptz)
ON CONFLICT (subject, period, bucket) DO UPDATE SET reserved = c.reserved + EXCLUDED.reserved`, reserve, r.Estimate)
		return err
	})
	if refusal != nil {
		return "", refusal, nil
	}
	if err != nil {
		return "", nil, err
	}
	return state, nil, nil
}

func (s *PostgresStore) check(ctx context.Context, tx *sql.Tx, c Check) (*Refusal, error) {
	rows, err := tx.QueryContext(ctx, `SELECT bucket, spent + reserved FROM toll_budget_counters
WHERE subject = $1 AND period = $2 AND bucket BETWEEN $3 AND $4 AND spent + reserved <> 0 ORDER BY bucket`,
		c.Subject, c.Period, c.First, c.Last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ref := &Refusal{}
	for rows.Next() {
		var b Bucket
		if err := rows.Scan(&b.Start, &b.Amount); err != nil {
			return nil, err
		}
		ref.Used += b.Amount
		ref.Buckets = append(ref.Buckets, b)
	}
	return ref, rows.Err()
}

// end ends a hold: an open one gives back its estimate; with charge, the
// actual cost is added to its charge counters.
func (s *PostgresStore) end(ctx context.Context, op, requestID string, to State, actual toll.Amount, at time.Time) (found bool, err error) {
	err = s.tx(ctx, op, func(tx *sql.Tx) error {
		var state State
		var estimate toll.Amount
		var reserve, charge string
		err := tx.QueryRowContext(ctx, `SELECT state, estimate, reserve, charge FROM toll_budget_holds WHERE request_id = $1 FOR UPDATE`, requestID).
			Scan(&state, &estimate, &reserve, &charge)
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
		if state == Open && estimate != 0 {
			if err := giveBack(ctx, tx, reserve, estimate); err != nil {
				return err
			}
		}
		if to == Settled && actual != 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO toll_budget_counters AS c (subject, period, bucket, spent)
SELECT x.s, x.p, x.b, $2 FROM jsonb_to_recordset($1::jsonb) AS x(s text, p text, b timestamptz)
ON CONFLICT (subject, period, bucket) DO UPDATE SET spent = c.spent + EXCLUDED.spent`, charge, actual); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE toll_budget_holds SET state = $2, finished_at = $3 WHERE request_id = $1`, requestID, to, at)
		return err
	})
	return found, err
}

func giveBack(ctx context.Context, tx *sql.Tx, reserve string, estimate toll.Amount) error {
	_, err := tx.ExecContext(ctx, `UPDATE toll_budget_counters AS c SET reserved = c.reserved - $2
FROM jsonb_to_recordset($1::jsonb) AS x(s text, p text, b timestamptz)
WHERE c.subject = x.s AND c.period = x.p AND c.bucket = x.b`, reserve, estimate)
	return err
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
// skipping holds that other transactions have locked.
func (s *PostgresStore) Sweep(ctx context.Context, now, forgetBefore time.Time) (int, error) {
	n := 0
	err := s.tx(ctx, "sweep", func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT request_id, estimate, reserve FROM toll_budget_holds
WHERE state = 'open' AND expires_at < $1 ORDER BY expires_at LIMIT 1000 FOR UPDATE SKIP LOCKED`, now)
		if err != nil {
			return err
		}
		type expired struct {
			id       string
			estimate toll.Amount
			reserve  string
		}
		var list []expired
		for rows.Next() {
			var e expired
			if err := rows.Scan(&e.id, &e.estimate, &e.reserve); err != nil {
				rows.Close()
				return err
			}
			list = append(list, e)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, e := range list {
			if e.estimate != 0 {
				if err := giveBack(ctx, tx, e.reserve, e.estimate); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE toll_budget_holds SET state = 'expired', finished_at = $2 WHERE request_id = $1`, e.id, now); err != nil {
				return err
			}
			n++
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM toll_budget_holds WHERE state <> 'open' AND finished_at < $1`, forgetBefore)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Sum implements [Store.Sum].
func (s *PostgresStore) Sum(ctx context.Context, subject, period string, first, last time.Time) (Spend, error) {
	out := Spend{Subject: subject}
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(sum(spent), 0), COALESCE(sum(reserved), 0) FROM toll_budget_counters
WHERE subject = $1 AND period = $2 AND bucket BETWEEN $3 AND $4`, subject, period, first, last).Scan(&out.Spent, &out.Reserved)
	return out, errs.Wrap(err, "budget: sum")
}

// Report implements [Store.Report].
func (s *PostgresStore) Report(ctx context.Context, period string, first, last time.Time, prefix string) ([]Spend, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT subject, sum(spent), sum(reserved) FROM toll_budget_counters
WHERE period = $1 AND bucket BETWEEN $2 AND $3 AND starts_with(subject, $4) GROUP BY subject ORDER BY subject`, period, first, last, prefix)
	if err != nil {
		return nil, errs.Wrap(err, "budget: report")
	}
	defer rows.Close()
	out := []Spend{}
	for rows.Next() {
		var sp Spend
		if err := rows.Scan(&sp.Subject, &sp.Spent, &sp.Reserved); err != nil {
			return nil, errs.Wrap(err, "budget: report")
		}
		out = append(out, sp)
	}
	return out, errs.Wrap(rows.Err(), "budget: report")
}
