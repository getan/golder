package mygoui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestProbeOfficialVirtualCopy(t *testing.T) {
	state := ui.ListState{FollowEnd: true, Key: func(i int) any { return i }}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.List(c, &state, 100, func(i int) {
			ui.Text(c, fmt.Sprintf("Message %03d", i)).Height(40)
		}).Fill().Selectable()
	}, 700, 500)
	last, ok := tt.Find("Message 099")
	if !ok {
		t.Fatal("missing last")
	}
	tt.ClickAt(last.X+2, last.Y+last.H/2)
	tt.Command("selectAll")
	tt.Command("copy")
	text := tt.Clipboard()
	t.Logf("copied=%d beginning=%.28q", strings.Count(text, "Message"), text)
}
