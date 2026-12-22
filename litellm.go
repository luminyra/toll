package toll

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/luminyra/errs"
)

// LiteLLMReport describes what [ImportLiteLLM] left out.
type LiteLLMReport struct {
	// Models is the number of models imported.
	Models int
	// Skipped lists the models that had no price this package
	// understands, or whose name repeats another's apart from case.
	Skipped []string
	// UnknownKeys counts, per price key that was not imported, the models
	// that had it, such as "output_cost_per_pixel".
	UnknownKeys map[string]int
}

// liteLLMBase maps LiteLLM's per-unit price keys to meters.
var liteLLMBase = map[string]Meter{
	"input_cost_per_token":                      InputTokens,
	"output_cost_per_token":                     OutputTokens,
	"cache_read_input_token_cost":               CacheReadTokens,
	"cache_creation_input_token_cost":           CacheWrite5mTokens,
	"cache_creation_input_token_cost_above_1hr": CacheWrite1hTokens,
	// OpenAI's long cache lifetime; no model has both.
	"cache_creation_input_token_cost_above_12hr": CacheWrite1hTokens,
	"output_cost_per_reasoning_token":            ReasoningTokens,
	"input_cost_per_audio_token":                 AudioInputTokens,
	"output_cost_per_audio_token":                AudioOutputTokens,
	"input_cost_per_image":                       Images,
	"output_cost_per_image":                      OutputImages,
	"input_cost_per_request":                     Requests,
	"input_cost_per_query":                       Requests,
	"input_cost_per_second":                      AudioSeconds,
	"input_cost_per_audio_per_second":            AudioSeconds,
	"input_cost_per_character":                   InputCharacters,
	"output_cost_per_second":                     Seconds,
}

// liteLLMServiceTiers maps LiteLLM's key suffixes to service tier names.
var liteLLMServiceTiers = map[string]string{
	"priority":  "priority",
	"flex":      "flex",
	"batches":   "batch",
	"ultrafast": "ultrafast",
	"balanced":  "balanced",
}

// liteLLMJSON accepts what the encoding/json v1 decoder accepted, so that a
// duplicate key or a stray invalid byte in the community-maintained file
// does not fail the whole import. A duplicate key keeps its last value.
var liteLLMJSON = json.JoinOptions(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))

var liteLLMKey = regexp.MustCompile(`^(.+?)(?:_above_(\d+)k_tokens)?(?:_(priority|flex|batches|ultrafast|balanced))?$`)

// ImportLiteLLM reads prices in the format of LiteLLM's
// model_prices_and_context_window.json, an object of model names to
// objects of USD prices per unit, and returns one [Entry] per model with
// its base, long-context ("_above_200k_tokens") and service tier
// ("_priority", "_flex", "_batches") rates.
//
// Prices convert to exact rates through their decimal text, rounded half
// up to a millionth of a dollar per million units; no float arithmetic is
// involved. search_context_cost_per_query imports its medium price as
// [WebSearchCalls]. Keys that do not name a price are ignored, and price
// keys this package does not map are counted in the report, as are
// models left without any price. The "sample_spec" entry is skipped.
// Entries are sorted by model name.
func ImportLiteLLM(r io.Reader) ([]Entry, LiteLLMReport, error) {
	var doc map[string]map[string]jsontext.Value
	if err := json.UnmarshalRead(r, &doc, liteLLMJSON); err != nil {
		return nil, LiteLLMReport{}, errs.Wrap(err, "toll: read LiteLLM prices")
	}
	report := LiteLLMReport{UnknownKeys: map[string]int{}}
	var entries []Entry
	seen := map[string]bool{}
	for _, model := range slices.Sorted(maps.Keys(doc)) {
		if model == "sample_spec" {
			continue
		}
		fields := doc[model]
		var p Price
		priced := false
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			if !strings.Contains(key, "cost") {
				continue
			}
			raw := fields[key]
			if key == "search_context_cost_per_query" {
				var sizes map[string]jsontext.Value
				if json.Unmarshal(raw, &sizes, liteLLMJSON) == nil {
					if rate, ok := liteLLMRate(sizes["search_context_size_medium"]); ok {
						setRate(&p, WebSearchCalls, rate, 0, "")
						priced = true
						continue
					}
				}
				report.UnknownKeys[key]++
				continue
			}
			m := liteLLMKey.FindStringSubmatch(key)
			meter, ok := liteLLMBase[m[1]]
			if !ok {
				report.UnknownKeys[key]++
				continue
			}
			rate, ok := liteLLMRate(raw)
			if !ok {
				if string(raw) != "null" {
					report.UnknownKeys[key]++
				}
				continue
			}
			var above int64
			if m[2] != "" {
				k, err := strconv.ParseInt(m[2], 10, 32)
				if err != nil {
					report.UnknownKeys[key]++
					continue
				}
				above = k * 1000
			}
			setRate(&p, meter, rate, above, liteLLMServiceTiers[m[3]])
			priced = true
		}
		lower := strings.ToLower(model)
		if !priced || seen[lower] {
			report.Skipped = append(report.Skipped, model)
			continue
		}
		seen[lower] = true
		entries = append(entries, Entry{Model: model, Price: p})
	}
	report.Models = len(entries)
	return entries, report, nil
}

// liteLLMRate converts a JSON number or numeric string of dollars per unit
// to a Rate.
func liteLLMRate(raw jsontext.Value) (Rate, bool) {
	text := string(raw)
	if raw.Kind() == '"' {
		if json.Unmarshal(raw, &text, liteLLMJSON) != nil {
			return 0, false
		}
	} else if raw.Kind() != '0' {
		return 0, false
	}
	v, _, err := parseScaled(strings.TrimSpace(text), 12)
	if err != nil || v < 0 {
		return 0, false
	}
	return Rate(v), true
}

func setRate(p *Price, m Meter, r Rate, above int64, serviceTier string) {
	put := func(rates *map[Meter]Rate) {
		if *rates == nil {
			*rates = map[Meter]Rate{}
		}
		(*rates)[m] = r
	}
	tiers := &p.Tiers
	if serviceTier != "" {
		if p.ServiceTiers == nil {
			p.ServiceTiers = map[string]ServiceTier{}
		}
		st := p.ServiceTiers[serviceTier]
		defer func() { p.ServiceTiers[serviceTier] = st }()
		if above == 0 {
			put(&st.Rates)
			return
		}
		tiers = &st.Tiers
	} else if above == 0 {
		put(&p.Rates)
		return
	}
	for i := range *tiers {
		if (*tiers)[i].Above == above {
			put(&(*tiers)[i].Rates)
			return
		}
	}
	*tiers = append(*tiers, Tier{Above: above, Rates: map[Meter]Rate{m: r}})
	slices.SortFunc(*tiers, func(a, b Tier) int { return cmp.Compare(a.Above, b.Above) })
}
