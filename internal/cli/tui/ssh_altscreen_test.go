package tui

import "testing"

func clearSSHEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
}

func TestSSHDefaultsToInlineRendering(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/pts/test")
	t.Setenv("SSH_CONNECTION", "client 123 server 22")
	m := NewModel(Options{Model: "test-model"})
	if !m.opts.NoAltScreen {
		t.Fatal("SSH session did not default to inline rendering")
	}
	if m.View().AltScreen {
		t.Fatal("SSH session still requested the alternate screen")
	}
}

func TestSSHCanForceAltScreen(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/pts/test")
	t.Setenv("SSH_CONNECTION", "client 123 server 22")
	m := NewModel(Options{Model: "test-model", ForceAltScreen: true})
	if m.opts.NoAltScreen {
		t.Fatal("--alt-screen was overridden by the SSH default")
	}
	if !m.View().AltScreen {
		t.Fatal("--alt-screen did not request the alternate screen")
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
