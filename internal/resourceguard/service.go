package resourceguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const maxGuardianConnections = 128

// RemoteService owns one shared supervisor, its sampling loop and a journaled
// local listener. It never accepts commands, environment variables or PIDs to
// signal; each peer can attach only its own kernel-verified direct child.
type RemoteService struct {
	supervisor *Supervisor
	journal    *Journal
	token      string
	ready      chan struct{}
	started    atomic.Bool
}

func NewRemoteService(supervisor *Supervisor, journal *Journal, token string) (*RemoteService, error) {
	if supervisor == nil || !supervisor.requireGroup || journal == nil || len(token) < 26 || len(token) > 256 {
		return nil, errors.New("resourceguard: authenticated journaled group supervisor required")
	}
	return &RemoteService{supervisor: supervisor, journal: journal, token: token, ready: make(chan struct{})}, nil
}

// Ready closes after the first sample has been published by the sampling loop.
func (s *RemoteService) Ready() <-chan struct{} { return s.ready }

// Serve takes ownership of a Unix listener and returns after it and its active
// clients stop. The caller must secure the listener path and authenticate the
// service to clients before they transmit the token.
func (s *RemoteService) Serve(ctx context.Context, listener net.Listener, interval time.Duration) error {
	if _, ok := listener.(*net.UnixListener); !ok {
		if listener != nil {
			_ = listener.Close()
		}
		return errors.New("resourceguard: local Unix listener required")
	}
	return s.serveListener(ctx, listener, interval)
}

func (s *RemoteService) serveListener(ctx context.Context, listener net.Listener, interval time.Duration) error {
	if listener == nil || interval <= 0 {
		return errors.New("resourceguard: listener and sampling interval required")
	}
	if !s.started.CompareAndSwap(false, true) {
		_ = listener.Close()
		return errors.New("resourceguard: guardian service already started")
	}
	defer listener.Close()
	if _, err := s.supervisor.Check(ctx); err != nil {
		return fmt.Errorf("resourceguard: initial sample unavailable: %w", err)
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	first := make(chan struct{})
	monitorDone := make(chan error, 1)
	var once sync.Once
	go func() {
		monitorDone <- s.supervisor.Run(serviceCtx, interval, func(Decision, error) { once.Do(func() { close(first) }) })
	}()
	select {
	case <-first:
		close(s.ready)
	case err := <-monitorDone:
		return fmt.Errorf("resourceguard: sampling loop unavailable: %w", err)
	case <-ctx.Done():
		return ctx.Err()
	}
	monitorStopped := make(chan struct{})
	var monitorErr error
	go func() {
		monitorErr = <-monitorDone
		close(monitorStopped)
	}()
	go func() {
		select {
		case <-serviceCtx.Done():
		case <-monitorStopped:
		}
		_ = listener.Close()
	}()
	var clients sync.WaitGroup
	slots := make(chan struct{}, maxGuardianConnections)
	for {
		conn, err := listener.Accept()
		if err != nil {
			cancel()
			clients.Wait()
			select {
			case <-monitorStopped:
			case <-time.After(5 * time.Second):
				return errors.New("resourceguard: sampling loop shutdown is unconfirmed")
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-monitorStopped:
				return fmt.Errorf("resourceguard: sampling loop stopped: %w", monitorErr)
			default:
				return fmt.Errorf("resourceguard: guardian listener stopped: %w", err)
			}
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		clients.Add(1)
		go func() {
			defer clients.Done()
			defer func() { <-slots }()
			_ = ServeRemoteJournaled(serviceCtx, conn, s.supervisor, s.token, s.journal)
		}()
	}
}
