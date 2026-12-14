package budget_test

import (
	"context"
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
		var exceeded *budget.Exceeded
		if errors.As(err, &exceeded) {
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
