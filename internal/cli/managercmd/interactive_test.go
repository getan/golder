package managercmd

import (
	"testing"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/provider"
)

func TestManagerLaunchInheritsGolderDefaults(t *testing.T) {
	got := managerLaunchValues(interactiveConfig{}, config.FileConfig{})
	if got.Model != launchcfg.DefaultModel || got.Provider != launchcfg.DefaultProvider {
		t.Fatalf("fallback model/provider = %q/%q", got.Model, got.Provider)
	}
	global := config.FileConfig{
		Provider: "opencode-go", Model: "legacy-model", ThinkingLevel: "low",
		ModelDefaults: map[string]string{"opencode-go": "saved-model"},
		ProviderProfiles: map[string]config.ProviderProfile{
			"opencode-go": {BaseURL: "https://gateway.invalid/v1", Protocol: "openai", ProtocolModel: "saved-model", Credential: "shared-profile"},
		},
	}
	got = managerLaunchValues(interactiveConfig{}, global)
	if got.Provider != "opencode-go" || got.Model != "saved-model" || got.ThinkingLevel != "low" ||
		got.BaseURL != "https://gateway.invalid/v1" || got.Protocol != "openai" || got.CredentialRef != "shared-profile" {
		t.Fatal("Manager did not inherit the active provider's saved profile")
	}
	got = managerLaunchValues(interactiveConfig{Model: "other-model", Thinking: "high"}, global)
	if got.Provider != "opencode-go" || got.Model != "other-model" || got.ThinkingLevel != "high" || got.Protocol != "" || got.CredentialRef != "shared-profile" {
		t.Fatal("Manager model override did not preserve the provider or drop the old model's protocol")
	}
}

func TestManagerLaunchProviderOverrideDoesNotReuseForeignConnection(t *testing.T) {
	global := config.FileConfig{Provider: "openai", Model: "openai-model", BaseURL: "https://foreign.invalid/v1", Protocol: "openai", Credential: "foreign-profile"}
	want, ok := provider.LookupProviderSpec("anthropic")
	if !ok {
		t.Fatal("missing anthropic provider spec")
	}
	got := managerLaunchValues(interactiveConfig{Provider: "anthropic"}, global)
	if got.Provider != want.Name || got.Model != want.DefaultModel || got.BaseURL != "" || got.Protocol != "" || got.CredentialRef != "" {
		t.Fatal("Manager provider override inherited another provider's connection")
	}
	global.ProviderProfiles = map[string]config.ProviderProfile{
		"anthropic": {BaseURL: "https://anthropic.invalid/v1", Credential: "manager-profile"},
	}
	got = managerLaunchValues(interactiveConfig{Provider: "anthropic"}, global)
	if got.BaseURL != "https://anthropic.invalid/v1" || got.CredentialRef != "manager-profile" {
		t.Fatal("Manager provider override did not use its own saved profile")
	}
}
