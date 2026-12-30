package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmOverviewAndBoardViewsShowLivePlanAndWorktree(t *testing.T) {
	now := time.Now()
	m := NewModel(Options{})
	m.width, m.height = 110, 32
	m.swarm = swarmPanel{open: true, tab: "overview", selected: "w1", view: manager.WorkspaceView{
		Tasks: []manager.Task{
			{ID: "t1", Goal: "Ship the board", Status: manager.TaskReview, Attempt: 1, CreatedAt: now, UpdatedAt: now},
			{ID: "t2", Goal: "needs approval", Status: manager.TaskBlocked, BlockedReason: "operator_required", CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute)},
		},
		Workers: []manager.WorkerView{{
			ID: "w1", Name: "writer", TaskStatus: manager.TaskDone,
			WorkspaceMode: manager.WorkspaceModeWorktree, Worktree: "/tmp/wt", WorktreeBranch: "swarm/writer",
		}},
		BoardNeedsYou: 1,
		Board: []manager.BoardPost{
			{Seq: 1, Author: "you", Text: "hello board"},
			{Seq: 2, Author: "api", Text: "@you check this", Mentions: []string{"you"}},
		},
	}}

	overview := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Overview", "Goal · Ship the board", "Plan · live from tasks · current task t1 (review)",
		"0 done / 2 tasks", "1 review", "1 blocked", "Needs you", "Ship the board", "needs approval", "writer",
		"worktree", "swarm/writer", "/tmp/wt",
	} {
		if !strings.Contains(overview, want) {
			t.Fatalf("overview missing %q:\n%s", want, overview)
		}
	}

	m.swarm.tab = "board"
	board := ansi.Strip(m.swarmView())
	for _, want := range []string{"#1 you", "hello board", "#2 api", "@you check this", "p post as you"} {
		if !strings.Contains(board, want) {
			t.Fatalf("board view missing %q:\n%s", want, board)
		}
	}
}

func TestSwarmBoardPostingKeysAndCursor(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 100, 30
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "overview", view: manager.WorkspaceView{BoardNeedsYou: 2}}

	if handled, _ := m.swarmKey("tab"); !handled || m.swarm.tab != "board" || m.swarm.view.BoardNeedsYou != 0 {
		t.Fatalf("tab switch = handled=%v tab=%q needs=%d", handled, m.swarm.tab, m.swarm.view.BoardNeedsYou)
	}
	if handled, _ := m.swarmKey("p"); !handled || !m.swarm.boardPosting {
		t.Fatalf("p did not start board posting: handled=%v posting=%v", handled, m.swarm.boardPosting)
	}
	for _, key := range []string{"h", "i", "space", "你"} {
		if handled, _ := m.swarmKey(key); !handled {
			t.Fatalf("key %q was not consumed while posting", key)
		}
	}
	if m.swarm.boardDraft != "hi 你" {
		t.Fatalf("draft = %q, want %q", m.swarm.boardDraft, "hi 你")
	}
	m.swarmKey("backspace")
	m.swarmKey("好")
	if m.swarm.boardDraft != "hi 好" {
		t.Fatalf("draft after backspace/input = %q", m.swarm.boardDraft)
	}
	m.swarmKey("esc")
	if m.swarm.boardPosting || m.swarm.boardDraft != "" {
		t.Fatalf("esc did not cancel posting: posting=%v draft=%q", m.swarm.boardPosting, m.swarm.boardDraft)
	}
	m.swarmKey("p")
	m.swarmKey("h")
	m.swarmKey("i")
	handled, cmd := m.swarmKey("enter")
	if !handled || cmd == nil || m.swarm.boardPosting || !m.swarm.boardSubmitting || m.swarm.boardDraft != "hi" {
		t.Fatalf("enter submit = handled=%v cmd!=nil=%v posting=%v submitting=%v draft=%q", handled, cmd != nil, m.swarm.boardPosting, m.swarm.boardSubmitting, m.swarm.boardDraft)
	}
	msg, ok := cmd().(swarmBoardPostedMsg)
	if !ok || msg.err != nil {
		t.Fatalf("board post command = %#v", msg)
	}
	next, _ := m.finishSwarmBoardPost(msg)
	m = next.(Model)
	if m.swarm.boardSubmitting || m.swarm.boardDraft != "" {
		t.Fatalf("successful post kept draft/submitting: submitting=%v draft=%q", m.swarm.boardSubmitting, m.swarm.boardDraft)
	}

	m.swarm.tab = "board"
	m.swarm.boardPosting = true
	m.swarm.boardDraft = "测试"
	m.swarm.view = manager.WorkspaceView{Board: []manager.BoardPost{{Seq: 1, Author: "you", Text: "hi"}}}
	cur := m.swarmBoardCursor(100)
	if cur == nil {
		t.Fatal("board posting has no real terminal cursor")
	}
	wantCol := ansi.StringWidth("  You › 测试")
	if cur.Position.Y < 0 || cur.Position.Y >= m.height || cur.Position.X != wantCol {
		t.Fatalf("board cursor position = %+v, want col=%d row<height", cur.Position, wantCol)
	}
}

func TestSwarmMainStripShowsNeedsYou(t *testing.T) {
	m := NewModel(Options{})
	m.width = 100
	m.session = &runSession{swarm: &swarmController{}, swarmMode: true}
	m.swarm.view = manager.WorkspaceView{
		BoardNeedsYou: 2,
		Workers:       []manager.WorkerView{{ID: "w", Name: "writer", TaskStatus: manager.TaskDone}},
	}
	got := ansi.Strip(strings.Join(m.swarmLines(100), "\n"))
	if !strings.Contains(got, "2 needs you") {
		t.Fatalf("main strip missing needs-you count: %q", got)
	}
}

func TestSwarmBoardAuthorRolesUseDistinctStyles(t *testing.T) {
	theme := DefaultTheme()
	roles := []struct{ author, kind string }{
		{"you", "post"},
		{"coordinator", "post"},
		{"monitor", "watchdog"},
		{"system", "post"},
		{"api", "post"},
		{"renamed-probe", "post"},
	}
	seen := make(map[string]string, len(roles))
	for _, role := range roles {
		key := theme.BoardAuthor(role.author, role.kind).Render("X")
		if key == "X" {
			t.Fatalf("%s/%s has no ANSI highlight", role.author, role.kind)
		}
		if prev, ok := seen[key]; ok {
			t.Fatalf("board roles %q and %q share the same author style", prev, role.author)
		}
		seen[key] = role.author
	}
}

func TestSwarmBoardHighlightsAuthorAndKeepsBodyReadable(t *testing.T) {
	m := NewModel(Options{})
	m.width, m.height = 120, 30
	m.swarm = swarmPanel{open: true, tab: "board", view: manager.WorkspaceView{Board: []manager.BoardPost{
		{Seq: 1, Author: "you", Text: "hello board", Kind: "post"},
		{Seq: 2, Author: "coordinator", Text: "ship it", Kind: "post"},
		{Seq: 3, Author: "api", Text: "plain body", Kind: "post"},
	}}}

	groups := m.swarmBoardRenderedPosts(120)
	if len(groups) != 3 {
		t.Fatalf("rendered board groups = %d, want 3", len(groups))
	}
	for i, want := range []struct {
		author, kind, body, plain string
	}{
		{"you", "post", "hello board", "  #1 you: hello board"},
		{"coordinator", "post", "ship it", "  #2 coordinator: ship it"},
		{"api", "post", "plain body", "  #3 api: plain body"},
	} {
		line := groups[i].lines[0]
		if !strings.Contains(line, m.theme.BoardAuthor(want.author, want.kind).Render(want.author)) {
			t.Errorf("board line %q did not highlight author %q with its role style", line, want.author)
		}
		if !strings.Contains(line, m.theme.Assistant.Render(": "+want.body)) {
			t.Errorf("board line %q did not render body %q in readable text style", line, want.body)
		}
		if got := ansi.Strip(line); got != want.plain {
			t.Errorf("stripped board line = %q, want %q", got, want.plain)
		}
	}
}

func TestSwarmRoutingGuideCoversBoardPlanAndWatchdog(t *testing.T) {
	for _, want := range []string{
		"Brief contract", "Board and plan", "Watchdog and lifecycle",
		"swarm board_post", "swarm board_read", "workspaceMode=worktree",
		"cleaned up automatically", "swarm rename", "4 hours by default",
		"no manual plan", "live from authoritative task records", "most recently updated task",
	} {
		if !strings.Contains(swarmRoutingGuide, want) {
			t.Fatalf("swarm routing guide missing %q", want)
		}
	}
	for _, banned := range []string{"plan_set", "plan_clear", "marked restored", "manual plan stale"} {
		if strings.Contains(swarmRoutingGuide, banned) {
			t.Fatalf("swarm routing guide still contains removed manual plan text %q", banned)
		}
	}
}
