package provider

import (
	"context"
	"crypto/tls"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	prewarmDialTimeout = 10 * time.Second
	prewarmTTL         = 30 * time.Second
)

type warmKind uint8

const (
	warmTCP warmKind = iota
	warmTLS
)

type warmKey struct {
	kind       warmKind
	addr       string
	serverName string
}

type warmEntry struct {
	key       warmKey
	ready     chan struct{}
	conn      net.Conn
	err       error
	createdAt time.Time
	claimed   bool
}

// warmDialer keeps at most one short-lived, unclaimed connection per route
// target. A request that arrives while the dial is in flight waits for the same
// attempt instead of opening a duplicate; expiry or failure simply falls back
// to a normal dial. Prewarmed connections are never sent any bytes until the
// HTTP transport adopts them.
type warmDialer struct {
	base    *net.Dialer
	tlsBase *tls.Config

	mu      sync.Mutex
	entries map[warmKey]*warmEntry
}

func newWarmDialer(base *net.Dialer, tlsBase *tls.Config) *warmDialer {
	if base == nil {
		base = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	return &warmDialer{
		base:    base,
		tlsBase: tlsBase,
		entries: make(map[warmKey]*warmEntry),
	}
}

var transportWarmDialer = newWarmDialer(
	&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second},
	nil,
)

// Prewarmer is an optional Provider capability: start connection setup for the
// provider's current route without sending an API request. It must not block
// the caller and must fail silently; the real request falls back to a normal
// dial.
type Prewarmer interface {
	Prewarm(ctx context.Context)
}

// PrewarmFunc adapts a Provider into the runtime's optional prewarm hook.
func PrewarmFunc(p Provider) func(context.Context) {
	if p == nil {
		return nil
	}
	return func(ctx context.Context) {
		if pw, ok := p.(Prewarmer); ok {
			pw.Prewarm(ctx)
		}
	}
}

// PrewarmRoute starts transport warming for rawURL using the same route/settings
// as clientForURL. Only DNS/TCP/TLS setup is performed; no request body or
// credential is sent. Unknown schemes and invalid proxy settings are ignored.
func PrewarmRoute(ctx context.Context, providerName, rawURL string) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" ||
		(!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return
	}
	cfg, err := ProxySettings()
	if err != nil {
		return
	}
	if proxySelected(cfg, providerName, rawURL) {
		rawProxy := effectiveProxyURL(cfg)
		if ValidateProxyURL(rawProxy) != nil {
			return
		}
		p, err := url.Parse(rawProxy)
		if err != nil || p.Hostname() == "" {
			return
		}
		port := p.Port()
		if port == "" {
			switch strings.ToLower(p.Scheme) {
			case "http":
				port = "80"
			case "https":
				port = "443"
			default:
				port = "1080"
			}
		}
		transportWarmDialer.Warm(ctx, warmKey{
			kind: warmTCP,
			addr: net.JoinHostPort(p.Hostname(), port),
		})
		return
	}
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	key := warmKey{addr: net.JoinHostPort(u.Hostname(), port)}
	if strings.EqualFold(u.Scheme, "https") {
		key.kind = warmTLS
		key.serverName = u.Hostname()
	} else {
		key.kind = warmTCP
	}
	transportWarmDialer.Warm(ctx, key)
}

// Warm starts one asynchronous connection attempt for key unless an unexpired
// entry is already pending/ready.
func (d *warmDialer) Warm(ctx context.Context, key warmKey) {
	if d == nil || key.addr == "" {
		return
	}
	now := time.Now()
	d.mu.Lock()
	if existing, ok := d.entries[key]; ok {
		if now.Sub(existing.createdAt) < prewarmTTL {
			d.mu.Unlock()
			return
		}
		d.removeLocked(key, existing)
	}
	entry := &warmEntry{key: key, ready: make(chan struct{}), createdAt: now}
	d.entries[key] = entry
	d.mu.Unlock()

	dialCtx, cancel := context.WithTimeout(ctx, prewarmDialTimeout)
	go func() {
		defer cancel()
		conn, err := d.dial(dialCtx, key)
		d.mu.Lock()
		entry.conn = conn
		entry.err = err
		ready := entry.ready
		d.mu.Unlock()
		close(ready)
		if err != nil {
			d.mu.Lock()
			if d.entries[key] == entry {
				delete(d.entries, key)
			}
			d.mu.Unlock()
			return
		}
		time.AfterFunc(prewarmTTL, func() { d.expire(key, entry) })
	}()
}

func (d *warmDialer) removeLocked(key warmKey, entry *warmEntry) {
	if d.entries[key] == entry {
		delete(d.entries, key)
	}
	if entry.conn != nil && !entry.claimed {
		entry.conn.Close()
		entry.conn = nil
	}
}

func (d *warmDialer) expire(key warmKey, entry *warmEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removeLocked(key, entry)
}

func (d *warmDialer) acquire(ctx context.Context, key warmKey) (net.Conn, bool, error) {
	if d == nil {
		return nil, false, nil
	}
	d.mu.Lock()
	entry := d.entries[key]
	if entry == nil {
		d.mu.Unlock()
		return nil, false, nil
	}
	if time.Since(entry.createdAt) >= prewarmTTL {
		d.removeLocked(key, entry)
		d.mu.Unlock()
		return nil, false, nil
	}
	d.mu.Unlock()

	select {
	case <-entry.ready:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}

	d.mu.Lock()
	if entry.claimed {
		d.mu.Unlock()
		return nil, false, nil
	}
	if d.entries[key] == entry {
		delete(d.entries, key)
	}
	if entry.err != nil || entry.conn == nil || time.Since(entry.createdAt) >= prewarmTTL {
		if entry.conn != nil {
			entry.conn.Close()
			entry.conn = nil
		}
		d.mu.Unlock()
		return nil, false, nil
	}
	entry.claimed = true
	conn := entry.conn
	d.mu.Unlock()
	return conn, true, nil
}

func (d *warmDialer) dial(ctx context.Context, key warmKey) (net.Conn, error) {
	base := d.base
	if base == nil {
		base = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	if key.kind == warmTCP {
		return base.DialContext(ctx, "tcp", key.addr)
	}
	dialCtx, cancel := context.WithTimeout(ctx, prewarmDialTimeout)
	defer cancel()
	raw, err := base.DialContext(dialCtx, "tcp", key.addr)
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(raw, d.tlsConfig(key.serverName))
	if err := tlsConn.HandshakeContext(dialCtx); err != nil {
		raw.Close()
		return nil, err
	}
	return tlsConn, nil
}

func (d *warmDialer) tlsConfig(serverName string) *tls.Config {
	var cfg *tls.Config
	if d.tlsBase != nil {
		cfg = d.tlsBase.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = serverName
	}
	if len(cfg.NextProtos) == 0 {
		cfg.NextProtos = []string{"h2", "http/1.1"}
	}
	return cfg
}

// DialContext is installed on provider HTTP transports. It adopts a prewarmed
// TCP connection when one is ready (plain HTTP or the proxy hop for HTTPS),
// otherwise it dials normally.
func (d *warmDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return d.dial(ctx, warmKey{kind: warmTCP, addr: addr})
	}
	key := warmKey{kind: warmTCP, addr: addr}
	if conn, ok, err := d.acquire(ctx, key); err != nil {
		return nil, err
	} else if ok {
		RequestTraceFromContext(ctx).MarkWarmHit()
		return conn, nil
	}
	return d.dial(ctx, key)
}

// DialTLSContext is installed on direct provider transports. It adopts a
// prewarmed *tls.Conn (with ALPN already negotiated) for direct HTTPS and dials
// TLS normally when no entry is present. The transport keeps HTTP/2 enabled via
// ForceAttemptHTTP2, using the returned connection's ConnectionState.
func (d *warmDialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	serverName := tlsServerName(addr)
	key := warmKey{kind: warmTLS, addr: addr, serverName: serverName}
	if conn, ok, err := d.acquire(ctx, key); err != nil {
		return nil, err
	} else if ok {
		RequestTraceFromContext(ctx).MarkWarmHit()
		return conn, nil
	}
	return d.dial(ctx, key)
}

func tlsServerName(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return strings.Trim(host, "[]")
}
