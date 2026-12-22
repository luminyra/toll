<img align="right" src="https://images.luminyra.dev/luminyra/github/toll/logo-v5.webp" alt="A brass balance weighing amber beads against a coral coin." width="96" height="96">

# toll

[![Go Reference](https://pkg.go.dev/badge/github.com/luminyra/toll.svg)](https://pkg.go.dev/github.com/luminyra/toll)
[![CI](https://github.com/luminyra/toll/actions/workflows/ci.yml/badge.svg)](https://github.com/luminyra/toll/actions/workflows/ci.yml)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/doc/devel/release)

toll works out what a request costs. You tell it how many tokens, images, seconds of audio or characters a model call used, and it prices them from a catalog of model prices, line by line, in whole nano-dollars, without a single floating-point operation.

- **Exact money.** `Amount` counts nano-dollars in an int64, `Rate` is micro-dollars per million units, the way providers publish token prices, and `Factor` is in millionths. All three read and write decimal strings such as `"0.075"`.
- **Tokens counted once.** Input, cache reads, 5-minute and 1-hour cache writes, output and reasoning are separate meters that never overlap, so OpenAI-style and Anthropic-style usage reports price the same way once normalized.
- **Real price lists.** Long-context tiers that switch rates above a prompt size, batch, flex and priority service tiers, per-image and per-request prices, and price histories by effective date.
- **Catalogs.** Exact names, aliases and `*` patterns, case-insensitive, swapped atomically for hot reload.
- **Cost and sale price.** `Pricing` quotes what the provider charges you and what you charge, with a markup, group discounts and time-of-day windows.
- **LiteLLM prices.** `ImportLiteLLM` loads LiteLLM's community price list and reports what it could not map.
- **Spending limits.** [`toll/budget`](#enforce-spending-limits) caps what each key, member or project may spend per rolling or calendar window, across gateway processes sharing PostgreSQL.
- **Only the standard library** and [errs](https://github.com/luminyra/errs). The PostgreSQL store uses `database/sql`; bring your own driver.

<p align="center"><img src="https://images.luminyra.dev/luminyra/github/toll/cover-v4.webp" alt="An abacus and a folded receipt illustrate usage-based pricing." width="640"></p>

## Install

```sh
go get github.com/luminyra/toll
```

Requires Go 1.27 or later.

## Getting started

<p align="center"><a href="https://images.luminyra.dev/luminyra/github/toll/demo-v4.webp"><img src="https://images.luminyra.dev/luminyra/github/toll/demo-v4.webp" alt="Input, cached reads and output cost $0.0036, $0.012 and $0.012 for a total of $0.0276." width="760"></a></p>

```go
price := toll.Price{
	Rates: map[toll.Meter]toll.Rate{
		toll.InputTokens:     3 * toll.DollarPerMillion,
		toll.CacheReadTokens: 300_000, // $0.30 per million
		toll.OutputTokens:    15 * toll.DollarPerMillion,
	},
	ServiceTiers: map[string]toll.ServiceTier{"batch": {Factor: toll.One / 2}},
}
usage := toll.Usage{toll.InputTokens: 1200, toll.CacheReadTokens: 40_000, toll.OutputTokens: 800}
b, err := price.Charge(usage, "")
// input_tokens         1200 × $3/M = $0.0036
// cache_read_tokens   40000 × $0.3/M = $0.012
// output_tokens         800 × $15/M = $0.012
// b.Total = 0.0276; with "batch", 0.0138
```

## Common tasks

### Count tokens the toll way

Fill a `Usage` so that no token appears in two meters:

| Meter | Holds | OpenAI usage | Anthropic usage |
| --- | --- | --- | --- |
| `InputTokens` | prompt tokens not read from or written to a cache | `prompt_tokens − cached_tokens − cache_write_tokens` | `input_tokens` |
| `CacheReadTokens` | prompt tokens read from a cache | `prompt_tokens_details.cached_tokens` | `cache_read_input_tokens` |
| `CacheWrite5mTokens`, `CacheWrite1hTokens` | prompt tokens written to a cache for its short and its long lifetime | `input_tokens_details.cache_write_tokens_details.ttl_30m_tokens`, `ttl_12h_tokens` | `cache_creation.ephemeral_5m_input_tokens`, `…_1h_…` |
| `OutputTokens` | generated tokens, reasoning included | `completion_tokens` | `output_tokens` |
| `ReasoningTokens` | the reasoning part of `OutputTokens` | `completion_tokens_details.reasoning_tokens` | — |

`ReasoningTokens` is not charged unless the price gives it a rate; then that many output tokens are charged at the reasoning rate and only the rest at the output rate. A meter with a quantity but no rate is left out of the total and listed in `Breakdown.Unpriced`, so a gateway can notice prices it is missing.

### Price speech

Speech APIs are billed by duration, by characters or by tokens, and toll has a meter for each:

| Billed by | Meters | Typical models |
| --- | --- | --- |
| duration of the input audio | `AudioSeconds` | `whisper-1`, Groq Whisper, most speech-to-text services |
| characters of the input text | `InputCharacters` | `tts-1`, `tts-1-hd` |
| seconds of generated audio | `Seconds` | some text-to-speech services |
| tokens | `InputTokens` (text), `AudioInputTokens`, `OutputTokens` (text), `AudioOutputTokens` | `gpt-4o-transcribe`, `gpt-4o-mini-tts` |

Per-second rates are rates like any other; `PerMinute` turns the per-minute price providers publish into one:

```go
whisper := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.AudioSeconds: toll.PerMinute(6 * toll.Milli)}} // $0.006 a minute
tts := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputCharacters: 15 * toll.DollarPerMillion}}      // $15 per million characters
b, err := whisper.Charge(toll.Usage{toll.AudioSeconds: 150}, "") // $0.015
```

The token meters and the duration and character meters measure the same audio. Fill the ones the provider reported, or give a price rates for one kind only, so that no audio is charged twice. Rounding a duration to whole seconds is the caller's choice; OpenAI rounds to the nearest second.

### Price long requests and service tiers

```go
price := toll.Price{
	Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 3 * toll.DollarPerMillion, toll.OutputTokens: 15 * toll.DollarPerMillion},
	Tiers: []toll.Tier{{Above: 200_000, Rates: map[toll.Meter]toll.Rate{
		toll.InputTokens: 6 * toll.DollarPerMillion, toll.OutputTokens: 22_500_000,
	}}},
	ServiceTiers: map[string]toll.ServiceTier{
		"priority": {Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 5 * toll.DollarPerMillion}},
		"batch":    {Factor: toll.One / 2},
	},
}
```

A tier applies to the whole request once the sum of its `On` meters passes `Above`; with no `On` it sums the prompt meters (input plus cache reads and writes). For each meter, toll takes the first rate it finds in the requested service tier's passed tier, the service tier's rates, the highest passed tier and the base rates, then scales every line by the service tier's factor. An unknown service tier uses the base price.

### Keep a catalog

```go
catalog, err := toll.NewCatalog([]toll.Entry{
	{Model: "claude-sonnet-*", Price: sonnet},
	{Model: "claude-sonnet-4-5", Aliases: []string{"sonnet"}, Price: sonnet45},
	{Model: "claude-sonnet-4-5", From: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), Price: sonnet45v2},
})
price, ok := catalog.Lookup("Claude-Sonnet-4-5", requestTime)
```

Names compare without regard to ASCII case. An exact name or alias wins over patterns, and among patterns the one with the most literal characters wins, then the one listed first. Entries for one name with different `From` dates keep a price history: `Lookup` returns a private copy of the price in effect at the given time, or now for the zero time. `Replace` validates new entries and swaps them all at once, so a price file can be reloaded while requests are being priced.

### Load LiteLLM's price list

```go
f, _ := os.Open("model_prices_and_context_window.json")
entries, report, err := toll.ImportLiteLLM(f)
catalog, err := toll.NewCatalog(entries)
log.Printf("%d models, %d skipped, unmapped keys %v", report.Models, len(report.Skipped), report.UnknownKeys)
```

Per-token prices such as `3.75e-06` convert through their decimal text into exact rates. The importer maps base prices (input, output, cache read, 5-minute and 1-hour cache creation, reasoning, audio tokens, images, requests, input audio seconds (`input_cost_per_second`), generated seconds (`output_cost_per_second`), input characters (`input_cost_per_character`) and the medium web-search price), `_above_Nk_tokens` tiers and the `_priority`, `_flex` and `_batches` service tiers, including their combinations. Prices it cannot map, such as per-pixel ones, are counted per key in the report. Like the encoding/json v1 decoder, it accepts duplicate keys (the last wins) and invalid UTF-8 in the file. toll does not bundle the list; fetch it from the LiteLLM repository or keep your own.

### Quote cost and sale price

```go
pricing := &toll.Pricing{
	Cost:    providerPrices,          // what the upstream charges you
	Sale:    listPrices,              // optional: your own prices
	Markup:  1_200_000,               // cost × 1.2 for models without a sale price
	Groups:  map[string]toll.Factor{"team": 900_000},
	Windows: []toll.Window{{Start: 22 * time.Hour, End: 6 * time.Hour, Factor: 700_000}},
}
q, err := pricing.Quote(toll.Query{Model: "gpt-5", Group: "team", Usage: usage, At: start})
margin, known := q.Margin()
```

The markup, group and window factors multiply into one factor, rounded to a millionth, that scales each sale line. A window whose end is not after its start runs past midnight. `Quote.Cost` is nil when the cost catalog has no price for the model.

### Enforce spending limits

Package `budget` caps spending per subject, an opaque string such as `key:42`, `member:ada` or `project:search`. A request is charged to several subjects at once, each with its own limits:

```go
store, _ := budget.NewPostgresStore(db) // any database/sql driver, such as pgx
if err := store.CreateTables(ctx); err != nil { … }
tracker, _ := budget.New(store, budget.Config{Location: shanghai})
defer tracker.Close()

budgets := []budget.Budget{
	{Subject: "key:42", Limits: []budget.Limit{{Window: budget.Rolling(5 * time.Hour), Max: 20 * toll.Dollar}}},
	{Subject: "member:ada", Limits: []budget.Limit{
		{Window: budget.Day, Max: 50 * toll.Dollar},
		{Window: budget.Month, Max: 500 * toll.Dollar},
	}},
	{Subject: "project:search"}, // no limit, counted for reports
}
hold, err := tracker.Reserve(ctx, requestID, budgets, estimate)
var exceeded *budget.Exceeded
if errors.As(err, &exceeded) {
	w.Header().Set("Retry-After", strconv.Itoa(int(exceeded.RetryAfter(time.Now()).Seconds())))
	// 429: exceeded.Subject, exceeded.Limit, exceeded.Used, exceeded.ResetsAt
}
// … forward the request, price its usage with toll …
err = hold.Settle(ctx, quote.Sale.Total) // or hold.Release(ctx) when it failed
```

- **All or nothing.** `Reserve` holds the estimate against every limit of every subject in one transaction, or against none and returns an `*Exceeded` for the first limit without room. A limit that is already used up refuses even a zero estimate.
- **Settling never fails for being over.** The actual cost is recorded in full even when it exceeds the estimate or the limit, and later reservations are refused until it leaves the window. The cost counts in the buckets current when the request was reserved.
- **Windows.** `Rolling(d)` counts the current bucket and the eleven before it, buckets being d/12 long and aligned to multiples of that length, so it covers between 11/12 of d and all of it, and spending leaves it up to d/12 early. `Day`, `Week` (from Monday) and `Month` follow the calendar in `Config.Location`.
- **When it resets.** `Exceeded.ResetsAt` is when enough of the oldest buckets leave the window for the request to fit, or the next calendar period; it is zero when the estimate alone exceeds the limit. Requests in flight that end sooner can free room earlier.
- **Idempotent.** `Hold.Created` is true only on insertion. A second `Reserve` with the same request ID returns the existing hold and original estimate, and settling or releasing twice does nothing. Holds left open longer than `HoldTTL` (30 minutes) are released by a background sweep but can still be settled; ended holds are remembered for `Retention` (24 hours).
- **Usage.** `Spent(ctx, subject, window)` returns what a subject spent and has reserved in a window now, and `Report(ctx, from, to, prefix)` totals spending per subject from an hourly series, for dashboards.

`PostgresStore` keeps a row per subject, window and bucket, plus a row per hold, in `toll_budget_counters` and `toll_budget_holds`. A reservation takes a transaction-scoped advisory lock per subject it checks, so reservations sharing a subject serialize across processes and others do not wait; settlements only add to counters, always in the same order, so they do not deadlock. That suits a team gateway of tens of requests a second on one or a few servers. `CreateTables` creates the tables idempotently under an advisory lock; to manage them in your own migrations, add the statements of `Schema`. Put them in another schema with the connection's `search_path`. `MemoryStore` indexes counters by period and subject. Sweep keeps 90 days of hourly reports and drops obsolete window buckets once unreserved. `PostgresStore` keeps the whole hourly series, the history `Report` reads, and its Sweep deletes up to 10,000 obsolete unreserved window buckets per window; delete old `period = 'hour'` rows yourself if you want to bound the history. Custom stores must return `budget.ReserveResult` from Reserve, including the original estimate and whether this call created the hold.

The store's statements go straight to `database/sql`, so a hook that your database library runs around its own queries does not see them. `WithHook` returns a copy of the store that reports each statement, begin, commit and rollback included, as a `SQLStatement` with the same `Op`, `Table` and `SQL` fields as cask's `Statement`, to a `SQLHook`. To trace them with the cask hook from `obs/otelcask`:

```go
hook := otelcask.Hook(ins) // the cask.Hook your cask.DB uses
store = store.WithHook(func(ctx context.Context, s budget.SQLStatement) (context.Context, func(error)) {
	return hook(ctx, cask.Statement{System: "postgresql", Op: s.Op, Table: s.Table, SQL: s.SQL})
})
```

## How it works

Each line is `quantity × rate × factor ÷ 10⁹`, computed in 64-bit integers with a math/big fallback for large products, rounded half up to a whole nano-dollar. The total is the sum of the rounded lines, so a breakdown always adds up. Quantities, rates and factors must not be negative, and a product beyond the int64 range is an error, not a wrapped value.

## Development

```sh
make check        # formatting, tidy, vet, race tests with coverage, examples
make integration  # the PostgreSQL store against a disposable server in Docker, or POSTGRES_DSN
```

## License

[MIT](LICENSE)
