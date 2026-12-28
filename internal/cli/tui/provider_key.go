package tui

import (
	"context"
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

// providerKeyWizard owns transient operator input for one provider connection:
// a masked API key and an optional base URL. Existing values are displayed
// (the key only as a prefix/suffix mask); nothing is sent to the model or saved
// until Enter confirms.
type providerKeyWizard struct {
	provider        string
	baseURL         bool
	envVars         []string
	switchAfterSave bool
	input           textinput.Model
	err             string

	existingKeyMask string
	keyDraft        string
	urlDraft        string
	urlInitial      string
	urlLoaded       bool
	currentURL      string
	urlSource       string
}

func maskProviderKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	r := []rune(key)
	switch {
	case len(r) <= 4:
		return strings.Repeat("•", len(r))
	case len(r) <= 8:
		return string(r[:1]) + strings.Repeat("•", len(r)-2) + string(r[len(r)-1:])
	default:
		return string(r[:4]) + "••••" + string(r[len(r)-4:])
	}
}

// existingProviderKey returns the effective credential for display masking.
// CLI/runtime overrides win, then config (legacy or named credential), then
// environment. It never logs or persists the returned value.
func (m Model) existingProviderKey(name string) string {
	if m.session != nil && m.session.creds != nil {
		status := m.session.creds.Status(name)
		if status.OAuth || status.Override || status.Named || status.Config {
			if key := strings.TrimSpace(m.session.creds.GetAPIKey(context.Background(), name)); key != "" {
				return key
			}
		}
	}
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err == nil {
		profile, legacyKey, _ := launchcfg.ProviderConnection(cfg, name)
		if key := strings.TrimSpace(legacyKey); key != "" {
			return key
		}
		if key := strings.TrimSpace(launchcfg.ResolveCredential(name, "", profile.Credential).ResolvedValue()); key != "" {
			return key
		}
	}
	if m.session != nil && m.session.creds != nil {
		if key := strings.TrimSpace(m.session.creds.GetAPIKey(context.Background(), name)); key != "" {
			return key
		}
	}
	return ""
}

func (w *providerKeyWizard) loadURLInfo(m Model, spec provider.ProviderSpec) {
	draft := ""
	cfg, err := config.LoadFileConfig(config.FileConfigPath())
	if err == nil {
		profile, _, _ := launchcfg.ProviderConnection(cfg, spec.Name)
		draft = strings.TrimSpace(profile.BaseURL)
	}
	if draft == "" && m.live != nil && m.live.ProviderName == spec.Name {
		draft = strings.TrimSpace(m.live.BaseURL)
	}
	if validateProviderBaseURL(draft) != nil {
		draft = ""
	}
	_, current, source, _ := prompts.ProviderEndpointParts(m.live, spec)
	if draft != "" {
		current, source = draft, "base URL override"
	}
	w.urlDraft, w.urlInitial = draft, draft
	w.currentURL, w.urlSource = current, source
	w.urlLoaded = true
}

func (w *providerKeyWizard) showURL(m Model, spec provider.ProviderSpec) {
	if !w.urlLoaded {
		w.loadURLInfo(m, spec)
	}
	w.baseURL = true
	w.err = ""
	w.input.Reset()
	w.input.EchoMode = textinput.EchoNormal
	w.input.SetValue(w.urlDraft)
	w.input.Focus()
}

func (w *providerKeyWizard) showKey() {
	w.baseURL = false
	w.err = ""
	w.input.Reset()
	w.input.EchoMode = textinput.EchoPassword
	w.input.SetValue(w.keyDraft)
	w.input.Focus()
}

func (m Model) newProviderWizard(name string, baseURL, switchAfterSave bool) (*providerKeyWizard, bool) {
	if m.session == nil {
		m.transcript.addSystem("No active session.")
		m.relayout()
		return nil, false
	}
	if m.session.creds == nil {
		m.session.creds = provider.NewCredentialStore(nil)
	}
	if m.running {
		message := "Finish the current run before changing an API key."
		if baseURL {
			message = "Finish the current run before changing a provider URL."
		}
		m.transcript.addSystem(message)
		m.relayout()
		return nil, false
	}
	spec, ok := provider.LookupProviderSpec(name)
	if !ok || spec.DecisionOnly {
		m.transcript.addSystem(fmt.Sprintf("provider: unknown provider %q", name))
		m.relayout()
		return nil, false
	}
	if !baseURL && len(spec.EnvVars) == 0 {
		m.transcript.addSystem(fmt.Sprintf("provider: %s needs no API key.", spec.Name))
		m.relayout()
		return nil, false
	}
	in := textinput.New()
	in.Prompt, in.CharLimit = "> ", 4096
	in.SetWidth(max(10, m.width-8))
	in.Focus()
	w := &providerKeyWizard{
		provider:        spec.Name,
		baseURL:         baseURL,
		envVars:         append([]string(nil), spec.EnvVars...),
		switchAfterSave: switchAfterSave,
		input:           in,
	}
	if len(spec.EnvVars) > 0 {
		if key := m.existingProviderKey(spec.Name); key != "" {
			w.existingKeyMask = maskProviderKey(key)
		}
	}
	if baseURL {
		w.input.EchoMode = textinput.EchoNormal
		w.loadURLInfo(m, spec)
		w.input.SetValue(w.urlDraft)
	} else {
		w.input.EchoMode = textinput.EchoPassword
	}
	return w, true
}

func (m Model) openProviderKeyWizard(name string, switchAfterSave bool) (tea.Model, tea.Cmd) {
	w, ok := m.newProviderWizard(name, false, switchAfterSave)
	if !ok {
		return m, nil
	}
	m.providerKey = w
	m.menu.close()
	return m, nil
}

func (m Model) openProviderURLWizard(name string, switchAfterSave bool) (tea.Model, tea.Cmd) {
	w, ok := m.newProviderWizard(name, true, switchAfterSave)
	if !ok {
		return m, nil
	}
	m.providerKey = w
	m.menu.close()
	return m, nil
}

func (m Model) openProviderEditWizard(name string) (tea.Model, tea.Cmd) {
	spec, ok := provider.LookupProviderSpec(name)
	if !ok || spec.DecisionOnly {
		return m, nil
	}
	if len(spec.EnvVars) == 0 {
		return m.openProviderURLWizard(spec.Name, false)
	}
	return m.openProviderKeyWizard(spec.Name, false)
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

func (m Model) saveProviderConnection(w *providerKeyWizard) (tea.Model, tea.Cmd) {
	if w.baseURL {
		w.urlDraft = w.input.Value()
	} else {
		w.keyDraft = w.input.Value()
	}
	key := strings.TrimSpace(w.keyDraft)
	urlValue := strings.TrimSpace(w.urlDraft)
	saveKey := key != ""
	if !saveKey && !w.baseURL && w.existingKeyMask == "" {
		w.err = "Enter an API key."
		return m, nil
	}
	if saveKey && strings.ContainsAny(key, "\r\n") {
		w.err = "API key must be a single line."
		return m, nil
	}
	saveURL := w.baseURL || (w.urlLoaded && urlValue != strings.TrimSpace(w.urlInitial))
	if saveURL {
		if err := validateProviderBaseURL(urlValue); err != nil {
			w.err = err.Error()
			return m, nil
		}
	}

	name := w.provider
	var messages []string
	if saveKey {
		if m.session == nil {
			w.err = "No active session."
			return m, nil
		}
		if m.session.creds == nil {
			m.session.creds = provider.NewCredentialStore(nil)
		}
		credentialName, err := prompts.SaveProviderCredential(name, key, m.session.creds)
		if err != nil {
			w.input.Reset()
			w.err = err.Error()
			return m, nil
		}
		messages = append(messages, fmt.Sprintf("API key saved for %s (named credential %q); applies to the next request and future sessions.", name, credentialName))
	}
	if saveURL {
		if err := m.saveProviderURL(name, urlValue); err != nil {
			if saveKey {
				w.keyDraft = ""
				w.existingKeyMask = maskProviderKey(key)
				w.err = "API key saved, but base URL failed: " + err.Error()
			} else {
				w.err = err.Error()
			}
			return m, nil
		}
		messages = append(messages, fmt.Sprintf("Base URL saved for %s; applies to the next request when selected.", name))
	}
	if len(messages) == 0 {
		messages = append(messages, fmt.Sprintf("No connection changes for %s.", name))
	}
	wasCurrent := m.live != nil && m.live.ProviderName == name
	switchAfterSave := w.switchAfterSave
	keyAvailable := saveKey || w.existingKeyMask != "" || (m.session != nil && prompts.CredentialAvailable(m.session.creds, name))
	w.input.Reset()
	m.providerKey = nil
	m.transcript.addSystem(strings.Join(messages, "\n"))
	if switchAfterSave && !wasCurrent && keyAvailable {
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

func (m Model) handleProviderKeyKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	w := m.providerKey
	if w == nil {
		return m, nil
	}
	switch msg.String() {
	case "esc", "ctrl+c":
		name := w.provider
		w.input.Reset()
		w.keyDraft = ""
		w.urlDraft = ""
		m.providerKey = nil
		return m.reopenProviderPickerKeeping(name)
	case "ctrl+v", "super+v":
		return m, tea.ReadClipboard
	case "down":
		if !w.baseURL {
			w.keyDraft = w.input.Value()
			if spec, ok := provider.LookupProviderSpec(w.provider); ok {
				w.showURL(m, spec)
			}
			return m, nil
		}
	case "up":
		if w.baseURL {
			w.urlDraft = w.input.Value()
			if len(w.envVars) == 0 {
				w.err = "This provider needs no API key."
				return m, nil
			}
			w.showKey()
			return m, nil
		}
	case "enter":
		return m.saveProviderConnection(w)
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
	editTitle := "Edit API key / URL…"
	if len(spec.EnvVars) == 0 {
		editTitle = "Edit base URL…"
	}
	rows := []pickItem{
		{Title: "Use this provider", Value: "use"},
		{Title: editTitle, Value: "edit"},
	}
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
		if w.currentURL != "" {
			if w.urlSource != "" {
				fmt.Fprintf(&b, "  Current: %s (%s)\n\n", w.currentURL, w.urlSource)
			} else {
				fmt.Fprintf(&b, "  Current: %s\n\n", w.currentURL)
			}
		}
		b.WriteString("  HTTPS URL (HTTP allowed for localhost); leave empty to use the environment or provider default.\n\n")
		b.WriteString("  " + w.input.View() + "\n\n")
		if w.err != "" {
			b.WriteString("  " + w.err + "\n\n")
		}
		if len(w.envVars) > 0 {
			b.WriteString("  ↑ edit API key · Enter save · Esc cancel")
		} else {
			b.WriteString("  Enter save · Esc cancel")
		}
		return b.String()
	}
	b.WriteString("\n  API key · operator only\n\n")
	fmt.Fprintf(&b, "  Provider: %s\n", w.provider)
	if len(w.envVars) > 0 {
		fmt.Fprintf(&b, "  Environment fallback: %s\n", strings.Join(w.envVars, " / "))
	}
	if w.existingKeyMask != "" {
		fmt.Fprintf(&b, "  Existing key: %s (leave blank to keep)\n", w.existingKeyMask)
	}
	b.WriteString("  Input is masked and stored in the encrypted named-credential file, never in config.toml or conversation history.\n\n")
	b.WriteString("  " + w.input.View() + "\n\n")
	if w.err != "" {
		b.WriteString("  " + w.err + "\n\n")
	}
	b.WriteString("  Enter save · ↓ edit base URL · Esc cancel")
	return b.String()
}
