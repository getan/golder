package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func TestHistorySearchFindsCompactedAndSiblingEntries(t *testing.T) {
	s := newStore(t)
	h := SessionHeader{ID: "search"}
	u := func(s string) agentcore.Message {
		return agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(s)})
	}
	leaf, err := s.AppendBranch(h, "", agentcore.MessageList{u("old 配置文件 needle"), u(" recent unrelated input")})
	if err != nil {
		t.Fatal(err)
	}
	_, entries, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendBranch(h, entries[0].ID, agentcore.MessageList{u("sibling Needle")}); err != nil {
		t.Fatal(err)
	}
	marker, err := s.AppendCompaction(h, leaf, 2, nil, agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "needle duplicate", KeptCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendBranch(h, marker, agentcore.MessageList{u("latest needle")}); err != nil {
		t.Fatal(err)
	}
	search := func(query string, opts HistorySearchOptions) HistorySearchResult {
		t.Helper()
		result, err := SearchHistory(context.Background(), s.Dir(), h.ID, query, opts, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := search("NEEDLE", HistorySearchOptions{Limit: 2})
	if len(first.Hits) != 2 || !strings.Contains(first.Hits[0].Snippet, "latest") || !strings.Contains(first.Hits[1].Snippet, "sibling") || first.NextBeforeLine == 0 {
		t.Fatalf("first page: %+v", first)
	}
	older := search("needle", HistorySearchOptions{Limit: 2, BeforeLine: first.NextBeforeLine})
	if len(older.Hits) != 1 || older.Hits[0].EntryID != entries[0].ID || older.NextBeforeLine != 0 {
		t.Fatalf("older page: %+v", older)
	}
	if res := search("配置文件", HistorySearchOptions{}); len(res.Hits) != 1 {
		t.Fatalf("CJK query: %+v", res)
	}
}

func TestHistorySearchPaginatesWithinTransaction(t *testing.T) {
	s := newStore(t)
	h := SessionHeader{ID: "search-transaction"}
	user := func(text string) agentcore.Message {
		return agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(text)})
	}
	leaf, err := s.AppendBranch(h, "", agentcore.MessageList{user("root")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendBranch(h, leaf, agentcore.MessageList{user("needle one"), user("needle two"), user("needle three")}); err != nil {
		t.Fatal(err)
	}
	first, err := SearchHistory(context.Background(), s.Dir(), h.ID, "needle", HistorySearchOptions{Limit: 2}, nil)
	if err != nil || len(first.Hits) != 2 || first.NextBeforeLine == 0 {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	second, err := SearchHistory(context.Background(), s.Dir(), h.ID, "needle", HistorySearchOptions{Limit: 2, BeforeLine: first.NextBeforeLine}, nil)
	if err != nil || len(second.Hits) != 1 || !strings.Contains(second.Hits[0].Snippet, "one") {
		t.Fatalf("second page: %+v, %v", second, err)
	}
}

func TestHistorySearchLegacyRedactionAndSkippedLines(t *testing.T) {
	s := newStore(t)
	data := `{"id":"old","version":2}` + "\n" +
		`{"role":"compaction","summary":"legacy recap"}` + "\n" + "broken line\n" +
		`{"role":"user","content":[{"type":"text","text":"phrase sk-` + strings.Repeat("z", 32) + `"}]}`
	if err := os.WriteFile(filepath.Join(s.Dir(), FileName("old")), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := SearchHistory(context.Background(), s.Dir(), "old", "phrase", HistorySearchOptions{}, nil)
	if err != nil || res.SkippedLines != 1 || len(res.Hits) != 1 || res.Hits[0].EntryID != "legacy-4" || strings.Contains(res.Hits[0].Snippet, "sk-") {
		t.Fatalf("legacy result: %+v, %v", res, err)
	}
	res, err = SearchHistory(context.Background(), s.Dir(), "old", "legacy recap", HistorySearchOptions{}, nil)
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Role != agentcore.RoleCompaction {
		t.Fatalf("legacy summary: %+v, %v", res, err)
	}
}
