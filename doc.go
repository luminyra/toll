// Package toll prices metered usage, such as the tokens of a language
// model request, with exact integer arithmetic.
//
// # Money
//
// An [Amount] is a sum in nano-dollars, a [Rate] a unit price in
// micro-dollars per million units (how providers publish token prices), and
// a [Factor] a multiplier in millionths. All three parse from and format to
// decimal strings, so prices in configuration files read as dollars, and
// none of them uses floating point.
//
// # Usage and prices
//
// A [Usage] counts what a request consumed per [Meter]. The predefined
// token meters never overlap: InputTokens excludes prompt-cache reads and
// writes, which have their own meters, and ReasoningTokens is the part of
// OutputTokens spent on reasoning. Any string is a meter too.
//
// A [Price] holds a rate per meter, [Tier] rates that replace them for
// large requests (such as long-context prices above 200,000 prompt
// tokens), and [ServiceTier] rates and factors for batch, flex or priority
// processing. [Price.Charge] returns a [Breakdown] with one rounded line
// per meter and the meters it could not price.
//
// # Catalogs
//
// A [Catalog] finds a model's price by exact name, alias or * pattern, and
// keeps price histories so that a request is billed at the price of its
// time. [Catalog.Replace] swaps all entries atomically for hot reload.
// [ImportLiteLLM] reads LiteLLM's model_prices_and_context_window.json.
//
// [Pricing] combines a catalog of provider costs with sale prices, a
// markup, per-group factors and time-of-day windows into a [Quote] with
// both the cost and the sale price of a request.
package toll
