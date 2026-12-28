// Package launchcfg owns the provider-facing part of launch configuration that
// every Golder front-end shares. It deliberately stops before run assembly: the
// CLI, TUI and GUI may build different views, but they must agree on flag/file
// precedence and on where a credential came from.
package launchcfg

import (
	"fmt"
	"os"
	"strings"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
)

const (
	DefaultProvider = "opencode-go"
	DefaultModel    = "deepseek-v4.1-flash"
)

// Values is the provider-facing launch state after defaults but before the
// config file is overlaid. APIKey is secret and must never be formatted or
// logged; the other fields are ordinary settings.
type Values struct {
	Model         string
	Provider      string
	BaseURL       string
	Protocol      string
	APIKey        string
	CredentialRef string
	ThinkingLevel string
}

// Changed reports whether a command-line flag was explicitly supplied. A nil
// function means no flag was supplied, which is what a settings-only GUI uses.
type Changed func(name string) bool

// ResolveModel canonicalizes a model and uses the selected provider's default
// when a provider was explicitly selected without a model.
func ResolveModel(model, name string, useProviderDefault bool) string {
	if useProviderDefault {
		if spec, ok := provider.LookupProviderSpec(name); ok && spec.DefaultModel != "" {
			model = spec.DefaultModel
		}
	}
	return provider.CanonicalizeModel(model)
}

// StartupThinkingLevel leaves the environment layer to the runtime resolver.
// A caller's explicit override wins; otherwise prefer saved per-model effort.
func StartupThinkingLevel(level, providerName, model string, explicit bool) string {
	if explicit {
		return level
	}
	if os.Getenv("GOLDER_THINKING_LEVEL") != "" {
		return ""
	}
	if saved, err := config.DefaultThinkingLevelFor(providerName, model); err == nil && saved != "" {
		return saved
	}
	return level
}

// CanonicalProviderName resolves aliases before looking up saved settings.
func CanonicalProviderName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if spec, ok := provider.LookupProviderSpec(name); ok {
		return spec.Name
	}
	return name
}

// SavedProviderProfile looks up a provider's saved settings. A protocol
// previously pinned to a different default no longer applies.
func SavedProviderProfile(cfg config.FileConfig, name string) (config.ProviderProfile, bool) {
	name = CanonicalProviderName(name)
	profile, ok := cfg.ProviderProfiles[name]
	model := cfg.ModelDefaults[name]
	if !ok {
		for alias, entry := range cfg.ProviderProfiles {
			if CanonicalProviderName(alias) == name {
				profile, ok = entry, true
				if model == "" {
					model = cfg.ModelDefaults[alias]
				}
				break
			}
		}
	}
	if model != "" && model != profile.ProtocolModel {
		profile.Protocol = ""
	}
	return profile, ok
}

// LegacyProviderName identifies the owner of pre-profile connection settings.
func LegacyProviderName(cfg config.FileConfig) string {
	if name := CanonicalProviderName(cfg.Provider); name != "" {
		return name
	}
	name, _ := provider.InferProviderFromModel(cfg.Model)
	return name
}

// ProviderConnection returns the settings owned by name. The legacy literal
// key is returned separately and must not be displayed or copied to a profile.
func ProviderConnection(cfg config.FileConfig, name string) (config.ProviderProfile, string, bool) {
	name = CanonicalProviderName(name)
	if profile, ok := SavedProviderProfile(cfg, name); ok {
		return profile, "", true
	}
	if LegacyProviderName(cfg) == name {
		if cfg.BaseURL != "" || cfg.Credential != "" || cfg.Protocol != "" || cfg.APIKey != "" {
			return config.ProviderProfile{BaseURL: cfg.BaseURL, Credential: cfg.Credential, Protocol: cfg.Protocol, ProtocolModel: cfg.Model}, cfg.APIKey, true
		}
	}
	return config.ProviderProfile{}, "", false
}

// Overlay applies the shared CLI > config.toml > built-in precedence for the
// provider-facing fields. A literal api_key wins over a named reference for
// backward compatibility, but new writers should save only CredentialRef.
func Overlay(v Values, cfg config.FileConfig, changed Changed) Values {
	set := func(name string) bool { return changed != nil && changed(name) }
	if cfg.Provider != "" && !set("provider") {
		v.Provider = cfg.Provider
	}
	if len(cfg.ProviderProfiles) > 0 {
		name := CanonicalProviderName(v.Provider)
		profile, key, _ := ProviderConnection(cfg, name)
		if name != "" {
			if model := cfg.ModelDefaults[name]; model != "" {
				cfg.Model = model
			} else if name != CanonicalProviderName(cfg.Provider) {
				cfg.Model = ""
				if spec, ok := provider.LookupProviderSpec(name); ok {
					cfg.Model = spec.DefaultModel
				}
			}
		}
		model := v.Model
		if cfg.Model != "" && !set("model") {
			model = cfg.Model
		}
		cfg.BaseURL, cfg.Credential, cfg.APIKey = profile.BaseURL, profile.Credential, key
		cfg.Protocol = profile.ProtocolFor(provider.CanonicalizeModel(model))
	}
	if cfg.Model != "" && !set("model") {
		v.Model = cfg.Model
	}
	if cfg.BaseURL != "" && !set("base-url") {
		v.BaseURL = cfg.BaseURL
	}
	if cfg.Protocol != "" && !set("protocol") {
		v.Protocol = cfg.Protocol
	}
	if cfg.APIKey != "" && !set("api-key") {
		v.APIKey = cfg.APIKey
		v.CredentialRef = ""
	} else if cfg.Credential != "" && !set("api-key") {
		v.CredentialRef = cfg.Credential
	}
	if cfg.ThinkingLevel != "" && !set("thinking-level") {
		v.ThinkingLevel = cfg.ThinkingLevel
	}
	return v
}

// ApplySavedNamedCredentials loads every saved provider profile's named
// credential into creds as the named layer. This lets provider listings,
// pickers, and switches see keys saved in earlier sessions even when that
// provider is not the launch provider. Unresolvable references are skipped so
// environment/config fallback still works. The active provider's launch
// credential should be applied afterward so explicit/current precedence wins.
func ApplySavedNamedCredentials(creds *provider.CredentialStore, cfg config.FileConfig) {
	if creds == nil {
		return
	}
	path := provider.CredentialFilePath()
	for _, spec := range provider.ProviderSpecs() {
		profile, saved := SavedProviderProfile(cfg, spec.Name)
		if !saved || strings.TrimSpace(profile.Credential) == "" {
			continue
		}
		key, err := provider.ResolveCredentialReference(path, profile.Credential)
		if err != nil || strings.TrimSpace(key) == "" {
			continue
		}
		creds.SetNamedCredential(spec.Name, profile.Credential, key)
	}
}

// CredentialSource is safe display metadata. It never contains the credential.
type CredentialSource string

const (
	CredentialMissing     CredentialSource = "missing"
	CredentialExplicit    CredentialSource = "explicit"
	CredentialNamed       CredentialSource = "named"
	CredentialEnvironment CredentialSource = "environment"
)

// CredentialStatus tells a UI whether authentication is available and where it
// came from, without revealing a value.
type CredentialStatus struct {
	Available bool
	Source    CredentialSource
	// Name is the named-credential reference when Source is named.
	Name string
	// EnvVar is the inherited environment variable when Source is environment.
	EnvVar string
}

// CredentialResult is the launch-time credential resolution. A value is returned
// only for an explicit value or a successfully loaded named reference; ambient
// environment credentials stay ambient and are read by CredentialStore.
type CredentialResult struct {
	apiKey   string
	Status   CredentialStatus
	Warnings []string
}

// ResolvedValue returns the launch-only secret for passing into the provider
// store. Callers must not display or persist it.
func (r CredentialResult) ResolvedValue() string { return r.apiKey }

// ResolveCredential applies the shared static credential precedence:
// explicit/config api_key > named credential > inherited provider environment.
// A broken named reference warns and falls through to the environment, matching
// the CLI's historical behavior.
func ResolveCredential(providerName, apiKey, credentialRef string) CredentialResult {
	if key := strings.TrimSpace(apiKey); key != "" {
		return CredentialResult{apiKey: key, Status: CredentialStatus{Available: true, Source: CredentialExplicit}}
	}

	var out CredentialResult
	name := strings.TrimSpace(credentialRef)
	if name != "" {
		path := provider.CredentialFilePath()
		if provider.CredentialFilePermissionsWarn(path) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s is readable by group/other; chmod 600 recommended", path))
		}
		key, err := provider.ResolveCredentialReference(path, name)
		if err == nil {
			out.apiKey = key
			out.Status = CredentialStatus{Available: true, Source: CredentialNamed, Name: name}
			return out
		}
		out.Warnings = append(out.Warnings, fmt.Sprintf("credential %q: %v", name, err))
	}

	if envVar, ok := provider.EnvCredentialVar(strings.TrimSpace(providerName)); ok {
		out.Status = CredentialStatus{Available: true, Source: CredentialEnvironment, EnvVar: envVar}
		return out
	}
	out.Status = CredentialStatus{Source: CredentialMissing, Name: name}
	return out
}
