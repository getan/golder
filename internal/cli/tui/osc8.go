package tui

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// webURLPattern finds the schemes Codex annotates. mailto and local files are
// deliberately absent: a terminal should not hand those to an opener.
var webURLPattern = regexp.MustCompile(`https?://`)

// The scheme itself can wrap. A partial candidate at the end of a row must
// still match a complete source URL before it becomes clickable.
var renderedURLStart = regexp.MustCompile(`https?://|h[ttps:/]{0,6}[ \t]*$`)

type urlSpan struct {
	start, end int
	dest       string
}

// linkifyOSC8 wraps complete http/https URLs in OSC 8 hyperlinks. The escape
// sequences are zero-width, so rendered layout and selection columns do not
// change. A URL that runs to the end of a line followed by more content may be
// a hard-wrap fragment, so it is left unlinked rather than opening a truncated
// destination; a URL before a blank line or at the end is complete.
func linkifyOSC8(s string) string {
	return linkifyOSC8Targets(s, nil)
}

// linkifyOSC8FromSource links the rendered text using the complete URLs from
// its Markdown source. The renderer word-wraps a URL that does not fit on one
// line, so the rendered lines hold fragments ("https://example." followed by
// "com/path"): linking a fragment alone would open a truncated destination.
// Matching the fragments back to a complete source URL lets every line of the
// wrap carry the full destination, which is what a terminal click needs.
func linkifyOSC8FromSource(rendered, src string) string {
	return linkifyOSC8Targets(rendered, sourceWebURLs(src))
}

// wrapWebText links plain transcript text one logical line at a time. These
// wraps are ours, so unrelated source lines cannot be joined to make a URL.
func wrapWebText(s string, width int) string {
	if !strings.Contains(s, "http") {
		return WrapToWidth(s, width)
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = linkifyOSC8FromSource(WrapToWidth(line, width), line)
	}
	return strings.Join(lines, "\n")
}

// sourceWebURLs returns the complete web URLs written in Markdown source.
func sourceWebURLs(src string) []string {
	targets := []string{}
	seen := make(map[string]bool)
	for _, span := range webURLSpans(src) {
		if seen[span.dest] {
			continue
		}
		seen[span.dest] = true
		targets = append(targets, span.dest)
	}
	return targets
}

func linkifyOSC8Targets(s string, targets []string) string {
	// A nil slice means the caller has no source. An empty non-nil slice
	// means the source contains no links: never promote a rendered fragment.
	if s == "" || len(targets) == 0 && (targets != nil || !strings.Contains(s, "http")) {
		return s
	}
	if len(targets) > 1 {
		targets = append([]string(nil), targets...)
		sort.SliceStable(targets, func(i, j int) bool { return len(targets[i]) > len(targets[j]) })
	}
	lines := strings.Split(s, "\n")
	plains := make([]string, len(lines))
	origs := make([][]int, len(lines))
	for i, line := range lines {
		plains[i], origs[i] = visibleWithOrigins(line)
	}
	spans := make([][]urlSpan, len(lines))
	for i := range lines {
		if targets != nil {
			for _, loc := range renderedURLStart.FindAllStringIndex(plains[i], -1) {
				start := loc[0]
				if !urlStartBoundary(plains[i], start) {
					continue
				}
				if overlapsURLSpan(spans[i], urlSpan{start: start, end: start + 1}) {
					continue
				}
				wrapped, ok := matchWrappedURL(plains, i, start, targets)
				if !ok {
					continue
				}
				for _, span := range wrapped {
					spans[span.line] = append(spans[span.line],
						urlSpan{start: span.start, end: span.end, dest: span.dest})
				}
			}
			continue
		}
		for _, span := range webURLSpans(plains[i]) {
			if span.end == len(plains[i]) && i+1 < len(lines) && strings.TrimSpace(plains[i+1]) != "" {
				// The URL reaches the wrap boundary; linking it could open a
				// truncated destination if the wrap split the URL itself.
				continue
			}
			spans[i] = append(spans[i], span)
		}
	}
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(applyURLSpans(line, origs[i], spans[i]))
	}
	return b.String()
}

// wrappedURLSpan is one rendered line's fragment of a URL that wraps.
type wrappedURLSpan struct {
	line       int
	start, end int
	dest       string
}

// matchWrappedURL reassembles a URL the renderer hard-wrapped: the first
// fragment starts at a scheme on line and runs to the trimmed end of that
// line, and the following lines continue it. It returns one span per line,
// but only when the fragments join into a URL present in the source followed
// by a real boundary: a line that merely looks like a continuation cannot
// invent a link, and a shorter URL cannot claim a longer one's prefix.
func matchWrappedURL(plains []string, line, start int, targets []string) ([]wrappedURLSpan, bool) {
	if line < 0 || line >= len(plains) || start < 0 || start >= len(plains[line]) {
		return nil, false
	}
	var fragments []wrappedURLSpan
	var joined strings.Builder
	var best string
	var bestRows, bestEnd int
	for cur := line; cur < len(plains); cur++ {
		offset := start
		if cur > line {
			body := strings.TrimLeft(plains[cur], " \t")
			quoted := strings.HasPrefix(body, "│")
			for strings.HasPrefix(body, "│") {
				body = strings.TrimLeft(strings.TrimPrefix(body, "│"), " \t")
			}
			if quoted && body == "" {
				continue // hard-wrap can leave Glamour's quote gutter alone
			}
			offset = len(plains[cur]) - len(body)
		}
		frag := strings.TrimRight(plains[cur][offset:], " \t")
		if frag == "" {
			break
		}
		fragments = append(fragments, wrappedURLSpan{line: cur, start: offset, end: offset + len(frag)})
		joined.WriteString(frag)
		accum := joined.String()
		continues := false
		for _, target := range targets {
			if len(target) > len(accum) && strings.HasPrefix(target, accum) {
				continues = true
			}
			if !strings.HasPrefix(accum, target) {
				continue
			}
			end := len(target) - (len(accum) - len(frag))
			if end <= 0 {
				continue
			}
			remainder := accum[len(target):]
			if remainder != "" {
				r, _ := utf8.DecodeRuneInString(remainder)
				if !urlBoundary(r) {
					continue
				}
			}
			best, bestRows, bestEnd = target, len(fragments), offset+end
			break // targets are sorted longest first
		}
		// Keep a shorter URL ending at the wrap as a fallback, but look
		// for a longer match on the continuation rows before returning it.
		if !continues {
			break
		}
	}
	if best == "" {
		return nil, false
	}
	fragments = fragments[:bestRows]
	fragments[bestRows-1].end = bestEnd
	for i := range fragments {
		fragments[i].dest = best
	}
	return fragments, true
}

// urlBoundary reports whether r can follow a URL rather than continue it.
func urlBoundary(r rune) bool {
	if urlProsePunctuation(r) || strings.ContainsRune("`│", r) {
		return true
	}
	return unicode.IsSpace(r) || strings.ContainsRune(".,;:!?'\")]}>", r)
}

// applyURLSpans writes the hyperlinks over one rendered line.
func applyURLSpans(line string, orig []int, spans []urlSpan) string {
	if len(spans) == 0 {
		return line
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var b strings.Builder
	last := 0
	for _, span := range spans {
		start, end := orig[span.start], orig[span.end]
		if start < last || end <= start {
			continue
		}
		b.WriteString(line[last:start])
		b.WriteString("\x1b]8;;")
		b.WriteString(span.dest)
		b.WriteString("\x07")
		b.WriteString(line[start:end])
		b.WriteString("\x1b]8;;\x07")
		last = end
	}
	b.WriteString(line[last:])
	return b.String()
}

func overlapsURLSpan(spans []urlSpan, span urlSpan) bool {
	for _, existing := range spans {
		if span.start < existing.end && existing.start < span.end {
			return true
		}
	}
	return false
}

// urlStartBoundary reports whether text[start] begins a URL rather than the
// middle of a word that happens to contain "http".
func urlStartBoundary(text string, start int) bool {
	if start <= 0 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(text[:start])
	return unicode.IsSpace(prev) || strings.ContainsRune("([{<'\"`│", prev) || urlProsePunctuation(prev)
}

// Common CJK prose delimiters and curly quotes, not arbitrary Unicode: a
// URL can legitimately contain non-ASCII text in its host, path or query.
func urlProsePunctuation(r rune) bool {
	return strings.ContainsRune("。，、；：！？（）【】《》「」『』“”‘’", r)
}

// visibleWithOrigins returns the line without ANSI control sequences and a map
// from each plain byte offset to its byte offset in line. The trailing entry is
// len(line), so a span ending at the plain text's end maps to the line's end.
func visibleWithOrigins(line string) (string, []int) {
	plain := make([]byte, 0, len(line))
	orig := make([]int, 0, len(line)+1)
	for i := 0; i < len(line); {
		if line[i] == 0x1b {
			i = skipANSISequence(line, i)
			continue
		}
		_, size := utf8.DecodeRuneInString(line[i:])
		if size < 1 {
			size = 1
		}
		start := len(plain)
		plain = append(plain, line[i:i+size]...)
		for j := start; j < len(plain); j++ {
			orig = append(orig, i)
		}
		i += size
	}
	orig = append(orig, len(line))
	return string(plain), orig
}

func skipANSISequence(s string, i int) int {
	if i+1 >= len(s) {
		return i + 1
	}
	switch s[i+1] {
	case '[':
		j := i + 2
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j < len(s) {
			j++
		}
		return j
	case ']':
		j := i + 2
		for j < len(s) {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return j
	default:
		return i + 2
	}
}

func webURLSpans(text string) []urlSpan {
	var spans []urlSpan
	for _, loc := range webURLPattern.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if !urlStartBoundary(text, start) {
			continue
		}
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			if unicode.IsSpace(r) || strings.ContainsRune("<>\"'`│…", r) || urlProsePunctuation(r) {
				break
			}
			end += size
		}
		for end > start {
			r, size := utf8.DecodeLastRuneInString(text[start:end])
			trim := strings.ContainsRune(".,;:!?'\"", r)
			if strings.ContainsRune(")]}>", r) {
				trim = unmatchedClosing(text[start:end], r)
			}
			if !trim {
				break
			}
			end -= size
		}
		if end <= start {
			continue
		}
		dest, ok := webDestination(text[start:end])
		if !ok {
			continue
		}
		spans = append(spans, urlSpan{start: start, end: end, dest: dest})
	}
	return spans
}

func unmatchedClosing(candidate string, closing rune) bool {
	opening := map[rune]rune{')': '(', ']': '[', '}': '{', '>': '<'}[closing]
	if opening == 0 {
		return false
	}
	return strings.Count(candidate, string(closing)) > strings.Count(candidate, string(opening))
}

func webDestination(raw string) (string, bool) {
	safe := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
	u, err := url.Parse(safe)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	return safe, true
}
