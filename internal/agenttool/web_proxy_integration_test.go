package agenttool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getan/golder/internal/cli/config"
)

// The proxy tunnels TLS to a local mock server. The child trusts only the test
// certificate and maps every non-loopback destination to that server, so no
// request can escape to the real web even when testing the direct route.
func TestWebToolsProxyEndToEnd(t *testing.T) {
	if os.Getenv("GOLDER_WEB_PROXY_TEST_CHILD") == "1" {
		runWebProxyIntegrationChild(t)
		return
	}
	var targetCalls atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		if got := r.Header.Get("Proxy-Authorization"); got != "" {
			t.Error("proxy credentials reached the origin")
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://foreign.invalid/not-followed", http.StatusFound)
			return
		}
		switch r.Host {
		case "fetch.invalid":
			if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
				t.Error("search credentials reached webfetch")
			}
			_, _ = io.WriteString(w, "local web page")
		case "api.tavily.com":
			if r.Header.Get("Authorization") != "Bearer tavily-key" || r.Header.Get("x-api-key") != "" {
				t.Error("incorrect Tavily credentials")
			}
			_, _ = io.WriteString(w, `{"results":[{"title":"tavily hit","url":"https://example.com","content":"tavily"}]}`)
		case "api.exa.ai":
			if r.Header.Get("x-api-key") != "exa-key" || r.Header.Get("Authorization") != "" {
				t.Error("incorrect Exa credentials")
			}
			_, _ = io.WriteString(w, `{"results":[{"title":"exa hit","url":"https://example.com","highlights":["exa"]}]}`)
		case "api.deepseek.com":
			if r.Header.Get("Authorization") != "Bearer deepseek-key" || r.Header.Get("x-api-key") != "" {
				t.Error("incorrect DeepSeek credentials")
			}
			_, _ = io.WriteString(w, `{"results":[{"title":"deepseek hit","url":"https://example.com","snippet":"deepseek"}]}`)
		case "html.duckduckgo.com":
			if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
				t.Error("search credentials reached DuckDuckGo")
			}
			_, _ = io.WriteString(w, `<a class="result__a" href="https://example.com">duck hit</a>`)
		default:
			t.Errorf("unexpected origin: %s", r.Host)
			http.Error(w, "unexpected origin", http.StatusBadRequest)
		}
	}))
	defer target.Close()
	if err := target.Certificate().VerifyHostname("127.0.0.1"); err != nil {
		t.Fatalf("local TLS certificate lacks loopback SAN: %v", err)
	}
	var firstCalls, secondCalls atomic.Int32
	newProxy := func(counter *atomic.Int32, wantAuth string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			if r.Header.Get("Proxy-Authorization") != wantAuth {
				t.Error("proxy received incorrect authentication")
			}
			if r.Method != http.MethodConnect {
				t.Errorf("expected CONNECT, got %s", r.Method)
				http.Error(w, "CONNECT required", http.StatusBadRequest)
				return
			}
			upstream, err := net.DialTimeout("tcp", target.Listener.Addr().String(), 2*time.Second)
			if err != nil {
				http.Error(w, "local target unavailable", http.StatusBadGateway)
				return
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				upstream.Close()
				t.Errorf("hijack proxy connection: %v", err)
				return
			}
			if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
				conn.Close()
				upstream.Close()
				return
			}
			go func() {
				_, _ = io.Copy(upstream, conn)
				upstream.Close()
			}()
			_, _ = io.Copy(conn, upstream)
			conn.Close()
		}))
	}
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("test-user:test-password"))
	first, second := newProxy(&firstCalls, ""), newProxy(&secondCalls, auth)
	defer first.Close()
	defer second.Close()
	certPath := filepath.Join(t.TempDir(), "server.crt")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw})
	if err := os.WriteFile(certPath, cert, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWebToolsProxyEndToEnd$")
	cmd.Env = append(os.Environ(),
		"GOLDER_WEB_PROXY_TEST_CHILD=1", "GOLDER_HOME="+t.TempDir(), "GOLDER_PROXY=",
		"GOLDER_TEST_PROXY_FIRST="+first.URL, "GOLDER_TEST_PROXY_SECOND="+second.URL,
		"GOLDER_TEST_WEB_TARGET="+target.Listener.Addr().String(), "GOLDER_TEST_WEB_CERT="+certPath,
		"HTTP_PROXY="+first.URL, "HTTPS_PROXY="+first.URL, "NO_PROXY=",
		"http_proxy=", "https_proxy=", "no_proxy=", "REQUEST_METHOD=")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("web tool child failed: %v\n%s", err, output)
	}
	if firstCalls.Load() < 6 || secondCalls.Load() < 2 || targetCalls.Load() != 11 {
		t.Fatalf("mock requests first=%d second=%d target=%d", firstCalls.Load(), secondCalls.Load(), targetCalls.Load())
	}
}

func runWebProxyIntegrationChild(t *testing.T) {
	t.Helper()
	cert, err := os.ReadFile(os.Getenv("GOLDER_TEST_WEB_CERT"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("could not add local test certificate")
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if host != "127.0.0.1" && host != "::1" {
			address = os.Getenv("GOLDER_TEST_WEB_TARGET")
		}
		return dialer.DialContext(ctx, network, address)
	}
	http.DefaultTransport = base

	on, off := true, false
	cfg := config.ProxyConfig{URL: os.Getenv("GOLDER_TEST_PROXY_FIRST"), Web: &on}
	save := func() {
		t.Helper()
		if err := config.SaveProxyConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	save()
	fetch := &WebFetchTool{}
	fetchPage := func(path string) {
		t.Helper()
		args := json.RawMessage(fmt.Sprintf(`{"url":"http://fetch.invalid/%s"}`, path))
		result, err := fetch.Execute(context.Background(), "fetch", args, nil)
		if err != nil || result.IsError || !strings.Contains(resultText(result), "local web page") {
			t.Fatalf("webfetch through route: %q, %v", resultText(result), err)
		}
	}
	var searchKey string
	search := NewWebSearchTool(func(name string) string {
		switch {
		case name == "TAVILY_API_KEY" && searchKey == name:
			return "tavily-key"
		case name == "EXA_API_KEY" && searchKey == name:
			return "exa-key"
		case name == "DEEPSEEK_API_KEY" && searchKey == name:
			return "deepseek-key"
		default:
			return ""
		}
	})
	searchFor := func(key, want string) {
		t.Helper()
		searchKey = key
		result, err := search.Execute(context.Background(), "search", json.RawMessage(`{"query":"hello"}`), nil)
		if err != nil || result.IsError || !strings.Contains(resultText(result), want) {
			t.Fatalf("search %s through route: %q, %v", key, resultText(result), err)
		}
	}
	fetchPage("first")
	searchFor("TAVILY_API_KEY", "tavily hit")
	searchFor("EXA_API_KEY", "exa hit")
	searchFor("DEEPSEEK_API_KEY", "deepseek hit")
	searchFor("", "duck hit")
	cfg.URL = strings.Replace(os.Getenv("GOLDER_TEST_PROXY_SECOND"), "http://", "http://test-user:test-password@", 1)
	save()
	fetchPage("second")
	searchFor("EXA_API_KEY", "exa hit")
	cfg.Web = &off
	save()
	fetchPage("direct")
	searchFor("TAVILY_API_KEY", "tavily hit")
	cfg.Web = nil
	save()
	fetchPage("environment")
	redirect, err := fetch.Execute(context.Background(), "redirect", json.RawMessage(`{"url":"https://fetch.invalid/redirect"}`), nil)
	if err != nil || redirect.IsError || !strings.Contains(resultText(redirect), "cross-origin redirect not followed") || !strings.Contains(resultText(redirect), "https://foreign.invalid/not-followed") {
		t.Fatalf("cross-origin redirect = %q, %v", resultText(redirect), err)
	}
}
