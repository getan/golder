package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/cli/config"
)

// resetClientCache clears the per-route client cache so a test can assert on
// cache identity without cross-test pollution.
func resetClientCache() {
	clientCacheMu.Lock()
	clear(clientCache)
	clientCacheMu.Unlock()
}

// TestProviderTransportsBoundTheHeaderWait: the SSE body guard only starts once
// response headers exist, so a server that accepts the request and then never
// answers is a gap the transport itself has to close. Both the shared transport
// and commandcode's tuned clone must carry the first-token budget.
func TestProviderTransportsBoundTheHeaderWait(t *testing.T) {
	want := firstContentTimeout(context.Background())
	if got := directTransport.ResponseHeaderTimeout; got != want {
		t.Errorf("direct transport header timeout = %s, want %s", got, want)
	}
	if got := transportForProvider("commandcode").ResponseHeaderTimeout; got != want {
		t.Errorf("commandcode transport header timeout = %s, want %s", got, want)
	}
}

// A large compaction summary may legitimately wait longer for response headers
// than an ordinary turn. The request-level budget clones the cached route
// client's transport for that one request, leaving the shared transport (and
// every other request using it) untouched.
func TestClientForStreamAppliesRequestHeaderBudget(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	resetClientCache()

	base := clientForURL("openai", "https://relay.example/v1")
	baseTr, ok := base.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("base transport = %T, want *http.Transport", base.Transport)
	}
	before := baseTr.ResponseHeaderTimeout
	want := 7 * time.Minute
	ctx := withStreamTimeouts(context.Background(), StreamTimeouts{FirstContent: want})
	got := clientForStream(ctx, "openai", "https://relay.example/v1")
	if got == base {
		t.Fatal("request-level header budget reused the shared client unchanged")
	}
	tr, ok := got.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("request transport = %T, want *http.Transport", got.Transport)
	}
	if tr.ResponseHeaderTimeout != want {
		t.Errorf("request header timeout = %s, want %s", tr.ResponseHeaderTimeout, want)
	}
	if tr == baseTr {
		t.Fatal("request header budget mutated the cached transport instead of cloning it")
	}
	if baseTr.ResponseHeaderTimeout != before {
		t.Errorf("shared transport header timeout changed from %s to %s", before, baseTr.ResponseHeaderTimeout)
	}
	if plain := clientForStream(context.Background(), "openai", "https://relay.example/v1"); plain != base {
		t.Error("a request without an override rebuilt the shared client")
	}
}

// One client is reused per resolved route so consecutive requests share a
// transport and its connection pool; distinct routes stay isolated.
func TestClientForURLReusesClientsPerRoute(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	if err := config.SaveProxyConfig(config.ProxyConfig{URL: "http://127.0.0.1:7897", Providers: []string{"openai"}}); err != nil {
		t.Fatal(err)
	}
	resetClientCache()

	proxied := clientForURL("openai", "https://relay.example/v1")
	if again := clientForURL("openai", "https://relay.example/v1"); again != proxied {
		t.Error("same proxy route built a second client")
	}
	if otherTarget := clientForURL("openai", "https://other.example/v1"); otherTarget != proxied {
		t.Error("same proxy address should share its route client regardless of target host")
	}
	direct := clientForURL("anthropic", "https://relay.example/v1")
	if direct == proxied {
		t.Error("direct route reused the proxy client")
	}
	if again := clientForURL("anthropic", "https://relay.example/v1"); again != direct {
		t.Error("direct route built a second client")
	}
}

func TestProxySelectionRoutesDiscoveryAndAllChatProtocols(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	paths := make(chan string, 10)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() || r.URL.Host != "relay.invalid" {
			t.Error("expected forward-proxy request to relay.invalid")
		}
		paths <- r.URL.Path
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"relay-model"}]}`))
		} else {
			// A terminal response suffices to verify routing without a live LLM.
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer proxy.Close()
	if err := config.SaveProxyConfig(config.ProxyConfig{URL: proxy.URL, Providers: []string{"openai", "anthropic"}}); err != nil {
		t.Fatal(err)
	}
	base := "http://relay.invalid/v1"
	ids, err := FetchProviderModels(context.Background(), "openai", base, "openai", "test-key")
	if err != nil || len(ids) != 1 || ids[0] != "relay-model" {
		t.Fatalf("discovery: ids=%v err=%v", ids, err)
	}
	if got := <-paths; got != "/v1/models" {
		t.Fatalf("model path = %q", got)
	}
	for _, tc := range []struct {
		driver Provider
		path   string
	}{
		{NewOpenAICompatibleProvider(base, nil), "/v1/chat/completions"},
		{NewOpenAIResponsesProvider("openai", base, nil), "/v1/responses"},
		{NewAnthropicProvider(base, nil), "/v1/messages"},
	} {
		stream, err := tc.driver.StreamCompletion(context.Background(), CompletionRequest{
			Model: "test-model", Config: StreamConfig{APIKey: "test-key"},
		})
		if err != nil && !strings.Contains(err.Error(), "400") {
			t.Fatal(err)
		}
		if stream != nil {
			for range stream.Events() {
			}
		}
		select {
		case got := <-paths:
			if got != tc.path {
				t.Errorf("path = %q, want %q", got, tc.path)
			}
		default:
			t.Errorf("%s did not reach the selected proxy", tc.path)
		}
	}
}

func TestProxyOffBypassesEnvironmentAndLegacyDefaults(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	if err := config.SaveProxyConfig(config.ProxyConfig{Providers: []string{}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"openai", "deepseek", "opencode-go"} {
		if NeedsProxy(name, "https://opencode.ai/zen/go/v1") {
			t.Errorf("%s unexpectedly selected", name)
		}
		tr := clientForURL(name, "https://relay.example/v1").Transport.(*http.Transport)
		if tr.Proxy != nil {
			t.Error("unselected provider inherited environment proxy")
		}
	}
}

func TestSelectedProxyWithoutAddressFailsClearly(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	if err := config.SaveProxyConfig(config.ProxyConfig{Providers: []string{"openai"}}); err != nil {
		t.Fatal(err)
	}
	_, err := FetchProviderModels(context.Background(), "openai", "http://relay.invalid/v1", "openai", "")
	if err == nil || !strings.Contains(err.Error(), "no address configured") {
		t.Fatalf("expected actionable proxy error, got %v", err)
	}
}

func TestProxyURLPrecedenceAndDisplay(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	if err := config.SaveProxyConfig(config.ProxyConfig{URL: "http://localhost:8080"}); err != nil {
		t.Fatal(err)
	}
	if ProxyURL() != "http://localhost:8080" {
		t.Fatal("saved address not used")
	}
	t.Setenv("GOLDER_PROXY", "http://localhost:7897")
	if ProxyURL() != "http://localhost:7897" {
		t.Fatal("environment address should win")
	}
	if got := DisplayURL("https://user:password@example.test/v1?key=secret#secret"); got != "https://example.test/v1" {
		t.Fatal("URL display did not remove sensitive components")
	}
}

func TestBrowserProxyServerIsExplicitAndCredentialFree(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	if err := config.SaveProxyConfig(config.ProxyConfig{
		URL: "socks5h://127.0.0.1:7897", Browser: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := BrowserProxyServer(); err != nil || got != "socks5://127.0.0.1:7897" {
		t.Fatalf("BrowserProxyServer = %q, %v", got, err)
	}
	if got := BrowserProxyStatus(); got != "proxy on next launch" {
		t.Fatalf("BrowserProxyStatus = %q", got)
	}

	t.Setenv("GOLDER_PROXY", "http://user:secret@127.0.0.1:7897")
	if got, err := BrowserProxyServer(); err == nil || got != "" || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("authenticated browser proxy = %q, %v", got, err)
	}

	t.Setenv("GOLDER_PROXY", "")
	if err := config.SaveProxyConfig(config.ProxyConfig{URL: "http://127.0.0.1:7897"}); err != nil {
		t.Fatal(err)
	}
	if got, err := BrowserProxyServer(); err != nil || got != "" {
		t.Fatalf("disabled browser proxy = %q, %v", got, err)
	}
}

func TestSpecialProvidersKeepRoutingIdentityAndBaseURLEnv(t *testing.T) {
	params := map[string]string{
		"AZURE_OPENAI_API_KEY": "test-key", "AWS_BEARER_TOKEN_BEDROCK": "test-key",
		"GOOGLE_CLOUD_API_KEY": "test-key", "GOOGLE_CLOUD_PROJECT": "test-project",
		"GOOGLE_CLOUD_LOCATION": "us-central1", "CLOUDFLARE_API_KEY": "test-key",
		"CLOUDFLARE_ACCOUNT_ID": "test-account", "CLOUDFLARE_GATEWAY_ID": "test-gateway",
	}
	// Iterate whatever the registry ships as special-auth, rather than a list
	// typed here: the property under test is "a special provider keeps its
	// routing identity and honors its <PROVIDER>_BASE_URL", and that holds for
	// each entry the registry has, present and future.
	var names []string
	for _, spec := range ProviderSpecs() {
		if IsSpecialAuthProvider(spec) {
			names = append(names, spec.Name)
		}
	}
	if len(names) == 0 {
		t.Fatal("registry ships no special-auth provider; the loop below would test nothing")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			spec, _ := LookupProviderSpec(name)
			envName := config.GenericBaseURLEnvVar(name)
			p, _, err := ResolveNamedProvider(name, "test-model", "", "", func(key string) string {
				if key == envName {
					return "https://relay.example/v1"
				}
				return params[key]
			})
			if err != nil {
				t.Fatal(err)
			}
			p = UnwrapProvider(p)
			if p.Name() != name {
				t.Fatalf("routing identity = %q, want %q", p.Name(), name)
			}
			var base string
			switch d := p.(type) {
			case *openAICompatDriver:
				base = d.baseURL
			case *anthropicCompatDriver:
				base = d.baseURL
			}
			if !strings.HasPrefix(base, "https://relay.example/v1") || !IsSpecialAuthProvider(spec) {
				t.Fatal("special provider ignored BASE_URL environment override")
			}
		})
	}
}
