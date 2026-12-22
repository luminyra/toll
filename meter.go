package toll

import (
	"cmp"
	"slices"
)

// Meter names something a request consumes and a price can charge for.
// Use the predefined meters where they fit and any other string for the
// rest, such as "video_seconds".
type Meter string

// Predefined meters. Token meters follow one convention so that a single
// usage report never counts a token twice: InputTokens excludes the tokens
// read from or written to a prompt cache, and ReasoningTokens is the part
// of OutputTokens spent on reasoning.
//
// Audio has two kinds of meter, for the two ways providers bill it: by
// tokens (AudioInputTokens, AudioOutputTokens) and by duration or text
// length (AudioSeconds, InputCharacters, Seconds). They measure the same
// audio, so fill the ones the provider bills by, or give a price rates
// for one kind only.
const (
	InputTokens        Meter = "input_tokens"          // prompt tokens, excluding cache reads and writes
	CacheReadTokens    Meter = "cache_read_tokens"     // prompt tokens read from a cache
	CacheWrite5mTokens Meter = "cache_write_5m_tokens" // prompt tokens written to a cache for its short lifetime: 5 minutes at Anthropic, 30 at OpenAI
	CacheWrite1hTokens Meter = "cache_write_1h_tokens" // prompt tokens written to a cache for its long lifetime: an hour at Anthropic, 12 at OpenAI
	OutputTokens       Meter = "output_tokens"         // generated tokens, including reasoning
	ReasoningTokens    Meter = "reasoning_tokens"      // the reasoning part of OutputTokens
	AudioInputTokens   Meter = "audio_input_tokens"    // audio prompt tokens, excluded from InputTokens
	AudioOutputTokens  Meter = "audio_output_tokens"   // generated audio tokens, excluded from OutputTokens
	Requests           Meter = "requests"              // calls
	Images             Meter = "images"                // images in the prompt
	OutputImages       Meter = "output_images"         // generated images
	AudioSeconds       Meter = "audio_seconds"         // seconds of input audio, as for transcription
	InputCharacters    Meter = "input_characters"      // characters of input text, as for speech synthesis
	Seconds            Meter = "seconds"               // seconds of processing or generated media, as for speech synthesis
	WebSearchCalls     Meter = "web_search_calls"      // web searches run by a built-in tool
)

// PromptMeters are the meters whose sum is the prompt size that a [Tier]
// with no On meters compares with its threshold.
var PromptMeters = []Meter{InputTokens, CacheReadTokens, CacheWrite5mTokens, CacheWrite1hTokens}

var meterOrder = map[Meter]int{
	InputTokens: 1, CacheReadTokens: 2, CacheWrite5mTokens: 3, CacheWrite1hTokens: 4,
	OutputTokens: 5, ReasoningTokens: 6, AudioInputTokens: 7, AudioOutputTokens: 8,
	Requests: 9, Images: 10, OutputImages: 11, AudioSeconds: 12, InputCharacters: 13, Seconds: 14, WebSearchCalls: 15,
}

// compareMeters orders predefined meters as declared, before other meters
// in byte order.
func compareMeters(a, b Meter) int {
	oa, ob := meterOrder[a], meterOrder[b]
	switch {
	case oa != 0 && ob != 0:
		return cmp.Compare(oa, ob)
	case oa != 0:
		return -1
	case ob != 0:
		return 1
	}
	return cmp.Compare(a, b)
}

// Usage is how much of each meter a request consumed.
type Usage map[Meter]int64

// Add adds the quantities of o to u, allocating u if it is nil, and returns u.
func (u Usage) Add(o Usage) Usage {
	if u == nil {
		u = make(Usage, len(o))
	}
	for m, q := range o {
		u[m] += q
	}
	return u
}

// sortedMeters returns the meters of u in display order.
func (u Usage) sortedMeters() []Meter {
	ms := make([]Meter, 0, len(u))
	for m := range u {
		ms = append(ms, m)
	}
	slices.SortFunc(ms, compareMeters)
	return ms
}
