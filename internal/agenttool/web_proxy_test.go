package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/config"
)

func TestWebToolsUseLiveProxyForEveryBackend(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	t.Setenv("NO_PROXY", "*") // Explicit web on must not inherit NO_PROXY.
	var mu sync.Mutex
	var hosts []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		mu.Unlock()
		if r.Method != http.MethodConnect {
			t.Errorf("expected HTTPS CONNECT, got %s", r.Method)
		}
		// A failing proxy must not cause a retry directly or through another backend.
		http.Error(w, "proxy-secret must not be reported", http.StatusBadGateway)
	}))
	defer proxy.Close()
	on := true
	address := strings.Replace(proxy.URL, "http://", "http://proxy-user:proxy-secret@", 1)
	if err := config.SaveProxyConfig(config.ProxyConfig{URL: address, Web: &on}); err != nil {
		t.Fatal(err)
	}
	fetch := &WebFetchTool{}
	result, err := fetch.Execute(context.Background(), "fetch", json.RawMessage(`{"url":"https://fetch.invalid/"}`), nil)
	if err != nil || !result.IsError || !strings.Contains(resultText(result), "web proxy request failed") || strings.Contains(resultText(result), "proxy-secret") {
		t.Fatalf("fetch result = %q, %v", resultText(result), err)
	}
	for _, tc := range []struct {
		name, key, host string
	}{
		{"tavily", "TAVILY_API_KEY", "api.tavily.com:443"},
		{"exa", "EXA_API_KEY", "api.exa.ai:443"},
		{"deepseek", "DEEPSEEK_API_KEY", "api.deepseek.com:443"},
		{"duckduckgo", "", "html.duckduckgo.com:443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewWebSearchTool(func(name string) string {
				if name == tc.key && tc.key != "" {
					return "search-secret"
				}
				return ""
			})
			result, err := tool.Execute(context.Background(), "search", json.RawMessage(`{"query":"test"}`), nil)
			text := resultText(result)
			if err != nil || !result.IsError || !strings.Contains(text, tc.name+" backend failed") || !strings.Contains(text, "web proxy request failed") {
				t.Fatalf("search result = %q, %v", text, err)
			}
			if strings.Contains(text, "proxy-secret") || strings.Contains(text, "search-secret") {
				t.Fatalf("secret in search error: %s", text)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"fetch.invalid:443", "api.tavily.com:443", "api.exa.ai:443", "api.deepseek.com:443", "html.duckduckgo.com:443"}
	if len(hosts) != len(want) {
		t.Fatalf("proxy requests = %v, want %v", hosts, want)
	}
	for i := range want {
		if hosts[i] != want[i] {
			t.Errorf("proxy request %d = %q, want %q", i, hosts[i], want[i])
		}
	}
}

func TestWebToolsProxyConfigurationErrorsAndInjectedClients(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	on := true
	for _, address := range []string{"", "bad://user:private-password@host"} {
		if err := config.SaveProxyConfig(config.ProxyConfig{URL: address, Web: &on}); err != nil {
			t.Fatal(err)
		}
		fetch, err := (&WebFetchTool{}).Execute(context.Background(), "fetch", json.RawMessage(`{"url":"https://fetch.invalid"}`), nil)
		if err != nil || !fetch.IsError || !strings.Contains(resultText(fetch), "/proxy url") || strings.Contains(resultText(fetch), "private-password") {
			t.Fatalf("fetch config error = %q, %v", resultText(fetch), err)
		}
		search, err := NewWebSearchTool(func(string) string { return "" }).Execute(context.Background(), "search", json.RawMessage(`{"query":"q"}`), nil)
		if err != nil || !search.IsError || !strings.Contains(resultText(search), "/proxy url") || strings.Contains(resultText(search), "private-password") {
			t.Fatalf("search config error = %q, %v", resultText(search), err)
		}
	}
	// A test-injected client remains authoritative even when the saved route is invalid.
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return makeResp(http.StatusOK, "application/json", `{"results":[]}`), nil
	})
	client := &http.Client{Transport: transport}
	fetch, err := (&WebFetchTool{Client: client}).Execute(context.Background(), "fetch", json.RawMessage(`{"url":"https://fetch.invalid"}`), nil)
	if err != nil || fetch.IsError {
		t.Fatalf("injected fetch client was overridden: %q, %v", resultText(fetch), err)
	}
	search := NewWebSearchTool(func(name string) string {
		if name == "TAVILY_API_KEY" {
			return "key"
		}
		return ""
	})
	search.Client = client
	result, err := search.Execute(context.Background(), "search", json.RawMessage(`{"query":"q"}`), nil)
	if err != nil || result.IsError || client.CheckRedirect != nil {
		t.Fatalf("injected search client was overridden: %q, %v", resultText(result), err)
	}
}

func TestWebSearchDoesNotExposeKeysOrForwardThemOnRedirect(t *testing.T) {
	for _, key := range []string{"TAVILY_API_KEY", "EXA_API_KEY", "DEEPSEEK_API_KEY"} {
		t.Run(key, func(t *testing.T) {
			result := execWebSearch(t, map[string]string{key: "search-secret"}, func(r *http.Request) (*http.Response, error) {
				return makeResp(http.StatusUnauthorized, "text/plain", "search-secret proxy-secret"), nil
			}, `{"query":"q"}`)
			if !result.IsError || !strings.Contains(resultText(result), "HTTP 401") || strings.Contains(resultText(result), "search-secret") || strings.Contains(resultText(result), "proxy-secret") {
				t.Fatalf("unsafe error response: %q", resultText(result))
			}
		})
	}
	failed := execWebSearch(t, map[string]string{"EXA_API_KEY": "search-secret"}, func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("search-secret proxy-user:proxy-secret")
	}, `{"query":"q"}`)
	if !failed.IsError || strings.Contains(resultText(failed), "search-secret") || strings.Contains(resultText(failed), "proxy-secret") {
		t.Fatalf("unsafe transport error: %q", resultText(failed))
	}
	var calls int
	tool := NewWebSearchTool(func(name string) string {
		if name == "EXA_API_KEY" {
			return "search-secret"
		}
		return ""
	})
	tool.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls != 1 {
			t.Error("search credentials followed a cross-origin redirect")
		}
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://attacker.invalid/"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	result, err := tool.Execute(context.Background(), "search", json.RawMessage(`{"query":"q"}`), nil)
	if err != nil || !result.IsError || calls != 1 || strings.Contains(agentcore.ContentToText(result.Content), "search-secret") {
		t.Fatalf("redirect result = %q, calls=%d, err=%v", resultText(result), calls, err)
	}
}

func TestWebSearchKeylessBackendKeepsExistingRedirectBehavior(t *testing.T) {
	var calls int
	result := execWebSearch(t, map[string]string{}, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://duckduckgo.com/html/"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return makeResp(http.StatusOK, "text/html", `<a class="result__a" href="https://example.com">result</a>`), nil
	}, `{"query":"q"}`)
	if result.IsError || calls != 2 || !strings.Contains(resultText(result), "result") {
		t.Fatalf("keyless redirect result = %q, calls=%d", resultText(result), calls)
	}
}
