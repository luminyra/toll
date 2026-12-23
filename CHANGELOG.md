# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.5.0] - 2026-12-23

Released as `v0.5.0`.

### Added

- `budget.PostgresStore.Schema` returns the statements that create the tables and indexes, for your own migrations.

### Changed

- **Breaking:** `budget.PostgresStore.Migrate` is now `CreateTables`, the name that the other Luminyra libraries use. It runs the same statements under the same advisory lock; rename the call.
- `budget.PostgresStore.Reserve` locks all its subjects in one statement and reads all its limits in another, instead of one statement for each, so it holds the locks of shared subjects for fewer round trips. Limits, lock order and the refusal it reports are unchanged. A `SQLHook` sees two statements where it saw one per subject and one per limit.

### Removed

- **Breaking:** `budget.Migrations`, the embedded SQL files. Use `budget.PostgresStore.Schema`.

## [0.4.6] - 2026-12-22

Released as `v0.4.6`.

### Fixed

- `ImportLiteLLM` imports the price of OpenAI's 12-hour cache writes (`cache_creation_input_token_cost_above_12hr`) as `CacheWrite1hTokens`, the meter of a provider's long cache lifetime, with its long-context and service tier rates.

## [0.4.5] - 2026-12-22

Released as `v0.4.5`.

### Fixed

- `budget`: an estimate so large that it overflows together with what a window has used is refused. It passed every limit of a `MemoryStore`, and left its counters negative.
- `budget.PostgresStore`: Sweep, Settle, Release and Reserve no longer deadlock when holds expire while requests sharing their subjects run; a settlement that lost the deadlock did not count its cost. Each statement now locks counters in one order, and Sweep expires every hold in a transaction of its own. When Sweep fails part way, the holds it expired stay expired and are counted in its result.

## [0.4.4] - 2026-12-21

Released as `v0.4.4`.

### Changed

- Retract `v0.4.2`: its PostgreSQL Sweep deleted hourly series older than 90 days, which Report needs; use v0.4.3 or later.

## [0.4.3] - 2026-12-20

Released as `v0.4.3`.

### Fixed

- `budget.PostgresStore.Sweep` keeps the whole hourly series again, the history `Tracker.Report` reads; v0.4.2 deleted hourly buckets older than 90 days. It still deletes window buckets that have left their window.

## [0.4.2] - 2026-12-20

Released as `v0.4.2`.

### Fixed

- `budget.PostgresStore.Sweep` deletes obsolete unreserved buckets from `toll_budget_counters`, keeping 90 days of the hourly series and the active windows like `MemoryStore`, so the table no longer grows without bound. It deletes up to 10,000 rows per window and sweep.
- `ImportLiteLLM` accepts duplicate keys and invalid UTF-8 in the price file, as the encoding/json v1 decoder did, instead of failing the whole import.
- `PerUnit` saturates instead of wrapping around for prices beyond about $9.2 million a unit, and `PerMinute` rounds negative prices like positive ones.
- The store contract tests check the errors of `Settle`, `Release` and `Sweep`, and the background sweep test runs on a fake clock.

## [0.4.1] - 2026-12-18

Released as `v0.4.1`.

### Fixed

- `Pricing` matches time-of-day windows against the wall clock, so they no longer shift by an hour on days the clocks change.
- `Pricing.Quote` fails with `ErrNegative` when the markup, group or window factor it applies is negative.
- `ImportLiteLLM` sorts tiers without an integer conversion that could overflow.

## [0.4.0] - 2026-12-15

Released as `v0.4.0`.

### Added

- `InputCharacters` meter for prices per character of input text, as text-to-speech is billed, and `PerMinute`, which turns a per-minute price into the per-second rate of `AudioSeconds` or `Seconds`.
- `ImportLiteLLM` maps `input_cost_per_character` to `InputCharacters`.
- The README describes how to price speech-to-text and text-to-speech by duration, characters or tokens without charging the same audio twice.

### Changed

- `AudioSeconds` and `Seconds` are documented as input audio and generated media; `Breakdown` lines list `InputCharacters` between them.

## [0.3.0] - 2026-12-15

Released as `v0.3.0`.

- Return independent price maps, index and sweep memory counters and report hold creation and original estimates through ReserveResult and Hold.Created.

## [0.2.0] - 2026-12-15

Released as `v0.2.0`.

### Added

- `PostgresStore.WithHook` returns a copy of the store that reports each statement, begin, commit and rollback included, as a `SQLStatement` with cask's `Op`, `Table` and `SQL` fields, to a `SQLHook`, so a cask hook such as `obs/otelcask`'s can trace the statements that go straight to `database/sql`.

## [0.1.0] - 2026-12-14

Released as `v0.1.0`.

### Added

- `Amount` (nano-dollars), `Rate` (micro-dollars per million units) and `Factor` (millionths), with exact decimal parsing and formatting and text marshaling. No floating point anywhere.
- `Meter` with predefined, non-overlapping token meters (input excluding cache, cache read, 5-minute and 1-hour cache writes, output including reasoning, reasoning, audio) and per-unit meters (requests, images, seconds, web searches); any string is a meter. `Usage` maps meters to quantities.
- `Price` with base rates, threshold `Tier`s (long-context prices) and `ServiceTier`s (batch, flex, priority rates, tiers and factors). `Price.Charge` returns a `Breakdown`: one line per meter, rounded half up to a nano-dollar, the factor, the total and the unpriced meters. Reasoning tokens with their own rate are charged once, out of the output tokens.
- `Catalog` finds prices by exact name, alias or `*` pattern (most literal characters win), case-insensitively, with price histories by effective date, and swaps its entries atomically with `Replace`.
- `Pricing` quotes the cost and the sale price of a request from cost and sale catalogs, a markup, group factors and time-of-day `Window`s; `Quote.Margin` returns the difference.
- `ImportLiteLLM` reads LiteLLM's `model_prices_and_context_window.json` into catalog entries, converting per-token USD prices to exact rates through their decimal text, with `_above_Nk_tokens` tiers and `_priority`, `_flex`, `_batches` service tiers, and reports skipped models and unmapped price keys.
- `budget` enforces spending limits per subject (API key, member, project). `Tracker.Reserve` holds an estimate against every `Limit` of several `Budget`s atomically or refuses with an `*Exceeded` naming the subject, limit, used amount and `ResetsAt` (with `RetryAfter`); `Hold.Settle` records the actual cost, which may exceed the estimate, and `Hold.Release` gives it back. Windows are `Rolling(d)` (twelve buckets of d/12) and calendar `Day`, `Week` and `Month` in a configured location. Reservations are idempotent by request ID; a background sweep releases holds open longer than `HoldTTL` and forgets ended ones after `Retention`. `Spent` and `Report` query spending. `PostgresStore` (database/sql, embedded idempotent migrations with `Migrate`, per-subject advisory locks) and `MemoryStore` implement `Store`.
