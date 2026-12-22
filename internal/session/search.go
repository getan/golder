package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
)

type HistorySearchOptions struct {
	Limit      int
	BeforeLine int // exclusive; zero searches through EOF
}

type HistoryHit struct {
	EntryID  string
	ParentID string
	Line     int
	Role     string
	Snippet  string
}

type HistorySearchResult struct {
	SessionID      string
	Hits           []HistoryHit // newest first
	NextBeforeLine int          // zero means there are no more known matches
	SkippedLines   int          // malformed or oversized lines, not searched
}

// SearchHistory scans one saved JSONL file, including sibling branches and
// messages outside the model window. It holds only one line and a capped set
// of hits in memory; the normal whole-session loading limit does not apply.
// authorize, if supplied, checks the header of the same opened file before any
// transcript is searched.
func SearchHistory(ctx context.Context, dir, id, query string, opts HistorySearchOptions, authorize func(SessionHeader) bool) (HistorySearchResult, error) {
	var out HistorySearchResult
	if id != strings.TrimSpace(id) || ValidateID(id) != nil {
		return out, fmt.Errorf("invalid session ID")
	}
	query = strings.ToLower(strings.Join(strings.Fields(query), " "))
	if query == "" || utf8.RuneCountInString(query) > 256 || opts.BeforeLine < 0 {
		return out, fmt.Errorf("provide a 1–256 character query and a non-negative before_line")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 8
	}
	limit = min(limit, 20)
	if err := ctx.Err(); err != nil {
		return out, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return out, err
	}
	defer root.Close()
	name := FileName(id)
	info, err := root.Lstat(name)
	if err != nil {
		return out, err
	}
	if !info.Mode().IsRegular() {
		return out, fmt.Errorf("session history is not a regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		return out, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return out, fmt.Errorf("session history changed while opening; retry the lookup")
	}
	br := bufio.NewReaderSize(f, sessionScanBufInit)
	raw, _, oversized, err := readBoundedLine(br, sessionScanBufMax)
	if err != nil {
		return out, fmt.Errorf("session: read history header: %w", err)
	}
	var header SessionHeader
	if oversized || json.Unmarshal(raw, &header) != nil || header.Version < 1 || header.Version > SchemaVersion || header.ID != id {
		return out, fmt.Errorf("session: invalid or unsupported history header")
	}
	if authorize != nil && !authorize(header) {
		return out, fmt.Errorf("session history is outside the current project")
	}
	out.SessionID = id
	parent := ""
	matches := 0
	hits := make([]HistoryHit, limit)
	line := 1
	for {
		if err := ctx.Err(); err != nil {
			return HistorySearchResult{}, err
		}
		raw, _, oversized, err := readBoundedLine(br, sessionScanBufMax)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return HistorySearchResult{}, err
		}
		if oversized {
			line++
			out.SkippedLines++
			continue
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			line++
			continue
		}
		if header.Version >= 5 && raw[len(raw)-1] != '\n' && isTransactionTail(raw) {
			break
		}
		trimmed := bytes.TrimSpace(raw)
		items := []json.RawMessage{trimmed}
		if recordKind(trimmed) == recordTransaction {
			var tx transactionRecord
			if err := json.Unmarshal(trimmed, &tx); err != nil {
				line++
				out.SkippedLines++
				continue
			}
			items = tx.Records
		}
		for _, item := range items {
			line++
			if opts.BeforeLine > 0 && line >= opts.BeforeLine {
				break
			}
			if kind := recordKind(item); kind != "" {
				continue
			}
			e, err := historyEntry(item, header.Version, line, parent, header.UpdatedAt)
			if err != nil {
				out.SkippedLines++
				continue
			}
			parent = e.ID
			if e.FirstKeptEntryID != "" && e.Message.Role() == agentcore.RoleCompaction {
				continue
			}
			text := RedactText(historyText(redactMessage(redact.SeamSession, e.Message)))
			if excerpt := historyExcerpt(text, query); excerpt != "" {
				hits[matches%limit] = HistoryHit{e.ID, e.ParentID, line, e.Message.Role(), excerpt}
				matches++
			}
		}
		if opts.BeforeLine > 0 && line >= opts.BeforeLine {
			break
		}
	}
	for i := 0; i < min(matches, limit); i++ {
		out.Hits = append(out.Hits, hits[(matches-1-i)%limit])
	}
	if matches > limit {
		out.NextBeforeLine = out.Hits[len(out.Hits)-1].Line
	}
	return out, nil
}

func historyEntry(raw []byte, version, line int, parent string, ts time.Time) (Entry, error) {
	var e Entry
	if version >= 3 {
		err := json.Unmarshal(raw, &e)
		return e, err
	}
	var one agentcore.MessageList
	if err := json.Unmarshal(append(append([]byte{'['}, raw...), ']'), &one); err != nil {
		return e, err
	}
	if len(one) != 1 {
		return e, fmt.Errorf("not one legacy message")
	}
	return Entry{ID: legacyEntryID(line), ParentID: parent, Timestamp: ts, Message: one[0]}, nil
}

func historyText(msg agentcore.Message) string {
	switch m := msg.(type) {
	case agentcore.UserMessage:
		return agentcore.ContentToText(m.Content)
	case agentcore.AssistantMessage:
		var b strings.Builder
		b.WriteString(agentcore.ContentToText(m.Content))
		for _, call := range m.ToolCalls() {
			if call.Name == "session_search" {
				continue // don't match prior searches for the same phrase
			}
			fmt.Fprintf(&b, "\n%s %s", call.Name, call.Arguments)
		}
		return b.String()
	case agentcore.ToolResultMessage:
		if m.ToolName != "session_search" {
			return m.ToolName + " " + agentcore.ContentToText(m.Content)
		}
	case agentcore.CompactionMessage:
		return m.Summary // old versions may only have the inline summary
	}
	return ""
}

func historyExcerpt(text, query string) string {
	text = strings.Join(strings.Fields(text), " ")
	folded := strings.ToLower(text)
	loc := strings.Index(folded, query)
	if loc < 0 {
		return ""
	}
	// Case-folding can change UTF-8 byte lengths: use the folded prefix's rune
	// count, not its byte offset, when slicing the original string.
	at := utf8.RuneCountInString(folded[:loc])
	rs := []rune(text)
	start := max(0, at-30)
	end := min(len(rs), start+300)
	snippet := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, string(rs[start:end]))
	if start > 0 {
		snippet = "…" + snippet
	}
	if end < len(rs) {
		snippet += "…"
	}
	return snippet
}

// FormatHistorySearch is shared by the CLI and agent tool. Snippets are single
// lines with control characters removed; identifiers are quoted.
func FormatHistorySearch(w io.Writer, report HistorySearchResult) {
	fmt.Fprintf(w, "session %s: %d match(es), newest first\n", strconv.Quote(report.SessionID), len(report.Hits))
	for _, hit := range report.Hits {
		fmt.Fprintf(w, "line %d entry %s parent %s [%s] %s\n", hit.Line, strconv.Quote(hit.EntryID), strconv.Quote(hit.ParentID), hit.Role, hit.Snippet)
	}
	if report.NextBeforeLine != 0 {
		fmt.Fprintf(w, "More matches: search with before_line=%d\n", report.NextBeforeLine)
	}
	if report.SkippedLines != 0 {
		fmt.Fprintf(w, "Skipped %d malformed or oversized JSONL line(s); results may be incomplete.\n", report.SkippedLines)
	}
}
