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
	a.swarmPanelOpen = true
	tt.Frame()
	if _, ok := tt.Find("Disable Swarm"); !ok {
		t.Fatal("enabled bee does not expose the disable action")
	}
	a.swarmPanelOpen = false
	tt.Frame()
	if _, ok := tt.Find("Show Swarm panel"); !ok {
		t.Fatal("hidden Swarm panel does not expose the show action")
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

func TestSwarmPanelShowsGoalAndHorizontalWorkers(t *testing.T) {
	a := testApp()
	a.swarmView = manager.WorkspaceView{
		PlanStatus: manager.PlanStatus{CurrentGoal: "inspect renderer"},
		Workers: []manager.WorkerView{
			{ID: "w1", Name: "worker-alpha", Status: manager.WorkerIdle, TaskStatus: manager.TaskDone,
				Step: "Streaming", OutputTail: "package main\n\nfunc main() {}"},
			{ID: "w2", Name: "worker-beta", Status: manager.WorkerBusy, TaskStatus: manager.TaskRunning,
				Step: "Running bash", OutputTail: "echo hello"},
		},
		Board: []manager.BoardPost{{Seq: 1, Author: "worker-alpha", Text: "board should be gone"}},
	}
	tt := ui.NewTester(a.swarmPanel, 900, 360)
	text := strings.Join(tt.Texts(), " ")
	for _, want := range []string{"Goal", "inspect renderer", "worker-alpha", "worker-beta", "done", "Running bash"} {
		if !strings.Contains(text, want) {
			t.Fatalf("embedded swarm panel missing %q: %s", want, text)
		}
	}
	for _, unwanted := range []string{"Streaming", "board should be gone", "Board"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("simplified swarm panel still shows %q: %s", unwanted, text)
		}
	}
	alpha, alphaOK := tt.Find("worker-alpha")
	beta, betaOK := tt.Find("worker-beta")
	if !alphaOK || !betaOK || alpha.Y != beta.Y || beta.X < alpha.X+alpha.W {
		t.Fatalf("workers are not laid out horizontally: alpha=%+v (%v) beta=%+v (%v)", alpha, alphaOK, beta, betaOK)
	}
}

func TestSwarmPanelHighlightsWorkerOutput(t *testing.T) {
	snippet := swarmWorkerSnippet("package main\n\nfunc main() {}\n")
	if !strings.Contains(snippet, "func main()") {
		t.Fatalf("snippet = %q", snippet)
	}
	spans := swarmHighlightSnippet(snippet, true)
	if len(spans) < 2 {
		t.Fatalf("expected syntax-highlighted spans, got %+v", spans)
	}
}

func TestSwarmBeeReopensHiddenPanelWithoutDisablingSwarm(t *testing.T) {
	for state, want := range map[[2]bool]swarmBeeAction{
		{false, false}: swarmEnable,
		{true, false}:  swarmShowPanel,
		{true, true}:   swarmDisable,
		{false, true}:  swarmEnable,
	} {
		if got := swarmToggleAction(state[0], state[1]); got != want {
			t.Fatalf("enabled=%v panel=%v: action=%v want=%v", state[0], state[1], got, want)
		}
	}
	a := testApp()
	a.status.SwarmEnabled = true
	a.swarmPanelOpen = false
	tt := ui.NewTester(a.composer, 900, 360)
	if err := tt.Click("Show Swarm panel"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !a.status.SwarmEnabled || !a.swarmPanelOpen || !tt.HasText("Goal") {
		t.Fatalf("bee did not reopen panel without disabling Swarm: enabled=%v open=%v texts=%q", a.status.SwarmEnabled, a.swarmPanelOpen, tt.Texts())
	}
}
