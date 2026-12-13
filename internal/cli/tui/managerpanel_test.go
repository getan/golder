package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
)

func TestManagerPanelShowsAttentionAndDetails(t *testing.T) {
	now := time.Now()
	view := manager.ProjectView([]manager.Worker{
		{ID: "ws/idle", Workspace: "ws", Status: manager.WorkerIdle, LastSeenAt: now.Add(-time.Minute)},
		{ID: "ws/worker", Workspace: "ws", Status: manager.WorkerBusy, LastSeenAt: now},
	}, []manager.Task{{ID: "task-1", Assignee: "ws/worker", Goal: "Review coverage", Status: manager.TaskBlocked,
		BlockedReason: "question", Progress: manager.TaskProgress{Tokens: 42}}}, now)
	m := NewModel(Options{})
	m.height = 24
	m.managerPanel.view = view
	if len(m.managerLines(80)) != 0 {
		t.Fatal("ordinary session displays the manager panel")
	}
	m.opts.Manager = &ManagerOptions{}
	compact := strings.Join(m.managerLines(100), "\n")
	for _, want := range []string{"1 need attention", "ws/worker", "blocked", "42 tokens", "dispatchable"} {
		if !strings.Contains(compact, want) {
			t.Errorf("missing %q in compact panel %s", want, compact)
		}
	}
	if handled, _ := m.managerKey("f6"); !handled {
		t.Fatal("manager panel did not accept focus")
	}
	if handled, _ := m.managerKey("enter"); !handled {
		t.Fatal("manager panel did not accept selection")
	}
	text := strings.Join(m.managerLines(100), "\n")
	for _, want := range []string{"1 need attention", "ws/worker", "blocked", "ws/idle", "unknown", "42 tokens", "task-1"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	if view.Workers[0].ID != "ws/worker" {
		t.Fatal("blocked worker was not ranked first")
	}
}

// TestManagerWorkerRowIsStyledLikeSubagent pins the two things the row must do
// at once: read like a sub-agent row (glyph + coloured head + parenthesised
// stats) and survive the panel's sanitiser, which strips control characters and
// would otherwise take the SGR with them.
func TestManagerWorkerRowIsStyledLikeSubagent(t *testing.T) {
	theme := DefaultTheme()
	row := manager.WorkerView{ID: "ws/scout", Name: "project-scout-2", Status: manager.WorkerIdle,
		TaskStatus: manager.TaskReview, Tokens: 17298, Dispatchable: true}

	headline := managerWorkerHeadline(theme, row)
	if !strings.Contains(headline, "\x1b[") {
		t.Fatalf("headline carries no SGR: %q", headline)
	}
	if !strings.Contains(headline, "⏺") {
		t.Fatalf("headline lacks the sub-agent glyph: %q", headline)
	}
	for _, want := range []string{"project-scout-2", "idle/managed", "review", "(17298 tokens)"} {
		if !strings.Contains(headline, want) {
			t.Errorf("headline missing %q: %q", want, headline)
		}
	}
	// The colour must differ from the sub-agent spinner, or the row stops being
	// distinguishable from this turn's own activity.
	if colorManagerWorker == colorSpinner {
		t.Fatalf("manager worker colour %q collides with the spinner colour", colorManagerWorker)
	}
}

// TestManagerLinesKeepWorkerColour is the regression guard for the sanitiser:
// managerLines runs every line through manager.Brief, and a styled row must
// still come out the other side with its escapes intact.
func TestManagerLinesKeepWorkerColour(t *testing.T) {
	now := time.Now()
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.view = manager.ProjectView([]manager.Worker{
		{ID: "ws/scout", Workspace: "ws", Name: "project-scout-2", Status: manager.WorkerIdle,
			LastSeenAt: now, Capabilities: []string{"read"}},
	}, []manager.Task{{ID: "task-1", Assignee: "ws/scout", Goal: "survey", Status: manager.TaskReview,
		Progress: manager.TaskProgress{Tokens: 17298}}}, now)

	joined := strings.Join(m.managerLines(120), "\n")
	if !strings.Contains(joined, "\x1b[") {
		t.Fatalf("worker row lost its colour after sanitising: %q", joined)
	}
	if !strings.Contains(joined, "project-scout-2") {
		t.Fatalf("worker name disappeared: %q", joined)
	}
}

// TestManagerWorkerCostMatchesRenderedLines keeps the line budget honest: the
// panel decides what fits by counting lines, so a mismatch silently hides
// workers that would have fit or overflows the reserved space.
func TestManagerWorkerCostMatchesRenderedLines(t *testing.T) {
	theme := DefaultTheme()
	cases := []manager.WorkerView{
		{ID: "a", Status: manager.WorkerIdle},
		{ID: "b", Status: manager.WorkerIdle, Goal: "survey the project"},
		{ID: "c", Status: manager.WorkerBusy, Goal: "survey", Step: "Thinking", LastTool: "bash", Tokens: 42},
	}
	for _, row := range cases {
		var p managerPanel
		got := managerWorkerCost(p, row)
		if want := len(managerWorkerLines(theme, "  ", row)); got != want {
			t.Errorf("cost(%s) = %d, rendered %d lines", row.ID, got, want)
		}
	}
}

// TestManagerDismissKeyGuards pins that the dismiss key never panics and always
// explains itself. The panel is live while a person is typing, so a nil core or
// an empty selection has to be a message, not a crash.
func TestManagerDismissKeyGuards(t *testing.T) {
	cases := []struct {
		name   string
		model  func() *Model
		expect string
	}{
		{
			name: "no workers",
			model: func() *Model {
				m := NewModel(Options{})
				m.height = 24
				m.opts.Manager = &ManagerOptions{}
				m.managerPanel.focused = true
				return &m
			},
			// "nothing selected" rather than "no worker selected": a row can now be
			// an orphan task, so naming a worker would be wrong for that case.
			expect: "nothing selected",
		},
		{
			name: "core unavailable",
			model: func() *Model {
				m := NewModel(Options{})
				m.height = 24
				m.opts.Manager = &ManagerOptions{}
				m.managerPanel.focused = true
				// A task id is required to reach the core guard: the row's own
				// state is reported first, so a taskless worker would stop there.
				m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "w", TaskID: "task-1"}}}
				return &m
			},
			expect: "core unavailable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.model()
			if handled, _ := m.managerKey("d"); !handled {
				t.Fatal("dismiss key was not consumed")
			}
			if got := m.managerPanel.notice; !strings.Contains(got, tc.expect) {
				t.Fatalf("notice = %q, want it to mention %q", got, tc.expect)
			}
		})
	}
}

// TestManagerDismissKeyWithoutTask keeps a worker that carries no task from
// producing a dismissal attempt.
func TestManagerDismissKeyWithoutTask(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.focused = true
	m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "idle-worker"}}}
	if handled, _ := m.managerKey("d"); !handled {
		t.Fatal("dismiss key was not consumed")
	}
	if got := m.managerPanel.notice; !strings.Contains(got, "no task") {
		t.Fatalf("notice = %q, want it to mention no task", got)
	}
}

// TestManagerDismissKeyNeedsFocus pins the gate: the panel must be focused
// before a plain letter key acts, or typing "d" into the prompt would dismiss a
// task.
func TestManagerDismissKeyNeedsFocus(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "w"}}}
	if handled, _ := m.managerKey("d"); handled {
		t.Fatal("dismiss key acted while the panel was unfocused")
	}
	if got := m.managerPanel.notice; got != "" {
		t.Fatalf("notice = %q, want no action when unfocused", got)
	}
}

// TestManagerNoticeIsRendered pins that a refusal reaches the screen: an
// invisible failure reads as a broken key.
func TestManagerNoticeIsRendered(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.notice = "dismissed task-1"
	m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "w", Status: manager.WorkerIdle}}}

	joined := strings.Join(m.managerLines(100), "\n")
	if !strings.Contains(joined, "dismissed task-1") {
		t.Fatalf("notice missing from panel: %q", joined)
	}
}

// TestManagerHeaderOffersDismissOnlyWhenItWorks pins the conditional hint: the
// key is quoted only while it would do something. Advertising an action that
// then refuses reads as a fault, so the hint and the action share one predicate.
func TestManagerHeaderOffersDismissOnlyWhenItWorks(t *testing.T) {
	var p managerPanel
	p.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w"}}, Attention: []string{"task-1"}}

	if line := managerHeaderLine(p, "auto on", false); strings.Contains(line, "d dismiss") {
		t.Errorf("hint offered while dismiss is unavailable: %q", line)
	}
	line := managerHeaderLine(p, "auto on", true)
	if !strings.Contains(line, "d dismiss") {
		t.Errorf("hint missing while dismiss is available: %q", line)
	}
}

// TestManagerHeaderHidesDismissWithoutCore keeps a panel with no manager behind
// it from promising an action it cannot perform.
func TestManagerHeaderHidesDismissWithoutCore(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.focused = true
	m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "w", TaskID: "task-1"}}}

	joined := strings.Join(m.managerLines(120), "\n")
	if strings.Contains(joined, "d dismiss") {
		t.Fatalf("hint offered without a manager core: %q", joined)
	}
}

// TestManagerHeaderHidesDismissWhenUnfocused: the key is gated on focus, so the
// hint must be too.
func TestManagerHeaderHidesDismissWhenUnfocused(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "w", TaskID: "task-1"}}}

	joined := strings.Join(m.managerLines(120), "\n")
	if strings.Contains(joined, "d dismiss") {
		t.Fatalf("hint offered while the panel is unfocused: %q", joined)
	}
}

// TestManagerOrphanRowIsDistinctFromAWorker pins the visual contract: a row for a
// task whose worker is gone must not reuse the worker glyph. The glyph promises a
// process you can talk to, and this row is a record nothing can advance.
func TestManagerOrphanRowIsDistinctFromAWorker(t *testing.T) {
	theme := DefaultTheme()
	task := manager.Task{ID: "task-orphan", Status: manager.TaskFailed, BlockedReason: "worker_destroyed"}

	orphan := managerOrphanHeadline(theme, task)
	if !strings.Contains(orphan, "◇") {
		t.Errorf("orphan headline lacks its own glyph: %q", orphan)
	}
	if strings.Contains(orphan, "⏺") {
		t.Errorf("orphan headline reuses the worker glyph: %q", orphan)
	}
	if !strings.Contains(orphan, "no worker") {
		t.Errorf("orphan headline does not say the worker is gone: %q", orphan)
	}

	// The worker path is asserted separately so the two can never converge by
	// accident.
	worker := managerWorkerHeadline(theme, manager.WorkerView{ID: "ws/w", Name: "w", Status: manager.WorkerIdle})
	if !strings.Contains(worker, "⏺") {
		t.Errorf("worker headline lost its glyph: %q", worker)
	}
}

// TestManagerOrphanRowCostMatchesLines keeps the line budget honest for orphan
// rows too: the panel decides what fits by counting lines.
func TestManagerOrphanRowCostMatchesLines(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	cases := []manager.Task{
		{ID: "bare", Status: manager.TaskFailed},
		{ID: "goal", Status: manager.TaskFailed, Goal: "survey the project"},
		{ID: "reason", Status: manager.TaskBlocked, Goal: "g", BlockedReason: "worker_destroyed"},
	}
	for _, task := range cases {
		row := managerRow{TaskID: task.ID, Task: task}
		got := m.managerRowCost(row)
		if want := len(m.managerRowLines("  ", row)); got != want {
			t.Errorf("cost(%s) = %d, rendered %d lines", task.ID, got, want)
		}
	}
}

// TestManagerOrphanDetailsShowEvidence is the reason the row exists: after the
// process is gone, evidence is the only surviving record of what it produced.
func TestManagerOrphanDetailsShowEvidence(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24

	withEvidence := managerRow{TaskID: "t1", Task: manager.Task{ID: "t1", Status: manager.TaskFailed,
		Evidence: []manager.Evidence{{Source: "agent", Summary: "wrote the regression test"}}}}
	joined := strings.Join(m.managerRowDetails(withEvidence), "\n")
	if !strings.Contains(joined, "wrote the regression test") {
		t.Fatalf("evidence missing from details: %q", joined)
	}

	empty := managerRow{TaskID: "t2", Task: manager.Task{ID: "t2", Status: manager.TaskFailed}}
	if got := strings.Join(m.managerRowDetails(empty), "\n"); !strings.Contains(got, "no evidence recorded") {
		t.Fatalf("empty evidence should say so: %q", got)
	}
}

// TestManagerRowsWithoutCoreKeepsWorkers documents the bound: orphan rows need
// the core to resolve a task id into a record, so without one the panel shows
// only the workers it already has rather than dropping rows or panicking.
func TestManagerRowsWithoutCoreKeepsWorkers(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.view = manager.WorkspaceView{
		Workers:   []manager.WorkerView{{ID: "ws/a"}, {ID: "ws/b"}},
		Attention: []string{"task-lost"},
	}
	rows := m.managerRows()
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want the 2 workers", len(rows))
	}
	for _, row := range rows {
		if row.Worker == nil {
			t.Fatal("invented an orphan row without a core to resolve it")
		}
	}
}

// TestManagerPreviewGuards pins the two states the preview key must explain
// rather than ignore.
func TestManagerPreviewGuards(t *testing.T) {
	t.Run("nothing selected", func(t *testing.T) {
		m := NewModel(Options{})
		m.height = 24
		m.opts.Manager = &ManagerOptions{}
		m.managerPanel.focused = true
		if cmd := m.previewSelected(); cmd != nil {
			t.Fatal("preview started without a selection")
		}
		if got := m.managerPanel.notice; !strings.Contains(got, "nothing selected") {
			t.Fatalf("notice = %q", got)
		}
	})

	t.Run("worker without a pane", func(t *testing.T) {
		m := NewModel(Options{})
		m.height = 24
		m.opts.Manager = &ManagerOptions{}
		m.managerPanel.focused = true
		m.managerPanel.view = manager.WorkspaceView{Workers: []manager.WorkerView{{ID: "ws/w", Name: "nameless-pane"}}}
		if cmd := m.previewSelected(); cmd != nil {
			t.Fatal("preview started for a worker with no pane")
		}
		if got := m.managerPanel.notice; !strings.Contains(got, "no pane") {
			t.Fatalf("notice = %q", got)
		}
	})
}

// TestManagerKeyPreviewIsConsumed pins that `o` reaches the panel instead of the
// prompt while the panel is focused.
func TestManagerKeyPreviewIsConsumed(t *testing.T) {
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.focused = true
	handled, _ := m.managerKey("o")
	if !handled {
		t.Fatal("preview key was not consumed")
	}
}
