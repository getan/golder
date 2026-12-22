package session

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func TestAppendBranchPhysicallyAppends(t *testing.T) {
	store := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "append-only", CreatedAt: now, UpdatedAt: now}
	if err := store.Save(h, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("one")}},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	_, entries, err := store.LoadEntries(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.UpdatedAt = now.Add(time.Minute)
	leaf, err := store.AppendBranch(h, entries[0].ID, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("two")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(store.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, before) || len(after) <= len(before) {
		t.Fatal("AppendBranch rewrote the previous session bytes instead of appending")
	}
	_, loaded, err := store.LoadEntries(h.ID)
	if err != nil || len(loaded) != 2 || loaded[1].ID != leaf {
		t.Fatalf("LoadEntries after append = %v, %v", loaded, err)
	}
	headers, err := store.List()
	if err != nil || len(headers) != 1 || !headers[0].UpdatedAt.Equal(h.UpdatedAt) {
		t.Fatalf("List did not reflect appended meta header: %+v, %v", headers, err)
	}
}

func TestAppendBranchPreservesUpdatedSessionMetadata(t *testing.T) {
	store := newStore(t)
	now := time.Now().UTC()
	header := SessionHeader{ID: "metadata-checkpoint", CreatedAt: now, UpdatedAt: now}
	leaf, err := store.AppendBranch(header, "", agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("first")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rename(header.ID, "Renamed session"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetArchived(header.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendBranch(header, leaf, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
	}); err != nil {
		t.Fatal(err)
	}
	got, _, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DisplayName != "Renamed session" || got.ArchivedAt == nil {
		t.Fatalf("checkpoint overwrote updated metadata: %+v", got)
	}
}

func TestInterruptedTransactionRecoversCommittedPrefix(t *testing.T) {
	store := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "interrupted-transaction", CreatedAt: now, UpdatedAt: now}
	first := agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("committed")})
	leaf, err := store.AppendBranch(h, "", agentcore.MessageList{first})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rename(h.ID, "preserved title"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendBranch(h, leaf, agentcore.MessageList{
		agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("not committed")}),
		agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("also not committed")}),
	}); err != nil {
		t.Fatal(err)
	}
	complete, err := os.ReadFile(store.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	transaction := complete[len(before):]
	for _, n := range []int{1, 12, len(transaction) / 2, len(transaction) - 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			partial := append(append([]byte(nil), before...), transaction[:n]...)
			if err := os.WriteFile(store.path(h.ID), partial, 0o600); err != nil {
				t.Fatal(err)
			}
			header, entries, err := store.LoadEntries(h.ID)
			if err != nil || len(entries) != 1 || header.DisplayName != "preserved title" {
				t.Fatalf("strict recovery: header=%+v entries=%d err=%v", header, len(entries), err)
			}
			_, entries, _, err = store.LoadEntriesLenient(h.ID)
			if err != nil || len(entries) != 1 {
				t.Fatalf("lenient recovery: entries=%d err=%v", len(entries), err)
			}
			hits, err := SearchHistory(context.Background(), store.Dir(), h.ID, "not committed", HistorySearchOptions{}, nil)
			if err != nil || len(hits.Hits) != 0 {
				t.Fatalf("history search exposed uncommitted transaction: %+v, %v", hits, err)
			}
			if _, err := store.AppendBranch(h, leaf, agentcore.MessageList{first}); err != nil {
				t.Fatalf("append after interruption: %v", err)
			}
			header, entries, err = store.LoadEntries(h.ID)
			if err != nil || len(entries) != 2 || header.DisplayName != "preserved title" {
				t.Fatalf("after recovery append: header=%+v entries=%d err=%v", header, len(entries), err)
			}
		})
	}
}

func TestUpdateLastAssistantAppendsFooterRecord(t *testing.T) {
	store := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "footer-append", CreatedAt: now, UpdatedAt: now}
	assistant := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("done")}}
	if err := store.Save(h, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("task")}},
		assistant,
	}); err != nil {
		t.Fatal(err)
	}
	_, entries, err := store.LoadEntries(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	leaf := entries[len(entries)-1].ID
	assistant.TurnDurationMS = 1234
	assistant.TurnHadWork = true
	if err := store.UpdateLastAssistant(h.ID, leaf, assistant); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(store.path(h.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, before) || len(after) <= len(before) {
		t.Fatal("UpdateLastAssistant rewrote history instead of appending a footer record")
	}
	_, loaded, err := store.LoadEntries(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := loaded[len(loaded)-1].Message.(agentcore.AssistantMessage)
	if !ok || got.TurnDurationMS != 1234 || !got.TurnHadWork {
		t.Fatalf("footer update not materialized on load: %+v", loaded[len(loaded)-1].Message)
	}
}
