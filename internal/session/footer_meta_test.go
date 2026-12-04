package session

import (
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func TestUpdateEntryMessagePersistsAssistantTurnStats(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	id := "turn-stats"
	assistant := agentcore.AssistantMessage{
		RoleField:       agentcore.RoleAssistant,
		Content:         agentcore.ContentList{agentcore.NewTextContent("done")},
		TurnDurationMS:  125000,
		TurnHadWork:     true,
		TurnCompletedAt: now.UnixMilli(),
	}
	if err := store.Save(SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now}, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("task")}},
		assistant,
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("a late shell record")}},
	}); err != nil {
		t.Fatal(err)
	}
	_, entries, err := store.LoadEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	leaf := entries[len(entries)-1].ID
	assistant.TurnCompletedAt = now.Add(time.Minute).UnixMilli()
	if err := store.UpdateLastAssistant(id, leaf, assistant); err != nil {
		t.Fatal(err)
	}
	_, entries, err = store.LoadEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := entries[len(entries)-2].Message.(agentcore.AssistantMessage)
	if !ok {
		t.Fatalf("updated message = %T, want AssistantMessage", entries[len(entries)-2].Message)
	}
	if got.TurnDurationMS != assistant.TurnDurationMS || !got.TurnHadWork || got.TurnCompletedAt != assistant.TurnCompletedAt {
		t.Fatalf("turn stats = (%d, %t, %d), want (%d, true, %d)",
			got.TurnDurationMS, got.TurnHadWork, got.TurnCompletedAt,
			assistant.TurnDurationMS, assistant.TurnCompletedAt)
	}
}
