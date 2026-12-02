package memory

import (
	"strings"
	"unicode"
)

// searchUnits splits a free-form query into Latin word runs and CJK runs.
// Keeping the scripts separate lets the FTS query expand CJK into n-grams
// without splitting English words or code identifiers.
func searchUnits(raw string) []string {
	var out []string
	var word, cjk []rune
	flushWord := func() {
		if len(word) > 0 {
			out = append(out, string(word))
			word = word[:0]
		}
	}
	flushCJK := func() {
		if len(cjk) > 0 {
			out = append(out, string(cjk))
			cjk = cjk[:0]
		}
	}
	for _, r := range raw {
		switch {
		case isCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			flushCJK()
			word = append(word, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

func isCJK(r rune) bool {
	return r >= 0x4E00 && r <= 0x9FFF || // CJK Unified Ideographs
		r >= 0x3400 && r <= 0x4DBF || // Extension A
		r >= 0xF900 && r <= 0xFAFF || // Compatibility Ideographs
		r >= 0x3040 && r <= 0x30FF || // Hiragana / Katakana
		r >= 0xAC00 && r <= 0xD7AF // Hangul syllables
}

// cjkQueryTerms returns the query terms that can match the indexed CJK
// n-grams. One-character runs keep the character; longer runs use bigrams and
// trigrams, which are indexed for every CJK run in the body.
func cjkQueryTerms(runes []rune) []string {
	if len(runes) == 1 {
		return []string{string(runes)}
	}
	var out []string
	seen := make(map[string]struct{})
	add := func(term string) {
		if _, ok := seen[term]; ok {
			return
		}
		seen[term] = struct{}{}
		out = append(out, term)
	}
	for i := 0; i+1 < len(runes); i++ {
		add(string(runes[i : i+2]))
	}
	for i := 0; i+2 < len(runes); i++ {
		add(string(runes[i : i+3]))
	}
	return out
}

// searchText indexes CJK unigrams, bigrams and trigrams. It deliberately does
// not duplicate Latin words: the FTS body column already indexes those.
func searchText(body string) string {
	var b strings.Builder
	for _, unit := range searchUnits(body) {
		runes := []rune(unit)
		if len(runes) == 0 || !isCJK(runes[0]) {
			continue
		}
		seen := make(map[string]struct{})
		add := func(term string) {
			if _, ok := seen[term]; ok {
				return
			}
			seen[term] = struct{}{}
			b.WriteString(term)
			b.WriteByte(' ')
		}
		for i, r := range runes {
			add(string(r))
			if i+1 < len(runes) {
				add(string(runes[i : i+2]))
			}
			if i+2 < len(runes) {
				add(string(runes[i : i+3]))
			}
		}
	}
	return b.String()
}

// fallbackSnippet supplies a body excerpt when FTS could not produce a snippet
// from the indexed body column (the common case for CJK n-gram queries, which
// match the auxiliary search_text column instead).
func fallbackSnippet(query, body string) string {
	body = strings.TrimSpace(body)
	if body == "" || len(body) <= 240 {
		return body
	}
	lower := strings.ToLower(body)
	index := -1
	for _, unit := range searchUnits(query) {
		if i := strings.Index(lower, strings.ToLower(unit)); i >= 0 {
			index = i
			break
		}
	}
	if index < 0 {
		return "..." + body[:240] + "..."
	}
	start := index - 60
	if start < 0 {
		start = 0
	}
	end := start + 240
	if end > len(body) {
		end = len(body)
	}
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "..."
	}
	if end < len(body) {
		suffix = "..."
	}
	return prefix + body[start:end] + suffix
}
