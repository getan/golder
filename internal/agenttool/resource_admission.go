package agenttool

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/resourceguard"
)

// ResourceAdmission is a trusted host capability, not a tool argument. Its
// reservation precedes security review; that review still authorizes execution.
type ResourceAdmission interface {
	Acquire(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error)
}

var defaultResourceAdmission struct {
	sync.RWMutex
	value ResourceAdmission
}

// SetDefaultResourceAdmission is called by trusted application entry points.
// Library users and tests remain unchanged unless they explicitly install one.
func SetDefaultResourceAdmission(admission ResourceAdmission) {
	defaultResourceAdmission.Lock()
	defaultResourceAdmission.value = admission
	defaultResourceAdmission.Unlock()
}

func DefaultResourceAdmission() ResourceAdmission {
	defaultResourceAdmission.RLock()
	defer defaultResourceAdmission.RUnlock()
	return defaultResourceAdmission.value
}

type resourceTicketKey struct{}
type resourceAdmissionKey struct{}

// ResourceAdmissionFromContext exposes only the trusted run's admission
// capability to derived in-process runs; it is not controlled by tool input.
func ResourceAdmissionFromContext(ctx context.Context) ResourceAdmission {
	admission, _ := ctx.Value(resourceAdmissionKey{}).(ResourceAdmission)
	return admission
}

type resourceTicket struct {
	mu    sync.Mutex
	guard execsess.LaunchGuard
}

func (t *resourceTicket) take() execsess.LaunchGuard {
	t.mu.Lock()
	defer t.mu.Unlock()
	guard := t.guard
	t.guard = nil
	return guard
}

func (t *resourceTicket) release() {
	if guard := t.take(); guard != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		guard.Stop(ctx, resourceguard.Event{})
	}
}

func takeResourceGuard(ctx context.Context) execsess.LaunchGuard {
	t, _ := ctx.Value(resourceTicketKey{}).(*resourceTicket)
	if t == nil {
		return nil
	}
	return t.take()
}

func hasResourceTicket(ctx context.Context) bool {
	_, ok := ctx.Value(resourceTicketKey{}).(*resourceTicket)
	return ok
}

// LocalResourceAdmission is suitable only for an explicitly configured local
// supervisor. It does not claim machine-wide or independent protection.
type LocalResourceAdmission struct {
	Supervisor *resourceguard.Supervisor
	Owner      resourceguard.Identity
}

func (a LocalResourceAdmission) Acquire(ctx context.Context, scope resourceguard.Scope) (execsess.LaunchGuard, error) {
	if a.Supervisor == nil {
		return nil, errors.New("resourceguard: supervisor unavailable")
	}
	return a.Supervisor.AcquireScoped(ctx, a.Owner, scope)
}

// RemoteResourceAdmission uses an authenticated local guardian connection for
// each reservation. Dial is trusted host wiring, never model-provided input.
type RemoteResourceAdmission struct {
	Dial  func(context.Context) (net.Conn, error)
	Token string
}

// GuardianAdmission lazily connects to the per-user guardian. It must only be
// installed by a trusted application entry point, before tool authorization.
type GuardianAdmission struct{ Client *resourceguard.GuardianClient }

func (a GuardianAdmission) Acquire(ctx context.Context, scope resourceguard.Scope) (execsess.LaunchGuard, error) {
	if a.Client == nil {
		return nil, errors.New("resourceguard: guardian client unavailable")
	}
	conn, token, err := a.Client.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return resourceguard.NewGuardianWorkForScope(ctx, conn, token, scope)
}

func (a RemoteResourceAdmission) Acquire(ctx context.Context, scope resourceguard.Scope) (execsess.LaunchGuard, error) {
	if a.Dial == nil || a.Token == "" {
		return nil, errors.New("resourceguard: remote supervisor unavailable")
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	conn, err := a.Dial(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := conn.(*net.UnixConn); !ok {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, errors.New("resourceguard: authenticated Unix connection required")
	}
	return resourceguard.NewRemoteWorkForScope(ctx, conn, a.Token, scope)
}
