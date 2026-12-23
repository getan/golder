// Package webnet resolves the independent route for webfetch and websearch.
package webnet

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/provider"
)

// Status describes the selected route without disclosing the proxy address.
func Status(cfg config.ProxyConfig) string {
	if cfg.Web == nil {
		return "environment (HTTP_PROXY / HTTPS_PROXY / NO_PROXY)"
	}
	if !*cfg.Web {
		return "direct"
	}
	raw := provider.ProxyURLForSettings(cfg)
	if _, ok := parseProxyURL(raw); !ok {
		return "proxy selected; check /proxy url or GOLDER_PROXY"
	}
	return "proxy"
}

func parseProxyURL(raw string) (*url.URL, bool) {
	if provider.ValidateProxyURL(raw) != nil {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	if port := u.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return nil, false
		}
	}
	return u, true
}

// Transport reads the route for each invocation. The default route delegates
// to Go's default transport, including its environment and NO_PROXY behavior.
// Explicit routes use bounded shared pools, keyed by the current address, so
// changes take effect on the next call without disturbing requests in flight.
func Transport() (http.RoundTripper, error) {
	cfg, err := config.LoadProxyConfig()
	if err != nil {
		return nil, err
	}
	if cfg.Web == nil {
		return safeTransport{base: http.DefaultTransport}, nil
	}
	if !*cfg.Web {
		return cachedTransport("direct", nil)
	}
	raw := provider.ProxyURLForSettings(cfg)
	if raw == "" {
		return nil, errors.New("web proxy is on but no address is configured; use /proxy url <url>, set GOLDER_PROXY, or use /proxy web off")
	}
	u, ok := parseProxyURL(raw)
	if !ok {
		return nil, errors.New("web proxy address is invalid; check /proxy url or GOLDER_PROXY")
	}
	return cachedTransport("proxy:"+raw, u)
}

const maxCachedTransports = 16

var (
	cacheMu sync.Mutex
	cache   = make(map[string]*safeTransport)
)

func cachedTransport(key string, proxy *url.URL) (*safeTransport, error) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if tr := cache[key]; tr != nil {
		return tr, nil
	}
	if len(cache) >= maxCachedTransports {
		for _, old := range cache {
			old.CloseIdleConnections()
		}
		clear(cache)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		return nil, errors.New("cannot construct an explicit web route from the default HTTP transport")
	}
	tr := base.Clone()
	tr.Proxy = nil
	if proxy != nil {
		tr.Proxy = http.ProxyURL(proxy)
	}
	safe := &safeTransport{base: tr, explicitProxy: proxy != nil}
	cache[key] = safe
	return safe, nil
}

// A proxy can place credentials in errors (including CONNECT responses). Do
// not surface raw transport errors; retain the cause for timeout/cancellation
// checks while keeping proxy credentials out of tool output.
type safeTransport struct {
	base          http.RoundTripper
	explicitProxy bool
}

func (t safeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, transportError{cause: err, explicitProxy: t.explicitProxy}
	}
	if resp != nil && resp.Body != nil {
		resp.Body = safeBody{ReadCloser: resp.Body, explicitProxy: t.explicitProxy}
	}
	return resp, nil
}

type safeBody struct {
	io.ReadCloser
	explicitProxy bool
}

func (b safeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		return n, transportError{cause: err, explicitProxy: b.explicitProxy}
	}
	return n, err
}

func (t safeTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type transportError struct {
	cause         error
	explicitProxy bool
}

func (e transportError) Error() string {
	if e.Timeout() {
		if e.explicitProxy {
			return "web proxy request timed out; check /proxy url, GOLDER_PROXY and proxy connectivity"
		}
		return "web request timed out; check network and proxy connectivity"
	}
	if e.explicitProxy {
		return "web proxy request failed; check /proxy url, GOLDER_PROXY and proxy connectivity"
	}
	return "web request failed; check network and proxy connectivity"
}

func (e transportError) Timeout() bool {
	var timeout interface{ Timeout() bool }
	return errors.As(e.cause, &timeout) && timeout.Timeout()
}

func (e transportError) Unwrap() error { return e.cause }

// TransportFailure exposes only our sanitized message, never the wrapped
// proxy or network error, to callers that need a safe user-facing summary.
func TransportFailure(err error) string {
	var failure transportError
	if errors.As(err, &failure) {
		return failure.Error()
	}
	return ""
}
