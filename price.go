package toll

import (
	"log/slog"
	"maps"
	"slices"

	"github.com/luminyra/errs"
)

// Price is what one model costs: a rate per meter, optionally replaced
// above a usage threshold or for a service tier.
//
// A rate is chosen per meter from the first of these that lists the meter:
// the highest passed tier of the requested [ServiceTier], that service
// tier's Rates, the highest [Tier] whose threshold the usage passes, and
// the base Rates. The service tier's Factor then scales every line.
// A meter with no rate at any step is not charged and is listed in
// [Breakdown.Unpriced].
type Price struct {
	// Rates are the base rates.
	Rates map[Meter]Rate `json:"rates,omitempty"`
	// Tiers replace rates for large requests, such as the long-context
	// prices that apply to a whole request once its prompt passes 200,000
	// tokens.
	Tiers []Tier `json:"tiers,omitempty"`
	// ServiceTiers change the price for a requested processing tier, such
	// as "batch", "flex" or "priority". An empty or unlisted tier uses the
	// base price.
	ServiceTiers map[string]ServiceTier `json:"service_tiers,omitempty"`
}

// Tier replaces rates for requests whose usage passes a threshold.
type Tier struct {
	// On are the meters whose quantities are summed and compared with
	// Above. Nil uses [PromptMeters].
	On []Meter `json:"on,omitempty"`
	// Above is the threshold: the tier applies when the sum exceeds it.
	Above int64 `json:"above"`
	// Rates replace the base rates of the meters they list.
	Rates map[Meter]Rate `json:"rates"`
}

// ServiceTier changes a price for one processing tier.
type ServiceTier struct {
	// Rates replace the rates of the meters they list.
	Rates map[Meter]Rate `json:"rates,omitempty"`
	// Tiers replace rates for large requests in this service tier.
	Tiers []Tier `json:"tiers,omitempty"`
	// Factor scales every line. Zero means [One].
	Factor Factor `json:"factor,omitempty"`
}

// Validate reports negative rates, thresholds and factors.
func (p Price) Validate() error {
	check := func(rates map[Meter]Rate) error {
		for m, r := range rates {
			if r < 0 {
				return errs.Wrap(ErrNegative, "toll: rate", slog.String("meter", string(m)))
			}
		}
		return nil
	}
	if err := check(p.Rates); err != nil {
		return err
	}
	checkTiers := func(tiers []Tier) error {
		for _, t := range tiers {
			if t.Above < 0 {
				return errs.Wrap(ErrNegative, "toll: tier threshold")
			}
			if err := check(t.Rates); err != nil {
				return err
			}
		}
		return nil
	}
	if err := checkTiers(p.Tiers); err != nil {
		return err
	}
	for name, s := range p.ServiceTiers {
		if s.Factor < 0 {
			return errs.Wrap(ErrNegative, "toll: service tier factor", slog.String("tier", name))
		}
		if err := check(s.Rates); err != nil {
			return err
		}
		if err := checkTiers(s.Tiers); err != nil {
			return err
		}
	}
	return nil
}

// highestTier returns the passed tier with the highest threshold, or nil.
func highestTier(tiers []Tier, u Usage) *Tier {
	var best *Tier
	for i := range tiers {
		t := &tiers[i]
		on := t.On
		if on == nil {
			on = PromptMeters
		}
		var sum int64
		for _, m := range on {
			sum += u[m]
		}
		if sum > t.Above && (best == nil || t.Above > best.Above) {
			best = t
		}
	}
	return best
}

// Line is the charge for one meter.
type Line struct {
	Meter    Meter  `json:"meter"`
	Quantity int64  `json:"quantity"`
	Rate     Rate   `json:"rate"`
	Amount   Amount `json:"amount"`
}

// Breakdown itemizes a charge.
type Breakdown struct {
	// Lines are the charges per meter, in a stable order: predefined
	// meters as declared, then others by name. Meters with a zero quantity
	// are left out.
	Lines []Line `json:"lines"`
	// Factor is the factor that scaled every line, [One] when none did.
	Factor Factor `json:"factor"`
	// Total is the sum of the lines.
	Total Amount `json:"total"`
	// Unpriced lists the meters that had a quantity but no rate.
	Unpriced []Meter `json:"unpriced,omitempty"`
}

// Charge prices usage at p for a service tier, which may be empty.
//
// Each line is quantity × rate × factor, rounded half up to a whole
// nano-dollar, and the total is the sum of the rounded lines. Amounts are
// never negative: a negative quantity is an error. When ReasoningTokens has
// a rate, that many of the OutputTokens are charged at it and the rest at
// the output rate; without one, ReasoningTokens only describes the output
// and is not charged.
func (p Price) Charge(u Usage, serviceTier string) (Breakdown, error) {
	return p.charge(u, serviceTier, One)
}

func (p Price) charge(u Usage, serviceTier string, extra Factor) (Breakdown, error) {
	if err := p.Validate(); err != nil {
		return Breakdown{}, err
	}
	for m, q := range u {
		if q < 0 {
			return Breakdown{}, errs.Wrap(ErrNegative, "toll: quantity", slog.String("meter", string(m)))
		}
	}
	tier := highestTier(p.Tiers, u)
	st := p.ServiceTiers[serviceTier]
	stTier := highestTier(st.Tiers, u)
	rate := func(m Meter) (Rate, bool) {
		if stTier != nil {
			if r, ok := stTier.Rates[m]; ok {
				return r, true
			}
		}
		if r, ok := st.Rates[m]; ok {
			return r, true
		}
		if tier != nil {
			if r, ok := tier.Rates[m]; ok {
				return r, true
			}
		}
		r, ok := p.Rates[m]
		return r, ok
	}
	factor, err := st.Factor.orOne().mul(extra.orOne())
	if err != nil {
		return Breakdown{}, err
	}
	b := Breakdown{Factor: factor}
	reasoningRate, chargeReasoning := rate(ReasoningTokens)
	for _, m := range u.sortedMeters() {
		q := u[m]
		switch {
		case m == ReasoningTokens && !chargeReasoning:
			continue
		case m == ReasoningTokens:
			q = min(q, u[OutputTokens])
		case m == OutputTokens && chargeReasoning:
			q -= min(u[ReasoningTokens], q)
		}
		if q == 0 {
			continue
		}
		r, ok := rate(m)
		if m == ReasoningTokens {
			r = reasoningRate
		}
		if !ok {
			b.Unpriced = append(b.Unpriced, m)
			continue
		}
		amount, err := mulDivRound(q, int64(r), int64(factor), 1000*int64(One))
		if err != nil {
			return Breakdown{}, errs.Wrap(err, "toll: charge", slog.String("meter", string(m)))
		}
		if b.Total > Amount(1<<63-1)-Amount(amount) {
			return Breakdown{}, errs.Wrap(ErrOverflow, "toll: charge total")
		}
		b.Total += Amount(amount)
		b.Lines = append(b.Lines, Line{Meter: m, Quantity: q, Rate: r, Amount: Amount(amount)})
	}
	return b, nil
}

// clone returns a deep copy of p.
func (p Price) clone() Price {
	c := Price{Rates: maps.Clone(p.Rates), Tiers: cloneTiers(p.Tiers)}
	if p.ServiceTiers != nil {
		c.ServiceTiers = make(map[string]ServiceTier, len(p.ServiceTiers))
		for k, s := range p.ServiceTiers {
			c.ServiceTiers[k] = ServiceTier{Rates: maps.Clone(s.Rates), Tiers: cloneTiers(s.Tiers), Factor: s.Factor}
		}
	}
	return c
}

func cloneTiers(tiers []Tier) []Tier {
	c := slices.Clone(tiers)
	for i := range c {
		c[i].On = slices.Clone(c[i].On)
		c[i].Rates = maps.Clone(c[i].Rates)
	}
	return c
}
