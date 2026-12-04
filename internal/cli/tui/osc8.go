package tui

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// webURLPattern finds the schemes Codex annotates. mailto and local files are
// deliberately absent: a terminal should not hand those to an opener.
var webURLPattern = regexp.MustCompile(`https?://`)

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
	if s == "" || !strings.Contains(s, "http") {
		return s
	}
	lines := strings.Split(s, "\n")
	plains := make([]string, len(lines))
	for i, line := range lines {
		plains[i], _ = visibleWithOrigins(line)
	}
	for i, line := range lines {
		next := ""
		if i+1 < len(lines) {
			next = plains[i+1]
		}
		lines[i] = linkifyOSC8Line(line, next)
	}
	return strings.Join(lines, "\n")
}

func linkifyOSC8Line(line, nextPlain string) string {
	plain, orig := visibleWithOrigins(line)
	spans := webURLSpans(plain)
	if len(spans) == 0 {
		return line
	}
	var b strings.Builder
	last := 0
	for _, span := range spans {
		if span.end == len(plain) && strings.TrimSpace(nextPlain) != "" {
			// The URL reaches the wrap boundary; linking it could open a
			// truncated destination if the wrap split the URL itself.
			continue
		}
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
		if start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:start])
			if !unicode.IsSpace(prev) && !strings.ContainsRune("([{<'\"", prev) {
				continue
			}
		}
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			if unicode.IsSpace(r) || strings.ContainsRune("<>\"'`", r) {
				break
			}
			end += size
		}
		for start < end {
			r, size := utf8.DecodeRuneInString(text[start:end])
			if !strings.ContainsRune("()[]{},.;!<>'\"", r) {
				break
			}
			start += size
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
