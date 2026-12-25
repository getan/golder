package mygoui

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// Track a row shared by two consecutive frames. Raw scroll.Y also includes
// corrections for measured heights and can't tell whether the reader moved.
func TestTranscriptWheelTravelThroughColdRows(t *testing.T) {
	a := coldBashApp()
	tt := ui.NewTester(a.view, 1200, 600)
	tt.Frame()
	checkWheelTravel(t, tt, a, -96)
	checkWheelTravel(t, tt, a, 80)
	tt.Wheel(700, 200, 0, -144)
	tt.Advance(20 * time.Millisecond)
	if a.list.wheel >= 0 {
		t.Fatal("expected upward momentum")
	}
	checkWheelTravel(t, tt, a, 8)
}

func checkWheelTravel(t *testing.T, tt *ui.Tester, a *App, dy float32) {
	t.Helper()
	var travel float32
	for i := range 64 {
		key := coldTitle((a.list.first + a.list.last) / 2)
		before, ok := tt.Find(key)
		if !ok {
			t.Fatalf("missing anchor %s before step %d", key, i)
		}
		if i < 32 && i%2 == 0 {
			tt.Wheel(700, 200, 0, dy)
		}
		tt.Advance(time.Second / 60)
		after, ok := tt.Find(key)
		step := before.Y - after.Y
		if !ok || step*dy < 0 && abs32(step) > 1 {
			t.Fatalf("anchor %s lost or reversed at step %d: %v -> %v", key, i, before, after)
		}
		travel += step
	}
	if abs32(travel-16*dy) > 2 {
		t.Fatalf("wheel travelled %.1f DIP, want %.1f", travel, 16*dy)
	}
}
