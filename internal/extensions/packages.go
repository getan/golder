package extensions

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// PackageView is a first-party extension package Golder knows how to host but
// never installs, registers, enables or executes by discovery alone.
type PackageView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Type        string    `json:"type"`
	Description string    `json:"description"`
	Source      SourceRef `json:"source"`
	State       string    `json:"state"`
	Executable  string    `json:"executable,omitempty"`
	Version     string    `json:"version,omitempty"`
	Installed   bool      `json:"installed"`
	Configured  bool      `json:"configured"`
	Enabled     bool      `json:"enabled"`
	Trusted     bool      `json:"trusted"`
	LastError   string    `json:"last_error,omitempty"`
	NextAction  string    `json:"next_action"`
	Docs        string    `json:"docs"`
}

// PackageViews returns the market package catalog. Listing is data-only: it
// never downloads, installs, configures, enables or executes a plugin.
func (m *Manager) PackageViews() []PackageView {
	market, err := NewMarketService(m)
	if err != nil {
		return nil
	}
	sources := m.List()
	out := make([]PackageView, 0, len(market.catalog.Plugins))
	for _, plugin := range market.catalog.Plugins {
		registerMarketPackage(plugin)
		ref := SourceRef{Kind: "mcp", ID: plugin.ID}
		view := PackageView{
			ID: plugin.ID, Name: plugin.Name, Type: "MCP package",
			Description: plugin.Description, Source: ref, State: "not installed",
			Version: plugin.Version, Docs: plugin.DocsURL,
			NextAction: "Install and enable from the market.",
		}
		if plugin.UIProfile == "lark" {
			view.NextAction = "Configure Lark in the market wizard, then install and enable."
		}
		if installed, ok := InstalledManagedPackage(plugin.ID); ok {
			view.Installed = true
			view.State, view.Executable, view.Version = "installed · not configured", installed.Executable, installed.Version
			view.NextAction = "Install and enable this package."
		}
		for _, source := range sources {
			if source.Ref != ref {
				continue
			}
			view.Configured, view.State = true, source.State
			view.Enabled, view.Trusted, view.LastError = source.Enabled, source.Trust == "approved", source.LastError
			if source.Version != "" {
				view.Version = source.Version
			}
			view.NextAction = "Open the market details to manage this source."
			break
		}
		out = append(out, view)
	}
	return out
}

func packageExecutable(name string) string {
	file := name
	if runtime.GOOS == "windows" {
		file += ".exe"
	}
	if self, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(self), file)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	if path, err := exec.LookPath(file); err == nil {
		if absolute, err := filepath.Abs(path); err == nil {
			return absolute
		}
		return path
	}
	return ""
}
