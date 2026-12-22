package provider

import (
	"context"
	"crypto/tls"
	"net"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	prewarmDialTimeout = 5 * time.Second
	prewarmTTL         = 30 * time.Second
	maxWarmRoutes      = 16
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
	cancel    context.CancelFunc
	stop      func() bool
	timer     *time.Timer
	ready     chan struct{}
	conn      net.Conn
	createdAt time.Time
}

// warmDialer keeps at most one short-lived, unclaimed connection per route
// target. Track live physical connections (including the raw TCP connection
// under TLS) so a healthy pool needs no speculative dials.
type warmDialer struct {
	base    *net.Dialer
	tlsBase *tls.Config

	mu      sync.Mutex
	entries map[warmKey]*warmEntry
	live    map[warmKey]int
}

type trackedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *trackedConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}

func newWarmDialer(base *net.Dialer, tlsBase *tls.Config) *warmDialer {
	if base == nil {
		base = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	return &warmDialer{
		base:    base,
		tlsBase: tlsBase,
		entries: make(map[warmKey]*warmEntry),
		live:    make(map[warmKey]int),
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
	pw, ok := p.(Prewarmer)
	if !ok {
		return nil
	}
	return func(ctx context.Context) {
		// Even resolving the user's proxy file can block on slow filesystems.
		if ctx.Err() == nil && os.Getenv("GOLDER_PREWARM") != "0" {
			go pw.Prewarm(ctx)
		}
	}
}

// PrewarmRoute starts transport warming for rawURL using the same route/settings
// as clientForURL. Only DNS/TCP/TLS setup is performed; no request body or
// credential is sent. Unknown schemes and invalid proxy settings are ignored.
func PrewarmRoute(ctx context.Context, providerName, rawURL string) {
	prewarmRoute(ctx, providerName, rawURL, false)
}

func prewarmRoute(ctx context.Context, providerName, rawURL string, tcpOnly bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || ctx.Err() != nil || os.Getenv("GOLDER_PREWARM") == "0" {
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
	if !tcpOnly && strings.EqualFold(u.Scheme, "https") {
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
	if d == nil || key.addr == "" || ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	if d.live[key] > 0 || d.entries[key] != nil || len(d.entries) >= maxWarmRoutes {
		d.mu.Unlock()
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, prewarmDialTimeout)
	entry := &warmEntry{ready: make(chan struct{}), createdAt: time.Now(), cancel: cancel}
	d.entries[key] = entry
	entry.stop = context.AfterFunc(ctx, func() { d.expire(key, entry) })
	d.mu.Unlock()

	go func() {
		defer cancel()
		conn, err := d.dial(dialCtx, key)
		d.mu.Lock()
		if d.entries[key] != entry || err != nil || ctx.Err() != nil {
			if d.entries[key] == entry {
				delete(d.entries, key)
			}
			entry.stop()
		} else {
			entry.conn, conn = conn, nil
			ttl := prewarmTTL
			// HTTP/2 peers generally require the client preface promptly.
			if c, ok := entry.conn.(*tls.Conn); ok && c.ConnectionState().NegotiatedProtocol == "h2" {
				ttl = 5 * time.Second
			}
			entry.timer = time.AfterFunc(ttl, func() { d.expire(key, entry) })
		}
		close(entry.ready)
		d.mu.Unlock()
		if conn != nil {
			conn.Close()
		}
	}()
}

func (d *warmDialer) expire(key warmKey, entry *warmEntry) {
	d.mu.Lock()
	var conn net.Conn
	if d.entries[key] == entry {
		delete(d.entries, key)
		entry.cancel()
		entry.stop()
		if entry.timer != nil {
			entry.timer.Stop()
		}
		conn, entry.conn = entry.conn, nil
	}
	d.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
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
	d.mu.Unlock()

	// Never serialize a foreground dial behind the speculative timeout.
	// Give a nearly finished handshake a short head start, then race it.
	type dialResult struct {
		conn net.Conn
		err  error
	}
	var fresh chan dialResult
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-entry.ready:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-timer.C:
		raceCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		fresh = make(chan dialResult)
		go func() {
			c, err := d.dial(raceCtx, key)
			select {
			case fresh <- dialResult{c, err}:
			case <-raceCtx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
		select {
		case result := <-fresh:
			if result.conn != nil {
				go d.expire(key, entry)
			}
			return result.conn, false, result.err
		case <-entry.ready:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}

	d.mu.Lock()
	if d.entries[key] != entry || entry.conn == nil {
		d.mu.Unlock()
		if fresh != nil {
			select {
			case result := <-fresh:
				return result.conn, false, result.err
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		return nil, false, nil
	}
	if time.Since(entry.createdAt) >= prewarmTTL || !entry.stop() {
		d.mu.Unlock()
		go d.expire(key, entry)
		return nil, false, nil
	}
	delete(d.entries, key)
	entry.timer.Stop()
	conn := entry.conn
	d.mu.Unlock()
	return conn, true, nil
}

func (d *warmDialer) dial(ctx context.Context, key warmKey) (net.Conn, error) {
	base := d.base
	if base == nil {
		base = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	raw, err := base.DialContext(ctx, "tcp", key.addr)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.live[key]++
	d.mu.Unlock()
	raw = &trackedConn{Conn: raw, release: func() {
		d.mu.Lock()
		d.live[key]--
		if d.live[key] == 0 {
			delete(d.live, key)
		}
		d.mu.Unlock()
	}}
	if key.kind == warmTCP {
		return raw, nil
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tlsConn := tls.Client(raw, d.tlsConfig(key.serverName))
	ct := httptrace.ContextClientTrace(ctx)
	if ct != nil && ct.TLSHandshakeStart != nil {
		ct.TLSHandshakeStart()
	}
	err = tlsConn.HandshakeContext(dialCtx)
	if ct != nil && ct.TLSHandshakeDone != nil {
		ct.TLSHandshakeDone(tlsConn.ConnectionState(), err)
	}
	if err != nil {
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
	if network != "tcp" {
		return d.base.DialContext(ctx, network, addr)
	}
	key := warmKey{kind: warmTCP, addr: addr}
	return d.foreground(ctx, key)
}

// DialTLSContext is installed on direct provider transports. It adopts a
// prewarmed *tls.Conn (with ALPN already negotiated) for direct HTTPS and dials
// TLS normally when no entry is present. The transport keeps HTTP/2 enabled via
// ForceAttemptHTTP2, using the returned connection's ConnectionState.
func (d *warmDialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	serverName := tlsServerName(addr)
	key := warmKey{kind: warmTLS, addr: addr, serverName: serverName}
	return d.foreground(ctx, key)
}

func (d *warmDialer) foreground(ctx context.Context, key warmKey) (net.Conn, error) {
	if conn, ok, err := d.acquire(ctx, key); err != nil {
		return nil, err
	} else if conn != nil {
		if ok {
			RequestTraceFromContext(ctx).MarkWarmHit()
		}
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
