package integration

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/toll"
	"github.com/luminyra/toll/budget"
)

// BenchmarkPostgresReserve reserves and settles from 32 goroutines for three
// subjects with two limits each. In "shared" every request has the project
// in common, so its lock serializes them; in "separate" none has.
func BenchmarkPostgresReserve(b *testing.B) {
	for _, shared := range []bool{true, false} {
		name := "separate"
		if shared {
			name = "shared"
		}
		b.Run(name, func(b *testing.B) {
			tracker, err := budget.New(open(b), budget.Config{SweepInterval: -1})
			if err != nil {
				b.Fatal(err)
			}
			defer tracker.Close()
			limits := []budget.Limit{{Window: budget.Rolling(5 * time.Hour), Max: 1000000 * toll.Dollar}, {Window: budget.Month, Max: 1000000 * toll.Dollar}}
			run := fmt.Sprint(time.Now().UnixNano())
			var workers atomic.Int64
			b.SetParallelism(32) // with -cpu 1, 32 goroutines
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				w := fmt.Sprint(run, "-", workers.Add(1))
				project := "project:" + w
				if shared {
					project = "project:" + run
				}
				budgets := []budget.Budget{{Subject: "key:" + w, Limits: limits}, {Subject: "member:" + w, Limits: limits}, {Subject: project, Limits: limits}}
				for i := 0; pb.Next(); i++ {
					hold, err := tracker.Reserve(b.Context(), fmt.Sprint(w, "-", i), budgets, toll.Dollar/100)
					if err != nil {
						b.Error(err)
						return
					}
					if err := hold.Settle(b.Context(), toll.Dollar/200); err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
		})
	}
}
