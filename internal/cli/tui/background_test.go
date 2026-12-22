package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/execsess"
)

func TestBackgroundPanelReminders(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(time.Hour)
	if _, err := s.Create("first task\nsecond line", &at, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("repeat", nil, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.session = &runSession{schedule: s}
	m.relayout()
	if text := ansi.Strip(strings.Join(m.backgroundLines(80), "\n")); !strings.Contains(text, "2 scheduled") {
		t.Fatal(text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF8})
	if !m.background.open {
		t.Fatal("F8 did not open panel")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.background.detail {
		t.Fatal("Enter did not open details")
	}
	text := ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "sched-1") || !strings.Contains(text, "one-shot") {
		t.Fatal(text)
	}
	for i := 0; i < 5; i++ {
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "first task") || !strings.Contains(text, "second line") {
		t.Fatal(text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.background.detail || !m.background.open {
		t.Fatal("Esc should return to list")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "sched-2") || !strings.Contains(text, "every 5m") {
		t.Fatal(text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.background.open || m.quitting {
		t.Fatal("Ctrl+C should close panel without quitting")
	}
	if len(s.List()) != 2 {
		t.Fatal("viewing panel changed scheduler")
	}
}

func TestBackgroundPanelDueAndDelivered(t *testing.T) {
	now := time.Now()
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(-time.Second)
	if _, err := s.Create("due", &at, 0); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 60, Height: 12})
	m.session = &runSession{schedule: s}
	if text := ansi.Strip(strings.Join(m.backgroundLines(60), "\n")); !strings.Contains(text, "due, waiting") {
		t.Fatal(text)
	}
	s.TakeDue(now)
	if len(m.backgroundLines(60)) != 0 {
		t.Fatal("delivered reminder still counted as pending")
	}
	m.background.open = true
	if text := ansi.Strip(strings.Join(m.backgroundLines(60), "\n")); !strings.Contains(text, "delivered") {
		t.Fatal(text)
	}
	m.background.detail = true
	if lines := m.backgroundLines(60); len(lines) > 4 {
		t.Fatalf("panel exceeded height budget: %v", lines)
	}
}

func TestBackgroundTextStripsTerminalControls(t *testing.T) {
	if got := backgroundText("ok\x1b[31mred\x1b[0m\x07\nnext"); strings.ContainsAny(got, "\x1b\x07") || !strings.Contains(got, "\nnext") {
		t.Fatal(got)
	}
}

func TestBackgroundPanelSlashAndResize(t *testing.T) {
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 40, Height: 12})
	s := agenttool.NewSchedule()
	at := time.Now().Add(time.Hour)
	if _, err := s.Create("reminder", &at, 0); err != nil {
		t.Fatal(err)
	}
	m.session = &runSession{schedule: s}
	next, _ := m.runSlash("/bg")
	m = next.(Model)
	if !m.background.open || !strings.Contains(ansi.Strip(m.View().Content), "sched-1") {
		t.Fatal("/bg did not render the reminder")
	}
	m = apply(t, m, tea.WindowSizeMsg{Width: 40, Height: 7})
	if m.background.open {
		t.Fatal("an invisible panel must not retain keyboard focus")
	}
}

func TestBackgroundPanelRelayoutAfterDelivery(t *testing.T) {
	now := time.Now()
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(-time.Second)
	if _, err := s.Create("due", &at, 0); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.session = &runSession{schedule: s}
	m.relayout()
	if m.backgroundRows != 1 {
		t.Fatal("pending reminder did not reserve one row")
	}
	s.TakeDue(now)
	m = apply(t, m, struct{}{})
	if m.backgroundRows != 0 {
		t.Fatal("delivery did not reclaim the summary row")
	}
}

func TestBackgroundPanelShellSessions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("background shell test uses bash")
	}
	mgr := execsess.NewManager()
	flag := filepath.Join(t.TempDir(), "release")
	command := fmt.Sprintf("echo shell-hello; while [ ! -e %q ]; do sleep 0.05; done", flag)
	running, err := mgr.Start(execsess.StartRequest{
		Command: command,
		Argv:    []string{"bash", "-c", command},
	})
	if err != nil {
		t.Fatalf("start running shell: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(flag, []byte("1"), 0o600)
		running.Wait(context.Background(), 5*time.Second, execsess.WaitExit)
	})
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(running.TailOutput(4096), "shell-hello") {
		if time.Now().After(deadline) {
			t.Fatal("running shell produced no output")
		}
		running.Wait(context.Background(), 50*time.Millisecond, execsess.WaitOutput)
	}
	exited, err := mgr.Start(execsess.StartRequest{
		Command: "exit 7",
		Argv:    []string{"bash", "-c", "exit 7"},
	})
	if err != nil {
		t.Fatalf("start exited shell: %v", err)
	}
	if !exited.Wait(context.Background(), 5*time.Second, execsess.WaitExit) {
		t.Fatal("exited shell did not exit")
	}
	now := time.Now()
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(time.Hour)
	if _, err := s.Create("scheduled work", &at, 0); err != nil {
		t.Fatal(err)
	}
	m := NewModel(Options{
		NoAnimations:      true,
		NoPromptTemplates: true,
		Tools:             []agentcore.AgentTool{&agenttool.BashTool{Sessions: mgr}},
	})
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.session = &runSession{schedule: s}
	m.relayout()
	text := ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "1 shell running") || !strings.Contains(text, "1 scheduled") {
		t.Fatalf("collapsed summary = %q", text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF8})
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	for _, want := range []string{running.ID, "running", "echo shell-hello", "sched-1", "scheduled work", exited.ID, "exited 7", "exit 7"} {
		if !strings.Contains(text, want) {
			t.Fatalf("panel list missing %q:\n%s", want, text)
		}
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "command:") || !strings.Contains(text, "echo shell-hello") {
		t.Fatalf("shell detail missing command:\n%s", text)
	}
	for i := 0; i < 10; i++ {
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "output:") || !strings.Contains(text, "shell-hello") {
		t.Fatalf("shell detail missing output tail:\n%s", text)
	}
	if got := running.ReadNew(); !strings.Contains(got, "shell-hello") {
		t.Fatalf("viewing background detail consumed output: %q", got)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.background.detail || !m.background.open {
		t.Fatal("Esc should return to the unified list")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "sched-1") || !strings.Contains(text, "scheduled work") {
		t.Fatalf("reminder detail after shell selection:\n%s", text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.background.open || m.quitting {
		t.Fatal("Ctrl+C in background panel should close it without quitting")
	}
	if len(mgr.List()) != 2 || len(s.List()) != 1 {
		t.Fatal("viewing background tasks changed tracked state")
	}
	if err := os.WriteFile(flag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !running.Wait(context.Background(), 5*time.Second, execsess.WaitExit) {
		t.Fatal("running shell did not exit after release")
	}
}

func TestBackgroundPanelShellRelayout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("background shell test uses bash")
	}
	mgr := execsess.NewManager()
	flag := filepath.Join(t.TempDir(), "release")
	command := fmt.Sprintf("while [ ! -e %q ]; do sleep 0.05; done", flag)
	m := NewModel(Options{
		NoAnimations:      true,
		NoPromptTemplates: true,
		Tools:             []agentcore.AgentTool{&agenttool.BashTool{Sessions: mgr}},
	})
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	m.relayout()
	if m.backgroundRows != 0 {
		t.Fatalf("empty background reserved %d rows", m.backgroundRows)
	}
	run, err := mgr.Start(execsess.StartRequest{
		Command: command,
		Argv:    []string{"bash", "-c", command},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(flag, []byte("1"), 0o600)
		run.Wait(context.Background(), 5*time.Second, execsess.WaitExit)
	})
	m = apply(t, m, struct{}{})
	if m.backgroundRows != 1 {
		t.Fatalf("running shell reserved %d rows, want 1", m.backgroundRows)
	}
	if err := os.WriteFile(flag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !run.Wait(context.Background(), 5*time.Second, execsess.WaitExit) {
		t.Fatal("shell did not exit after release")
	}
	m = apply(t, m, struct{}{})
	if m.backgroundRows != 0 {
		t.Fatalf("finished shell left %d summary rows reserved", m.backgroundRows)
	}
}
