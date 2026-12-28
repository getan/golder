package run

import (
	"context"
	"testing"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
)

func TestSetupEnvPreloadsSavedNamedCredentialsForNonCurrentProviders(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	if err := provider.SaveCredential(provider.CredentialFilePath(), "golder-gateway-default", "saved-gateway-key"); err != nil {
		t.Fatal(err)
	}
	if err := config.SetProviderProfile(provider.GolderGatewayProvider, config.ProviderProfile{Credential: "golder-gateway-default"}, false); err != nil {
		t.Fatal(err)
	}

	env, err := SetupEnv("gpt-fixture", "", "", "openai", "current-openai-key", true, true, "", nil, false, NewToolPolicy(nil, nil))
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	if got := env.Credentials.GetAPIKey(context.Background(), provider.GolderGatewayProvider); got != "saved-gateway-key" {
		t.Fatalf("golder-gateway key = %q, want saved named credential", got)
	}
	if st := env.Credentials.Status(provider.GolderGatewayProvider); !st.Named || st.NamedRef != "golder-gateway-default" {
		t.Fatalf("golder-gateway status = %+v", st)
	}
	if st := env.Credentials.Status("openai"); !st.Override {
		t.Fatalf("current provider override missing: %+v", st)
	}

	// A managed worker with NoAmbientCredentials must not receive unrelated
	// saved provider credentials.
	worker, err := SetupEnv("gpt-fixture", "", "", "openai", "current-openai-key", true, true, "", nil, false, NewToolPolicy(nil, nil), SetupOptions{NoAmbientCredentials: true})
	if err != nil {
		t.Fatalf("SetupEnv worker: %v", err)
	}
	if st := worker.Credentials.Status(provider.GolderGatewayProvider); st.Named {
		t.Fatalf("worker preloaded unrelated saved credential: %+v", st)
	}
}

func TestSetupEnvNamedLaunchCredentialKeepsNamedSource(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_GATEWAY_API_KEY", "")
	if err := provider.SaveCredential(provider.CredentialFilePath(), "golder-gateway-default", "saved-gateway-key"); err != nil {
		t.Fatal(err)
	}
	if err := config.SetProviderProfile(provider.GolderGatewayProvider, config.ProviderProfile{Credential: "golder-gateway-default"}, false); err != nil {
		t.Fatal(err)
	}
	env, err := SetupEnv("deepseek-v4.1-flash", "", "", provider.GolderGatewayProvider, "saved-gateway-key", true, true, "", nil, false, NewToolPolicy(nil, nil), SetupOptions{LaunchCredentialNamed: true})
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	st := env.Credentials.Status(provider.GolderGatewayProvider)
	if !st.Named || st.Override || st.Source() != "named credential" {
		t.Fatalf("named launch status = %+v (source=%q)", st, st.Source())
	}
	if got := env.Credentials.GetAPIKey(context.Background(), provider.GolderGatewayProvider); got != "saved-gateway-key" {
		t.Fatalf("key = %q", got)
	}
}
