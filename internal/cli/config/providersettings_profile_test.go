package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetProviderProfileWritesCredentialWithoutChangingDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOLDER_HOME", home)
	path := filepath.Join(home, "config.toml")
	original := "# keep me\nprovider = \"golder-gateway\"\nmodel = \"deepseek-v4.1-flash\"\nbase_url = \"https://legacy.example/v1\"\napi_key = \"legacy-secret\"\n\n[provider_profiles.openai]\ncredential = \"openai-default\"\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetProviderProfile("golder-gateway", ProviderProfile{
		BaseURL: "https://legacy.example/v1", Credential: "golder-gateway-default",
	}, true); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"# keep me", `provider = "golder-gateway"`, `model = "deepseek-v4.1-flash"`,
		"[provider_profiles.golder-gateway]", `credential = "golder-gateway-default"`,
		`base_url = "https://legacy.example/v1"`, "[provider_profiles.openai]", `credential = "openai-default"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("config missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "api_key") || strings.Contains(text, "legacy-secret") {
		t.Fatalf("legacy key survived profile migration:\n%s", text)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "golder-gateway" || cfg.Model != "deepseek-v4.1-flash" ||
		cfg.ProviderProfiles["golder-gateway"].Credential != "golder-gateway-default" ||
		cfg.ProviderProfiles["openai"].Credential != "openai-default" {
		t.Fatalf("loaded config = %+v", cfg)
	}
}
