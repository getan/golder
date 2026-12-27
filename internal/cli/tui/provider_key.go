package tui

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/cli/prompts"
	"github.com/getan/golder/internal/provider"
)

// providerKeyWizard owns one transient, masked API-key entry. The key stays in
// this operator-only surface until it is saved to the encrypted credential
// store; it is never added to history, transcript, diagnostics, or the model.
type providerKeyWizard struct {
	provider        string
	baseURL         bool
	envVars         []string
	switchAfterSave bool
	input           textinput.Model
	err             string
}

func (m Model) openProviderURLWizard(name string) (tea.Model, tea.Cmd) {
	if m.running || m.session == nil {
		m.transcript.addSystem("Finish the current run before changing a provider URL.")
		return m, nil
	}
	spec, ok := provider.LookupProviderSpec(name)
	if !ok || spec.DecisionOnly {
		return m, nil
	}
	in := textinput.New()
	in.Prompt, in.CharLimit = "> ", 4096
	in.SetWidth(max(10, m.width-8))
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err != nil {
		m.transcript.addSystem("provider: cannot load settings: " + err.Error())
		return m, nil
	}
	profile, _, _ := launchcfg.ProviderConnection(cfg, spec.Name)
	if validateProviderBaseURL(profile.BaseURL) == nil {
		in.SetValue(profile.BaseURL)
	}
	in.Focus()
	m.providerKey = &providerKeyWizard{provider: spec.Name, baseURL: true, input: in}
	m.menu.close()
	return m, nil
}

func validateProviderBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("enter a URL without credentials, query, or fragment")
	}
	if strings.EqualFold(u.Scheme, "https") {
		return nil
	}
	if strings.EqualFold(u.Scheme, "http") && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil
	}
	return fmt.Errorf("base URL must use HTTPS (loopback HTTP is allowed)")
}

func (m Model) saveProviderURL(name, raw string) error {
	raw = strings.TrimSpace(raw)
	if err := validateProviderBaseURL(raw); err != nil {
		return err
	}
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err != nil {
		return err
	}
	var resolved provider.Provider
	if m.live != nil && m.live.ProviderName == name {
		resolved, _, err = provider.ResolveProvider(m.live.Model, raw, m.live.Protocol, name, os.Getenv)
		if err != nil {
			return fmt.Errorf("cannot apply provider URL: %w", err)
		}
	}
	if err := config.SetProviderBaseURL(name, raw, launchcfg.LegacyProviderName(cfg)); err != nil {
		return err
	}
	if resolved != nil {
		m.live.BaseURL, m.live.Provider = raw, resolved
		m.live.FetchedModels = nil
		m.live.FetchedAt = time.Time{}
		m.live.FetchedKey = ""
	}
	return nil
}

func (m Model) openProviderKeyWizard(name string, switchAfterSave bool) (tea.Model, tea.Cmd) {
	if m.session == nil {
		m.transcript.addSystem("No active session.")
		m.relayout()
		return m, nil
	}
	if m.session.creds == nil {
		m.session.creds = provider.NewCredentialStore(nil)
	}
	if m.running {
		m.transcript.addSystem("Finish the current run before changing an API key.")
		m.relayout()
		return m, nil
	}
	spec, ok := provider.LookupProviderSpec(name)
	if !ok {
		m.transcript.addSystem(fmt.Sprintf("provider: unknown provider %q", name))
		m.relayout()
		return m, nil
	}
	if len(spec.EnvVars) == 0 {
		m.transcript.addSystem(fmt.Sprintf("provider: %s needs no API key.", spec.Name))
		m.relayout()
		return m, nil
	}
	in := textinput.New()
	in.Prompt, in.CharLimit = "> ", 4096
	in.SetWidth(max(10, m.width-8))
	in.EchoMode = textinput.EchoPassword
	in.Focus()
	m.providerKey = &providerKeyWizard{
		provider:        spec.Name,
		envVars:         append([]string(nil), spec.EnvVars...),
		switchAfterSave: switchAfterSave,
		input:           in,
	}
	m.menu.close()
	return m, nil
}

func (m Model) providerKeyPaste(content string) (tea.Model, tea.Cmd) {
	w := m.providerKey
	if w == nil {
		return m, nil
	}
	w.err = ""
	var cmd tea.Cmd
	w.input, cmd = w.input.Update(tea.PasteMsg{Content: content})
	return m, cmd
}

func (m Model) handleProviderKeyKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	w := m.providerKey
	if w == nil {
		return m, nil
	}
	switch msg.String() {
	case "esc", "ctrl+c":
		name := w.provider
		w.input.Reset()
		m.providerKey = nil
		return m.reopenProviderPickerKeeping(name)
	case "ctrl+v", "super+v":
		return m, tea.ReadClipboard
	case "down":
		if !w.baseURL {
			if w.input.Value() != "" {
				w.err = "Clear the unsaved key before editing the base URL."
				return m, nil
			}
			name := w.provider
			w.input.Reset()
			m.providerKey = nil
			return m.openProviderURLWizard(name)
		}
	case "enter":
		if w.baseURL {
			if err := m.saveProviderURL(w.provider, w.input.Value()); err != nil {
				w.err = err.Error()
				return m, nil
			}
			name := w.provider
			w.input.Reset()
			m.providerKey = nil
			m.transcript.addSystem(fmt.Sprintf("Base URL saved for %s; applies to the next request when selected.", name))
			return m.reopenProviderPickerKeeping(name)
		}
		key := strings.TrimSpace(w.input.Value())
		if key == "" {
			w.err = "Enter an API key."
			return m, nil
		}
		if strings.ContainsAny(key, "\r\n") {
			w.err = "API key must be a single line."
			return m, nil
		}
		if m.session == nil {
			w.err = "No active session."
			return m, nil
		}
		credentialName, err := prompts.SaveProviderCredential(w.provider, key, m.session.creds)
		w.input.Reset()
		if err != nil {
			w.err = err.Error()
			return m, nil
		}
		name := w.provider
		switchAfterSave := w.switchAfterSave
		wasCurrent := m.live != nil && m.live.ProviderName == name
		m.providerKey = nil
		m.transcript.addSystem(fmt.Sprintf("API key saved for %s (named credential %q); applies to the next request and future sessions.", name, credentialName))
		if switchAfterSave && !wasCurrent {
			m.menu.close()
			m.input.Clear()
			m.recordHistory("/provider " + name)
			return m.runSlash("/provider " + name)
		}
		if wasCurrent {
			m.relayout()
			return m, nil
		}
		return m.reopenProviderPickerKeeping(name)
	}
	w.err = ""
	var cmd tea.Cmd
	w.input, cmd = w.input.Update(msg)
	return m, cmd
}

func (m Model) openProviderActionPicker(name string) (tea.Model, tea.Cmd) {
	spec, ok := provider.LookupProviderSpec(name)
	if !ok || spec.DecisionOnly {
		return m, nil
	}
	current := m.live != nil && m.live.ProviderName == spec.Name
	rows := []pickItem{{Title: "Use this provider", Value: "use"}}
	if len(spec.EnvVars) > 0 {
		rows = append(rows, pickItem{Title: "Replace API key…", Value: "replace"})
	}
	rows = append(rows, pickItem{Title: "Edit base URL…", Value: "url"})
	selected := 0
	if current {
		rows[0].Title = "Keep current provider"
		selected = 1
	}
	m.menu.openPickerDrill(rows, "", "provider-action")
	m.menu.pickProvider = spec.Name
	m.menu.selected = selected
	m.menu.pickHint = "↑↓ select · Enter confirm"
	m.relayout()
	return m, nil
}

func (m Model) reopenProviderPickerKeeping(name string) (tea.Model, tea.Cmd) {
	next, cmd := m.openProviderPicker()
	if nm, ok := next.(Model); ok {
		for i, it := range nm.menu.pick {
			if !it.Heading && it.Value == name {
				nm.menu.selected = i
				break
			}
		}
		nm.relayout()
		return nm, cmd
	}
	return next, cmd
}

func (w *providerKeyWizard) view() string {
	var b strings.Builder
	if w.baseURL {
		fmt.Fprintf(&b, "\n  Base URL · %s\n\n", w.provider)
		b.WriteString("  HTTPS URL (HTTP allowed for localhost); leave empty to use the environment or provider default.\n\n")
		b.WriteString("  " + w.input.View() + "\n\n")
		if w.err != "" {
			b.WriteString("  " + w.err + "\n\n")
		}
		b.WriteString("  Enter save · Esc cancel")
		return b.String()
	}
	b.WriteString("\n  API key · operator only\n\n")
	fmt.Fprintf(&b, "  Provider: %s\n", w.provider)
	if len(w.envVars) > 0 {
		fmt.Fprintf(&b, "  Environment fallback: %s\n", strings.Join(w.envVars, " / "))
	}
	b.WriteString("  Input is masked and stored in the encrypted named-credential file, never in config.toml or conversation history.\n\n")
	b.WriteString("  " + w.input.View() + "\n\n")
	if w.err != "" {
		b.WriteString("  " + w.err + "\n\n")
	}
	b.WriteString("  Enter save · ↓ edit base URL · Esc cancel")
	return b.String()
}
