package toll_test

import (
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/luminyra/toll"
)

func ExamplePrice_Charge() {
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
	if err != nil {
		log.Fatal(err)
	}
	for _, line := range b.Lines {
		fmt.Printf("%-18s %6d × $%s/M = $%s\n", line.Meter, line.Quantity, line.Rate, line.Amount)
	}
	fmt.Println("total", b.Total)
	batch, _ := price.Charge(usage, "batch")
	fmt.Println("batch", batch.Total)
	// Output:
	// input_tokens         1200 × $3/M = $0.0036
	// cache_read_tokens   40000 × $0.3/M = $0.012
	// output_tokens         800 × $15/M = $0.012
	// total 0.0276
	// batch 0.0138
}

func ExamplePerMinute() {
	// Speech-to-text priced by the minute, text-to-speech by the character.
	whisper := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.AudioSeconds: toll.PerMinute(6 * toll.Milli)}}
	tts := toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputCharacters: 15 * toll.DollarPerMillion}}
	stt, _ := whisper.Charge(toll.Usage{toll.AudioSeconds: 150}, "")
	speech, _ := tts.Charge(toll.Usage{toll.InputCharacters: 2000}, "")
	fmt.Println("150 seconds transcribed:", stt.Total)
	fmt.Println("2000 characters spoken:", speech.Total)
	// Output:
	// 150 seconds transcribed: 0.015
	// 2000 characters spoken: 0.03
}

func ExampleCatalog() {
	catalog, err := toll.NewCatalog([]toll.Entry{
		{Model: "claude-sonnet-*", Price: toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 3 * toll.DollarPerMillion}}},
		{Model: "claude-sonnet-4-5", Aliases: []string{"sonnet"}, Price: toll.Price{Rates: map[toll.Meter]toll.Rate{toll.InputTokens: 2 * toll.DollarPerMillion}}},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, model := range []string{"claude-sonnet-4-5", "SONNET", "claude-sonnet-4", "gpt-5"} {
		p, ok := catalog.Lookup(model, time.Time{})
		fmt.Println(model, ok, p.Rates[toll.InputTokens])
	}
	// Output:
	// claude-sonnet-4-5 true 2
	// SONNET true 2
	// claude-sonnet-4 true 3
	// gpt-5 false 0
}

func ExamplePricing_Quote() {
	cost, _ := toll.NewCatalog([]toll.Entry{{Model: "gpt-5", Price: toll.Price{Rates: map[toll.Meter]toll.Rate{
		toll.InputTokens: 1_250_000, toll.OutputTokens: 10 * toll.DollarPerMillion,
	}}}})
	pricing := &toll.Pricing{Cost: cost, Markup: 1_200_000, Groups: map[string]toll.Factor{"team": 900_000}}
	q, err := pricing.Quote(toll.Query{Model: "gpt-5", Group: "team", Usage: toll.Usage{toll.InputTokens: 100_000, toll.OutputTokens: 10_000}})
	if err != nil {
		log.Fatal(err)
	}
	margin, _ := q.Margin()
	fmt.Println("cost", q.Cost.Total, "sale", q.Sale.Total, "factor", q.Sale.Factor, "margin", margin)
	// Output:
	// cost 0.225 sale 0.243 factor 1.08 margin 0.018
}

func ExampleImportLiteLLM() {
	prices := `{"claude-sonnet-4-5": {
		"input_cost_per_token": 3e-06,
		"output_cost_per_token": 1.5e-05,
		"input_cost_per_token_above_200k_tokens": 6e-06,
		"output_cost_per_pixel": 1e-09,
		"max_tokens": 64000
	}}`
	entries, report, err := toll.ImportLiteLLM(strings.NewReader(prices))
	if err != nil {
		log.Fatal(err)
	}
	p := entries[0].Price
	fmt.Println(entries[0].Model, p.Rates[toll.InputTokens], p.Rates[toll.OutputTokens], p.Tiers[0].Above, p.Tiers[0].Rates[toll.InputTokens])
	fmt.Println(report.UnknownKeys)
	// Output:
	// claude-sonnet-4-5 3 15 200000 6
	// map[output_cost_per_pixel:1]
}
