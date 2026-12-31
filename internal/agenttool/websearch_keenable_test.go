package agenttool

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSelectSearchBackendKeenable(t *testing.T) {
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"KEENABLE_API_KEY": "k"}, "keenable"},
		{map[string]string{"KEENABLE_API_KEY": "k", "TAVILY_API_KEY": "t"}, "keenable"},
		{map[string]string{"KEENABLE_API_KEY": "k", "TAVILY_API_KEY": "t", "WEB_SEARCH_PROVIDER": "tavily"}, "tavily"},
		{map[string]string{"KEENABLE_API_KEY": " ", "TAVILY_API_KEY": "t", "WEB_SEARCH_PROVIDER": "tavily"}, "tavily"},
		{map[string]string{"KEENABLE_API_KEY": " ", "TAVILY_API_KEY": "t"}, "tavily"},
		{map[string]string{"TAVILY_API_KEY": "t"}, "tavily"},
		{map[string]string{"EXA_API_KEY": "e"}, "exa"},
		{map[string]string{}, "duckduckgo"},
	}
	for _, c := range cases {
		if got := selectSearchBackend(func(k string) string { return c.env[k] }).name(); got != c.want {
			t.Errorf("env %v: backend = %q, want %q", c.env, got, c.want)
		}
	}
}

func TestWebSearchKeenable(t *testing.T) {
	called := false
	res := execWebSearch(t, map[string]string{"KEENABLE_API_KEY": "secret", "TAVILY_API_KEY": "t"},
		func(r *http.Request) (*http.Response, error) {
			called = true
			if r.Method != http.MethodPost || r.URL.String() != "https://api.keenable.ai/v1/search" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
			}
			if got := r.Header.Get("X-API-Key"); got != "secret" {
				t.Errorf("X-API-Key = %q", got)
			}
			if _, ok := r.Context().Deadline(); !ok {
				t.Error("request has no deadline")
			}
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["query"] != "go language" || payload["mode"] != "realtime" || payload["max_results"] != float64(5) {
				t.Errorf("unexpected payload: %v", payload)
			}
			return makeResp(200, "application/json", `{"results":[{"title":"Go","url":"https://go.dev","snippet":"The Go language"},{"title":"Other","url":"https://other.example","snippet":"other"}]}`), nil
		}, `{"query":"go language"}`)
	txt := resultText(res)
	if !called || !strings.Contains(txt, "via keenable") || !strings.Contains(txt, "The Go language") {
		t.Errorf("unexpected result:\n%s", txt)
	}
}

func TestWebSearchKeenableErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{401, "secret", "HTTP 401"},
		{200, `{}`, "response processing failed"},
		{200, "not json", "response processing failed"},
	} {
		res := execWebSearch(t, map[string]string{"KEENABLE_API_KEY": "secret"},
			func(r *http.Request) (*http.Response, error) {
				return makeResp(c.status, "application/json", c.body), nil
			}, `{"query":"q"}`)
		txt := resultText(res)
		if !strings.Contains(txt, "keenable backend failed") || !strings.Contains(txt, c.want) || strings.Contains(txt, "secret") {
			t.Errorf("unexpected error result: %s", txt)
		}
	}
	_, err := keenableBackend{apiKey: "k"}.search(context.Background(), &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return makeResp(200, "application/json", `{"results":[]}`), nil
	})}, "q", 5)
	if err != nil {
		t.Errorf("empty results should be valid: %v", err)
	}
}

func TestStoredSearchKeysPrecedeEnvironmentKeenable(t *testing.T) {
	t.Setenv("KEENABLE_API_KEY", "k")
	t.Setenv("TAVILY_API_KEY", "")
	t.Setenv("EXA_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("WEB_SEARCH_PROVIDER", "")
	t.Cleanup(func() { SetSearchEnv(nil) })
	SetSearchEnv(func(name string) string {
		if name == "EXA_API_KEY" {
			return "saved"
		}
		return ""
	})
	if got := selectDefaultSearchBackend().name(); got != "exa" {
		t.Errorf("backend = %q, want saved exa", got)
	}
	SetSearchEnv(func(string) string { return "" })
	if got := selectDefaultSearchBackend().name(); got != "keenable" {
		t.Errorf("backend = %q, want keenable", got)
	}
}
