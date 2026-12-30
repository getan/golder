package tui

import (
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/manager"
)

func TestSwarmBoardScrollWrapAndDraftTail(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 46, 12
	m.session = &runSession{swarm: c, swarmMode: true}
	posts := make([]manager.BoardPost, 0, 8)
	for i := 0; i < 8; i++ {
		text := "post " + strings.Repeat("长消息", 20)
		if i == 0 {
			text = "oldest post " + strings.Repeat("长消息", 20)
		}
		if i == 7 {
			text = "newest post"
		}
		posts = append(posts, manager.BoardPost{Seq: uint64(i + 1), Author: "api", Text: text})
	}
	m.swarm = swarmPanel{open: true, tab: "board", view: manager.WorkspaceView{
		Board:   posts,
		Workers: []manager.WorkerView{{ID: "w", Name: "writer", TaskStatus: manager.TaskReview}},
	}}
	limit := m.swarmBoardScrollLimit(46)
	if limit < 9 {
		t.Fatalf("scroll limit = %d, want at least 9", limit)
	}
	m.swarmKey("up")
	if m.swarm.boardScroll != 1 {
		t.Fatalf("up scroll = %d, want 1", m.swarm.boardScroll)
	}
	m.swarmKey("pgup")
	if m.swarm.boardScroll != min(limit, 9) {
		t.Fatalf("pgup scroll = %d, want %d", m.swarm.boardScroll, min(limit, 9))
	}
	m.swarmKey("pgdown")
	m.swarmKey("down")
	if m.swarm.boardScroll != 0 {
		t.Fatalf("scroll reset = %d, want 0", m.swarm.boardScroll)
	}
	board := ansi.Strip(m.swarmBoardView(46))
	if !strings.Contains(board, "newest post") {
		t.Fatalf("wrapped board missing newest post:\n%s", board)
	}
	for _, line := range strings.Split(board, "\n") {
		if ansi.StringWidth(line) > 46 {
			t.Fatalf("board line exceeds width 46 (%d): %q", ansi.StringWidth(line), line)
		}
	}
	m.swarmKey("home")
	home := ansi.Strip(m.swarmBoardView(46))
	if !strings.Contains(home, "oldest post") {
		t.Fatalf("home did not reach oldest post:\n%s", home)
	}
	m.swarmKey("end")
	if strings.Contains(ansi.Strip(m.swarmBoardView(46)), "oldest post") {
		t.Fatalf("end did not return to newest posts")
	}
	m.swarm.boardPosting = true
	m.swarm.boardDraft = strings.Repeat("中", 100)
	cur := m.swarmBoardCursor(46)
	if cur == nil || cur.Position.X >= 46 {
		t.Fatalf("long draft cursor = %#v, width 46", cur)
	}
	if view := ansi.Strip(m.swarmBoardView(46)); !strings.Contains(view, "…") {
		t.Fatalf("long draft did not show a tail window:\n%s", view)
	}
}

func TestSwarmBoardPostFailureKeepsDraftAndKeysAreScoped(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 100, 30
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "board", boardSubmitting: true, boardDraft: "keep this draft"}
	next, _ := m.finishSwarmBoardPost(swarmBoardPostedMsg{controller: c, err: errors.New("disk full"), draft: "keep this draft"})
	m = next.(Model)
	if !m.swarm.boardPosting || m.swarm.boardDraft != "keep this draft" || !strings.Contains(m.swarm.issue, "Board post failed") {
		t.Fatalf("failed post = posting=%v draft=%q issue=%q", m.swarm.boardPosting, m.swarm.boardDraft, m.swarm.issue)
	}
	reviewC, task := reviewableSwarm(t)
	m.session = &runSession{swarm: reviewC, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "overview", selected: task.Assignee, view: reviewC.scheduleView()}
	m.swarmKey("a")
	if m.swarm.confirmation == nil {
		t.Fatal("review accelerator did not fire on Overview")
	}
	m.swarm.confirmation = nil
	m.swarm.tab = "board"
	m.swarmKey("d")
	if m.swarm.cancelSchedule != nil {
		t.Fatal("schedule cancel accelerator fired on Board")
	}
	m.swarmKey("a")
	if m.swarm.confirmation != nil {
		t.Fatal("review accelerator fired on Board")
	}
}

func TestSwarmBoardTabPreservesUnseenMentionsAndStatusIsLight(t *testing.T) {
	t.Run("older unseen mention survives board tab", func(t *testing.T) {
		c := newTestSwarm(t, &swarmTestBackend{})
		if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "@you old", Kind: "post"}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 120; i++ {
			if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "plain", Kind: "post"}); err != nil {
				t.Fatal(err)
			}
		}
		m := NewModel(Options{})
		m.width, m.height = 100, 30
		m.session = &runSession{swarm: c, swarmMode: true}
		m.swarm = swarmPanel{open: true, tab: "overview", view: c.scheduleView()}
		if m.swarm.view.BoardNeedsYou != 1 {
			t.Fatalf("initial needs you = %d, want 1", m.swarm.view.BoardNeedsYou)
		}
		m.setSwarmTab("board")
		if unread := c.core.BoardUnread("you"); len(unread) != 1 {
			t.Fatalf("unseen mention cleared: %+v", unread)
		}
		if m.swarm.view.BoardNeedsYou == 0 {
			t.Fatal("unseen mention removed from needs-you count")
		}
	})
	t.Run("visible mention clears when board opens", func(t *testing.T) {
		c := newTestSwarm(t, &swarmTestBackend{})
		if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "@you visible", Kind: "post"}); err != nil {
			t.Fatal(err)
		}
		m := NewModel(Options{})
		m.width, m.height = 100, 30
		m.session = &runSession{swarm: c, swarmMode: true}
		m.swarm = swarmPanel{open: true, tab: "overview", view: c.scheduleView()}
		m.setSwarmTab("board")
		if unread := c.core.BoardUnread("you"); len(unread) != 0 {
			t.Fatalf("visible mention not consumed: %+v", unread)
		}
		if m.swarm.view.BoardNeedsYou != 0 {
			t.Fatalf("needs you = %d after visible board", m.swarm.view.BoardNeedsYou)
		}
	})
	t.Run("status view avoids loading board", func(t *testing.T) {
		c := newTestSwarm(t, &swarmTestBackend{})
		if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "hello", Kind: "post"}); err != nil {
			t.Fatal(err)
		}
		view := c.statusView()
		if view.Board != nil || view.BoardLastSeq == 0 {
			t.Fatalf("status board=%v lastSeq=%d", view.Board, view.BoardLastSeq)
		}
	})
}
