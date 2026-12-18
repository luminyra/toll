package toll

import (
	"log/slog"
	"slices"
	"time"

	"github.com/luminyra/errs"
)

// Pricing turns usage into what a request costs you and what you charge
// for it. Build a new Pricing to change its settings; its catalogs can
// change in place with [Catalog.Replace]. It is safe for concurrent use.
type Pricing struct {
	// Cost holds what the upstream provider charges you. Nil leaves
	// [Quote.Cost] unset.
	Cost *Catalog
	// Sale holds your list prices. A model it lacks, or a nil Sale, is
	// sold at its Cost price times Markup.
	Sale *Catalog
	// Markup scales cost prices into sale prices. Zero means [One].
	Markup Factor
	// Groups scale sale prices per customer group, such as a discount
	// for "enterprise". An unlisted group uses [One].
	Groups map[string]Factor
	// Windows scale sale prices by the time of day, such as off-peak
	// discounts. The first window containing the request's time applies.
	Windows []Window
	// Location is the time zone of Windows. Nil means UTC.
	Location *time.Location
}

// Window is a daily period with its own sale factor.
type Window struct {
	// Days are the weekdays it applies on. Empty means every day.
	Days []time.Weekday `json:"days,omitempty"`
	// Start and End are offsets from midnight. A window whose End is not
	// after its Start runs past midnight into the next day, which counts
	// for Days as the day it started.
	Start time.Duration `json:"start"`
	End   time.Duration `json:"end"`
	// Factor scales the sale price. Zero means [One].
	Factor Factor `json:"factor"`
}

// Query describes a request to price.
type Query struct {
	Model       string
	Usage       Usage
	ServiceTier string
	Group       string
	// At is when the request ran, which selects prices and windows. Zero
	// means now.
	At time.Time
}

// Quote is the price of a request.
type Quote struct {
	// Cost is what the provider charges, nil when the Cost catalog has no
	// price for the model.
	Cost *Breakdown `json:"cost,omitempty"`
	// Sale is what the customer pays.
	Sale Breakdown `json:"sale"`
}

// Margin returns the sale total minus the cost total, and false when the
// cost is unknown.
func (q Quote) Margin() (Amount, bool) {
	if q.Cost == nil {
		return 0, false
	}
	return q.Sale.Total - q.Cost.Total, true
}

// Quote prices a request. The sale price is the Sale catalog's price, or
// the Cost price times Markup, times the group's factor and the window's
// factor; the factors combine into one, rounded to a millionth, that
// scales each line. It fails with [ErrUnknownModel] when neither catalog
// prices the model, and with [ErrNegative] when a factor it applies is
// negative.
func (p *Pricing) Quote(q Query) (Quote, error) {
	at := q.At
	if at.IsZero() {
		at = time.Now()
	}
	var out Quote
	var cost Price
	var hasCost bool
	if p.Cost != nil {
		cost, hasCost = p.Cost.Lookup(q.Model, at)
	}
	if hasCost {
		b, err := cost.Charge(q.Usage, q.ServiceTier)
		if err != nil {
			return Quote{}, err
		}
		out.Cost = &b
	}
	group, window := p.Groups[q.Group], p.window(at)
	if group < 0 {
		return Quote{}, errs.Wrap(ErrNegative, "toll: group factor", slog.String("group", q.Group))
	}
	if window < 0 {
		return Quote{}, errs.Wrap(ErrNegative, "toll: window factor")
	}
	factor, err := group.orOne().mul(window)
	if err != nil {
		return Quote{}, err
	}
	sale, ok := Price{}, false
	if p.Sale != nil {
		sale, ok = p.Sale.Lookup(q.Model, at)
	}
	if !ok {
		if !hasCost {
			return Quote{}, errs.Wrap(ErrUnknownModel, "", slog.String("model", q.Model))
		}
		if p.Markup < 0 {
			return Quote{}, errs.Wrap(ErrNegative, "toll: markup")
		}
		sale = cost
		if factor, err = factor.mul(p.Markup.orOne()); err != nil {
			return Quote{}, err
		}
	}
	out.Sale, err = sale.charge(q.Usage, q.ServiceTier, factor)
	if err != nil {
		return Quote{}, err
	}
	return out, nil
}

func (p *Pricing) window(at time.Time) Factor {
	loc := p.Location
	if loc == nil {
		loc = time.UTC
	}
	at = at.In(loc)
	// The wall clock, not the time elapsed since midnight, which differs
	// on days the clocks change.
	h, m, s := at.Clock()
	offset := time.Duration(h)*time.Hour + time.Duration(m)*time.Minute +
		time.Duration(s)*time.Second + time.Duration(at.Nanosecond())
	for _, w := range p.Windows {
		if w.End > w.Start {
			if offset >= w.Start && offset < w.End && onDay(w.Days, at.Weekday()) {
				return w.Factor.orOne()
			}
			continue
		}
		// Past midnight: the late part belongs to today, the early part
		// to the window that started yesterday.
		if offset >= w.Start && onDay(w.Days, at.Weekday()) ||
			offset < w.End && onDay(w.Days, (at.Weekday()+6)%7) {
			return w.Factor.orOne()
		}
	}
	return One
}

func onDay(days []time.Weekday, d time.Weekday) bool {
	return len(days) == 0 || slices.Contains(days, d)
}
