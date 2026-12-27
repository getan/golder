package prompts

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
)

func TestSaveProviderCredentialPersistsNamedCredentialAndUpdatesStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOLDER_HOME", home)
	configPath := filepath.Join(home, "config.toml")
	if err := os.WriteFile(configPath, []byte("provider = \"golder-gateway\"\nmodel = \"deepseek-v4.1-flash\"\napi_key = \"legacy-plain\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	creds := provider.NewCredentialStore(nil)
	const key = "fixture-gateway-key"
	name, err := SaveProviderCredential(provider.GolderGatewayProvider, key, creds)
	if err != nil || name != "golder-gateway-default" {
		t.Fatalf("name=%q err=%v", name, err)
	}
	if got := creds.GetAPIKey(context.Background(), provider.GolderGatewayProvider); got != key {
		t.Fatalf("live credential = %q, want saved key", got)
	}
	if stored, err := provider.ResolveCredentialReference(provider.CredentialFilePath(), name); err != nil || stored != key {
		t.Fatalf("stored credential = %q, %v", stored, err)
	}
	cfg, err := config.LoadFileConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "golder-gateway" || cfg.Model != "deepseek-v4.1-flash" || cfg.APIKey != "" ||
		cfg.ProviderProfiles["golder-gateway"].Credential != name {
		t.Fatalf("config = %+v", cfg)
	}
	if _, err := SaveProviderCredential(provider.GolderGatewayProvider, "  ", creds); err == nil {
		t.Fatal("empty key was accepted")
	}
}
