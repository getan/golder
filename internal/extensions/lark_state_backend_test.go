//go:build unix

package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getan/golder/extension"
)

type leasedLarkFixture struct {
	cat   Catalog
	call  func(context.Context, extension.Call) (extension.Result, error)
	close func() error
}

func (f *leasedLarkFixture) Catalog(context.Context) (Catalog, error) { return f.cat, nil }
func (f *leasedLarkFixture) Call(ctx context.Context, c extension.Call, _ func(extension.Progress)) (extension.Result, error) {
	return f.call(ctx, c)
}
func (f *leasedLarkFixture) GetPrompt(context.Context, string, map[string]string) (string, error) {
	return "prompt", nil
}
func (f *leasedLarkFixture) ReadResource(context.Context, string) (string, error) {
	return "resource", nil
}
func (f *leasedLarkFixture) Close() error {
	if f.close != nil {
		return f.close()
	}
	return nil
}

func callScopedStateTestBackendFor(t *testing.T, command string, open func(context.Context, context.Context) (backend, error)) *callScopedStateBackend {
	t.Helper()
	cfg := SourceConfig{Transport: "stdio", StateDir: true, Command: command, stateHome: sourceHome(SourceRef{Kind: "mcp", ID: filepath.Base(command)})}
	b := newCallScopedStateBackend(context.Background(), cfg, "", t.TempDir(), &logBuffer{}, func() {}, func() error { return nil })
	b.open = open
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func callScopedStateTestBackend(t *testing.T, open func(context.Context, context.Context) (backend, error)) *callScopedStateBackend {
	return callScopedStateTestBackendFor(t, "/native/golder-lark", open)
}

func larkStateTestCatalog() Catalog {
	return Catalog{Tools: []extension.ToolSpec{{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
}

func TestLarkStateBackendQueuesWithoutHoldingIdleLease(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	var active, peak, opens, closes atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	open := func(context.Context, context.Context) (backend, error) {
		opens.Add(1)
		n := active.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		return &leasedLarkFixture{cat: larkStateTestCatalog(), call: func(ctx context.Context, c extension.Call) (extension.Result, error) {
			if c.ID == "first" {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return extension.Result{}, ctx.Err()
				}
			}
			return extension.Text(c.ID), nil
		}, close: func() error { active.Add(-1); closes.Add(1); return nil }}, nil
	}
	a, b := callScopedStateTestBackend(t, open), callScopedStateTestBackend(t, open)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, backend := range []*callScopedStateBackend{a, b} {
		if _, err := backend.Catalog(ctx); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(filepath.Dir(a.cfg.stateHome), ".lock")
	unlock, err := lockState(path)
	if err != nil {
		t.Fatalf("idle logical connections retained a lifetime lock: %v", err)
	}
	unlock()
	firstDone := make(chan error, 1)
	go func() { _, err := a.Call(ctx, extension.Call{ID: "first", Tool: "echo"}, nil); firstDone <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first call did not start")
	}
	if _, err := lockState(path); !errors.Is(err, errStateInUse) {
		t.Fatalf("active call did not exclude setup/reset: %v", err)
	}
	queued := make(chan struct{}, 1)
	secondCtx, cancelSecond := context.WithCancel(ctx)
	secondDone := make(chan error, 1)
	go func() {
		_, err := b.Call(secondCtx, extension.Call{ID: "cancelled", Tool: "echo"}, func(extension.Progress) { queued <- struct{}{} })
		secondDone <- err
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("second call did not enter a cancellable queue")
	}
	cancelSecond()
	select {
	case err := <-secondDone:
		var before *stateNotDispatchedError
		if !errors.Is(err, context.Canceled) || !errors.As(err, &before) || opens.Load() != 3 {
			t.Fatalf("cancelled queue launched a child or lost not-dispatched classification: opens=%d err=%v", opens.Load(), err)
		}
	case <-ctx.Done():
		t.Fatal("cancelled queue did not return")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if _, err := b.Call(ctx, extension.Call{ID: "second", Tool: "echo", PolicyApproved: true}, nil); err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 1 || opens.Load() != closes.Load() {
		t.Fatalf("state writers overlapped or children leaked: peak=%d opens=%d closes=%d", peak.Load(), opens.Load(), closes.Load())
	}
}

func TestCallScopedStateBackendQueuesManagedDaemonHelper(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	var active, peak, opens, closes atomic.Int32
	entered, release := make(chan struct{}, 1), make(chan struct{})
	open := func(context.Context, context.Context) (backend, error) {
		opens.Add(1)
		n := active.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		return &leasedLarkFixture{cat: larkStateTestCatalog(), call: func(ctx context.Context, c extension.Call) (extension.Result, error) {
			if c.ID == "first" {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return extension.Result{}, ctx.Err()
				}
			}
			return extension.Text(c.ID), nil
		}, close: func() error { active.Add(-1); closes.Add(1); return nil }}, nil
	}
	a, b := callScopedStateTestBackendFor(t, "/native/golder-bilibili", open), callScopedStateTestBackendFor(t, "/native/golder-bilibili", open)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, backend := range []*callScopedStateBackend{a, b} {
		if _, err := backend.Catalog(ctx); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(filepath.Dir(a.cfg.stateHome), ".lock")
	if unlock, err := lockState(path); err != nil {
		t.Fatalf("idle managed helper retained a lifetime lock: %v", err)
	} else {
		unlock()
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := a.Call(ctx, extension.Call{ID: "first", Tool: "echo"}, nil)
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first Bilibili call did not start")
	}
	queued := make(chan struct{}, 1)
	secondCtx, cancelSecond := context.WithCancel(ctx)
	secondDone := make(chan error, 1)
	go func() {
		_, err := b.Call(secondCtx, extension.Call{ID: "cancelled", Tool: "echo"}, func(extension.Progress) {
			select {
			case queued <- struct{}{}:
			default:
			}
		})
		secondDone <- err
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("second Bilibili call did not enter a cancellable queue")
	}
	cancelSecond()
	select {
	case err := <-secondDone:
		var before *stateNotDispatchedError
		if !errors.Is(err, context.Canceled) || !errors.As(err, &before) || opens.Load() != 3 {
			t.Fatalf("cancelled queue launched a helper or lost not-dispatched classification: opens=%d err=%v", opens.Load(), err)
		}
	case <-ctx.Done():
		t.Fatal("cancelled queue did not return")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if _, err := b.Call(ctx, extension.Call{ID: "second", Tool: "echo"}, nil); err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 1 || opens.Load() != closes.Load() {
		t.Fatalf("Bilibili helpers overlapped or leaked: peak=%d opens=%d closes=%d", peak.Load(), opens.Load(), closes.Load())
	}
}

func TestLarkStateBackendRevalidatesAfterQueueAndBeforeDispatch(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	var calls atomic.Int32
	b := callScopedStateTestBackend(t, func(context.Context, context.Context) (backend, error) {
		return &leasedLarkFixture{cat: larkStateTestCatalog(), call: func(context.Context, extension.Call) (extension.Result, error) {
			calls.Add(1)
			return extension.Text("ok"), nil
		}}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := b.Catalog(ctx); err != nil {
		t.Fatal(err)
	}
	if err := privateStateParent(b.cfg.stateHome); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockState(filepath.Join(filepath.Dir(b.cfg.stateHome), ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	queued := make(chan struct{}, 1)
	var revoked atomic.Bool
	b.check = func() error {
		if revoked.Load() {
			return errors.New("source fingerprint changed while waiting")
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.Call(ctx, extension.Call{Tool: "echo"}, func(extension.Progress) { queued <- struct{}{} })
		done <- err
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("call did not queue")
	}
	revoked.Store(true)
	unlock()
	if err := <-done; err == nil || calls.Load() != 0 {
		t.Fatalf("queued call ignored revocation: calls=%d err=%v", calls.Load(), err)
	}
	revoked.Store(false)
	b.open = func(context.Context, context.Context) (backend, error) {
		return &leasedLarkFixture{cat: Catalog{Tools: []extension.ToolSpec{{Name: "echo", InputSchema: json.RawMessage(`{"type":"string"}`)}}}, call: func(context.Context, extension.Call) (extension.Result, error) {
			calls.Add(1)
			return extension.Text("bad"), nil
		}}, nil
	}
	if _, err := b.Call(ctx, extension.Call{Tool: "echo"}, nil); err == nil || calls.Load() != 0 {
		t.Fatal("per-call restart dispatched with a changed schema")
	}
}

func TestStateLeaseWaitsForConfirmedChildExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	unlock, err := lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	exited, cleaned := make(chan struct{}), make(chan struct{})
	lease := &stateOperationLease{path: path, exited: exited, unlock: unlock}
	if finishStateLease(lease, func() { close(cleaned) }) {
		t.Fatal("an unconfirmed child exit released the state lease")
	}
	if _, err := lockState(path); !errors.Is(err, errStateInUse) {
		t.Fatalf("another writer entered while cleanup was pending: %v", err)
	}
	close(exited)
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("child exit did not release pending cleanup")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	unlock2, err := lockStateContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
	unlock2() // Release is idempotent; never unlock a reused descriptor.
}

func TestCallScopedStatePolicyCoversManagedHelpersAndExplicitOptIn(t *testing.T) {
	for _, helper := range managedCallScopedStateHelpers {
		c := SourceConfig{Transport: "stdio", Command: "/native/" + executableName(helper), StateDir: true, stateHome: "/private/home"}
		if !callScopedState(c) {
			t.Fatalf("managed helper %q was not selected for call-scoped state", helper)
		}
		if isLarkStateHelper(c) != (helper == "golder-lark") {
			t.Fatalf("Lark helper classification changed for %q", helper)
		}
	}
	explicit := SourceConfig{Transport: "stdio", Command: "/native/third-party-mcp", StateDir: true, stateHome: "/private/home", CallScopedState: true}
	if !callScopedState(explicit) {
		t.Fatal("explicit call_scoped_state opt-in was not selected")
	}
	base := SourceConfig{Transport: "stdio", Command: "/native/golder-lark", StateDir: true, stateHome: "/private/home"}
	for _, c := range []SourceConfig{
		{Transport: "stdio", Command: "/native/third-party-mcp", StateDir: true, stateHome: "/private/home"},
		{Transport: "http", Command: base.Command, StateDir: true, stateHome: base.stateHome},
		{Runtime: "rpc", Command: base.Command, StateDir: true, stateHome: base.stateHome},
		{Transport: "stdio", Command: base.Command},
		{Transport: "stdio", Command: "/native/third-party-mcp", CallScopedState: true},
	} {
		if callScopedState(c) {
			t.Fatalf("unrelated source opted into call-scoped state: %+v", c)
		}
	}
}

func TestCallScopedStateConfigRequiresStateDirAndStdio(t *testing.T) {
	ref := SourceRef{Kind: "mcp", ID: "third-party"}
	for name, cfg := range map[string]SourceConfig{
		"without state_dir": {Enabled: true, Transport: "stdio", Command: "/native/third-party", CallScopedState: true},
		"http transport":    {Enabled: true, Transport: "http", URL: "https://example.com/mcp", CallScopedState: true},
	} {
		if err := validateConfig(ref, cfg); err == nil {
			t.Fatalf("%s: call_scoped_state was accepted without a stdio state_dir helper", name)
		}
	}
	ok := SourceConfig{Enabled: true, Transport: "stdio", Command: "/native/third-party", StateDir: true, CallScopedState: true}
	if err := validateConfig(ref, ok); err != nil {
		t.Fatalf("valid call_scoped_state opt-in was rejected: %v", err)
	}
}

func TestLarkStateBackendPreservesExactApprovalAndNeverReplays(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	want := extension.Call{ID: "exact-call", Tool: "echo", Arguments: json.RawMessage(`{"value":"reviewed"}`), OperatorConfirmed: true, PolicyApproved: true}
	var calls int
	b := callScopedStateTestBackend(t, func(context.Context, context.Context) (backend, error) {
		return &leasedLarkFixture{cat: larkStateTestCatalog(), call: func(_ context.Context, got extension.Call) (extension.Result, error) {
			calls++
			if got.ID != want.ID || got.Tool != want.Tool || string(got.Arguments) != string(want.Arguments) || got.OperatorConfirmed != want.OperatorConfirmed || got.PolicyApproved != want.PolicyApproved {
				t.Fatalf("call-scoped transport changed exact authorization: %+v", got)
			}
			return extension.Result{}, errors.New("connection lost after dispatch")
		}}, nil
	})
	if _, err := b.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := b.Call(context.Background(), want, nil)
	var before *stateNotDispatchedError
	if err == nil || errors.As(err, &before) || calls != 1 {
		t.Fatalf("unknown execution was replayed or mislabeled: calls=%d err=%v", calls, err)
	}
}

func TestLarkStateBackendPreservesCallAndCleanupErrors(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	callErr := errors.New("call failed")
	closeErr := errors.New("cleanup failed")
	b := callScopedStateTestBackend(t, func(context.Context, context.Context) (backend, error) {
		return &leasedLarkFixture{
			cat: larkStateTestCatalog(),
			call: func(context.Context, extension.Call) (extension.Result, error) {
				return extension.Result{}, callErr
			},
			close: func() error { return closeErr },
		}, nil
	})
	b.catalog = larkStateTestCatalog()
	_, err := b.Call(context.Background(), extension.Call{Tool: "echo"}, nil)
	if !errors.Is(err, callErr) || !errors.Is(err, closeErr) {
		t.Fatalf("lost call or cleanup error: %v", err)
	}
}
