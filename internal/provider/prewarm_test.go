package provider

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func readyWarm(t *testing.T, pool *warmDialer, key warmKey) {
	t.Helper()
	pool.Warm(t.Context(), key)
	pool.mu.Lock()
	e := pool.entries[key]
	pool.mu.Unlock()
	if e == nil {
		t.Fatal("warm dial failed")
	}
	select {
	case <-e.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("warm dial stalled")
	}
}

func TestWarmDialerReusesPrewarmedTCPConnection(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	pool := newWarmDialer(&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}, nil)
	addr := srv.Listener.Addr().String()
	readyWarm(t, pool, warmKey{kind: warmTCP, addr: addr})

	tr := &http.Transport{
		DialContext:       pool.DialContext,
		DialTLSContext:    pool.DialTLSContext,
		ForceAttemptHTTP2: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	trace := NewRequestTrace("prewarm-test", "model")
	req, err := http.NewRequestWithContext(WithRequestTrace(context.Background(), trace), http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if got := newConns.Load(); got != 1 {
		t.Fatalf("server saw %d connections, want 1 prewarmed connection", got)
	}
	if !trace.WarmHit {
		t.Fatalf("trace did not record a prewarm hit: %s", trace.String())
	}
	if !strings.Contains(trace.String(), "prewarm=hit") {
		t.Fatalf("trace line lacks prewarm=hit: %s", trace.String())
	}
}

func TestWarmDialerPrewarmsTLSHTTP2(t *testing.T) {
	var newConns atomic.Int32
	var proto atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	pool := newWarmDialer(
		&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second},
		&tls.Config{InsecureSkipVerify: true},
	)
	addr := srv.Listener.Addr().String()
	readyWarm(t, pool, warmKey{kind: warmTLS, addr: addr, serverName: tlsServerName(addr)})

	tr := &http.Transport{
		DialContext:       pool.DialContext,
		DialTLSContext:    pool.DialTLSContext,
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	trace := NewRequestTrace("prewarm-test", "model")
	req, err := http.NewRequestWithContext(WithRequestTrace(context.Background(), trace), http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	gotProto, _ := proto.Load().(string)
	if gotProto != "HTTP/2.0" {
		t.Fatalf("server protocol = %q, want HTTP/2.0", gotProto)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("server saw %d connections, want 1 prewarmed TLS connection", got)
	}
	if !trace.WarmHit {
		t.Fatalf("trace did not record a TLS prewarm hit: %s", trace.String())
	}
}
