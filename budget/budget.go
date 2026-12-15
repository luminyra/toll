package budget

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/luminyra/errs"
	"github.com/luminyra/toll"
)

// Errors returned by this package. Compare them with [errors.Is].
var (
	// ErrExceeded reports a reservation that a limit refused. The returned
	// error is an [*Exceeded] with the details.
	ErrExceeded = errs.Sentinel("budget: limit exceeded")

	// ErrInvalid reports an argument the tracker cannot accept, such as a
	// negative amount, an empty subject or request ID, or a zero window.
	ErrInvalid = errs.Sentinel("budget: invalid argument")

	// ErrUnknownHold reports a settlement or release of a request with no
	// hold, for example one forgotten after its retention.
	ErrUnknownHold = errs.Sentinel("budget: no hold for request")
)

// Limit caps a subject's spending over a window.
type Limit struct {
	Window Window      `json:"window"`
	Max    toll.Amount `json:"max"`
}

// Budget names a subject a request is charged to, such as "key:123",
// "member:ada" or "project:x", and the limits that apply to it. A subject
// with no limits is still charged, so that it appears in reports.
type Budget struct {
	Subject string  `json:"subject"`
	Limits  []Limit `json:"limits,omitempty"`
}

// Exceeded is the error for a refused reservation. It matches
// [ErrExceeded].
type Exceeded struct {
	Subject string
	Limit   Limit
	// Used is what the window had spent and reserved.
	Used toll.Amount
	// Estimate is what the request asked to reserve.
	Estimate toll.Amount
	// ResetsAt is when enough of the window's spending will have left it
	// for the request to fit, for a Retry-After header; zero when the
	// estimate alone exceeds the limit. Requests in flight that end
	// sooner can free room earlier.
	ResetsAt time.Time
}

// Error describes the refusal.
func (e *Exceeded) Error() string {
	return fmt.Sprintf("budget: %s would exceed its %s limit of %s (used %s, requested %s)",
		e.Subject, e.Limit.Window, e.Limit.Max, e.Used, e.Estimate)
}

// Is makes the error match [ErrExceeded].
func (e *Exceeded) Is(target error) bool { return target == ErrExceeded }

// RetryAfter returns how long after now the request may fit, at least one
// second, or zero when ResetsAt is zero.
func (e *Exceeded) RetryAfter(now time.Time) time.Duration {
	if e.ResetsAt.IsZero() {
		return 0
	}
	return max(e.ResetsAt.Sub(now).Round(time.Second), time.Second)
}

// Config configures a [Tracker]. The zero value uses the defaults.
type Config struct {
	// Location is the time zone of calendar windows. Nil means UTC.
	Location *time.Location
	// HoldTTL is how long a hold may stay open before the sweep releases
	// it. A hold released this way can still be settled. Zero means 30
	// minutes.
	HoldTTL time.Duration
	// Retention is how long ended holds are kept, so that a repeated
	// settlement or reservation of the same request is recognized. Zero
	// means 24 hours.
	Retention time.Duration
	// SweepInterval is how often the tracker sweeps holds in the
	// background. Zero means one minute; a negative value disables it.
	SweepInterval time.Duration
	// Logger receives sweep failures. Nil uses slog.Default.
	Logger *slog.Logger
}

// Tracker enforces spending limits. It is safe for concurrent use, and
// trackers in several processes may share a store.
type Tracker struct {
	store Store
	cfg   Config
	loc   *time.Location
	log   *slog.Logger
	now   func() time.Time

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// New returns a tracker over store and starts its background sweep. Call
// [Tracker.Close] to stop it.
func New(store Store, cfg Config) (*Tracker, error) {
	return newTracker(store, cfg, time.Now)
}

func newTracker(store Store, cfg Config, now func() time.Time) (*Tracker, error) {
	if store == nil {
		return nil, errs.Wrap(ErrInvalid, "budget: nil store")
	}
	if cfg.HoldTTL <= 0 {
		cfg.HoldTTL = 30 * time.Minute
	}
	if cfg.Retention <= 0 {
		cfg.Retention = 24 * time.Hour
	}
	if cfg.SweepInterval == 0 {
		cfg.SweepInterval = time.Minute
	}
	t := &Tracker{store: store, cfg: cfg, loc: cfg.Location, log: cfg.Logger, now: now, stop: make(chan struct{}), done: make(chan struct{})}
	if t.loc == nil {
		t.loc = time.UTC
	}
	if t.log == nil {
		t.log = slog.Default()
	}
	go t.run()
	return t, nil
}

// Close stops the background sweep.
func (t *Tracker) Close() error {
	t.closeOnce.Do(func() { close(t.stop) })
	<-t.done
	return nil
}

func (t *Tracker) run() {
	defer close(t.done)
	if t.cfg.SweepInterval < 0 {
		<-t.stop
		return
	}
	tick := time.NewTicker(t.cfg.SweepInterval)
	defer tick.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(context.Background(), t.cfg.SweepInterval)
			if _, err := t.Sweep(ctx); err != nil {
				t.log.Warn("budget: sweep holds", slog.Any("error", err))
			}
			cancel()
		}
	}
}

// Hold is the estimate of one request, reserved against its budgets.
// Settle it with what the request cost, or Release it.
type Hold struct {
	Created   bool // whether this call inserted the hold
	t         *Tracker
	requestID string
	estimate  toll.Amount
	state     State
}

// RequestID returns the request the hold is for.
func (h *Hold) RequestID() string { return h.requestID }

// Estimate returns the reserved amount.
func (h *Hold) Estimate() toll.Amount { return h.estimate }

// State returns the hold's state when it was reserved: Open for a new
// hold, or the state of the hold that already existed for the request.
func (h *Hold) State() State { return h.state }

// Settle records the request's actual cost. See [Tracker.Settle].
func (h *Hold) Settle(ctx context.Context, actual toll.Amount) error {
	return h.t.Settle(ctx, h.requestID, actual)
}

// Release ends the hold without a cost. See [Tracker.Release].
func (h *Hold) Release(ctx context.Context) error { return h.t.Release(ctx, h.requestID) }

// Reserve reserves estimate against every budget at once: each limit must
// have room for it, or nothing is reserved and Reserve returns an
// [*Exceeded] for the first limit that refused, matching [ErrExceeded].
// A limit that is already used up refuses even a zero estimate. Reserving
// a request that already has a hold returns that hold unchanged.
//
// The request is charged to the buckets current at the time of the
// reservation, whenever it settles.
func (t *Tracker) Reserve(ctx context.Context, requestID string, budgets []Budget, estimate toll.Amount) (*Hold, error) {
	r, err := t.reservation(requestID, budgets, estimate)
	if err != nil {
		return nil, err
	}
	result, refusal, err := t.store.Reserve(ctx, r)
	if err != nil {
		return nil, errs.Wrap(err, "budget: reserve", slog.String("request_id", requestID))
	}
	if refusal != nil {
		return nil, t.exceeded(r, budgets, refusal, estimate)
	}
	return &Hold{t: t, requestID: requestID, estimate: result.Estimate, state: result.State, Created: result.Created}, nil
}

type limitRef struct {
	subject string
	limit   Limit
}

func (t *Tracker) reservation(requestID string, budgets []Budget, estimate toll.Amount) (Reservation, error) {
	if requestID == "" || estimate < 0 || len(budgets) == 0 {
		return Reservation{}, errs.Wrap(ErrInvalid, "budget: reserve", slog.String("request_id", requestID))
	}
	now := t.now()
	r := Reservation{RequestID: requestID, Estimate: estimate, Created: now, Expires: now.Add(t.cfg.HoldTTL)}
	seen := map[string]bool{}
	reserved := map[Counter]bool{}
	for _, b := range budgets {
		if b.Subject == "" || seen[b.Subject] {
			return Reservation{}, errs.Wrap(ErrInvalid, "budget: empty or repeated subject", slog.String("subject", b.Subject))
		}
		seen[b.Subject] = true
		r.Charge = append(r.Charge, Counter{Subject: b.Subject, Period: hourly, Bucket: now.Truncate(time.Hour)})
		for _, l := range b.Limits {
			if err := l.Window.validate(); err != nil {
				return Reservation{}, err
			}
			if l.Max < 0 {
				return Reservation{}, errs.Wrap(ErrInvalid, "budget: negative limit", slog.String("subject", b.Subject))
			}
			first, last, _ := l.Window.span(now, t.loc)
			p := l.Window.period()
			r.Checks = append(r.Checks, Check{Subject: b.Subject, Period: p, First: first, Last: last, Max: l.Max})
			c := Counter{Subject: b.Subject, Period: p, Bucket: last}
			if !reserved[c] {
				reserved[c] = true
				r.Reserve = append(r.Reserve, c)
				r.Charge = append(r.Charge, c)
			}
		}
	}
	return r, nil
}

func (t *Tracker) exceeded(r Reservation, budgets []Budget, refusal *Refusal, estimate toll.Amount) error {
	var refs []limitRef
	for _, b := range budgets {
		for _, l := range b.Limits {
			refs = append(refs, limitRef{b.Subject, l})
		}
	}
	if refusal.Check < 0 || refusal.Check >= len(refs) {
		return errs.Wrap(ErrExceeded, "", slog.String("request_id", r.RequestID))
	}
	ref := refs[refusal.Check]
	e := &Exceeded{Subject: ref.subject, Limit: ref.limit, Used: refusal.Used, Estimate: estimate}
	fits := func(used toll.Amount) bool {
		return used+estimate <= ref.limit.Max && (estimate > 0 || used < ref.limit.Max)
	}
	// The request fits once the oldest buckets have left enough room.
	left := refusal.Used
	buckets := slices.Clone(refusal.Buckets)
	slices.SortFunc(buckets, func(a, b Bucket) int { return a.Start.Compare(b.Start) })
	for _, b := range buckets {
		left -= b.Amount
		if fits(left) {
			e.ResetsAt = ref.limit.Window.expiry(b.Start, t.loc)
			break
		}
	}
	return e
}

// Settle records the request's actual cost against its budgets and ends
// its hold. It never fails for exceeding a limit: a cost above the
// estimate is recorded in full and refuses later reservations until it
// leaves the window. Settling a hold that the sweep released still
// records the cost; settling again, or after Release, does nothing. It
// fails with [ErrUnknownHold] when the store has no hold for the request.
func (t *Tracker) Settle(ctx context.Context, requestID string, actual toll.Amount) error {
	if requestID == "" || actual < 0 {
		return errs.Wrap(ErrInvalid, "budget: settle", slog.String("request_id", requestID))
	}
	found, err := t.store.Settle(ctx, requestID, actual, t.now())
	if err != nil {
		return errs.Wrap(err, "budget: settle", slog.String("request_id", requestID))
	}
	if !found {
		return errs.Wrap(ErrUnknownHold, "", slog.String("request_id", requestID))
	}
	return nil
}

// Release ends the request's hold without a cost. Releasing a hold that
// has ended does nothing. It fails with [ErrUnknownHold] when the store
// has no hold for the request.
func (t *Tracker) Release(ctx context.Context, requestID string) error {
	if requestID == "" {
		return errs.Wrap(ErrInvalid, "budget: release")
	}
	found, err := t.store.Release(ctx, requestID, t.now())
	if err != nil {
		return errs.Wrap(err, "budget: release", slog.String("request_id", requestID))
	}
	if !found {
		return errs.Wrap(ErrUnknownHold, "", slog.String("request_id", requestID))
	}
	return nil
}

// Sweep releases holds open longer than HoldTTL and forgets holds that
// ended more than Retention ago. It returns the number of holds released.
// The tracker sweeps in the background every SweepInterval.
func (t *Tracker) Sweep(ctx context.Context) (int, error) {
	now := t.now()
	n, err := t.store.Sweep(ctx, now, now.Add(-t.cfg.Retention))
	return n, errs.Wrap(err, "budget: sweep")
}

// Spent returns what the subject spent and has reserved in the window as
// it stands now.
func (t *Tracker) Spent(ctx context.Context, subject string, w Window) (Spend, error) {
	if err := w.validate(); err != nil {
		return Spend{}, err
	}
	first, last, _ := w.span(t.now(), t.loc)
	s, err := t.store.Sum(ctx, subject, w.period(), first, last)
	s.Subject = subject
	return s, errs.Wrap(err, "budget: spent", slog.String("subject", subject))
}

// Report returns the spending per subject from the hourly series between
// from and to, for subjects starting with prefix, ordered by subject. It
// counts every hour that overlaps [from, to), so a range that starts or
// ends inside an hour includes all of that hour.
func (t *Tracker) Report(ctx context.Context, from, to time.Time, prefix string) ([]Spend, error) {
	first, last := from.Truncate(time.Hour), to.Add(-time.Nanosecond).Truncate(time.Hour)
	if last.Before(first) {
		return nil, nil
	}
	out, err := t.store.Report(ctx, hourly, first, last, prefix)
	return out, errs.Wrap(err, "budget: report")
}
