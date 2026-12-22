// Package integration runs budget.PostgresStore against a real PostgreSQL
// server. It is a separate module so that the driver stays out of toll's
// dependencies; run it with make integration.
package integration

import (
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/luminyra/toll/budget"
	"github.com/luminyra/toll/internal/budgettest"
)

func open(t testing.TB) *budget.PostgresStore {
	t.Helper()
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN is not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxIdleConns(32)
	t.Cleanup(func() { db.Close() })
	s, err := budget.NewPostgresStore(db)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if err := s.CreateTables(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestPostgresContract(t *testing.T) {
	budgettest.Run(t, open(t))
}

func TestPostgresTrackers(t *testing.T) {
	budgettest.RunTrackers(t, open(t))
}
