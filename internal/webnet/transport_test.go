package webnet

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getan/golder/internal/cli/config"
)

func boolPtr(value bool) *bool { return &value }

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type failingBody struct{ err error }

func (b failingBody) Read([]byte) (int, error) { return 0, b.err }
func (failingBody) Close() error               { return nil }

func TestTransportAndBodyErrorsHideCredentialsAndPreserveTimeout(t *testing.T) {
	secret := errors.New("proxy user:private-password")
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"credential", secret},
		{"timeout", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := testRoundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: failingBody{err: tc.failure}}, nil
			})
			transport := safeTransport{base: base, explicitProxy: true}
			resp, err := transport.RoundTrip(&http.Request{})
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(resp.Body)
			if err == nil || !errors.Is(err, tc.failure) || strings.Contains(err.Error(), "private-password") {
				t.Fatalf("body error leaked or lost cause: %v", err)
			}
			if tc.name == "timeout" && (!err.(interface{ Timeout() bool }).Timeout() || !strings.Contains(err.Error(), "timed out")) {
				t.Fatalf("timeout classification lost: %v", err)
			}
		})
	}
}

func saveRoute(t *testing.T, cfg config.ProxyConfig) {
	t.Helper()
	if err := config.SaveProxyConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func getRoute(t *testing.T, target string) (string, error) {
	t.Helper()
	transport, err := Transport()
	if err != nil {
		return "", err
	}
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestRouteReloadAndExplicitDirect(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "*")
	var firstCalls, secondCalls, directCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls.Add(1)
		if r.URL.Host != "target.invalid" {
			t.Errorf("first proxy got target %q", r.URL.Host)
		}
		_, _ = io.WriteString(w, "first proxy")
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls.Add(1)
		_, _ = io.WriteString(w, "second proxy")
	}))
	defer second.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directCalls.Add(1)
		_, _ = io.WriteString(w, "direct")
	}))
	defer target.Close()

	cfg := config.ProxyConfig{URL: first.URL, Web: boolPtr(true), Browser: true, Providers: []string{"openai"}}
	saveRoute(t, cfg)
	transport1, err := Transport()
	if err != nil {
		t.Fatal(err)
	}
	transport2, err := Transport()
	if err != nil || transport1 != transport2 {
		t.Fatalf("same route should reuse its transport: %v", err)
	}
	if body, err := getRoute(t, "http://target.invalid/a"); err != nil || body != "first proxy" {
		t.Fatalf("first route = %q, %v", body, err)
	}
	cfg.URL = second.URL
	saveRoute(t, cfg)
	if body, err := getRoute(t, "http://target.invalid/a"); err != nil || body != "second proxy" {
		t.Fatalf("changed address = %q, %v", body, err)
	}
	// GOLDER_PROXY takes precedence, even after a different route was cached.
	t.Setenv("GOLDER_PROXY", first.URL)
	if body, err := getRoute(t, "http://target.invalid/a"); err != nil || body != "first proxy" {
		t.Fatalf("environment override = %q, %v", body, err)
	}
	t.Setenv("GOLDER_PROXY", "invalid://user:private-password@proxy")
	if _, err := getRoute(t, "http://target.invalid/a"); err == nil || !strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "private-password") {
		t.Fatalf("invalid override should fail without using the saved route: %v", err)
	}
	cfg.Web = boolPtr(false)
	saveRoute(t, cfg)
	if body, err := getRoute(t, target.URL); err != nil || body != "direct" {
		t.Fatalf("explicit direct = %q, %v", body, err)
	}
	if firstCalls.Load() != 2 || secondCalls.Load() != 1 || directCalls.Load() != 1 {
		t.Fatalf("calls first=%d second=%d direct=%d", firstCalls.Load(), secondCalls.Load(), directCalls.Load())
	}
	loaded, err := config.LoadProxyConfig()
	if err != nil || !loaded.Browser || len(loaded.Providers) != 1 || loaded.Providers[0] != "openai" {
		t.Fatalf("other routes changed: %+v, %v", loaded, err)
	}
}

func TestSelectedProxyErrorsDoNotFallBackOrExposeCredentials(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	var directCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directCalls.Add(1)
		_, _ = io.WriteString(w, "must not connect")
	}))
	defer target.Close()

	for _, tc := range []struct {
		address string
		want    string
	}{
		{"", "no address"},
		{"http://user:private-password@invalid:badport", "invalid"},
		{"http://user:private-password@invalid:65536", "invalid"},
		{"http://user:private-password@invalid:0", "invalid"},
	} {
		saveRoute(t, config.ProxyConfig{URL: tc.address, Web: boolPtr(true)})
		_, err := getRoute(t, target.URL)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "/proxy") || strings.Contains(err.Error(), "private-password") {
			t.Fatalf("address %q: unexpected error %v", tc.address, err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	saveRoute(t, config.ProxyConfig{URL: "http://user:private-password@" + address, Web: boolPtr(true)})
	_, err = getRoute(t, target.URL)
	if err == nil || !strings.Contains(err.Error(), "web proxy request failed") || strings.Contains(err.Error(), "private-password") || strings.Contains(err.Error(), "user:") {
		t.Fatalf("unreachable proxy error = %v", err)
	}
	if directCalls.Load() != 0 {
		t.Fatal("a broken selected proxy fell back to the target")
	}
}

// ProxyFromEnvironment caches its environment on first use, so exercise the
// legacy route in a fresh process with actual HTTP_PROXY and NO_PROXY values.
func TestWebTransportEnvironmentSubprocess(t *testing.T) {
	if os.Getenv("GOLDER_WEBNET_TEST_CHILD") == "1" {
		base := http.DefaultTransport.(*http.Transport).Clone()
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == "legacy.invalid:80" || address == "proxied.invalid:80" {
				address = os.Getenv("GOLDER_WEBNET_TEST_TARGET")
			}
			return dialer.DialContext(ctx, network, address)
		}
		http.DefaultTransport = base
		if body, err := getRoute(t, "http://proxied.invalid/"); err != nil || body != "environment proxy" {
			t.Fatalf("HTTP_PROXY was not honored: %q, %v", body, err)
		}
		if body, err := getRoute(t, "http://legacy.invalid/"); err != nil || body != "no proxy" {
			t.Fatalf("NO_PROXY was not honored: %q, %v", body, err)
		}
		saveRoute(t, config.ProxyConfig{Web: boolPtr(false)})
		if body, err := getRoute(t, "http://proxied.invalid/"); err != nil || body != "no proxy" {
			t.Fatalf("explicit direct inherited HTTP_PROXY: %q, %v", body, err)
		}
		return
	}
	var proxyCalls, targetCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		_, _ = io.WriteString(w, "environment proxy")
	}))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		_, _ = io.WriteString(w, "no proxy")
	}))
	defer target.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWebTransportEnvironmentSubprocess$")
	cmd.Env = append(os.Environ(),
		"GOLDER_WEBNET_TEST_CHILD=1", "GOLDER_HOME="+t.TempDir(), "GOLDER_PROXY=http://127.0.0.1:1",
		"HTTP_PROXY="+proxy.URL, "HTTPS_PROXY="+proxy.URL, "NO_PROXY=legacy.invalid",
		"http_proxy=", "https_proxy=", "no_proxy=", "REQUEST_METHOD=",
		"GOLDER_WEBNET_TEST_TARGET="+target.Listener.Addr().String())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child failed: %v\n%s", err, output)
	}
	if proxyCalls.Load() != 1 || targetCalls.Load() != 2 {
		t.Fatalf("legacy route: proxy=%d target=%d", proxyCalls.Load(), targetCalls.Load())
	}
}
