package budget_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/luminyra/toll"
	"github.com/luminyra/toll/budget"
)

func Example() {
	ctx := context.Background()
	// Use a budget.PostgresStore to share limits between gateway processes.
	tracker, err := budget.New(&budget.MemoryStore{}, budget.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer tracker.Close()

	budgets := []budget.Budget{
		{Subject: "key:42", Limits: []budget.Limit{{Window: budget.Rolling(5 * time.Hour), Max: 2 * toll.Dollar}}},
		{Subject: "member:ada", Limits: []budget.Limit{{Window: budget.Month, Max: 100 * toll.Dollar}}},
		{Subject: "project:search"}, // no limit, but counted for reports
	}
	for i, estimate := range []toll.Amount{150 * toll.Cent, 100 * toll.Cent} {
		hold, err := tracker.Reserve(ctx, fmt.Sprintf("req-%d", i), budgets, estimate)
		if exceeded, ok := errors.AsType[*budget.Exceeded](err); ok {
			fmt.Printf("429: %s used %s of its %s limit\n", exceeded.Subject, exceeded.Used, exceeded.Limit.Window)
			continue
		}
		if err != nil {
			log.Fatal(err)
		}
		// ... call the upstream, price its usage with toll ...
		if err := hold.Settle(ctx, 120*toll.Cent); err != nil {
			log.Fatal(err)
		}
	}
	spent, _ := tracker.Spent(ctx, "member:ada", budget.Month)
	fmt.Println("member:ada spent", spent.Spent)
	// Output:
	// 429: key:42 used 1.20 of its 5h0m0s limit
	// member:ada spent 1.20
}

// A hook sees each statement of the store, for tracing or metrics. With cask
// and obs/otelcask, convert the statement to a cask.Statement and pass it to
// the hook that traces the rest of your queries.
func ExamplePostgresStore_WithHook() {
	var db *sql.DB // opened with a PostgreSQL driver, such as pgx
	store, err := budget.NewPostgresStore(db)
	if err != nil {
		log.Fatal(err)
	}
	store = store.WithHook(func(ctx context.Context, s budget.SQLStatement) (context.Context, func(error)) {
		start := time.Now()
		return ctx, func(err error) {
			log.Printf("%s %s %s: %v in %s", s.Op, s.Table, s.SQL, err, time.Since(start))
		}
	})
	tracker, err := budget.New(store, budget.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer tracker.Close()
}
