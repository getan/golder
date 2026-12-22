package tui

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

func TestBlurSlowsStreamRenderCadence(t *testing.T) {
	clearMotionEnv(t)
	m := NewModel(Options{})
	if got := m.streamRenderDelay(); got != 50*time.Millisecond {
		t.Fatalf("focused delay = %s, want 50ms", got)
	}
	m = apply(t, m, tea.BlurMsg{})
	if got := m.streamRenderDelay(); got != 250*time.Millisecond {
		t.Fatalf("blurred delay = %s, want 250ms", got)
	}
	m = apply(t, m, tea.FocusMsg{})
	if got := m.streamRenderDelay(); got != 50*time.Millisecond {
		t.Fatalf("refocused delay = %s, want 50ms", got)
	}
}
