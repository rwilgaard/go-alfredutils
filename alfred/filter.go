package alfred

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"go.deanishe.net/fuzzy"
)

// MatchWeight is how much a match on one of an item's fields counts in
// Filter and Rank.
type MatchWeight int

const (
	// MatchPrimary is for the field users search by, usually the name. Without
	// a MatchOn(MatchPrimary, …) call, an item's Match text or title is used.
	MatchPrimary MatchWeight = iota
	// MatchSecondary is for supporting text such as a URL or path.
	MatchSecondary
	// MatchMeta is for grouping text such as a folder, vault or category.
	MatchMeta
)

// weights are the scores for an exact, prefix, contains and fuzzy match on a field.
type weights struct{ exact, prefix, contains, fuzzy float64 }

// The tiers are far enough apart that a stronger kind of match on a field
// always beats a weaker one, whatever the fuzzy score or usage boost adds.
var (
	fieldWeights = [...]weights{
		MatchPrimary:   {1000, 500, 200, 100},
		MatchSecondary: {100, 50, 30, 10},
		MatchMeta:      {50, 30, 20, 5},
	}
	// phraseWeights score a multi-word query as one phrase against the primary fields.
	phraseWeights = weights{2000, 1000, 400, 200}
)

// exactBonus is for a word equal to a MatchExact value. Those only match
// exactly: IDs are random, so partial or fuzzy hits on them are noise.
const exactBonus = 800

// usageWeight scales the usage boost. Heavy use (score ~50) adds ~280, enough
// to reorder items within a match tier but not to lift a contains match over a
// prefix match (a 300 gap).
const usageWeight = 50

// MatchField is one field Filter and Rank match a query against.
type MatchField struct {
	Text   string
	Weight MatchWeight
}

// Match is what Rank matches a value on: the same parts an Item has for
// Filter.
type Match struct {
	// ID identifies the value for usage ranking, like an item's UID. Empty
	// means no usage boost.
	ID string
	// Fields are matched against the query words. A multi-word query also
	// earns a bonus when the whole phrase matches a MatchPrimary field.
	Fields []MatchField
	// Exact values match only when a query word equals one, ignoring case,
	// like MatchExact.
	Exact []string
}

// filterConfig is what Filter needs beyond the items. FatalError keeps it
// when it replaces the response.
type filterConfig struct {
	fuzzyOpts []fuzzy.Option
	noFuzzy   bool
	usage     *Usage
}

// FuzzyMatch turns fuzzy matching in Filter and Rank on or off. It is on by
// default; off, only exact, prefix and substring matches count.
func (r *Response) FuzzyMatch(on bool) *Response {
	r.filter.noFuzzy = !on
	return r
}

// Filter keeps the items that match query, best first. Every word of the
// query must match at least one of an item's fields (see MatchOn), and an
// exact match beats a prefix match, which beats a substring match, which
// beats a fuzzy one. With WithUsage, often and recently used items move up
// within the same tier. Ties keep the order the items were added in.
//
// An empty query keeps every item, ordered by usage with WithUsage and left
// as it is without. Pinned items are never filtered or reordered.
func (r *Response) Filter(query string) {
	pinned, rest := partitionPinned(r.items)
	matches := make([]Match, len(rest))
	for i, it := range rest {
		matches[i] = Match{ID: it.uid, Fields: it.fields(), Exact: it.exact}
	}
	items := pinned
	for _, i := range r.filter.rank(matches, query) {
		items = append(items, rest[i])
	}
	r.items = items
}

// Rank returns the items that match query, best first, ranked the way
// Filter ranks a Script Filter's items, including usage with WithUsage and
// FuzzyMatch. match describes each item. Use it for lists the workflow
// filters itself, such as an Alfred UI dataview, whose own filter keeps rows
// in their original order. items is left as it is.
//
// Rank is a function rather than a method because methods can't have type
// parameters.
func Rank[T any](wf *Workflow, items []T, query string, match func(T) Match) []T {
	matches := make([]Match, len(items))
	for i, it := range items {
		matches[i] = match(it)
	}
	order := wf.filter.rank(matches, query)
	out := make([]T, len(order))
	for i, j := range order {
		out[i] = items[j]
	}
	return out
}

// rank returns the indexes of the matches for query, best first. An empty
// query keeps them all, ordered by usage when there is any.
func (c filterConfig) rank(matches []Match, query string) []int {
	query = strings.ToLower(strings.TrimSpace(query))
	var scores map[string]float64
	if c.usage != nil {
		scores = c.usage.Scores()
	}
	boost := func(m Match) float64 {
		if m.ID == "" {
			return 0
		}
		return usageWeight * math.Log2(1+scores[m.ID])
	}

	type scored struct {
		index int
		score float64
	}
	var ranked []scored
	if query == "" {
		for i, m := range matches {
			ranked = append(ranked, scored{i, boost(m)})
		}
	} else {
		words := strings.Fields(query)
		for i, m := range matches {
			if s, ok := c.score(m, query, words); ok {
				ranked = append(ranked, scored{i, s + boost(m)})
			}
		}
	}
	slices.SortStableFunc(ranked, func(a, b scored) int { return cmp.Compare(b.score, a.score) })

	order := make([]int, len(ranked))
	for i, s := range ranked {
		order[i] = s.index
	}
	return order
}

// partitionPinned splits items into pinned and the rest, keeping their order.
func partitionPinned(items []*Item) (pinned, rest []*Item) {
	for _, it := range items {
		if it.pinned {
			pinned = append(pinned, it)
		} else {
			rest = append(rest, it)
		}
	}
	return pinned, rest
}

// fields returns what Filter matches an item on. Without an explicit primary
// field, the Match text or title is the primary one.
func (it *Item) fields() []MatchField {
	if slices.ContainsFunc(it.matchFields, func(f MatchField) bool { return f.Weight == MatchPrimary }) {
		return it.matchFields
	}
	primary := it.title
	if it.match != nil {
		primary = *it.match
	}
	return append([]MatchField{{primary, MatchPrimary}}, it.matchFields...)
}

// score scores m against a lower-case query split into words.
func (c filterConfig) score(m Match, query string, words []string) (float64, bool) {
	var total float64
	// A multi-word query also earns a bonus when the whole phrase matches a primary field.
	if len(words) > 1 {
		for _, f := range m.Fields {
			if f.Weight == MatchPrimary {
				if s, ok := c.scoreField(f.Text, query, phraseWeights); ok {
					total += s
				}
			}
		}
	}
	for _, w := range words {
		s, ok := c.scoreWord(m, w)
		if !ok {
			return 0, false
		}
		total += s
	}
	return total, true
}

// scoreWord scores one lower-case query word against all of m's fields.
func (c filterConfig) scoreWord(m Match, word string) (float64, bool) {
	var total float64
	var matched bool
	for _, f := range m.Fields {
		if s, ok := c.scoreField(f.Text, word, fieldWeights[f.Weight]); ok {
			total += s
			matched = true
		}
	}
	for _, e := range m.Exact {
		if strings.EqualFold(e, word) {
			total += exactBonus
			matched = true
		}
	}
	return total, matched
}

// scoreField scores val against term, which must already be lower case.
func (c filterConfig) scoreField(val, term string, w weights) (float64, bool) {
	if val == "" {
		return 0, false
	}
	lower := strings.ToLower(val)
	if lower == term {
		return w.exact, true
	}

	var score float64
	var matched bool
	if strings.HasPrefix(lower, term) {
		score, matched = w.prefix, true
	} else if strings.Contains(lower, term) {
		score, matched = w.contains, true
	}
	if !c.noFuzzy {
		if res := fuzzy.Match(val, term, c.fuzzyOpts...); res.Match {
			score += w.fuzzy + res.Score
			matched = true
		}
	}
	return score, matched
}
