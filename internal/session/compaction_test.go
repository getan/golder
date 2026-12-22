package session

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func TestCompactionAppendsWithStaleHeaderVersion(t *testing.T) {
	s := newStore(t)
	h := SessionHeader{ID: "compaction-append", UpdatedAt: time.Now()}
	user := func(text string) agentcore.Message {
		return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
	}
	leaf, err := s.AppendBranch(h, "", agentcore.MessageList{user("first"), user("second")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rename(h.ID, "kept name"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AppendCompaction(h, leaf, 2, nil, agentcore.CompactionMessage{
		RoleField: agentcore.RoleCompaction, Summary: "summary", KeptCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(s.path(h.ID))
	if err != nil || !bytes.HasPrefix(after, before) {
		t.Fatalf("compaction rewrote existing history: %v", err)
	}
	header, _, err := s.LoadEntries(h.ID)
	if err != nil || header.DisplayName != "kept name" {
		t.Fatalf("compaction lost metadata: %+v, %v", header, err)
	}
}

func TestCompactionPreservesEntriesAndProjectsEachBranch(t *testing.T) {
	s := newStore(t)
	h := SessionHeader{ID: "compact", UpdatedAt: time.Now()}
	u := func(text string) agentcore.Message {
		return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
	}
	original := agentcore.MessageList{u("first"), u("second"), u("third")}
	leaf, err := s.AppendBranch(h, "", original)
	if err != nil {
		t.Fatal(err)
	}
	_, initial, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.AppendBranch(h, initial[0].ID, agentcore.MessageList{u("sibling")})
	if err != nil {
		t.Fatal(err)
	}
	first := agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "first summary", KeptCount: 2}
	marker, err := s.AppendCompaction(h, leaf, 3, agentcore.MessageList{u("fourth")}, first)
	if err != nil {
		t.Fatal(err)
	}
	second := agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "updated summary", KeptCount: 3}
	// Keep an entry from before the previous marker and two newer entries.
	leaf2, err := s.AppendCompaction(h, marker, 3, agentcore.MessageList{u("fifth"), u("sixth")}, second)
	if err != nil {
		t.Fatal(err)
	}
	leaf2, err = s.AppendBranch(h, leaf2, agentcore.MessageList{u("seventh")})
	if err != nil {
		t.Fatal(err)
	}
	_, entries, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 10 || !reflect.DeepEqual(initial, entries[:3]) {
		t.Fatal("old entries changed, or retained messages were duplicated")
	}
	for _, tc := range []struct {
		leaf string
		want agentcore.MessageList
	}{
		{leaf, original},
		{sibling, agentcore.MessageList{u("first"), u("sibling")}},
		{marker, agentcore.MessageList{first, u("third"), u("fourth")}},
		{leaf2, agentcore.MessageList{second, u("fourth"), u("fifth"), u("sixth"), u("seventh")}},
	} {
		if got := ContextMessages(PathToLeaf(entries, tc.leaf)); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("context for %s = %#v; want %#v", tc.leaf, got, tc.want)
		}
	}
	_, transcript, err := s.LoadTranscript(h.ID)
	if want := append(original, u("fourth"), u("fifth"), u("sixth"), u("seventh")); err != nil || !reflect.DeepEqual(transcript, want) {
		t.Fatalf("transcript = %#v, %v; want %#v", transcript, err, want)
	}
	_, fork, err := s.Fork(h.ID, marker, time.Now())
	if err != nil || !reflect.DeepEqual(ContextMessages(fork), agentcore.MessageList{first, u("third"), u("fourth")}) {
		t.Fatalf("fork did not preserve its marker: %v", err)
	}
	path := filepath.Join(t.TempDir(), "export.jsonl")
	if _, err := s.Export(h.ID, path); err != nil {
		t.Fatal(err)
	}
	_, imported, err := s.Import(path, time.Now())
	if err != nil || !reflect.DeepEqual(imported, entries) {
		t.Fatalf("export/import did not preserve entry IDs or references: %v", err)
	}
}

func TestCompactionBadReferenceAndLegacyResume(t *testing.T) {
	s := newStore(t)
	file := filepath.Join(s.Dir(), FileName("legacy"))
	if err := os.WriteFile(file, []byte(`{"version":2,"id":"legacy"}
{"role":"compaction","summary":"old inline summary"}
{"role":"user","content":[{"type":"text","text":"keep me"}]}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	h, entries, err := s.LoadEntries("legacy")
	if err != nil {
		t.Fatal(err)
	}
	summary := agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "update", KeptCount: 1}
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendCompaction(h, "missing", 2, nil, summary); err == nil {
		t.Fatal("compaction accepted an unknown parent")
	}
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
		t.Fatal("failed compaction changed the file")
	}
	leaf, err := s.AppendCompaction(h, LatestLeaf(entries), 2, nil, summary)
	if err != nil {
		t.Fatal(err)
	}
	_, saved, err := s.LoadEntries(h.ID)
	if err != nil || LatestLeaf(saved) != leaf || saved[2].FirstKeptEntryID != entries[1].ID {
		t.Fatalf("legacy IDs were not stable: %+v, %v", saved, err)
	}
	saved[2].FirstKeptEntryID = "missing"
	if got := ContextMessages(saved); !reflect.DeepEqual(got, TranscriptMessages(entries)) {
		t.Fatalf("invalid reference hid original history: %#v", got)
	}
}
