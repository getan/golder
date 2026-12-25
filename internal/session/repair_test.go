package session

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func writeSessionLines(t *testing.T, dir, id string, lines ...[]byte) string {
	t.Helper()
	path := filepath.Join(dir, FileName(id))
	var b strings.Builder
	for _, line := range lines {
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRepairPreservesTransactionsAndFooter(t *testing.T) {
	store := newStore(t)
	h := SessionHeader{ID: "repair-transaction", UpdatedAt: time.Now()}
	assistant := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("answer")}}
	leaf, err := store.AppendBranch(h, "", agentcore.MessageList{assistant})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err = store.AppendBranch(h, leaf, agentcore.MessageList{agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("next")})})
	if err != nil {
		t.Fatal(err)
	}
	assistant.TurnDurationMS = 42
	if err := store.UpdateLastAssistant(h.ID, leaf, assistant); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rename(h.ID, "title"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RepairOversized(h.ID); err != nil {
		t.Fatal(err)
	}
	header, entries, err := store.LoadEntries(h.ID)
	if err != nil || header.DisplayName != "title" || len(entries) != 2 {
		t.Fatalf("repair lost transaction data: header=%+v entries=%d err=%v", header, len(entries), err)
	}
	got, ok := entries[0].Message.(agentcore.AssistantMessage)
	if !ok || got.TurnDurationMS != 42 {
		t.Fatalf("repair lost footer: %+v", entries[0].Message)
	}
}

func TestRepairOversizedLine(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header := SessionHeader{Version: SchemaVersion, ID: "big", CreatedAt: now, UpdatedAt: now}
	hraw, _ := json.Marshal(header)
	normal := Entry{
		ID: "e1", Timestamp: now,
		Message: agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
	}
	nraw, _ := json.Marshal(normal)
	huge := Entry{
		ID: "e2", ParentID: "e1", Timestamp: now,
		Message: agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("x", sessionScanBufMax+1024))},
		},
	}
	hrawBig, _ := json.Marshal(huge)
	path := writeSessionLines(t, store.Dir(), "big", hraw, nraw, hrawBig)

	if _, _, err := store.LoadEntries("big"); !errors.Is(err, ErrSessionLineTooLong) {
		t.Fatalf("LoadEntries error = %v, want ErrSessionLineTooLong", err)
	}

	report, err := store.RepairOversized("big")
	if err != nil {
		t.Fatalf("RepairOversized: %v", err)
	}
	if report.Omitted != 1 || report.Lines != 2 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := os.Stat(path + ".pre-repair"); err != nil {
		t.Fatalf("backup: %v", err)
	}

	_, entries, err := store.LoadEntries("big")
	if err != nil {
		t.Fatalf("LoadEntries after repair: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d", len(entries))
	}
	if entries[1].ID != "e2" || entries[1].ParentID != "e1" {
		t.Fatalf("tree fields = %+v", entries[1])
	}
	um, ok := entries[1].Message.(agentcore.UserMessage)
	if !ok {
		t.Fatalf("message = %T", entries[1].Message)
	}
	if text := agentcore.ContentToText(um.Content); !strings.Contains(text, "oversized message omitted") {
		t.Fatalf("placeholder = %q", text)
	}
}

func TestLoadEntriesRefusesAnOversizedFile(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	header := SessionHeader{Version: SchemaVersion, ID: "huge", CreatedAt: time.Now().UTC()}
	raw, _ := json.Marshal(header)
	path := writeSessionLines(t, store.Dir(), "huge", raw)
	if err := os.Truncate(path, SessionMaxLoadBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LoadEntries("huge"); !errors.Is(err, ErrSessionTooLarge) {
		t.Fatalf("LoadEntries error = %v, want ErrSessionTooLarge", err)
	}
}

func TestLoadEntriesLenientSkipsOversizedLine(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header := SessionHeader{Version: SchemaVersion, ID: "big", CreatedAt: now, UpdatedAt: now}
	hraw, _ := json.Marshal(header)
	normal := Entry{
		ID: "e1", Timestamp: now,
		Message: agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
	}
	nraw, _ := json.Marshal(normal)
	huge := Entry{
		ID: "e2", ParentID: "e1", Timestamp: now,
		Message: agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("x", sessionScanBufMax+1024))},
		},
	}
	hrawBig, _ := json.Marshal(huge)
	path := writeSessionLines(t, store.Dir(), "big", hraw, nraw, hrawBig)
	before, _ := os.Stat(path)

	_, entries, skipped, err := store.LoadEntriesLenient("big")
	if err != nil {
		t.Fatalf("LoadEntriesLenient: %v", err)
	}
	if skipped != 1 || len(entries) != 2 {
		t.Fatalf("skipped=%d entries=%d", skipped, len(entries))
	}
	if entries[1].ID != "e2" || entries[1].ParentID != "e1" {
		t.Fatalf("tree fields = %+v", entries[1])
	}
	after, _ := os.Stat(path)
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("the lenient load rewrote the session")
	}
}

func TestLoadEntriesLenientStreamsAFileOverTheLoadLimit(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	header := SessionHeader{Version: SchemaVersion, ID: "huge", CreatedAt: time.Now().UTC()}
	raw, _ := json.Marshal(header)
	path := writeSessionLines(t, store.Dir(), "huge", raw)
	if err := os.Truncate(path, SessionMaxLoadBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LoadEntries("huge"); !errors.Is(err, ErrSessionTooLarge) {
		t.Fatalf("strict LoadEntries = %v, want ErrSessionTooLarge", err)
	}
	_, entries, skipped, err := store.LoadEntriesLenient("huge")
	if err != nil {
		t.Fatalf("LoadEntriesLenient: %v", err)
	}
	if skipped != 1 || len(entries) != 1 {
		t.Fatalf("skipped=%d entries=%d", skipped, len(entries))
	}
}

func TestRuntimeWritesStreamAnOversizedSession(t *testing.T) {
	store := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "runtime-huge", CreatedAt: now, UpdatedAt: now}
	user := func(text string) agentcore.Message {
		return agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
		}
	}
	assistant := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewTextContent("answer")},
	}
	leaf, err := store.AppendBranch(h, "", agentcore.MessageList{user("question"), assistant})
	if err != nil {
		t.Fatal(err)
	}
	path := store.path(h.ID)
	if err := os.Truncate(path, SessionMaxLoadBytes+1); err != nil {
		t.Fatal(err)
	}
	// Keep the synthetic oversized line newline-terminated so the write-path
	// recovery check sees a complete append log, not a torn transaction.
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{'\n'}, SessionMaxLoadBytes); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LoadEntries(h.ID); !errors.Is(err, ErrSessionTooLarge) {
		t.Fatalf("strict LoadEntries = %v, want ErrSessionTooLarge", err)
	}

	marker, err := store.AppendCompaction(h, leaf, 2, nil, agentcore.CompactionMessage{
		RoleField: agentcore.RoleCompaction,
		Summary:   "summary",
		KeptCount: 1,
	})
	if err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	if err := store.Append(h.ID, time.Now().UTC(), agentcore.MessageList{user("follow-up")}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.UpdateEntryMessage(h.ID, leaf, agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewTextContent("updated")},
	}); err != nil {
		t.Fatalf("UpdateEntryMessage: %v", err)
	}

	_, entries, skipped, err := store.LoadEntriesLenient(h.ID)
	if err != nil {
		t.Fatalf("LoadEntriesLenient: %v", err)
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1", skipped)
	}
	var markerEntry *Entry
	for i := range entries {
		if entries[i].ID == marker {
			markerEntry = &entries[i]
			break
		}
	}
	if markerEntry == nil {
		t.Fatalf("compaction marker %q not found", marker)
	}
	compacted := ContextMessages(PathToLeaf(entries, marker))
	if len(compacted) != 2 || compacted[0].Role() != agentcore.RoleCompaction ||
		agentcore.ContentToText(compacted[1].(agentcore.AssistantMessage).Content) != "updated" {
		t.Fatalf("compacted context = %#v", compacted)
	}
}
