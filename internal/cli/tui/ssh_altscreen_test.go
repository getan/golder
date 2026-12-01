package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

func clearSSHEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
}

func TestSSHKeepsAltScreenByDefault(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/pts/test")
	t.Setenv("SSH_CONNECTION", "client 123 server 22")
	m := NewModel(Options{Model: "test-model"})
	if m.opts.NoAltScreen {
		t.Fatal("SSH session unexpectedly defaulted to inline rendering")
	}
	if !m.View().AltScreen {
		t.Fatal("SSH session lost the alternate screen default")
	}
}

func TestSSHCanDisableAltScreen(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/pts/test")
	t.Setenv("SSH_CONNECTION", "client 123 server 22")
	m := NewModel(Options{Model: "test-model", NoAltScreen: true})
	if m.View().AltScreen {
		t.Fatal("--no-alt-screen still requested the alternate screen")
	}
}

func TestNoAltScreenForcesInlineLocally(t *testing.T) {
	clearSSHEnv(t)
	m := NewModel(Options{Model: "test-model", NoAltScreen: true})
	if m.View().AltScreen {
		t.Fatal("--no-alt-screen still requested the alternate screen")
	}
}

func TestLocalSessionKeepsAltScreen(t *testing.T) {
	clearSSHEnv(t)
	m := NewModel(Options{Model: "test-model"})
	if !m.View().AltScreen {
		t.Fatal("local session lost the alternate screen default")
	}
}

func TestSSHDisablesMouseByDefault(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/pts/test")
	t.Setenv("SSH_CONNECTION", "client 123 server 22")
	m := NewModel(Options{Model: "test-model"})
	if got := m.View().MouseMode; got != tea.MouseModeNone {
		t.Fatalf("SSH mouse mode = %v, want MouseModeNone", got)
	}
}

func TestSSHCanEnableMouse(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/pts/test")
	t.Setenv("SSH_CONNECTION", "client 123 server 22")
	m := NewModel(Options{Model: "test-model", ForceMouse: true})
	if got := m.View().MouseMode; got != tea.MouseModeCellMotion {
		t.Fatalf("--mouse mode = %v, want MouseModeCellMotion", got)
	}
}

func TestLocalSessionKeepsMouse(t *testing.T) {
	clearSSHEnv(t)
	m := NewModel(Options{Model: "test-model"})
	if got := m.View().MouseMode; got != tea.MouseModeCellMotion {
		t.Fatalf("local mouse mode = %v, want MouseModeCellMotion", got)
	}
}
