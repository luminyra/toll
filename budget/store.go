package budget

import (
	"context"
	"time"

	"github.com/luminyra/toll"
)

// Counter names one bucket of spending: a subject, a period such as "day"
// or "r18000" (a five-hour rolling window), and the bucket's start.
type Counter struct {
	Subject string
	Period  string
	Bucket  time.Time
}

// Check is one limit a reservation must pass: the spent and reserved
// amounts of the subject's buckets of Period from First to Last, both
// inclusive, plus the estimate, must not exceed Max, and must be below Max
// when the estimate is zero.
type Check struct {
	Subject string
	Period  string
	First   time.Time
	Last    time.Time
	Max     toll.Amount
}

// Reservation is what [Store.Reserve] records.
type Reservation struct {
	RequestID string
	Estimate  toll.Amount
	// Created is when the hold was made and Expires when [Store.Sweep]
	// may release it.
	Created, Expires time.Time
	// Checks are the limits to enforce.
	Checks []Check
	// Reserve are the counters that hold the estimate until settlement.
	Reserve []Counter
	// Charge are the counters that the actual cost is added to.
	Charge []Counter
}

// ReserveResult describes the stored hold, including its original estimate.
type ReserveResult struct {
	State    State
	Estimate toll.Amount
	Created  bool // true only for the call that inserted the hold
}

// Bucket is the amount of one bucket.
type Bucket struct {
	Start  time.Time
	Amount toll.Amount
}

// Refusal reports the first check a reservation failed.
type Refusal struct {
	// Check is the index of the failed check in [Reservation.Checks].
	Check int
	// Used is the spent and reserved amount the check counted.
	Used toll.Amount
	// Buckets are the non-empty buckets the check counted, oldest first.
	Buckets []Bucket
}

// State is the state of a hold in a store.
type State string

// Hold states.
const (
	Open     State = "open"
	Settled  State = "settled"
	Released State = "released"
	Expired  State = "expired" // released by Sweep; it can still be settled
)

// Spend is the spending of one subject.
type Spend struct {
	Subject  string      `json:"subject"`
	Spent    toll.Amount `json:"spent"`
	Reserved toll.Amount `json:"reserved"`
}

// Store keeps spending counters and holds. Each method runs in one
// transaction. Reservations that share a subject must serialize, so that
// two of them cannot both pass a check that only one fits. [PostgresStore]
// is the durable implementation and [MemoryStore] the in-memory one.
type Store interface {
	// Reserve records a hold unless one exists for the request ID. A new
	// hold must pass every check; then the estimate is added to the
	// reserved amount of each Reserve counter. It returns the state of
	// the existing hold, or Open for a new one, and a non-nil Refusal,
	// recording nothing, when a check fails.
	Reserve(ctx context.Context, r Reservation) (ReserveResult, *Refusal, error)

	// Settle ends a hold with its actual cost, added to the spent amount
	// of its Charge counters; an open hold also gives back its estimate.
	// It does nothing for a settled or released hold, and reports whether
	// it found the hold.
	Settle(ctx context.Context, requestID string, actual toll.Amount, at time.Time) (bool, error)

	// Release ends an open hold without a cost, giving back its estimate.
	// It does nothing for a hold that has ended, and reports whether it
	// found the hold.
	Release(ctx context.Context, requestID string, at time.Time) (bool, error)

	// Sweep marks open holds that expired before now as Expired, giving
	// back their estimates, and deletes holds that ended before
	// forgetBefore. It returns the number of holds it expired.
	Sweep(ctx context.Context, now, forgetBefore time.Time) (int, error)

	// Sum returns the spent and reserved amounts of a subject's buckets of
	// a period from first to last, both inclusive.
	Sum(ctx context.Context, subject, period string, first, last time.Time) (Spend, error)

	// Report returns the spent and reserved amounts per subject of the
	// buckets of a period from first to last, both inclusive, for subjects
	// starting with prefix, ordered by subject.
	Report(ctx context.Context, period string, first, last time.Time, prefix string) ([]Spend, error)
}
