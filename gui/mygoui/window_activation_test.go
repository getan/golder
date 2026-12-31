package mygoui

import (
	"slices"
	"testing"
)

type fakeMainWindow struct {
	minimized bool
	visible   bool
	steps     []string
}

func (w *fakeMainWindow) IsMinimized() bool { return w.minimized }
func (w *fakeMainWindow) Restore() {
	w.steps = append(w.steps, "restore")
	w.minimized = false
}
func (w *fakeMainWindow) IsVisible() bool { return w.visible }
func (w *fakeMainWindow) Show() {
	w.steps = append(w.steps, "show")
	w.visible = true
}
func (w *fakeMainWindow) Focus() { w.steps = append(w.steps, "focus") }

func TestRevealMainWindowRestoresMinimizedOrHidden(t *testing.T) {
	for _, tc := range []struct {
		name      string
		minimized bool
		visible   bool
		want      []string
	}{
		{"minimized", true, true, []string{"restore", "focus"}},
		{"hidden", false, false, []string{"show", "focus"}},
		{"minimized and hidden", true, false, []string{"restore", "show", "focus"}},
		{"already visible", false, true, []string{"focus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			win := &fakeMainWindow{minimized: tc.minimized, visible: tc.visible}
			revealMainWindow(win)
			if !slices.Equal(win.steps, tc.want) {
				t.Fatalf("steps = %v, want %v", win.steps, tc.want)
			}
			if win.minimized || !win.visible {
				t.Fatalf("window state after reveal: minimized=%v visible=%v", win.minimized, win.visible)
			}
		})
	}
}
