package toll

import (
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/luminyra/errs"
)

// Entry prices one model in a [Catalog].
type Entry struct {
	// Model is the model name, or a pattern in which each * matches any
	// run of characters, such as "claude-sonnet-4-5*". Names compare
	// without regard to ASCII case.
	Model string `json:"model"`
	// Aliases are more names or patterns for the same price.
	Aliases []string `json:"aliases,omitempty"`
	// From is when the price takes effect. Zero means it always applied.
	// Several entries for one name with different From dates keep a price
	// history, so that a request is billed at the price of its time.
	From time.Time `json:"from,omitzero"`
	// Price is the price.
	Price Price `json:"price"`
}

// Catalog finds the price of a model by name. Lookups are safe for
// concurrent use with each other and with [Catalog.Replace], which swaps
// the whole table at once, for prices loaded from a file that changes.
type Catalog struct {
	table atomic.Pointer[catalogTable]
}

type version struct {
	from  time.Time
	price Price
}

type pattern struct {
	glob     string
	parts    []string
	literal  int // non-wildcard bytes, for specificity
	order    int
	versions []version
}

type catalogTable struct {
	entries  []Entry
	exact    map[string][]version
	patterns []pattern
}

// NewCatalog returns a catalog of the entries. It fails with
// [ErrInvalidCatalog] when a name is empty or has two prices from the same
// time, and with [ErrNegative] for a negative rate.
func NewCatalog(entries []Entry) (*Catalog, error) {
	c := &Catalog{}
	if err := c.Replace(entries); err != nil {
		return nil, err
	}
	return c, nil
}

// Replace swaps the catalog's entries for new ones, validated as by
// [NewCatalog]. On error the catalog keeps its previous entries.
func (c *Catalog) Replace(entries []Entry) error {
	t := &catalogTable{exact: make(map[string][]version)}
	byGlob := map[string]int{}
	for i, e := range entries {
		if err := e.Price.Validate(); err != nil {
			return errs.Wrap(err, "", slog.String("model", e.Model))
		}
		e.Price = e.Price.clone()
		e.Aliases = slices.Clone(e.Aliases)
		t.entries = append(t.entries, e)
		for _, name := range append([]string{e.Model}, e.Aliases...) {
			name = strings.ToLower(name)
			if name == "" {
				return errs.Wrap(ErrInvalidCatalog, "toll: empty model name", slog.Int("entry", i))
			}
			v := version{from: e.From, price: e.Price}
			if !strings.Contains(name, "*") {
				if slices.ContainsFunc(t.exact[name], func(o version) bool { return o.from.Equal(v.from) }) {
					return errs.Wrap(ErrInvalidCatalog, "toll: duplicate price", slog.String("model", name))
				}
				t.exact[name] = append(t.exact[name], v)
				continue
			}
			j, ok := byGlob[name]
			if !ok {
				j = len(t.patterns)
				byGlob[name] = j
				t.patterns = append(t.patterns, pattern{glob: name, parts: strings.Split(name, "*"), literal: len(name) - strings.Count(name, "*"), order: j})
			}
			p := &t.patterns[j]
			if slices.ContainsFunc(p.versions, func(o version) bool { return o.from.Equal(v.from) }) {
				return errs.Wrap(ErrInvalidCatalog, "toll: duplicate price", slog.String("model", name))
			}
			p.versions = append(p.versions, v)
		}
	}
	newest := func(a, b version) int { return b.from.Compare(a.from) }
	for _, vs := range t.exact {
		slices.SortStableFunc(vs, newest)
	}
	for i := range t.patterns {
		slices.SortStableFunc(t.patterns[i].versions, newest)
	}
	slices.SortStableFunc(t.patterns, func(a, b pattern) int {
		if a.literal != b.literal {
			return b.literal - a.literal
		}
		return a.order - b.order
	})
	c.table.Store(t)
	return nil
}

// Lookup returns the price of model in effect at time at, or now when at
// is zero. An exact name wins over patterns, and among matching patterns
// the one with the most literal characters, then the earliest, wins. A
// name or pattern whose prices all start after at does not match. Do not
// modify the maps of the returned price.
func (c *Catalog) Lookup(model string, at time.Time) (Price, bool) {
	t := c.table.Load()
	if t == nil {
		return Price{}, false
	}
	if at.IsZero() {
		at = time.Now()
	}
	model = strings.ToLower(model)
	if vs, ok := t.exact[model]; ok {
		if p, ok := effective(vs, at); ok {
			return p, true
		}
	}
	for _, p := range t.patterns {
		if match(p.parts, model) {
			if price, ok := effective(p.versions, at); ok {
				return price, true
			}
		}
	}
	return Price{}, false
}

// Entries returns a copy of the catalog's entries.
func (c *Catalog) Entries() []Entry {
	t := c.table.Load()
	if t == nil {
		return nil
	}
	out := make([]Entry, len(t.entries))
	for i, e := range t.entries {
		e.Price = e.Price.clone()
		e.Aliases = slices.Clone(e.Aliases)
		out[i] = e
	}
	return out
}

func effective(vs []version, at time.Time) (Price, bool) {
	for _, v := range vs {
		if !v.from.After(at) {
			return v.price, true
		}
	}
	return Price{}, false
}

// match reports whether s matches a pattern split at its wildcards, each of
// which matches any run of bytes, including none.
func match(parts []string, s string) bool {
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return strings.HasSuffix(s, last)
}
