package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
)

func TestProviderURLValidation(t *testing.T) {
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"", true}, {"https://gateway.example/v1", true}, {"http://127.0.0.1:8080/v1", true},
		{"http://remote.example/v1", false}, {"https://user:secret@example.com", false},
		{"https://example.com/?key=secret", false}, {"https://example.com/#fragment", false},
	} {
		if got := validateProviderBaseURL(tc.url); (got == nil) != tc.ok {
			t.Errorf("URL %q: error %v", tc.url, got)
		}
	}
}

func TestProviderURLPickerSaveAndReset(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_BASE_URL", "")
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(provider.GolderGatewayProvider, "fixture-key")
	m := NewModel(Options{})
	m.session = &runSession{creds: creds}
	m.live.ProviderName, m.live.Model = provider.GolderGatewayProvider, "deepseek-v4.1-flash"
	next, _ := m.runSlash("/provider")
	m = next.(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.menu.pickKind != "provider-action" {
		t.Fatalf("kind=%q", m.menu.pickKind)
	}
	if selected, _ := m.menu.pickCurrent(); selected != "edit" {
		t.Fatalf("selected=%q, want edit", selected)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.providerKey == nil || m.providerKey.baseURL {
		t.Fatal("key editor not opened")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.providerKey == nil || !m.providerKey.baseURL {
		t.Fatal("URL editor not opened from key editor")
	}
	m.providerKey.input.SetValue("https://gateway.example/v1")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.providerKey != nil || m.live.BaseURL != "https://gateway.example/v1" || m.live.Provider == nil {
		t.Fatalf("live URL=%q editor=%v", m.live.BaseURL, m.providerKey != nil)
	}
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err != nil || cfg.ProviderProfiles[provider.GolderGatewayProvider].BaseURL != m.live.BaseURL {
		t.Fatalf("profile=%+v err=%v", cfg.ProviderProfiles, err)
	}
	if creds.GetAPIKey(t.Context(), provider.GolderGatewayProvider) != "fixture-key" {
		t.Fatal("URL edit changed credential")
	}
	next, _ = m.openProviderURLWizard(provider.GolderGatewayProvider, false)
	m = next.(Model)
	if m.providerKey.input.Value() != "https://gateway.example/v1" {
		t.Fatal("existing URL was not loaded")
	}
	m.providerKey.input.SetValue("")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.live.BaseURL != "" {
		t.Fatalf("URL reset failed: %q", m.live.BaseURL)
	}
}

func TestProviderKeyWizardDownOpensBaseURL(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	m := NewModel(Options{})
	m.session = &runSession{creds: provider.NewCredentialStore(nil)}
	m.live.ProviderName, m.live.Model = "opencode-go", "muse-spark-1.3-contributor"
	next, _ := m.runSlash("/provider")
	m = next.(Model)
	for i, it := range m.menu.pick {
		if it.Value == provider.GolderGatewayProvider {
			m.menu.selected = i
			break
		}
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.providerKey == nil || m.providerKey.baseURL {
		t.Fatalf("missing-key provider did not open key wizard: %+v", m.providerKey)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.providerKey == nil || !m.providerKey.baseURL {
		t.Fatalf("down did not switch to base URL editor: %+v", m.providerKey)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if m.providerKey == nil || m.providerKey.baseURL {
		t.Fatalf("up did not return to key editor: %+v", m.providerKey)
	}
}

func TestProviderURLRefusesLegacyCredentialLoss(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	if err := config.SetProviderDefaults(config.ProviderDefaults{Provider: "openai", Model: "gpt-test", Credential: "saved"}); err != nil {
		t.Fatal(err)
	}
	if err := config.SetProviderBaseURL("openai", "https://example.com/v1", "openai"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err != nil || cfg.ProviderProfiles["openai"].Credential != "saved" || !strings.Contains(cfg.ProviderProfiles["openai"].BaseURL, "example.com") {
		t.Fatalf("profile=%+v err=%v", cfg.ProviderProfiles, err)
	}
}
