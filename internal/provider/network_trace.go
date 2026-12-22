package provider

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"time"
)

// Match a complete configured API root, not a provider label or hostname suffix.
func endpointOptIn(key, base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	for item := range strings.SplitSeq(os.Getenv(key), ",") {
		if strings.TrimRight(strings.TrimSpace(item), "/") == strings.TrimRight(base, "/") {
			return true
		}
	}
	return false
}

func traceLabel(s string) string {
	if len(s) > 128 || strings.ContainsAny(s, "?@#=\r\n\t ") || strings.Contains(s, "://") || strings.HasPrefix(s, "sk-") {
		return "redacted"
	}
	return s
}

type networkTiming struct {
	start, dns, resolved, tcp, connected, tls, secure, got, wrote, firstByte time.Time
	reused                                                                   bool
	route, encoding                                                          string
	wireBytes                                                                int64
}

func (n networkTiming) summary(start time.Time) string {
	return fmt.Sprintf(" route=%s reused=%t dns_ms=%d tcp_ms=%d tls_ms=%d acquire_ms=%d upload_ms=%d uploaded_at_ms=%d ttfb_ms=%d encoding=%s wire_bytes=%d",
		n.route, n.reused, msBetween(n.dns, n.resolved), msBetween(n.tcp, n.connected), msBetween(n.tls, n.secure), msBetween(n.start, n.got), msBetween(n.got, n.wrote), msBetween(start, n.wrote), msBetween(n.start, n.firstByte), n.encoding, n.wireBytes)
}

// HTTP phase timings are for the latest attempt. Don't let delayed callbacks
// from an abandoned dial overwrite the next attempt's measurements.
func (t *RequestTrace) begin(req *http.Request, client *http.Client, rawBytes int64) *http.Request {
	if t == nil {
		return req
	}
	route := "unknown"
	if tr, ok := client.Transport.(*http.Transport); ok {
		route = "direct"
		if tr.Proxy != nil {
			route = "proxy"
		}
	}
	encoding := req.Header.Get("Content-Encoding")
	if encoding != "gzip" && encoding != "zstd" {
		encoding = "identity"
	}
	now := time.Now()
	t.mu.Lock()
	t.Attempts++
	id := t.Attempts
	t.network = networkTiming{start: now, route: route, encoding: encoding, wireBytes: req.ContentLength}
	t.WarmHit = false
	t.ConnectStartAt, t.HeadersAt, t.HTTPProto = now, time.Time{}, ""
	if t.RequestBuiltAt.IsZero() {
		t.RequestBuiltAt, t.RequestBytes = now, rawBytes
	}
	t.mu.Unlock()
	record := func(dst *time.Time) {
		t.mu.Lock()
		if id == t.Attempts && dst.IsZero() {
			*dst = time.Now()
		}
		t.mu.Unlock()
	}
	n := &t.network
	ct := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { record(&n.dns) }, DNSDone: func(httptrace.DNSDoneInfo) { record(&n.resolved) },
		ConnectStart: func(string, string) { record(&n.tcp) }, ConnectDone: func(_, _ string, err error) {
			if err == nil {
				record(&n.connected)
			}
		},
		TLSHandshakeStart: func() { record(&n.tls) }, TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				record(&n.secure)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			if id == t.Attempts {
				n.got, n.reused = time.Now(), info.Reused
			}
			t.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				record(&n.wrote)
			}
		},
		GotFirstResponseByte: func() { record(&n.firstByte) },
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), ct))
}

func sendStreamRequest(req *http.Request, client *http.Client, send func(*http.Request) (*http.Response, error), encoding string) (*http.Response, error) {
	trace := RequestTraceFromContext(req.Context())
	do := func(r *http.Request) (*http.Response, error) {
		resp, err := send(trace.begin(r, client, req.ContentLength))
		if resp != nil && trace != nil {
			trace.MarkHeaders(time.Now(), resp.Proto)
		}
		return resp, err
	}
	if packed := compressRequest(req, encoding); packed != req {
		resp, err := do(packed)
		if err != nil || resp == nil || resp.StatusCode != http.StatusUnsupportedMediaType || req.Context().Err() != nil {
			req.Body.Close()
			return resp, err
		}
		resp.Body.Close()
	}
	return do(req)
}
