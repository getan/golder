package memory

// buildFtsQuery builds an FTS5 MATCH expression from a free-form user query.
//
// FTS5's MATCH grammar has its own operators and special characters
// (`"`, `(`, `)`, `*`, `:`, `^`, `-`, `.`, `{`, `}`). Passing a raw user string
// containing any of these crashes the parser. We tokenize on non-word runs,
// wrap each token in phrase quotes (which turn it into a literal-word search
// that ignores FTS5 special chars), and OR-join.
//
// OR (not AND): AND-join requires EVERY query word to appear in a document, so
// a single descriptive word the user added that is absent from the stored text
// zeroes the whole query even when most tokens match. OR lets BM25 rank by how
// many / how rare the matched tokens are; the caller applies a relative score
// floor to drop common-word-only noise (see Store.Search).
//
// Returns "" when no usable tokens are extracted. Callers treat that as "empty
// query, no results" and send no SQL.
func buildFtsQuery(raw string) string {
	var terms []string
	seen := make(map[string]struct{})
	add := func(term string) {
		term = removeQuotes(term)
		if term == "" {
			return
		}
		if _, ok := seen[term]; ok {
			return
		}
		seen[term] = struct{}{}
		terms = append(terms, `"`+term+`"`)
	}
	for _, unit := range searchUnits(raw) {
		runes := []rune(unit)
		if len(runes) > 0 && isCJK(runes[0]) {
			for _, term := range cjkQueryTerms(runes) {
				add(term)
			}
			continue
		}
		add(unit)
	}
	if len(terms) == 0 {
		return ""
	}

	out := terms[0]
	for _, q := range terms[1:] {
		out += " OR " + q
	}
	return out
}

// removeQuotes strips every double-quote character from s.
func removeQuotes(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r != '"' {
			out = append(out, r)
		}
	}
	return string(out)
}
