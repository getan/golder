package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
)

func TestRunEndAddsCompletionTimeAfterFinalText(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.transcript.addUser("long task")
	m.transcript.finalizeTurn(agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewTextContent("the answer")},
	})
	m.running = true
	m = apply(t, m, runEndMsg{})
	last := m.transcript.blocks[len(m.transcript.blocks)-1]
	if last.role != roleMeta || (!strings.HasPrefix(last.text, "Completed at ") && !strings.HasPrefix(last.text, "完成于 ")) {
		t.Fatalf("last block = %+v, want completion metadata", last)
	}
	if !strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "the answer") {
		t.Fatal("completion metadata replaced the final answer")
	}
}

func TestRunEndSkipsCompletionOnFailureInterruptAndSideRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  runEndMsg
		side bool
	}{
		{name: "error", msg: runEndMsg{err: errors.New("boom")}},
		{name: "interrupt", msg: runEndMsg{err: context.Canceled}},
		{name: "side thread", msg: runEndMsg{}, side: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
			m.running = true
			m.sideRun = tc.side
			m = apply(t, m, tc.msg)
			if strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "Completed at ") {
				t.Fatal("failed, interrupted or side run claimed completion")
			}
		})
	}
}

func TestIntermediateTurnDoesNotAddCompletionTime(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewTextContent("an intermediate step")},
	}})
	if strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "Completed at ") {
		t.Fatal("intermediate turn was marked as task completion")
	}
}
