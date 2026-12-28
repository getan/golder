package tui

import (
	"strings"
	"testing"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/cli/prompts"
	"github.com/getan/golder/internal/provider"
)

func TestProviderKeyWizardSavesMaskedCredential(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	m := NewModel(Options{})
	m.session = &runSession{creds: provider.NewCredentialStore(nil)}
	m.live.Model = "muse-spark-1.3-contributor"
	m.live.ProviderName = "opencode-go"
	got, _ := m.runSlash("/provider")
	m = got.(Model)
	for i, it := range m.menu.pick {
		if it.Value == provider.GolderGatewayProvider {
			m.menu.selected = i
			break
		}
	}
	if sel, ok := m.menu.pickCurrent(); !ok || sel != provider.GolderGatewayProvider {
		t.Fatalf("selected provider = %q, %v", sel, ok)
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey == nil || m.providerKey.provider != provider.GolderGatewayProvider ||
		m.providerKey.input.EchoMode != textinput.EchoPassword {
		t.Fatalf("provider key wizard did not open masked: %+v", m.providerKey)
	}
	const key = "fixture-provider-key"
	m.providerKey.input.SetValue(key)
	if strings.Contains(m.View().Content, key) {
		t.Fatal("secret was rendered in the key wizard")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey != nil {
		t.Fatal("key wizard stayed open after saving")
	}
	if m.live.ProviderName != provider.GolderGatewayProvider {
		t.Fatalf("provider after saving key = %q, want golder-gateway", m.live.ProviderName)
	}
	next, _ = m.runSlash("/provider")
	m = next.(Model)
	if sel, _ := m.menu.pickCurrent(); sel != provider.GolderGatewayProvider ||
		m.menu.pick[m.menu.selected].Status != "key set" {
		t.Fatalf("picker did not reflect key set: selected=%q item=%+v", sel, m.menu.pick[m.menu.selected])
	}
	if got := m.session.creds.GetAPIKey(t.Context(), provider.GolderGatewayProvider); got != key {
		t.Fatalf("current session key was not updated")
	}
	credentialName := provider.GolderGatewayProvider + "-default"
	if stored, err := provider.ResolveCredentialReference(provider.CredentialFilePath(), credentialName); err != nil || stored != key {
		t.Fatalf("stored key = %q, %v", stored, err)
	}
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProviderProfiles[provider.GolderGatewayProvider].Credential != credentialName {
		t.Fatalf("provider profile = %+v", cfg.ProviderProfiles)
	}
	if strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), key) {
		t.Fatal("secret leaked into the transcript")
	}
}

func TestProviderKeyWizardRejectsEmptyKey(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{creds: provider.NewCredentialStore(nil)}
	next, _ := m.openProviderKeyWizard(provider.GolderGatewayProvider, false)
	m = next.(Model)
	next, _ = m.handleProviderKeyKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey == nil || m.providerKey.err == "" {
		t.Fatalf("empty key was not rejected: %+v", m.providerKey)
	}
}

func TestProviderExistingKeyActionPopupReplaceKey(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	m := NewModel(Options{})
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(provider.GolderGatewayProvider, "fixture-old-key")
	m.session = &runSession{creds: creds}
	m.live.Model = "muse-spark-1.3-contributor"
	m.live.ProviderName = "opencode-go"
	got, _ := m.runSlash("/provider")
	m = got.(Model)
	for i, it := range m.menu.pick {
		if it.Value == provider.GolderGatewayProvider {
			m.menu.selected = i
			break
		}
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if !m.menu.picking() || m.menu.pickKind != "provider-action" || m.menu.pickProvider != provider.GolderGatewayProvider || len(m.menu.pick) != 2 {
		t.Fatalf("existing-key provider did not open action popup: kind=%q provider=%q", m.menu.pickKind, m.menu.pickProvider)
	}
	if sel, _ := m.menu.pickCurrent(); sel != "use" {
		t.Fatalf("default action = %q, want use", sel)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(Model)
	if sel, _ := m.menu.pickCurrent(); sel != "edit" {
		t.Fatalf("selected action = %q, want edit", sel)
	}
	if title := m.menu.pick[m.menu.selected].Title; title != "Edit API key / URL…" {
		t.Fatalf("selected action title = %q", title)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey == nil || m.providerKey.baseURL || m.providerKey.input.EchoMode != textinput.EchoPassword || m.providerKey.existingKeyMask == "" {
		t.Fatalf("edit action did not open key wizard with existing mask: %+v", m.providerKey)
	}
	if view := m.View().Content; !strings.Contains(view, m.providerKey.existingKeyMask) || strings.Contains(view, "fixture-old-key") {
		t.Fatalf("existing key mask not rendered safely: %q", view)
	}
	const replacement = "fixture-replacement-key"
	m.providerKey.input.SetValue(replacement)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey != nil {
		t.Fatal("replacement wizard stayed open")
	}
	if m.live.ProviderName != "opencode-go" {
		t.Fatalf("replacing key switched provider to %q", m.live.ProviderName)
	}
	if got := creds.GetAPIKey(t.Context(), provider.GolderGatewayProvider); got != replacement {
		t.Fatalf("session key was not replaced")
	}
	if stored, err := provider.ResolveCredentialReference(provider.CredentialFilePath(), provider.GolderGatewayProvider+"-default"); err != nil || stored != replacement {
		t.Fatalf("stored replacement = %q, %v", stored, err)
	}
	if !m.menu.picking() || m.menu.pickKind != "provider" {
		t.Fatalf("provider picker was not restored after replacing key: kind=%q", m.menu.pickKind)
	}
	if sel, _ := m.menu.pickCurrent(); sel != provider.GolderGatewayProvider || m.menu.pick[m.menu.selected].Status != "key set" {
		t.Fatalf("picker after replacement = %+v", m.menu.pick[m.menu.selected])
	}
}

func TestProviderCurrentKeyDefaultsToReplace(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	m := NewModel(Options{})
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(provider.GolderGatewayProvider, "fixture-old-key")
	m.session = &runSession{creds: creds}
	m.live.Model = "deepseek-v4.1-flash"
	m.live.ProviderName = provider.GolderGatewayProvider
	got, _ := m.runSlash("/provider")
	m = got.(Model)
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.menu.pickKind != "provider-action" {
		t.Fatalf("current provider did not open action popup: kind=%q", m.menu.pickKind)
	}
	if sel, _ := m.menu.pickCurrent(); sel != "edit" {
		t.Fatalf("current provider default action = %q, want edit", sel)
	}
	if title := m.menu.pick[m.menu.selected].Title; title != "Edit API key / URL…" {
		t.Fatalf("current provider default title = %q", title)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey == nil {
		t.Fatal("replace action did not open key wizard")
	}
	const replacement = "fixture-current-replacement"
	m.providerKey.input.SetValue(replacement)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.providerKey != nil || m.menu.picking() {
		t.Fatalf("current-provider replacement should return to the main view: wizard=%v picking=%v", m.providerKey != nil, m.menu.picking())
	}
	if m.live.ProviderName != provider.GolderGatewayProvider {
		t.Fatalf("provider changed to %q", m.live.ProviderName)
	}
	if got := creds.GetAPIKey(t.Context(), provider.GolderGatewayProvider); got != replacement {
		t.Fatalf("current session key was not replaced")
	}
}

func TestProviderPickerShowsSavedNamedCredentialWhenNotCurrent(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	const savedKey = "fixture-saved-gateway-key"
	if err := provider.SaveCredential(provider.CredentialFilePath(), "golder-gateway-default", savedKey); err != nil {
		t.Fatal(err)
	}
	if err := config.SetProviderProfile(provider.GolderGatewayProvider, config.ProviderProfile{Credential: "golder-gateway-default"}, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	creds := provider.NewCredentialStore(nil)
	launchcfg.ApplySavedNamedCredentials(creds, cfg)
	if !prompts.CredentialAvailable(creds, provider.GolderGatewayProvider) {
		t.Fatal("saved named credential not available after preload")
	}

	m := NewModel(Options{})
	m.session = &runSession{creds: creds}
	m.live.Model = "deepseek-v4.1-flash"
	m.live.ProviderName = "opencode-go"

	got, _ := m.runSlash("/provider")
	m = got.(Model)
	idx := -1
	for i, it := range m.menu.pick {
		if it.Value == provider.GolderGatewayProvider {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatal("golder-gateway row missing from provider picker")
	}
	row := m.menu.pick[idx]
	if row.Status != "key set" {
		t.Fatalf("row status = %q, want key set", row.Status)
	}
	keyNote := ""
	for _, line := range row.Info {
		if line.Label == "key" {
			keyNote = line.Note
		}
	}
	if keyNote != "set via named credential" {
		t.Fatalf("key note = %q, want set via named credential", keyNote)
	}

	// Selecting the saved-key provider must open the action picker, not the key wizard.
	m.menu.selected = idx
	next, _ := m.submitSlashSelected()
	m = next.(Model)
	if !m.menu.picking() || m.menu.pickKind != "provider-action" {
		t.Fatalf("selecting saved-key provider should open action picker: picking=%v kind=%q wizard=%v", m.menu.picking(), m.menu.pickKind, m.providerKey != nil)
	}
	next, _ = m.submitSlashSelected()
	m = next.(Model)
	if m.live.ProviderName != provider.GolderGatewayProvider {
		t.Fatalf("provider = %q, want golder-gateway", m.live.ProviderName)
	}
	if got := creds.GetAPIKey(t.Context(), provider.GolderGatewayProvider); got != savedKey {
		t.Fatalf("active key = %q, want saved key", got)
	}

	// On the now-current provider, edit must show the same saved key masked.
	got, _ = m.runSlash("/provider")
	m = got.(Model)
	idx = -1
	for i, it := range m.menu.pick {
		if it.Value == provider.GolderGatewayProvider {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatal("golder-gateway row missing after switch")
	}
	m.menu.selected = idx
	next, _ = m.submitSlashSelected()
	m = next.(Model)
	if m.menu.pickKind != "provider-action" {
		t.Fatalf("current provider action kind = %q", m.menu.pickKind)
	}
	if sel, _ := m.menu.pickCurrent(); sel != "edit" {
		t.Fatalf("current provider default action = %q, want edit", sel)
	}
	next, _ = m.submitSlashSelected()
	m = next.(Model)
	if m.providerKey == nil || m.providerKey.existingKeyMask == "" {
		t.Fatalf("edit wizard missing existing key mask: %+v", m.providerKey)
	}
	if strings.Contains(m.View().Content, savedKey) {
		t.Fatal("raw saved key was rendered in the edit wizard")
	}
}
