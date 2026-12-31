package mygoui

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/internal/manager"
)

func TestSwarmBeeButtonMatchesHandDimensions(t *testing.T) {
	a := testApp()
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Children(func() {
			compactIconButton(c, "hand", approvalHandIcon, "Approval mode", "Approval mode")
			a.swarmButton(c)
		})
	}, 200, 80)
	hand, handOK := tt.Find("Approval mode")
	bee, beeOK := tt.Find("Enable Swarm")
	if !handOK || !beeOK || hand.W != bee.W || hand.H != bee.H || bee.W != 30 || bee.H != 30 {
		t.Fatalf("hand=%+v (%v), bee=%+v (%v)", hand, handOK, bee, beeOK)
	}
	a.status.SwarmEnabled = true
	tt.Frame()
	if _, ok := tt.Find("Disable Swarm"); !ok {
		t.Fatal("enabled bee does not expose the disable action")
	}
}

func TestSwarmBeeIsNextToHandInsideComposer(t *testing.T) {
	a := testApp()
	tt := ui.NewTester(a.composer, 900, 300)
	hand, handOK := tt.Find("Approval mode")
	bee, beeOK := tt.Find("Enable Swarm")
	if !handOK || !beeOK || hand.W != bee.W || hand.H != bee.H || bee.X < hand.X+hand.W || bee.X-hand.X-hand.W > 10 {
		t.Fatalf("composer controls: hand=%+v (%v), bee=%+v (%v)", hand, handOK, bee, beeOK)
	}
}

func TestSwarmPanelShowsEmbeddedActivity(t *testing.T) {
	a := testApp()
	a.swarmView = manager.WorkspaceView{
		PlanStatus: manager.PlanStatus{CurrentGoal: "inspect renderer"},
		Workers: []manager.WorkerView{{Name: "bee-worker", Status: manager.WorkerBusy,
			Step: "reading source", OutputTail: "completed read"}},
		Board: []manager.BoardPost{{Seq: 1, Author: "bee-worker", Text: "found issue"}},
	}
	tt := ui.NewTester(a.swarmPanel, 500, 350)
	text := strings.Join(tt.Texts(), " ")
	for _, want := range []string{"inspect renderer", "bee-worker", "reading source", "completed read", "Board", "found issue"} {
		if !strings.Contains(text, want) {
			t.Fatalf("embedded swarm panel missing %q: %s", want, text)
		}
	}
}
