package prompts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runtime"
)

func TestProxyCommandPersistsSelection(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, &cli.LiveConfig{}, nil)
	for _, command := range []string{"/proxy url http://127.0.0.1:7897", "/proxy browser on", "/proxy openai on", "/proxy opencode off"} {
		out, err := reg.ResolveOutcome(command)
		if err != nil || !strings.Contains(out.Message, "Saved") {
			t.Fatalf("%s: %v %s", command, err, out.Message)
		}
	}
	cfg, err := config.LoadProxyConfig()
	if err != nil || cfg.URL != "http://127.0.0.1:7897" || !cfg.Browser ||
		!slices.Contains(cfg.Providers, "openai") || slices.Contains(cfg.Providers, "opencode-zen") {
		t.Fatalf("saved selection incorrect: %v", err)
	}
	info, err := os.Stat(config.ProxyConfigPath())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("proxy file must have private permissions")
	}
	before, _ := os.ReadFile(config.ProxyConfigPath())
	for _, command := range []string{"/proxy openai maybe", "/proxy browser maybe", "/proxy unknown on", "/proxy url invalid"} {
		reg.ResolveOutcome(command)
		after, _ := os.ReadFile(config.ProxyConfigPath())
		if string(before) != string(after) {
			t.Errorf("invalid command changed settings: %s", command)
		}
	}
	out, _ := reg.ResolveOutcome("/proxy")
	if !strings.Contains(out.Message, "[x] browser") || !strings.Contains(out.Message, "[x] openai") || !strings.Contains(out.Message, "[ ] deepseek") {
		t.Fatal("listing does not reflect saved selections")
	}
}

func TestProxyAddressAndBrowserPreserveLegacyProviderSelection(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, &cli.LiveConfig{}, nil)
	for _, command := range []string{"/proxy browser on", "/proxy url http://127.0.0.1:7897"} {
		out, err := reg.ResolveOutcome(command)
		if err != nil || !strings.Contains(out.Message, "Saved") {
			t.Fatalf("%s: %v %s", command, err, out.Message)
		}
	}
	raw, err := config.LoadProxyConfig()
	if err != nil || !raw.Browser || raw.URL != "http://127.0.0.1:7897" || raw.Providers != nil {
		t.Fatalf("address/browser changed provider selection: cfg=%+v err=%v", raw, err)
	}
	settings, err := provider.ProxySettings()
	if err != nil || len(settings.Providers) == 0 {
		t.Fatalf("legacy ForceProxy defaults were not retained: cfg=%+v err=%v", settings, err)
	}
}

func TestProxyWebRouteStatesAndIndependentPersistence(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, &cli.LiveConfig{}, nil)
	status := func(want string) {
		t.Helper()
		out, err := reg.ResolveOutcome("/proxy")
		if err != nil || !strings.Contains(out.Message, want) {
			t.Fatalf("status missing %q: %q, %v", want, out.Message, err)
		}
	}
	status("webfetch / websearch (environment")
	for _, tc := range []struct {
		command, want string
		state         *bool
	}{
		{"/proxy web on", "[x] webfetch / websearch (proxy selected", new(true)},
		{"/proxy web off", "[ ] webfetch / websearch (direct)", new(false)},
		{"/proxy web env", "[ ] webfetch / websearch (environment", nil},
	} {
		out, err := reg.ResolveOutcome(tc.command)
		if err != nil || !strings.Contains(out.Message, "Saved") {
			t.Fatalf("%s = %q, %v", tc.command, out.Message, err)
		}
		cfg, err := config.LoadProxyConfig()
		if err != nil || cfg.Providers != nil || cfg.Browser || (cfg.Web == nil) != (tc.state == nil) || (cfg.Web != nil && *cfg.Web != *tc.state) {
			t.Fatalf("%s altered another route or lost its state: %+v, %v", tc.command, cfg, err)
		}
		status(tc.want)
	}
	raw, err := os.ReadFile(config.ProxyConfigPath())
	if err != nil || strings.Contains(string(raw), "web =") {
		t.Fatalf("environment mode must omit web in TOML: %q, %v", raw, err)
	}
	before := string(raw)
	reg.ResolveOutcome("/proxy web maybe")
	raw, _ = os.ReadFile(config.ProxyConfigPath())
	if string(raw) != before {
		t.Fatal("invalid web command changed proxy settings")
	}
	for _, command := range []string{"/proxy url http://127.0.0.1:7897", "/proxy browser on", "/proxy openai on", "/proxy web off", "/proxy url http://127.0.0.1:7898"} {
		out, err := reg.ResolveOutcome(command)
		if err != nil || !strings.Contains(out.Message, "Saved") {
			t.Fatalf("%s = %q, %v", command, out.Message, err)
		}
	}
	cfg, err := config.LoadProxyConfig()
	if err != nil || cfg.Web == nil || *cfg.Web || !cfg.Browser || !slices.Contains(cfg.Providers, "openai") || cfg.URL != "http://127.0.0.1:7898" {
		t.Fatalf("routes changed one another: %+v, %v", cfg, err)
	}
}

func TestProxyStatusNeverDisplaysProxyCredentialsOrPath(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "http://user:private-password@127.0.0.1:7897/private-token")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, &cli.LiveConfig{}, nil)
	for _, command := range []string{"/proxy", "/proxy web on", "/proxy", "/proxy url http://user:private-password@127.0.0.1:7897", "/proxy url http://127.0.0.1:7897/private-token"} {
		out, err := reg.ResolveOutcome(command)
		if err != nil || strings.Contains(out.Message, "private-password") || strings.Contains(out.Message, "private-token") || strings.Contains(out.Message, "user:") {
			t.Fatalf("%s exposed proxy credentials: %q, %v", command, out.Message, err)
		}
	}
}

func TestProviderSwitchUsesEnvironmentRelayForModelsAndCache(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")
	// The provider switch resolves a wire for openai; without this the
	// background probe would ask the relay for /responses as well, racing the
	// model-list request the test is counting.
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	var requests atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("incorrect relay model request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"relay-only-model"}]}`))
	}))
	defer relay.Close()
	t.Setenv("OPENAI_BASE_URL", relay.URL+"/v1")
	live := &cli.LiveConfig{ProviderName: "deepseek", BaseURL: "https://previous.invalid"}
	reg := runtime.NewSlashRegistry()
	creds := provider.NewCredentialStore(nil)
	RegisterLiveCommands(reg, live, creds)
	reg.ResolveOutcome("/provider openai")
	ids, err := EnsureModelCatalog(live, creds)
	if err != nil || len(ids) != 1 || ids[0] != "relay-only-model" || requests.Load() != 1 {
		t.Fatalf("relay discovery failed: ids=%v err=%v requests=%d", ids, err, requests.Load())
	}
	key := provider.ModelCatalogCacheKey("openai", relay.URL+"/v1")
	if cached, fresh := provider.CachedModelCatalog(key); !fresh || len(cached) != 1 {
		t.Fatal("catalog not cached under relay endpoint")
	}
	list, _ := reg.ResolveOutcome("/provider")
	for _, want := range []string{"OPENAI_BASE_URL", relay.URL + "/v1", "[OPENAI_BASE_URL]", "direct"} {
		if !strings.Contains(list.Message, want) {
			t.Errorf("provider listing missing %q", want)
		}
	}
	// Changing endpoint must not reuse the previous relay's session cache.
	t.Setenv("OPENAI_BASE_URL", "https://different.invalid/v1")
	if ids := CachedModelCatalog(live); len(ids) != 0 {
		t.Fatalf("stale endpoint catalog reused: %v", ids)
	}
}
