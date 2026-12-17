package apiserver

// Structured predicate search (oz dec 16 2026): fields as data,
// compiled daemon-side before limit/pagination. Schema and
// validation mirror bouncer/predicate.py exactly; spec in
// go/PREDICATE-SEARCH.md. Unknown fields reject at json decode
// (DisallowUnknownFields in the handler) and here.

import (
	"fmt"
	"strings"
)

// SearchPredicate is the structured search filter. All fields
// optional; empty predicate + empty Q is a handler 400.
type SearchPredicate struct {
	Q            string   `json:"q,omitempty"`
	Types        []string `json:"types,omitempty"`
	TypesExclude []string `json:"types_exclude,omitempty"`
	NickIn       []string `json:"nick_in,omitempty"`
	NickNotIn    []string `json:"nick_not_in,omitempty"`
	Channels     []string `json:"channels,omitempty"`
	TextContains string   `json:"text_contains,omitempty"`
	TextWord     string   `json:"text_word,omitempty"`
	SinceTS      *float64 `json:"since_ts,omitempty"`
	UntilTS      *float64 `json:"until_ts,omitempty"`
}

// Empty reports whether no filter is set.
func (p SearchPredicate) Empty() bool {
	return p.Q == "" && len(p.Types) == 0 && len(p.TypesExclude) == 0 &&
		len(p.NickIn) == 0 && len(p.NickNotIn) == 0 &&
		len(p.Channels) == 0 && p.TextContains == "" &&
		p.TextWord == "" && p.SinceTS == nil && p.UntilTS == nil
}

// LegacyOnly: plain q search, the pre-predicate shape. The
// archive client keeps the GET path for these (rollback compat).
func (p SearchPredicate) LegacyOnly() bool {
	rest := p
	rest.Q = ""
	return rest.Empty()
}

func validateList(name string, items []string, cap int) error {
	if len(items) > cap {
		return fmt.Errorf("%s capped at %d entries", name, cap)
	}
	for _, item := range items {
		if strings.TrimSpace(item) == "" {
			return fmt.Errorf("%s entries must be non-empty strings", name)
		}
		if len(item) > 128 {
			return fmt.Errorf("%s entry over 128 chars", name)
		}
	}
	return nil
}

// Validate enforces the shared schema caps.
func (p SearchPredicate) Validate() error {
	for _, f := range []struct {
		name  string
		items []string
		cap   int
	}{
		{"types", p.Types, 16},
		{"types_exclude", p.TypesExclude, 16},
		{"nick_in", p.NickIn, 32},
		{"nick_not_in", p.NickNotIn, 32},
		{"channels", p.Channels, 32},
	} {
		if err := validateList(f.name, f.items, f.cap); err != nil {
			return err
		}
	}
	if len(p.Q) > 512 {
		return fmt.Errorf("q capped at 512 chars")
	}
	if len(p.TextContains) > 512 {
		return fmt.Errorf("text_contains capped at 512 chars")
	}
	if len(p.TextWord) > 128 {
		return fmt.Errorf("text_word capped at 128 chars")
	}
	if p.SinceTS != nil && *p.SinceTS < 0 {
		return fmt.Errorf("since_ts must be >= 0")
	}
	if p.UntilTS != nil && *p.UntilTS < 0 {
		return fmt.Errorf("until_ts must be >= 0")
	}
	if p.SinceTS != nil && p.UntilTS != nil && *p.SinceTS > *p.UntilTS {
		return fmt.Errorf("since_ts after until_ts")
	}
	return nil
}

// Query is the chaining builder (oz dec 16 2026): client code
// compiles chained calls to the predicate object, validated
// client-side. List methods accumulate; scalars overwrite.
type Query struct{ pred SearchPredicate }

// NewQuery starts a predicate builder.
func NewQuery() *Query { return &Query{} }

func (q *Query) Q(text string) *Query { q.pred.Q = text; return q }
func (q *Query) TypeIn(types ...string) *Query {
	q.pred.Types = append(q.pred.Types, types...)
	return q
}
func (q *Query) TypeNotIn(types ...string) *Query {
	q.pred.TypesExclude = append(q.pred.TypesExclude, types...)
	return q
}
func (q *Query) NickIn(nicks ...string) *Query {
	q.pred.NickIn = append(q.pred.NickIn, nicks...)
	return q
}
func (q *Query) NickNotIn(nicks ...string) *Query {
	q.pred.NickNotIn = append(q.pred.NickNotIn, nicks...)
	return q
}
func (q *Query) ChannelIn(channels ...string) *Query {
	q.pred.Channels = append(q.pred.Channels, channels...)
	return q
}
func (q *Query) Contains(text string) *Query {
	q.pred.TextContains = text
	return q
}
func (q *Query) Word(term string) *Query { q.pred.TextWord = term; return q }
func (q *Query) Since(ts float64) *Query { q.pred.SinceTS = &ts; return q }
func (q *Query) Until(ts float64) *Query { q.pred.UntilTS = &ts; return q }

// Build validates and returns the predicate; empty is an error.
func (q *Query) Build() (SearchPredicate, error) {
	if err := q.pred.Validate(); err != nil {
		return SearchPredicate{}, err
	}
	if q.pred.Empty() {
		return SearchPredicate{}, fmt.Errorf("empty predicate")
	}
	return q.pred, nil
}
