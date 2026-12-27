package resourceguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/getan/golder/internal/workerproto"
)

const guardianProtocolVersion = 1

// ServeRemote supervises a single authenticated local launcher's reservation.
// The peer's kernel identity, never a request field, establishes the owner.
// The host must own the supervisor's sampling loop and listener lifecycle.
func ServeRemote(ctx context.Context, conn net.Conn, supervisor *Supervisor, token string) error {
	return serveRemote(ctx, conn, supervisor, token, nil)
}

// ServeRemoteJournaled persists outstanding reservations before granting them.
// Production listeners must use this form to fail closed after guardian loss.
func ServeRemoteJournaled(ctx context.Context, conn net.Conn, supervisor *Supervisor, token string, journal *Journal) error {
	if journal == nil {
		if conn != nil {
			_ = conn.Close()
		}
		return errors.New("resourceguard: guardian journal unavailable")
	}
	return serveRemote(ctx, conn, supervisor, token, journal)
}

func serveRemote(ctx context.Context, conn net.Conn, supervisor *Supervisor, token string, journal *Journal) error {
	if conn == nil || supervisor == nil || token == "" {
		if conn != nil {
			_ = conn.Close()
		}
		return errors.New("resourceguard: remote supervisor unavailable")
	}
	owner, err := PeerIdentity(ctx, conn, supervisor.sampler)
	if err != nil {
		_ = conn.Close()
		return err
	}
	if err := authenticateGuardianClient(ctx, conn, supervisor.sampler, token, owner); err != nil {
		_ = conn.Close()
		return err
	}
	return serveRemoteWithJournal(ctx, conn, supervisor, owner, token, journal)
}

type remoteServer struct {
	ctx          context.Context
	supervisor   *Supervisor
	owner        Identity
	peer         *workerproto.Peer
	mu           sync.Mutex
	work         *Work
	reserving    bool
	cleaned      bool
	journal      *Journal
	journalBegun bool
}

func serveRemoteAuthenticated(ctx context.Context, conn net.Conn, supervisor *Supervisor, owner Identity, token string) error {
	return serveRemoteWithJournal(ctx, conn, supervisor, owner, token, nil)
}

func serveRemoteWithJournal(ctx context.Context, conn net.Conn, supervisor *Supervisor, owner Identity, token string, journal *Journal) error {
	session, err := workerproto.NewServerSessionWithToken(conn, token)
	if err != nil {
		_ = conn.Close()
		return err
	}
	serverCtx, cancel := context.WithCancel(ctx)
	h := &remoteServer{ctx: serverCtx, supervisor: supervisor, owner: owner, journal: journal}
	h.peer = workerproto.NewPeer(session, h)
	go h.peer.Serve()
	select {
	case <-ctx.Done():
	case <-h.peer.Done():
	}
	cancel()
	h.mu.Lock()
	work, cleaned := h.work, h.cleaned
	h.mu.Unlock()
	if work != nil && !cleaned {
		// A disconnected owner cannot prove that its group is still pinned.
		// Keep the reservation, and never guess a process to signal.
		work.Quarantine()
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		work.Stop(cleanup, Event{})
		stop()
	}
	_ = h.peer.Close()
	return nil
}

func (h *remoteServer) Handle(_ context.Context, channel workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
	if channel != workerproto.ChannelControl || len(raw) > 1024 {
		return nil, errors.New("resourceguard: invalid supervisor request")
	}
	if method == "status" {
		status := h.supervisor.Status()
		status.ProtocolVersion = guardianProtocolVersion
		// A generic health probe must not disclose other sessions' labels.
		status.Jobs = nil
		status.Decision.Warnings = nil
		return json.Marshal(status)
	}
	if method == "reserve" {
		var request struct {
			Version int   `json:"version"`
			Scope   Scope `json:"scope"`
		}
		if err := json.Unmarshal(raw, &request); err != nil || request.Version != guardianProtocolVersion || request.Scope.Validate() != nil {
			return nil, errors.New("resourceguard: invalid scope metadata")
		}
		h.mu.Lock()
		if h.work != nil || h.reserving {
			h.mu.Unlock()
			return nil, errors.New("resourceguard: reservation already requested")
		}
		h.reserving = true
		h.mu.Unlock()
		work, err := h.supervisor.AcquireScoped(h.ctx, h.owner, request.Scope)
		if err == nil {
			err = work.BindGroup(remoteGroupStopper{peer: h.peer})
		}
		begun := false
		if err == nil && h.journal != nil {
			err = h.journal.Begin()
			begun = err == nil
		}
		h.mu.Lock()
		h.reserving = false
		if err == nil && h.ctx.Err() == nil {
			h.work = work
			h.journalBegun = begun
			h.mu.Unlock()
			return json.RawMessage(`{}`), nil
		}
		h.mu.Unlock()
		if work != nil {
			outcome := work.Stop(context.Background(), Event{})
			if begun && outcome.Cleanup.KnownGone && !outcome.Cleanup.Unknown {
				_ = h.journal.End()
			}
		}
		if err == nil {
			err = h.ctx.Err()
		}
		return nil, err
	}
	h.mu.Lock()
	work := h.work
	h.mu.Unlock()
	if work == nil {
		return nil, errors.New("resourceguard: no reservation")
	}
	switch method {
	case "attach":
		var req struct {
			PID int `json:"pid"`
		}
		if err := json.Unmarshal(raw, &req); err != nil || req.PID <= 1 {
			return nil, errors.New("resourceguard: invalid child identity")
		}
		if err := work.AttachPID(h.ctx, req.PID); err != nil {
			return nil, err
		}
		return json.RawMessage(`{}`), nil
	case "release":
		if err := work.Release(h.ctx, func() error { return nil }); err != nil {
			return nil, err
		}
		return json.RawMessage(`{}`), nil
	case "stop", "complete", "recheck":
		cleanup, cancel := context.WithTimeout(h.ctx, 5*time.Second)
		defer cancel()
		var outcome Outcome
		var err error
		switch method {
		case "stop":
			outcome = work.Stop(cleanup, Event{})
		case "complete":
			outcome = work.Complete(cleanup)
		case "recheck":
			outcome, err = work.RecheckCleanup(cleanup)
		}
		if err != nil {
			return nil, err
		}
		if outcome.Cleanup.KnownGone && !outcome.Cleanup.Unknown {
			h.mu.Lock()
			if !h.cleaned && h.journalBegun {
				err = h.journal.End()
			}
			if err == nil {
				h.cleaned = true
			}
			h.mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(outcome)
	case "quarantine":
		work.Quarantine()
		return json.RawMessage(`{}`), nil
	default:
		return nil, errors.New("resourceguard: unsupported supervisor request")
	}
}

type remoteGroupStopper struct{ peer *workerproto.Peer }

func (s remoteGroupStopper) SignalOwnedGroup(ctx context.Context, force bool) error {
	raw, _ := json.Marshal(struct {
		Force bool `json:"force"`
	}{force})
	return s.peer.Call(ctx, workerproto.ChannelControl, "signal", raw, nil)
}

// RemoteWork is one connection-bound reservation. Its signal handler accepts
// no PID: it can only use the local launcher's already-pinned group capability.
type RemoteWork struct {
	peer        *workerproto.Peer
	mu          sync.Mutex
	group       GroupStopper
	stopping    bool
	released    bool
	quarantined bool
	finished    bool
}

// NewRemoteWork reserves capacity before the caller performs security review.
// A failed or canceled reserve closes the connection, canceling the server's
// pending admission rather than allowing a late command to start.
func NewRemoteWork(ctx context.Context, conn net.Conn, token string) (*RemoteWork, error) {
	return NewRemoteWorkForScope(ctx, conn, token, Scope{})
}

// NewRemoteWorkForScope carries bounded correlation labels, not authorization.
func NewRemoteWorkForScope(ctx context.Context, conn net.Conn, token string, scope Scope) (*RemoteWork, error) {
	return newAuthenticatedRemoteWork(ctx, conn, token, scope, NewSystemSampler())
}

// NewGuardianWorkForScope also verifies that a legacy guardian without live
// policy reload is enforcing the currently configured budgets. This check is
// made on the same authenticated connection that obtains the reservation.
func NewGuardianWorkForScope(ctx context.Context, conn net.Conn, token string, scope Scope) (*RemoteWork, error) {
	sampler := NewSystemSampler()
	return newAuthenticatedRemoteWorkWithCheck(ctx, conn, token, scope, sampler, func(status Status) error {
		return compatibleGuardianPolicy(ctx, status, sampler, UserLimits)
	})
}

func compatibleGuardianPolicy(ctx context.Context, status Status, sampler Sampler, load func(uint64) (Limits, error)) error {
	if status.ProtocolVersion != guardianProtocolVersion {
		return errors.New("resourceguard: incompatible guardian protocol; command not started")
	}
	if status.PolicyError != "" {
		return fmt.Errorf("%w: guardian policy invalid; command not started: %s", ErrInvalidConfig, status.PolicyError)
	}
	if status.PolicyReloadSupported {
		return nil
	}
	host, err := sampler.Host(ctx)
	if err != nil {
		return fmt.Errorf("resourceguard: cannot verify legacy guardian policy: %w", err)
	}
	desired, err := load(host.Total)
	if err != nil {
		return err
	}
	if desired != status.Limits {
		return errors.New("resourceguard: existing guardian does not support live policy reload and its limits differ from the configured policy; command not started; safely restart the guardian after active work is confirmed stopped")
	}
	return nil
}

// ProbeRemote authenticates a guardian before requesting its aggregate health.
// It does not acquire a reservation or authorize any command.
func ProbeRemote(ctx context.Context, conn net.Conn, token string) (Status, error) {
	return probeRemote(ctx, conn, token, NewSystemSampler())
}

func probeRemote(ctx context.Context, conn net.Conn, token string, sampler Sampler) (Status, error) {
	if conn == nil || token == "" {
		return Status{}, errors.New("resourceguard: remote supervisor unavailable")
	}
	if err := authenticateGuardianServer(ctx, conn, sampler, token); err != nil {
		_ = conn.Close()
		return Status{}, err
	}
	session, err := workerproto.NewClientSessionWithToken(conn, token)
	if err != nil {
		_ = conn.Close()
		return Status{}, err
	}
	peer := workerproto.NewPeer(session, nil)
	go peer.Serve()
	defer peer.Close()
	var status Status
	if err := peer.Call(ctx, workerproto.ChannelControl, "status", json.RawMessage(`{}`), &status); err != nil {
		return Status{}, err
	}
	if status.ProtocolVersion != guardianProtocolVersion {
		return Status{}, errors.New("resourceguard: incompatible guardian protocol")
	}
	return status, nil
}

func newAuthenticatedRemoteWork(ctx context.Context, conn net.Conn, token string, scope Scope, sampler Sampler) (*RemoteWork, error) {
	return newAuthenticatedRemoteWorkWithCheck(ctx, conn, token, scope, sampler, nil)
}

func newAuthenticatedRemoteWorkWithCheck(ctx context.Context, conn net.Conn, token string, scope Scope, sampler Sampler, check func(Status) error) (*RemoteWork, error) {
	if conn == nil || token == "" {
		return nil, errors.New("resourceguard: remote supervisor unavailable")
	}
	if err := scope.Validate(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := authenticateGuardianServer(ctx, conn, sampler, token); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return newRemoteWorkUnverifiedWithCheck(ctx, conn, token, scope, check)
}

// The unverified transport is restricted to in-process protocol tests. A host
// must authenticate the peer before sending its token on a real connection.
func newRemoteWorkUnverified(ctx context.Context, conn net.Conn, token string, scope Scope) (*RemoteWork, error) {
	return newRemoteWorkUnverifiedWithCheck(ctx, conn, token, scope, nil)
}

func newRemoteWorkUnverifiedWithCheck(ctx context.Context, conn net.Conn, token string, scope Scope, check func(Status) error) (*RemoteWork, error) {
	if conn == nil || token == "" {
		return nil, errors.New("resourceguard: remote supervisor unavailable")
	}
	session, err := workerproto.NewClientSessionWithToken(conn, token)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	work := &RemoteWork{}
	work.peer = workerproto.NewPeer(session, workerproto.HandlerFunc(work.handle))
	go work.peer.Serve()
	if check != nil {
		var status Status
		if err := work.peer.Call(ctx, workerproto.ChannelControl, "status", json.RawMessage(`{}`), &status); err != nil {
			_ = work.peer.Close()
			return nil, fmt.Errorf("resourceguard: guardian policy status unavailable; command not started: %w", err)
		}
		if err := check(status); err != nil {
			_ = work.peer.Close()
			return nil, err
		}
	}
	request, err := json.Marshal(struct {
		Version int   `json:"version"`
		Scope   Scope `json:"scope"`
	}{guardianProtocolVersion, scope})
	if err != nil {
		_ = work.peer.Close()
		return nil, err
	}
	if err := work.peer.Call(ctx, workerproto.ChannelControl, "reserve", request, nil); err != nil {
		_ = work.peer.Close()
		return nil, fmt.Errorf("resourceguard: remote reservation failed: %w", err)
	}
	go work.watchDisconnect()
	return work, nil
}

// A lost supervisor can no longer grant new work. While this launcher still
// owns a pinned group, it also attempts bounded local cleanup; if the launcher
// itself dies the server retains the reservation as unknown instead.
func (w *RemoteWork) watchDisconnect() {
	<-w.peer.Done()
	w.mu.Lock()
	if w.finished || !w.released || w.group == nil {
		w.mu.Unlock()
		return
	}
	w.stopping = true
	group := w.group
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = group.SignalOwnedGroup(ctx, false)
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return
	}
	w.mu.Lock()
	finished := w.finished
	w.mu.Unlock()
	if !finished {
		_ = group.SignalOwnedGroup(ctx, true)
	}
}

func (w *RemoteWork) finishConnection() {
	w.mu.Lock()
	w.finished = true
	w.mu.Unlock()
	_ = w.peer.Close()
}

func (w *RemoteWork) RequiresGroupAnchor() bool { return true }

func (w *RemoteWork) BindGroup(group GroupStopper) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if group == nil || w.group != nil || w.stopping || w.quarantined {
		return errors.New("resourceguard: group anchor cannot be bound")
	}
	w.group = group
	return nil
}

func (w *RemoteWork) handle(ctx context.Context, channel workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
	if channel != workerproto.ChannelControl || method != "signal" || len(raw) > 128 {
		return nil, errors.New("resourceguard: invalid group request")
	}
	var req struct {
		Force bool `json:"force"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.group == nil || w.quarantined {
		return nil, errors.New("resourceguard: pinned group unavailable")
	}
	w.stopping = true
	if err := w.group.SignalOwnedGroup(ctx, req.Force); err != nil {
		return nil, err
	}
	return json.RawMessage(`{}`), nil
}

func (w *RemoteWork) AttachPID(ctx context.Context, pid int) error {
	w.mu.Lock()
	ready := w.group != nil && !w.stopping && !w.quarantined
	w.mu.Unlock()
	if !ready {
		return errors.New("resourceguard: pinned group unavailable")
	}
	raw, _ := json.Marshal(struct {
		PID int `json:"pid"`
	}{pid})
	err := w.peer.Call(ctx, workerproto.ChannelControl, "attach", raw, nil)
	w.invalidateTransport(err)
	return err
}

func (w *RemoteWork) Release(ctx context.Context, start func() error) error {
	if start == nil {
		return errors.New("resourceguard: launch barrier unavailable")
	}
	if err := w.peer.Call(ctx, workerproto.ChannelControl, "release", json.RawMessage(`{}`), nil); err != nil {
		w.invalidateTransport(err)
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping || w.quarantined || w.released || w.group == nil || ctx.Err() != nil {
		return errors.New("resourceguard: work stopped before launch barrier")
	}
	w.released = true // a failed write can have partial effects
	if err := start(); err != nil {
		return fmt.Errorf("resourceguard: launch state unknown: %w", err)
	}
	return nil
}

func (w *RemoteWork) outcome(ctx context.Context, method string) (Outcome, error) {
	var outcome Outcome
	if err := w.peer.Call(ctx, workerproto.ChannelControl, method, json.RawMessage(`{}`), &outcome); err != nil {
		w.invalidateTransport(err)
		return Outcome{Cleanup: CleanupResult{Unknown: true, Estimated: true}, EffectUnknown: true}, err
	}
	return outcome, nil
}

func (w *RemoteWork) invalidateTransport(err error) {
	if err == nil {
		return
	}
	var rpcErr *workerproto.RPCError
	if !errors.As(err, &rpcErr) {
		// A transport failure or deadline has unknown dispatch state. Closing
		// activates local anchored-group cleanup and prevents any replay.
		go func() { _ = w.peer.Close() }()
	}
}

func (w *RemoteWork) Stop(ctx context.Context, _ Event) Outcome {
	outcome, err := w.outcome(ctx, "stop")
	if err == nil && outcome.Cleanup.KnownGone && !outcome.Cleanup.Unknown {
		w.finishConnection()
	}
	return outcome
}

func (w *RemoteWork) Complete(ctx context.Context) Outcome {
	outcome, _ := w.outcome(ctx, "complete")
	return outcome
}

func (w *RemoteWork) RecheckCleanup(ctx context.Context) (Outcome, error) {
	outcome, err := w.outcome(ctx, "recheck")
	if err == nil && outcome.Cleanup.KnownGone && !outcome.Cleanup.Unknown {
		w.finishConnection()
	}
	return outcome, err
}

func (w *RemoteWork) Quarantine() {
	w.mu.Lock()
	w.quarantined = true
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.peer.Call(ctx, workerproto.ChannelControl, "quarantine", json.RawMessage(`{}`), nil); err != nil {
		_ = w.peer.Close()
	}
}
