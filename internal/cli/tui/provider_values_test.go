package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
)

func TestProviderWizardShowsExistingMaskedKeyAndURL(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	t.Setenv("GOLDER_GATEWAY_BASE_URL", "")
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	if err := config.SetProviderBaseURL(provider.GolderGatewayProvider, "https://existing.example/v1", ""); err != nil {
		t.Fatal(err)
	}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(provider.GolderGatewayProvider, "sk-1234567890abcd")
	m := NewModel(Options{})
	m.session = &runSession{creds: creds}
	m.live.ProviderName, m.live.Model = "opencode-go", "muse-spark-1.3-contributor"
	next, _ := m.openProviderKeyWizard(provider.GolderGatewayProvider, false)
	m = next.(Model)
	if m.providerKey == nil || m.providerKey.existingKeyMask != "sk-1••••abcd" {
		t.Fatalf("existing key mask = %+v", m.providerKey)
	}
	view := m.View().Content
	if !strings.Contains(view, "sk-1••••abcd") || strings.Contains(view, "sk-1234567890abcd") {
		t.Fatalf("key view did not mask existing key: %q", view)
	}
	m.providerKey.input.SetValue("draft-key")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.providerKey == nil || !m.providerKey.baseURL || m.providerKey.input.Value() != "https://existing.example/v1" {
		t.Fatalf("URL view did not show existing URL: %+v", m.providerKey)
	}
	if !strings.Contains(m.View().Content, "https://existing.example/v1") {
		t.Fatalf("URL view did not render existing URL: %q", m.View().Content)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if m.providerKey == nil || m.providerKey.baseURL || m.providerKey.input.Value() != "draft-key" {
		t.Fatalf("up did not restore key draft: %+v", m.providerKey)
	}
}

func TestMaskProviderKey(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""}, {"abcd", "••••"}, {"abcde", "a•••e"},
		{"sk-1234567890abcd", "sk-1••••abcd"},
	} {
		if got := maskProviderKey(tc.in); got != tc.want {
			t.Errorf("maskProviderKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
