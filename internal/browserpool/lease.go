package browserpool

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/getan/kitty-browse/browserhost"
)

// ViewIdentity identifies a particular generation of a shared view. Socket and
// logical view ID alone are not sufficient: both are reused after a restart.
type ViewIdentity struct {
	Conversation string
	Instance     string
	ViewID       string
	Socket       string
	BrowserID    string
	HubEpoch     string
	LeaseID      string
}

type ReleaseState string

const (
	ReleaseClosed        ReleaseState = "closed"
	ReleaseDetached      ReleaseState = "detached"
	ReleaseProtected     ReleaseState = "protected"
	ReleaseBusy          ReleaseState = "busy"
	ReleaseReplaced      ReleaseState = "replaced"
	ReleaseNotDispatched ReleaseState = "not_dispatched"
	ReleaseUnknown       ReleaseState = "unknown"
)

type ReleaseResult struct {
	State           ReleaseState
	Err             error
	MetadataRemoved bool
}

type ownedView interface {
	Owns() bool
	KeepAlive(context.Context) func()
	Release(context.Context) (string, error)
}

// ViewLease owns precisely one hub-issued owner capability. Attachments created
// by ReconnectShared do not carry that capability and cannot construct a lease.
// Canceling its owner context stops heartbeat; Release is still required to
// detach promptly. Concurrent callers share one outcome and never resend quit.
type ViewLease struct {
	Identity ViewIdentity
	opts     browserhost.SharedOptions
	view     ownedView
	stop     func()
	inspect  func(context.Context) (string, error)
	mu       sync.Mutex
	done     chan struct{}
	result   ReleaseResult
}

func NewViewLease(owner context.Context, opts browserhost.SharedOptions, conversation, instance string, view *browserhost.RemoteView) (*ViewLease, error) {
	if owner == nil || owner.Err() != nil || view == nil || !view.Owns() || conversation == "" || instance == "" || view.BrowserID == "" || view.HubEpoch == "" || view.OwnerLabel == "" {
		return nil, errors.New("browser lease requires a live owner and an exact view identity")
	}
	id := browserhost.ViewID(conversation, instance)
	if view.Socket != browserhost.ViewSocket(opts.RuntimeDir, id) {
		return nil, errors.New("browser lease endpoint does not match its view identity")
	}
	l := &ViewLease{Identity: ViewIdentity{Conversation: conversation, Instance: instance, ViewID: id, Socket: view.Socket, BrowserID: view.BrowserID, HubEpoch: view.HubEpoch, LeaseID: view.OwnerLabel}, opts: opts, view: view}
	l.stop = view.KeepAlive(owner)
	l.inspect = func(ctx context.Context) (string, error) {
		return browserhost.InspectShared(ctx, opts, id, view.BrowserID, view.HubEpoch)
	}
	return l, nil
}

// Release stops heartbeat before releasing the owner. When the hub accepted a
// close, it confirms only this generation's absence; a timeout or transport
// failure is unknown, and the destructive request is never automatically sent
// a second time. Another owner's live view is a successful detached result.
func (l *ViewLease) Release(ctx context.Context) ReleaseResult {
	if l == nil || ctx == nil {
		return ReleaseResult{State: ReleaseUnknown, Err: errors.New("browser lease or context unavailable")}
	}
	l.mu.Lock()
	if l.done != nil {
		done := l.done
		l.mu.Unlock()
		select {
		case <-done:
			l.mu.Lock()
			result := l.result
			l.mu.Unlock()
			return result
		case <-ctx.Done():
			return ReleaseResult{State: ReleaseUnknown, Err: ctx.Err()}
		}
	}
	l.done = make(chan struct{})
	done := l.done
	l.mu.Unlock()
	if l.stop != nil {
		l.stop()
	}
	result := l.release(ctx)
	l.mu.Lock()
	l.result = result
	close(done)
	l.mu.Unlock()
	return result
}

// Observe reads the exact view generation without sending a release or
// renewing the owner. It is safe after a local explicit close was dispatched.
func (l *ViewLease) Observe(ctx context.Context) (string, error) {
	if l == nil || l.inspect == nil || ctx == nil {
		return "unknown", errors.New("browser lease inspection unavailable")
	}
	return l.inspect(ctx)
}

// StopHeartbeat drops local renewal only. It does not send a close request.
func (l *ViewLease) StopHeartbeat() {
	if l != nil && l.stop != nil {
		l.stop()
	}
}

func (l *ViewLease) release(ctx context.Context) ReleaseResult {
	if err := ctx.Err(); err != nil {
		return ReleaseResult{State: ReleaseNotDispatched, Err: err}
	}
	state, err := l.view.Release(ctx)
	if err != nil {
		return ReleaseResult{State: ReleaseUnknown, Err: err}
	}
	switch state {
	case "detached":
		return ReleaseResult{State: ReleaseDetached}
	case "protected":
		return ReleaseResult{State: ReleaseProtected}
	case "busy":
		return ReleaseResult{State: ReleaseBusy}
	case "closing":
		return l.waitClosed(ctx)
	default:
		return ReleaseResult{State: ReleaseUnknown, Err: errors.New("unrecognized browser release outcome")}
	}
}

func (l *ViewLease) waitClosed(ctx context.Context) ReleaseResult {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		state, err := l.inspect(ctx)
		if err != nil {
			return ReleaseResult{State: ReleaseUnknown, Err: err}
		}
		switch state {
		case "absent":
			return ReleaseResult{State: ReleaseClosed}
		case "replaced":
			return ReleaseResult{State: ReleaseReplaced}
		case "hub_changed":
			return ReleaseResult{State: ReleaseUnknown, Err: errors.New("browser hub changed before view shutdown was confirmed")}
		case "protected":
			return ReleaseResult{State: ReleaseProtected}
		case "closing", "live":
		default:
			return ReleaseResult{State: ReleaseUnknown, Err: errors.New("unrecognized browser inspection outcome")}
		}
		select {
		case <-ctx.Done():
			return ReleaseResult{State: ReleaseUnknown, Err: ctx.Err()}
		case <-tick.C:
		}
	}
}

// WaitForViewClosed observes an exact previously-dispatched release without
// sending another release. A replacement hub is not proof of old process exit.
func WaitForViewClosed(ctx context.Context, opts browserhost.SharedOptions, identity ViewIdentity) ReleaseResult {
	if ctx == nil || identity.ViewID == "" || identity.BrowserID == "" || identity.HubEpoch == "" {
		return ReleaseResult{State: ReleaseUnknown, Err: errors.New("browser view identity is incomplete")}
	}
	l := &ViewLease{inspect: func(ctx context.Context) (string, error) {
		return browserhost.InspectShared(ctx, opts, identity.ViewID, identity.BrowserID, identity.HubEpoch)
	}}
	return l.waitClosed(ctx)
}
