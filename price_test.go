package toll_test

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/luminyra/toll"
)

func TestAmountText(t *testing.T) {
	for in, want := range map[string]toll.Amount{
		"1.5": 1_500_000_000, "-0.03": -30_000_000, "0.000000001": 1, "12": 12 * toll.Dollar,
	} {
		got, err := toll.ParseAmount(in)
		if err != nil || got != want {
			t.Errorf("ParseAmount(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := toll.ParseAmount("0.0000000001"); !errors.Is(err, toll.ErrPrecision) {
		t.Errorf("err = %v", err)
	}
	if _, err := toll.ParseAmount("x"); !errors.Is(err, toll.ErrSyntax) {
		t.Errorf("err = %v", err)
	}
	if s := (toll.Dollar + 50*toll.Cent).String(); s != "1.50" {
		t.Errorf("String = %q", s)
	}
	var v struct {
		A toll.Amount
		R toll.Rate
		F toll.Factor
	}
	if err := json.Unmarshal([]byte(`{"A":"2.25","R":"0.075","F":"1.5"}`), &v); err != nil {
		t.Fatal(err)
	}
	if v.A != 2_250_000_000 || v.R != 75_000 || v.F != 1_500_000 {
		t.Fatalf("decoded %+v", v)
	}
	out, _ := json.Marshal(v)
	if string(out) != `{"A":"2.25","R":"0.075","F":"1.5"}` {
		t.Fatalf("encoded %s", out)
	}
	for _, bad := range []string{`{"A":"x"}`, `{"R":"x"}`, `{"F":"x"}`} {
		if err := json.Unmarshal([]byte(bad), &v); err == nil {
			t.Errorf("%s decoded", bad)
		}
	}
	if r, err := toll.ParseRate("3"); err != nil || r != 3*toll.DollarPerMillion {
		t.Errorf("ParseRate = %v, %v", r, err)
	}
	if f, err := toll.ParseFactor("0.5"); err != nil || f != toll.One/2 {
		t.Errorf("ParseFactor = %v, %v", f, err)
	}
	if toll.PerUnit(4*toll.Cent) != 40_000_000_000 {
		t.Errorf("PerUnit = %v", toll.PerUnit(4*toll.Cent))
	}
	// PerUnit saturates instead of wrapping around.
	if r := toll.PerUnit(toll.Amount(1 << 62)); r != toll.Rate(1<<63-1) {
		t.Errorf("PerUnit overflow = %d", r)
	}
	if r := toll.PerUnit(toll.Amount(-1 << 62)); r != toll.Rate(-1<<63) {
		t.Errorf("PerUnit negative overflow = %d", r)
	}
}

func sonnet() toll.Price {
	return toll.Price{
		Rates: map[toll.Meter]toll.Rate{
			toll.InputTokens:        3 * toll.DollarPerMillion,
			toll.CacheReadTokens:    300_000,
			toll.CacheWrite5mTokens: 3_750_000,
			toll.OutputTokens:       15 * toll.DollarPerMillion,
		},
		Tiers: []toll.Tier{{Above: 200_000, Rates: map[toll.Meter]toll.Rate{
			toll.InputTokens:  6 * toll.DollarPerMillion,
			toll.OutputTokens: 22_500_000,
		}}},
		ServiceTiers: map[string]toll.ServiceTier{
			"batch":    {Factor: toll.One / 2},
			"priority": {Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 5 * toll.DollarPerMillion}, Tiers: []toll.Tier{{Above: 200_000, Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 10 * toll.DollarPerMillion}}}},
		},
	}
}

func TestChargeBase(t *testing.T) {
	b, err := sonnet().Charge(toll.Usage{
		toll.InputTokens: 1000, toll.CacheReadTokens: 10_000, toll.OutputTokens: 500, toll.Images: 2, toll.CacheWrite1hTokens: 0,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []toll.Line{
		{Meter: toll.InputTokens, Quantity: 1000, Rate: 3_000_000, Amount: 3_000_000},
		{Meter: toll.CacheReadTokens, Quantity: 10_000, Rate: 300_000, Amount: 3_000_000},
		{Meter: toll.OutputTokens, Quantity: 500, Rate: 15_000_000, Amount: 7_500_000},
	}
	if !slices.Equal(b.Lines, want) || b.Total != 13_500_000 || b.Factor != toll.One {
		t.Fatalf("breakdown %+v", b)
	}
	if !slices.Equal(b.Unpriced, []toll.Meter{toll.Images}) {
		t.Fatalf("unpriced %v", b.Unpriced)
	}
}

func TestChargeTierAndServiceTier(t *testing.T) {
	long := toll.Usage{toll.InputTokens: 150_000, toll.CacheReadTokens: 60_000, toll.OutputTokens: 1000}
	b, err := sonnet().Charge(long, "")
	if err != nil {
		t.Fatal(err)
	}
	// Input 150k at $6/M, cache reads keep the base rate, output at $22.5/M.
	if b.Total != 900_000_000+18_000_000+22_500_000 {
		t.Fatalf("long total %v: %+v", b.Total, b.Lines)
	}
	b, _ = sonnet().Charge(long, "batch")
	if b.Factor != toll.One/2 || b.Total != (900_000_000+18_000_000+22_500_000)/2 {
		t.Fatalf("batch %+v", b)
	}
	b, _ = sonnet().Charge(long, "priority")
	if b.Lines[0].Rate != 10*toll.DollarPerMillion {
		t.Fatalf("priority long input rate %v", b.Lines[0].Rate)
	}
	b, _ = sonnet().Charge(toll.Usage{toll.InputTokens: 10}, "priority")
	if b.Lines[0].Rate != 5*toll.DollarPerMillion {
		t.Fatalf("priority input rate %v", b.Lines[0].Rate)
	}
	b, _ = sonnet().Charge(toll.Usage{toll.InputTokens: 10}, "unknown")
	if b.Lines[0].Rate != 3*toll.DollarPerMillion || b.Factor != toll.One {
		t.Fatalf("unknown tier %+v", b)
	}
	// A tier on explicit meters, and the highest passed tier wins.
	p := toll.Price{
		Rates: map[toll.Meter]toll.Rate{toll.Requests: 1},
		Tiers: []toll.Tier{
			{On: []toll.Meter{toll.Requests}, Above: 10, Rates: map[toll.Meter]toll.Rate{toll.Requests: 2}},
			{On: []toll.Meter{toll.Requests}, Above: 100, Rates: map[toll.Meter]toll.Rate{toll.Requests: 3}},
			{On: []toll.Meter{toll.Requests}, Above: 50, Rates: map[toll.Meter]toll.Rate{toll.Requests: 4}},
		},
	}
	b, _ = p.Charge(toll.Usage{toll.Requests: 101}, "")
	if b.Lines[0].Rate != 3 {
		t.Fatalf("highest tier rate %v", b.Lines[0].Rate)
	}
}

func TestChargeReasoning(t *testing.T) {
	p := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.OutputTokens: 10 * toll.DollarPerMillion}}
	u := toll.Usage{toll.OutputTokens: 1000, toll.ReasoningTokens: 400}
	b, _ := p.Charge(u, "")
	if len(b.Lines) != 1 || b.Lines[0].Quantity != 1000 || len(b.Unpriced) != 0 {
		t.Fatalf("without reasoning rate %+v", b)
	}
	p.Rates[toll.ReasoningTokens] = 20 * toll.DollarPerMillion
	b, _ = p.Charge(u, "")
	if len(b.Lines) != 2 || b.Lines[0].Quantity != 600 || b.Lines[1].Quantity != 400 || b.Total != 6_000_000+8_000_000 {
		t.Fatalf("with reasoning rate %+v", b)
	}
	b, _ = p.Charge(toll.Usage{toll.OutputTokens: 100, toll.ReasoningTokens: 400}, "")
	if len(b.Lines) != 1 || b.Lines[0].Meter != toll.ReasoningTokens || b.Lines[0].Quantity != 100 {
		t.Fatalf("reasoning above output %+v", b)
	}
}

func TestChargeRounding(t *testing.T) {
	p := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 75_000, "custom": 1499, "zero": 0}}
	b, err := p.Charge(toll.Usage{toll.InputTokens: 1, "custom": 1, "zero": 5}, "")
	if err != nil {
		t.Fatal(err)
	}
	// 1 × 0.075 $/M = 75 nano; 1 × 1499 µ$/M = 1.499 nano rounds to 1; zero rate stays a line.
	if b.Total != 76 || len(b.Lines) != 3 || b.Lines[1].Meter != "custom" || b.Lines[2].Amount != 0 {
		t.Fatalf("breakdown %+v", b)
	}
	b, _ = toll.Price{Rates: map[toll.Meter]toll.Rate{"x": 500}}.Charge(toll.Usage{"x": 1}, "")
	if b.Total != 1 {
		t.Fatalf("half rounds up: %v", b.Total)
	}
}

func TestChargeErrors(t *testing.T) {
	p := sonnet()
	if _, err := p.Charge(toll.Usage{toll.InputTokens: -1}, ""); !errors.Is(err, toll.ErrNegative) {
		t.Errorf("negative quantity err = %v", err)
	}
	big := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputTokens: math.MaxInt64}}
	if _, err := big.Charge(toll.Usage{toll.InputTokens: math.MaxInt64}, ""); !errors.Is(err, toll.ErrOverflow) {
		t.Errorf("overflow err = %v", err)
	}
	two := toll.Price{Rates: map[toll.Meter]toll.Rate{"a": math.MaxInt64, "b": math.MaxInt64}}
	if _, err := two.Charge(toll.Usage{"a": 1000, "b": 1000}, ""); !errors.Is(err, toll.ErrOverflow) {
		t.Errorf("total overflow err = %v", err)
	}
	huge := toll.Price{ServiceTiers: map[string]toll.ServiceTier{"x": {Factor: math.MaxInt64}}, Rates: map[toll.Meter]toll.Rate{"a": 1}}
	if _, err := (&toll.Pricing{Cost: mustCatalog(t, toll.Entry{Model: "m", Price: huge}), Markup: math.MaxInt64}).Quote(toll.Query{Model: "m", ServiceTier: "x"}); !errors.Is(err, toll.ErrOverflow) {
		t.Errorf("factor overflow err = %v", err)
	}
	for _, bad := range []toll.Price{
		{Rates: map[toll.Meter]toll.Rate{"a": -1}},
		{Tiers: []toll.Tier{{Above: -1}}},
		{Tiers: []toll.Tier{{Rates: map[toll.Meter]toll.Rate{"a": -1}}}},
		{ServiceTiers: map[string]toll.ServiceTier{"x": {Factor: -1}}},
		{ServiceTiers: map[string]toll.ServiceTier{"x": {Rates: map[toll.Meter]toll.Rate{"a": -1}}}},
		{ServiceTiers: map[string]toll.ServiceTier{"x": {Tiers: []toll.Tier{{Above: -1}}}}},
	} {
		if _, err := bad.Charge(nil, ""); !errors.Is(err, toll.ErrNegative) {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
}

func mustCatalog(t *testing.T, entries ...toll.Entry) *toll.Catalog {
	t.Helper()
	c, err := toll.NewCatalog(entries)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func flat(r toll.Rate) toll.Price {
	return toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputTokens: r}}
}

func rateOf(t *testing.T, c *toll.Catalog, model string, at time.Time) toll.Rate {
	t.Helper()
	p, ok := c.Lookup(model, at)
	if !ok {
		return -1
	}
	return p.Rates[toll.InputTokens]
}

func TestCatalogLookup(t *testing.T) {
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jun := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := mustCatalog(t,
		toll.Entry{Model: "claude-*", Price: flat(1)},
		toll.Entry{Model: "claude-sonnet-*", Aliases: []string{"sonnet"}, Price: flat(2)},
		toll.Entry{Model: "Claude-Sonnet-4-5", Price: flat(3)},
		toll.Entry{Model: "claude-sonnet-4-5", From: jun, Price: flat(4)},
		toll.Entry{Model: "gpt-*-mini", Price: flat(5)},
		toll.Entry{Model: "gpt-*-*", Price: flat(6)},
		toll.Entry{Model: "future", From: jun, Price: flat(7)},
		toll.Entry{Model: "*-preview", Price: flat(8)},
	)
	for _, tc := range []struct {
		model string
		at    time.Time
		want  toll.Rate
	}{
		{"claude-sonnet-4-5", jan, 3},
		{"CLAUDE-SONNET-4-5", jun, 4},
		{"claude-sonnet-4-5", time.Time{}, 4},
		{"claude-sonnet-4", jan, 2},
		{"sonnet", jan, 2},
		{"claude-opus", jan, 1},
		{"gpt-5-mini", jan, 5},
		{"gpt-5-nano", jan, 6},
		{"gpt-5", jan, -1},
		{"future", jan, -1},
		{"future", jun, 7},
		{"claude-preview", jan, 8}, // more literal characters than "claude-*"
		{"x-preview", jan, 8},
		{"unknown", jan, -1},
	} {
		if got := rateOf(t, c, tc.model, tc.at); got != tc.want {
			t.Errorf("Lookup(%q, %v) = %v, want %v", tc.model, tc.at.Format(time.DateOnly), got, tc.want)
		}
	}
	if got := rateOf(t, &toll.Catalog{}, "x", jan); got != -1 {
		t.Errorf("empty catalog = %v", got)
	}
	if (&toll.Catalog{}).Entries() != nil {
		t.Error("empty catalog has entries")
	}
}

func TestCatalogPatternHistory(t *testing.T) {
	jun := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := mustCatalog(t,
		toll.Entry{Model: "m-*", Price: flat(1)},
		toll.Entry{Model: "m-*", From: jun, Price: flat(2)},
		toll.Entry{Model: "m-x*", From: jun, Price: flat(3)},
	)
	if got := rateOf(t, c, "m-x1", jun.Add(-time.Hour)); got != 1 {
		t.Errorf("before = %v", got)
	}
	if got := rateOf(t, c, "m-x1", jun); got != 3 {
		t.Errorf("after = %v", got)
	}
	if got := rateOf(t, c, "m-y", jun); got != 2 {
		t.Errorf("history = %v", got)
	}
}

func TestCatalogReplaceAndEntries(t *testing.T) {
	c := mustCatalog(t, toll.Entry{Model: "a", Aliases: []string{"b"}, Price: sonnet()})
	p, _ := c.Lookup("a", time.Time{})
	clear(p.Rates)
	if rateOf(t, c, "a", time.Time{}) != 3*toll.DollarPerMillion {
		t.Fatal("Lookup shares state")
	}
	entries := c.Entries()
	entries[0].Price.Rates[toll.InputTokens] = 0
	entries[0].Aliases[0] = "z"
	if rateOf(t, c, "b", time.Time{}) != 3*toll.DollarPerMillion {
		t.Fatal("Entries shares state")
	}
	for _, bad := range [][]toll.Entry{
		{{Model: ""}},
		{{Model: "a"}, {Model: "A"}},
		{{Model: "a*"}, {Model: "A*"}},
		{{Model: "a", Price: flat(-1)}},
	} {
		if err := c.Replace(bad); err == nil {
			t.Errorf("Replace(%+v) succeeded", bad)
		}
	}
	if rateOf(t, c, "a", time.Time{}) != 3*toll.DollarPerMillion {
		t.Fatal("failed Replace changed the catalog")
	}
	if _, err := toll.NewCatalog([]toll.Entry{{Model: ""}}); !errors.Is(err, toll.ErrInvalidCatalog) {
		t.Fatalf("err = %v", err)
	}
	if err := c.Replace([]toll.Entry{{Model: "n", Price: flat(9)}}); err != nil {
		t.Fatal(err)
	}
	if rateOf(t, c, "a", time.Time{}) != -1 || rateOf(t, c, "n", time.Time{}) != 9 {
		t.Fatal("Replace did not swap")
	}
}

func TestPricingQuote(t *testing.T) {
	cost := mustCatalog(t, toll.Entry{Model: "m", Price: flat(2 * toll.DollarPerMillion)}, toll.Entry{Model: "c", Price: flat(toll.DollarPerMillion)})
	sale := mustCatalog(t, toll.Entry{Model: "m", Price: flat(3 * toll.DollarPerMillion)}, toll.Entry{Model: "s", Price: flat(toll.DollarPerMillion)})
	p := &toll.Pricing{
		Cost:   cost,
		Sale:   sale,
		Markup: 1_200_000,
		Groups: map[string]toll.Factor{"vip": 800_000},
	}
	u := toll.Usage{toll.InputTokens: 1_000_000}
	q, err := p.Quote(toll.Query{Model: "m", Usage: u})
	if err != nil {
		t.Fatal(err)
	}
	if q.Cost.Total != 2*toll.Dollar || q.Sale.Total != 3*toll.Dollar {
		t.Fatalf("quote %+v", q)
	}
	if m, ok := q.Margin(); !ok || m != toll.Dollar {
		t.Fatalf("margin %v %v", m, ok)
	}
	q, _ = p.Quote(toll.Query{Model: "c", Usage: u, Group: "vip"})
	if q.Sale.Total != 960*toll.Milli || q.Sale.Factor != 960_000 {
		t.Fatalf("markup × group %+v", q.Sale)
	}
	q, _ = p.Quote(toll.Query{Model: "s", Usage: u})
	if q.Cost != nil || q.Sale.Total != toll.Dollar {
		t.Fatalf("sale only %+v", q)
	}
	if _, ok := q.Margin(); ok {
		t.Fatal("margin without cost")
	}
	if _, err := p.Quote(toll.Query{Model: "nope", Usage: u}); !errors.Is(err, toll.ErrUnknownModel) {
		t.Fatalf("err = %v", err)
	}
	if _, err := p.Quote(toll.Query{Model: "m", Usage: toll.Usage{toll.InputTokens: -1}}); !errors.Is(err, toll.ErrNegative) {
		t.Fatalf("cost err = %v", err)
	}
	if _, err := p.Quote(toll.Query{Model: "s", Usage: toll.Usage{toll.InputTokens: -1}}); !errors.Is(err, toll.ErrNegative) {
		t.Fatalf("sale err = %v", err)
	}
	if _, err := (&toll.Pricing{}).Quote(toll.Query{Model: "m"}); !errors.Is(err, toll.ErrUnknownModel) {
		t.Fatalf("empty pricing err = %v", err)
	}
}

func TestPricingWindows(t *testing.T) {
	shanghai := time.FixedZone("CST", 8*3600)
	p := &toll.Pricing{
		Cost:     mustCatalog(t, toll.Entry{Model: "m", Price: flat(toll.DollarPerMillion)}),
		Location: shanghai,
		Windows: []toll.Window{
			{Days: []time.Weekday{time.Saturday, time.Sunday}, Start: 0, End: 24 * time.Hour, Factor: 500_000},
			{Start: 22 * time.Hour, End: 6 * time.Hour, Factor: 700_000},
			{Start: 9 * time.Hour, End: 18 * time.Hour, Factor: 1_500_000},
			{Start: 18 * time.Hour, End: 19 * time.Hour},
		},
	}
	u := toll.Usage{toll.InputTokens: 1_000_000}
	for _, tc := range []struct {
		at   time.Time
		want toll.Factor
	}{
		{time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai), 1_500_000}, // Monday daytime
		{time.Date(2026, 12, 14, 7, 0, 0, 0, shanghai), toll.One},
		{time.Date(2026, 12, 14, 23, 0, 0, 0, shanghai), 700_000},
		{time.Date(2026, 12, 15, 1, 0, 0, 0, shanghai), 700_000},    // after midnight
		{time.Date(2026, 12, 13, 10, 0, 0, 0, shanghai), 500_000},   // Sunday
		{time.Date(2026, 12, 14, 18, 30, 0, 0, shanghai), toll.One}, // zero factor means One
		{time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC), 1_500_000},  // 10:00 in Shanghai
	} {
		q, err := p.Quote(toll.Query{Model: "m", Usage: u, At: tc.at})
		if err != nil {
			t.Fatal(err)
		}
		if q.Sale.Factor != tc.want {
			t.Errorf("%v: factor %v, want %v", tc.at, q.Sale.Factor, tc.want)
		}
	}
	wrapDays := &toll.Pricing{
		Cost:    p.Cost,
		Windows: []toll.Window{{Days: []time.Weekday{time.Friday}, Start: 22 * time.Hour, End: 2 * time.Hour, Factor: 2 * toll.One}},
	}
	for at, want := range map[time.Time]toll.Factor{
		time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC): 2 * toll.One, // Friday night
		time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC):  2 * toll.One, // early Saturday belongs to Friday
		time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC):  toll.One,
		time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC): toll.One,
	} {
		q, _ := wrapDays.Quote(toll.Query{Model: "m", Usage: u, At: at})
		if q.Sale.Factor != want {
			t.Errorf("%v: factor %v, want %v", at, q.Sale.Factor, want)
		}
	}
	q, _ := (&toll.Pricing{Cost: p.Cost}).Quote(toll.Query{Model: "m", Usage: u})
	if q.Sale.Factor != toll.One {
		t.Errorf("no windows factor %v", q.Sale.Factor)
	}
}

func TestPricingWindowsDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	p := &toll.Pricing{
		Cost:     mustCatalog(t, toll.Entry{Model: "m", Price: flat(toll.DollarPerMillion)}),
		Location: ny,
		Windows:  []toll.Window{{Start: 9 * time.Hour, End: 17 * time.Hour, Factor: 2 * toll.One}},
	}
	u := toll.Usage{toll.InputTokens: 1_000_000}
	// Clocks spring forward on 8 March and fall back on 1 November 2026.
	for at, want := range map[time.Time]toll.Factor{
		time.Date(2026, 3, 8, 9, 30, 0, 0, ny):  2 * toll.One,
		time.Date(2026, 3, 8, 8, 30, 0, 0, ny):  toll.One,
		time.Date(2026, 3, 8, 16, 30, 0, 0, ny): 2 * toll.One,
		time.Date(2026, 11, 1, 8, 30, 0, 0, ny): toll.One,
		time.Date(2026, 11, 1, 9, 30, 0, 0, ny): 2 * toll.One,
		time.Date(2026, 11, 1, 17, 0, 0, 0, ny): toll.One,
	} {
		q, err := p.Quote(toll.Query{Model: "m", Usage: u, At: at})
		if err != nil {
			t.Fatal(err)
		}
		if q.Sale.Factor != want {
			t.Errorf("%v: factor %v, want %v", at, q.Sale.Factor, want)
		}
	}
}

func TestPricingNegativeFactors(t *testing.T) {
	cost := mustCatalog(t, toll.Entry{Model: "m", Price: flat(toll.DollarPerMillion)})
	u := toll.Usage{toll.InputTokens: 1_000_000}
	for name, p := range map[string]*toll.Pricing{
		"markup": {Cost: cost, Markup: -toll.One},
		"group":  {Cost: cost, Groups: map[string]toll.Factor{"g": -toll.One}},
		"window": {Cost: cost, Windows: []toll.Window{{Start: 0, End: 24 * time.Hour, Factor: -toll.One}}},
	} {
		if _, err := p.Quote(toll.Query{Model: "m", Usage: u, Group: "g"}); !errors.Is(err, toll.ErrNegative) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestImportLiteLLM(t *testing.T) {
	f, err := os.Open("testdata/litellm_sample.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	entries, report, err := toll.ImportLiteLLM(f)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Model)
	}
	if !slices.Equal(names, []string{"GPT-Example", "claude-sonnet-example", "free-example", "image-example", "tts-example", "whisper-example"}) {
		t.Fatalf("models %v", names)
	}
	if report.Models != 6 || !slices.Equal(report.Skipped, []string{"gpt-example", "odd-example", "unpriced-example"}) {
		t.Fatalf("report %+v", report)
	}
	for _, key := range []string{"output_cost_per_pixel", "output_cost_per_token", "input_cost_per_token", "search_context_cost_per_query"} {
		if report.UnknownKeys[key] == 0 {
			t.Errorf("unknown key %s not reported: %v", key, report.UnknownKeys)
		}
	}
	c := mustCatalog(t, entries...)
	p, _ := c.Lookup("claude-sonnet-example", time.Time{})
	want := map[toll.Meter]toll.Rate{
		toll.InputTokens: 3_000_000, toll.OutputTokens: 15_000_000, toll.CacheReadTokens: 300_000,
		toll.CacheWrite5mTokens: 3_750_000, toll.CacheWrite1hTokens: 6_000_000, toll.WebSearchCalls: toll.PerUnit(toll.Cent),
	}
	for m, r := range want {
		if p.Rates[m] != r {
			t.Errorf("%s rate %v, want %v", m, p.Rates[m], r)
		}
	}
	if len(p.Tiers) != 1 || p.Tiers[0].Above != 200_000 || p.Tiers[0].Rates[toll.OutputTokens] != 22_500_000 {
		t.Errorf("tiers %+v", p.Tiers)
	}
	if p.ServiceTiers["batch"].Rates[toll.InputTokens] != 1_500_000 {
		t.Errorf("batch %+v", p.ServiceTiers)
	}
	img, _ := c.Lookup("image-example", time.Time{})
	if img.Rates[toll.OutputImages] != toll.PerUnit(4*toll.Cent) || img.Rates[toll.Requests] != toll.PerUnit(toll.Milli) {
		t.Errorf("image rates %+v", img.Rates)
	}
	whisper, _ := c.Lookup("whisper-example", time.Time{})
	if whisper.Rates[toll.AudioSeconds] != toll.PerMinute(6*toll.Milli) || whisper.Rates[toll.Seconds] != 100_000_000 {
		t.Errorf("whisper rates %+v", whisper.Rates)
	}
	tts, _ := c.Lookup("tts-example", time.Time{})
	if tts.Rates[toll.InputCharacters] != 15*toll.DollarPerMillion {
		t.Errorf("tts rates %+v", tts.Rates)
	}
	if _, _, err := toll.ImportLiteLLM(strings.NewReader("[")); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestImportLiteLLMServiceTierTiers(t *testing.T) {
	entries, _, err := toll.ImportLiteLLM(strings.NewReader(`{"m": {
		"input_cost_per_token": 1e-06,
		"input_cost_per_token_priority": 2e-06,
		"input_cost_per_token_above_272k_tokens_priority": 4e-06,
		"output_cost_per_token_above_272k_tokens_priority": 8e-06,
		"input_cost_per_token_above_128k_tokens": 3e-06,
		"input_cost_per_token_flex": "5e-07",
		"output_cost_per_reasoning_token": 1e-05,
		"input_cost_per_token_above_99999999999k_tokens": 1e-06
	}}`))
	if err != nil {
		t.Fatal(err)
	}
	p := entries[0].Price
	pr := p.ServiceTiers["priority"]
	if pr.Rates[toll.InputTokens] != 2_000_000 || len(pr.Tiers) != 1 || pr.Tiers[0].Above != 272_000 || len(pr.Tiers[0].Rates) != 2 {
		t.Fatalf("priority %+v", pr)
	}
	if p.ServiceTiers["flex"].Rates[toll.InputTokens] != 500_000 || p.Rates[toll.ReasoningTokens] != 10_000_000 {
		t.Fatalf("price %+v", p)
	}
	if len(p.Tiers) != 1 || p.Tiers[0].Above != 128_000 {
		t.Fatalf("tiers %+v", p.Tiers)
	}
}

func TestPerMinute(t *testing.T) {
	for _, c := range []struct {
		price toll.Amount
		want  toll.Rate
	}{
		{6 * toll.Milli, 100 * toll.DollarPerMillion},               // $0.006 a minute is $0.0001 a second
		{toll.Cent + 11*toll.Milli/10, 185 * toll.DollarPerMillion}, // $0.0111
		{toll.Nano, 17}, // 16.67 rounds up
		{0, 0},
		{toll.Amount(1<<63 - 1), toll.Rate(1<<63 - 1)},
		{-toll.Nano, -17}, // rounds like a positive price
		{toll.Amount(-1 << 63), toll.Rate(-1 << 63)},
	} {
		if got := toll.PerMinute(c.price); got != c.want {
			t.Errorf("PerMinute(%s) = %d, want %d", c.price, got, c.want)
		}
	}
}

func TestAudioMeters(t *testing.T) {
	transcribe := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.AudioSeconds: toll.PerMinute(6 * toll.Milli)}}
	b, err := transcribe.Charge(toll.Usage{toll.AudioSeconds: 90, toll.Requests: 1}, "")
	if err != nil || b.Total != 9*toll.Milli || len(b.Lines) != 1 {
		t.Fatalf("transcription %+v %v", b, err)
	}
	speech := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputCharacters: 15 * toll.DollarPerMillion}}
	b, err = speech.Charge(toll.Usage{toll.InputCharacters: 1000, toll.Seconds: 60}, "")
	if err != nil || b.Total != 15*toll.Milli || !slices.Equal(b.Unpriced, []toll.Meter{toll.Seconds}) {
		t.Fatalf("speech %+v %v", b, err)
	}
	all := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.Seconds: 1, toll.InputCharacters: 1, toll.AudioSeconds: 1, toll.WebSearchCalls: 1}}
	b, _ = all.Charge(toll.Usage{toll.Seconds: 1, toll.InputCharacters: 1, toll.AudioSeconds: 1, toll.WebSearchCalls: 1}, "")
	var order []toll.Meter
	for _, l := range b.Lines {
		order = append(order, l.Meter)
	}
	if !slices.Equal(order, []toll.Meter{toll.AudioSeconds, toll.InputCharacters, toll.Seconds, toll.WebSearchCalls}) {
		t.Errorf("order %v", order)
	}
}

func TestUsageAdd(t *testing.T) {
	var u toll.Usage
	u = u.Add(toll.Usage{toll.InputTokens: 2, "custom": 1})
	u = u.Add(toll.Usage{toll.InputTokens: 3})
	if u[toll.InputTokens] != 5 || u["custom"] != 1 {
		t.Fatalf("usage %v", u)
	}
	p := toll.Price{Rates: map[toll.Meter]toll.Rate{"b": 1, "a": 1, toll.OutputTokens: 1}}
	b, _ := p.Charge(toll.Usage{"b": 1, "a": 1, toll.OutputTokens: 1, toll.InputTokens: 1}, "")
	var order []toll.Meter
	for _, l := range b.Lines {
		order = append(order, l.Meter)
	}
	if !slices.Equal(order, []toll.Meter{toll.OutputTokens, "a", "b"}) || !slices.Equal(b.Unpriced, []toll.Meter{toll.InputTokens}) {
		t.Fatalf("order %v unpriced %v", order, b.Unpriced)
	}
}

// The community file is not validated: a duplicate key or an invalid byte
// in a description must not fail the whole import.
func TestImportLiteLLMLenient(t *testing.T) {
	doc := "{\"m\": {\"input_cost_per_token\": 9e-06, \"input_cost_per_token\": 1e-06, \"note\": \"caf\xe9\"}," +
		"\"m\": {\"output_cost_per_token\": 2e-06}}"
	entries, _, err := toll.ImportLiteLLM(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries %+v", entries)
	}
	if r := entries[0].Price.Rates; r[toll.InputTokens] != 1_000_000 || r[toll.OutputTokens] != 2_000_000 {
		t.Fatalf("rates %+v", r)
	}
}

// OpenAI's 12-hour cache writes fill the meter of the long lifetime.
func TestImportLiteLLMLongCacheWrites(t *testing.T) {
	entries, _, err := toll.ImportLiteLLM(strings.NewReader(`{"gpt-6.2-sol":{"litellm_provider":"openai","input_cost_per_token":2e-06,"cache_creation_input_token_cost":2.5e-06,
		"cache_creation_input_token_cost_above_12hr":5e-06,"cache_creation_input_token_cost_above_12hr_above_272k_tokens":1e-05,"cache_creation_input_token_cost_above_12hr_priority":1e-05}}`))
	if err != nil || len(entries) != 1 {
		t.Fatalf("%v %v", entries, err)
	}
	p := entries[0].Price
	if p.Rates[toll.CacheWrite1hTokens] != 5*toll.DollarPerMillion || len(p.Tiers) != 1 || p.Tiers[0].Rates[toll.CacheWrite1hTokens] != 10*toll.DollarPerMillion ||
		p.ServiceTiers["priority"].Rates[toll.CacheWrite1hTokens] != 10*toll.DollarPerMillion {
		t.Errorf("price %+v", p)
	}
}
