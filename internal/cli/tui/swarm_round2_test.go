package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmBoardClosedRefreshPreservesUnread(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 80, 20
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{tab: "board"}
	if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "@you pending"}); err != nil {
		t.Fatal(err)
	}
	m.updateSwarm(swarmRefreshMsg{controller: c, view: c.scheduleView()})
	if len(c.core.BoardUnread("you")) != 1 {
		t.Fatal("refresh marked hidden board read")
	}
}

func TestBoardReadDeliversFullLongPost(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	text := strings.Repeat("x", 2400) + "endmarker"
	if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: text, Kind: "post"}); err != nil {
		t.Fatal(err)
	}
	value, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"board_read"}`))
	if err != nil {
		t.Fatal(err)
	}
	out := value.(map[string]any)
	rendered, _ := out["text"].(string)
	if !strings.Contains(rendered, "endmarker") {
		t.Fatalf("board_read truncated the post after consuming cursor: %q", rendered)
	}
	if count, _ := out["count"].(int); count != 1 {
		t.Fatalf("board_read count = %v, want 1", out["count"])
	}
}

func TestSwarmBoardMarksOnlyRenderedMentionsAndLoadsEarlierHistory(t *testing.T) {
	t.Run("visible viewport controls unread", func(t *testing.T) {
		c := newTestSwarm(t, &swarmTestBackend{})
		if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "@you oldmarker", Kind: "post"}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20; i++ {
			if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "plain", Kind: "post"}); err != nil {
				t.Fatal(err)
			}
		}
		m := NewModel(Options{})
		m.width, m.height = 40, 10
		m.session = &runSession{swarm: c, swarmMode: true}
		m.swarm = swarmPanel{open: true, tab: "overview", view: c.scheduleView()}
		m.setSwarmTab("board")
		if unread := c.core.BoardUnread("you"); len(unread) != 1 {
			t.Fatalf("unseen mention cleared on opening board: %+v", unread)
		}
		m.swarmKey("home")
		if unread := c.core.BoardUnread("you"); len(unread) != 0 {
			t.Fatalf("mention remained unread after scrolling into view: %+v", unread)
		}
	})
	t.Run("load earlier history reaches older unread", func(t *testing.T) {
		c := newTestSwarm(t, &swarmTestBackend{})
		if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "@you hidden", Kind: "post"}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 130; i++ {
			if _, _, _, err := c.core.BoardPost(t.Context(), manager.BoardRequest{Author: "api", Text: "plain", Kind: "post"}); err != nil {
				t.Fatal(err)
			}
		}
		m := NewModel(Options{})
		m.width, m.height = 40, 10
		m.session = &runSession{swarm: c, swarmMode: true}
		m.swarm = swarmPanel{open: true, tab: "overview", view: c.scheduleView()}
		m.setSwarmTab("board")
		if unread := c.core.BoardUnread("you"); len(unread) != 1 {
			t.Fatalf("unloaded mention should stay unread: %+v", unread)
		}
		m.swarmKey("b")
		if unread := c.core.BoardUnread("you"); len(unread) != 0 {
			t.Fatalf("loading earlier history did not reveal and consume old mention: %+v", unread)
		}
	})
}
