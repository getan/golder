package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browserpool"
)

// nativeBrowserHosts owns headless Chromium instances opened by the desktop
// Agent. Their frames are rendered by MyGo's Bitmap Browser Surface; no terminal
// pane or second golder executable is involved.
type nativeBrowserHosts struct {
	mu       sync.Mutex
	hosts    map[nativeBrowserHost]bool
	starting map[context.Context]context.CancelFunc
	closed   bool
	start    func(context.Context, browserhost.Options) (nativeBrowserHost, error)
}

type nativeBrowserHost interface {
	Wait() error
	Close() error
}

type nativeBrowserSafeCloser interface {
	CloseIfIdle(context.Context) (string, error)
}

type nativeBrowserInput interface {
	SendOperatorInput(context.Context, browserhost.OperatorInput) error
}

// A dependency regression must fail at build time instead of silently falling
// back to page-script input. The adapter keeps GUI and library types separate.
var _ nativeBrowserInput = (*browserhost.Host)(nil)

type nativeOperatorAdapter struct{ host nativeBrowserInput }

func (a nativeOperatorAdapter) SendOperatorInput(ctx context.Context, in appsession.BrowserOperatorInput) error {
	return a.host.SendOperatorInput(ctx, browserhost.OperatorInput{
		BrowserID: in.BrowserID, TabID: in.TabID, TargetID: in.TargetID,
		Kind: in.Kind, X: in.X, Y: in.Y, DeltaY: in.DeltaY, Text: in.Text, Key: in.Key,
	})
}

func newNativeBrowserHosts() *nativeBrowserHosts {
	return &nativeBrowserHosts{
		hosts:    map[nativeBrowserHost]bool{},
		starting: map[context.Context]context.CancelFunc{},
		start: func(ctx context.Context, opts browserhost.Options) (nativeBrowserHost, error) {
			return browserhost.Start(ctx, opts)
		},
	}
}

func (h *nativeBrowserHosts) Start(ctx context.Context, req agenttool.NativeBrowserRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if req.ConversationID != "" {
		opts, err := browserpool.Options(req.ProfileDir, req.LoginProfile, req.ProxyServer)
		if err != nil {
			return err
		}
		startup, cancel := context.WithCancel(ctx)
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			cancel()
			return fmt.Errorf("browser host is shutting down")
		}
		h.starting[startup] = cancel
		h.mu.Unlock()
		view, err := browserpool.Open(startup, opts, req.ConversationID, req.Instance, req.URL, req.LeaseID)
		h.mu.Lock()
		delete(h.starting, startup)
		closed := h.closed
		h.mu.Unlock()
		cancel()
		if err != nil {
			return err
		}
		if view.Socket != req.Socket || closed || ctx.Err() != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_, _ = view.Release(cleanup)
			stop()
			if closed {
				return fmt.Errorf("browser host is shutting down")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("shared browser returned another session's socket")
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_, _ = view.Release(cleanup)
			stop()
			return fmt.Errorf("browser host is shutting down")
		}
		err = appsession.RegisterOwnedSharedBrowser(req.Project, req.ConversationID, req.OwnerID, req.Instance, opts, view)
		h.mu.Unlock()
		if err != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_, _ = view.Release(cleanup)
			stop()
		}
		return err
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return fmt.Errorf("native browser host is shutting down")
	}
	opts := browserhost.DefaultOptions()
	opts.URL = req.URL
	opts.Socket = req.Socket
	opts.ProfileDir = req.ProfileDir
	opts.LoginProfile = req.LoginProfile
	// The configured route is explicit and reviewed by the launcher; the host
	// rejects credentials or malformed values rather than falling back to direct.
	opts.ProxyServer = req.ProxyServer
	opts.Chrome = os.Getenv("KITTY_BROWSE_CHROME")
	opts.BrowserOutput = os.Stderr
	opts.RequireSandbox = true
	// The tool call controls startup, but a successful browser belongs to the
	// GUI host and must survive cancellation of that individual tool call.
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		return fmt.Errorf("native browser host is shutting down")
	}
	h.starting[life] = cancel
	h.mu.Unlock()
	stop := context.AfterFunc(ctx, cancel)
	host, err := h.start(life, opts)
	h.mu.Lock()
	delete(h.starting, life)
	h.mu.Unlock()
	if err != nil {
		stop()
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if !stop() || ctx.Err() != nil {
		cancel()
		_ = host.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		_ = host.Close()
		return fmt.Errorf("native browser host is shutting down")
	}
	h.hosts[host] = true
	unregister := func() {}
	if operator, ok := host.(nativeBrowserInput); ok {
		unregister = appsession.RegisterBrowserOperator(req.Socket, nativeOperatorAdapter{host: operator})
	}
	h.mu.Unlock()
	go func() {
		defer cancel()
		_ = host.Wait()
		unregister()
		h.mu.Lock()
		delete(h.hosts, host)
		h.mu.Unlock()
	}()
	return nil
}

func (h *nativeBrowserHosts) Close() {
	h.mu.Lock()
	h.closed = true
	pending := make([]context.CancelFunc, 0, len(h.starting))
	for _, cancel := range h.starting {
		pending = append(pending, cancel)
	}
	hosts := make([]nativeBrowserHost, 0, len(h.hosts))
	for host := range h.hosts {
		hosts = append(hosts, host)
	}
	h.mu.Unlock()
	for _, cancel := range pending {
		cancel()
	}
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
	for _, result := range appsession.ReleaseAllOwnedBrowsers(cleanup) {
		if result.Err != nil || result.State == browserpool.ReleaseProtected || result.State == browserpool.ReleaseBusy {
			fmt.Fprintf(os.Stderr, "golder-gui: browser owner cleanup: %s\n", result.State)
		}
	}
	for _, host := range hosts {
		closer, ok := host.(nativeBrowserSafeCloser)
		if !ok {
			fmt.Fprintln(os.Stderr, "golder-gui: browser owner cleanup: unknown")
			continue
		}
		state, err := closer.CloseIfIdle(cleanup)
		if err != nil || state != "closed" {
			fmt.Fprintf(os.Stderr, "golder-gui: browser owner cleanup: %s\n", state)
		}
	}
	stop()
}

func (h *nativeBrowserHosts) Abort(ctx context.Context, req agenttool.NativeBrowserRequest) error {
	result, found := appsession.AbortOwnedBrowserLease(ctx, req.Project, req.ConversationID, req.OwnerID, req.LeaseID)
	if !found || result.Err != nil {
		return fmt.Errorf("owner cleanup outcome is %s: %v", result.State, result.Err)
	}
	if result.State != browserpool.ReleaseClosed && result.State != browserpool.ReleaseDetached {
		return fmt.Errorf("owner cleanup left the view %s", result.State)
	}
	return nil
}
