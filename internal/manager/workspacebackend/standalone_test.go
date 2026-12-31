package workspacebackend

import (
	"testing"

	"github.com/getan/golder/internal/hostcompat"
)

func TestStandaloneWorkspaceIgnoresInheritedPaneMarkers(t *testing.T) {
	t.Setenv("GOLDER_WORKSPACE", "1")
	t.Setenv("TUIOS_ENV", "1")
	t.Setenv("TUIOS_SOCKET", "/outer/socket")
	t.Setenv("TUIOS_PANE_ID", "outer-pane")
	t.Setenv("GOLDER_HOME", t.TempDir())
	regular := NewWorkspaceBackend("test")
	standalone := NewWorkspaceBackend("test")
	standalone.Standalone = true
	if got := hostcompat.Resolve(regular.workspaceGetenv).Multiplexer; got != hostcompat.MuxGolder {
		t.Fatalf("regular TUI backend host = %q", got)
	}
	if got := hostcompat.Resolve(standalone.workspaceGetenv).Multiplexer; got != hostcompat.MuxNone {
		t.Fatalf("GUI backend inherited outer pane host %q", got)
	}
	if standalone.workspaceGetenv("TUIOS_SOCKET") != "" || standalone.workspaceGetenv("TUIOS_PANE_ID") != "" || standalone.workspaceGetenv("GOLDER_HOME") == "" {
		t.Fatal("GUI backend retained pane identity or lost its state directory")
	}
}
