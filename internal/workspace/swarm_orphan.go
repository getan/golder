package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/cli/workspacecmd"
	"github.com/getan/golder/internal/computeruse"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/panecontrol"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/swarmlease"
	"github.com/getan/golder/internal/tuiosctl"
	"github.com/getan/golder/internal/workerproto"
)

// SwarmWatch is registered before a worker is created. The private endpoint
// and its token identify that particular worker, not an arbitrary pane name.
type SwarmWatch struct {
	OwnerLease string `json:"owner_lease"`
	SessionID  string `json:"session_id"`
	Endpoint   string `json:"endpoint"`
	TokenFile  string `json:"token_file"`
	Project    string `json:"project"`
}

type orphanWatch struct {
	spec       SwarmWatch
	proof      *swarmlease.Watch
	parentDone <-chan bool
	suspended  bool // a stop was attempted; never repeat an uncertain request
	stop       chan struct{}
	once       sync.Once
}

func (w *orphanWatch) cancel() { w.once.Do(func() { close(w.stop) }) }

func validSwarmSession(id string) bool {
	return id != "" && id != "." && id != ".." && filepath.Base(id) == id && !strings.ContainsAny(id, `/\`)
}

// An initial headless workspace starts its worker before its lifecycle socket
// is ready. Its own argv supplies the watch, including when the parent died
// during daemon startup. Other workspace commands do not create such a watch.
func initialSwarmWatch(args []string) (*SwarmWatch, error) {
	if len(args) == 0 || args[0] != "swarm-worker" {
		return nil, nil
	}
	values := make(map[string]string)
	for i := 1; i < len(args); i += 2 {
		if i+1 >= len(args) || !strings.HasPrefix(args[i], "--") || values[args[i]] != "" {
			return nil, errors.New("swarm: invalid initial worker arguments")
		}
		values[args[i]] = args[i+1]
	}
	if values["--owner-lease"] == "" && values["--owner-session"] == "" {
		return nil, nil // older or manually launched worker
	}
	spec := &SwarmWatch{OwnerLease: values["--owner-lease"], SessionID: values["--owner-session"],
		Endpoint: values["--socket"], TokenFile: values["--token-file"], Project: values["--project"]}
	if spec.OwnerLease == "" || !validSwarmSession(spec.SessionID) || spec.Endpoint == "" || spec.TokenFile == "" || spec.Project == "" || values["--owner-pipe"] != "1" {
		return nil, errors.New("swarm: incomplete initial worker ownership")
	}
	return spec, nil
}

// bootstrapOwnerPipe checks the inherited pipe's lease generation first. Only
// EOF after that handshake proves exit; additional data or read errors do not.
func bootstrapOwnerPipe(f *os.File, ownerLease string) (<-chan bool, error) {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil, errors.New("swarm: initial owner pipe is unavailable")
	}
	ready := make(chan error, 1)
	result := make(chan bool, 1)
	go func() {
		reader := bufio.NewReaderSize(f, 256)
		line, err := reader.ReadSlice('\n')
		if err != nil || string(line) != filepath.Base(ownerLease)+"\n" {
			ready <- errors.New("swarm: initial owner pipe identity mismatch")
			close(result)
			return
		}
		ready <- nil
		_, err = reader.ReadByte()
		result <- errors.Is(err, io.EOF)
		close(result)
	}()
	select {
	case err := <-ready:
		if err != nil {
			return nil, err
		}
		return result, nil
	case <-time.After(3 * time.Second):
		_ = f.Close()
		return nil, errors.New("swarm: initial owner pipe identity timed out")
	}
}

func (s *ownerServer) registerSwarmWatch(spec SwarmWatch, requireAlive bool, parentDone <-chan bool) error {
	home := s.home
	if (!requireAlive && parentDone == nil) || !filepath.IsAbs(home) || !validSwarmSession(spec.SessionID) || spec.Project == "" || spec.Endpoint == "" ||
		filepath.Dir(filepath.Clean(spec.TokenFile)) != filepath.Join(home, "swarm", "workers") {
		return errors.New("swarm: incomplete or unsafe owner watch")
	}
	if err := privatepath.CheckFile(spec.TokenFile, 0o600); err != nil {
		return fmt.Errorf("swarm: worker proof unavailable: %w", err)
	}
	proof, err := swarmlease.Open(spec.OwnerLease, filepath.Join(home, "swarm", "owners"), requireAlive)
	if err != nil {
		return err
	}
	w := &orphanWatch{spec: spec, proof: proof, parentDone: parentDone, stop: make(chan struct{})}
	s.mu.Lock()
	if s.watches == nil {
		s.watches = make(map[string]*orphanWatch)
	}
	if _, exists := s.watches[spec.Endpoint]; exists {
		s.mu.Unlock()
		proof.Close()
		return errors.New("swarm: worker endpoint is already watched")
	}
	select {
	case <-s.done:
		s.mu.Unlock()
		proof.Close()
		return errors.New("workspace: lifecycle server is closed")
	default:
	}
	s.watches[spec.Endpoint] = w
	s.wg.Add(1)
	s.mu.Unlock()
	go s.watchSwarmOwner(w)
	return nil
}

func (s *ownerServer) disarmSwarmWatch(endpoint, ownerLease string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.watches[endpoint]
	if w == nil || w.spec.OwnerLease != ownerLease || w.suspended {
		return errors.New("swarm: worker owner watch is not registered")
	}
	w.suspended = true
	return nil
}

func (s *ownerServer) forgetSwarmWatch(endpoint, ownerLease string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.watches[endpoint]
	if w == nil || w.spec.OwnerLease != ownerLease {
		return errors.New("swarm: worker owner watch is not registered")
	}
	delete(s.watches, endpoint)
	w.cancel()
	return nil
}

func (s *ownerServer) watchSwarmOwner(w *orphanWatch) {
	s.runSwarmOwnerWatch(w, s.stopOrphan)
}

func (s *ownerServer) runSwarmOwnerWatch(w *orphanWatch, cleanup func(context.Context, SwarmWatch) error) {
	defer s.wg.Done()
	defer func() {
		w.proof.Close()
		s.mu.Lock()
		if s.watches[w.spec.Endpoint] == w {
			delete(s.watches, w.spec.Endpoint)
		}
		s.mu.Unlock()
	}()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-w.stop:
			return
		case <-ticker.C:
			exited, err := w.proof.OwnerExited()
			if err != nil {
				s.logSwarmCleanup("owner identity could not be verified: " + err.Error())
				return
			}
			if !exited {
				continue
			}
			if w.parentDone != nil {
				select {
				case confirmed := <-w.parentDone:
					if !confirmed {
						s.logSwarmCleanup("initial owner pipe did not confirm exit")
						return
					}
				case <-w.stop:
					return
				case <-s.done:
					return
				}
			}
			s.mu.Lock()
			if s.watches[w.spec.Endpoint] != w {
				s.mu.Unlock()
				return
			}
			suspended := w.suspended
			delete(s.watches, w.spec.Endpoint)
			s.mu.Unlock()
			if suspended {
				s.logSwarmCleanup("owner exited during worker shutdown; outcome is unknown, no request was repeated")
				return
			}
			// Other workers of the same owner must be able to observe the same
			// released lease while this worker is being cancelled.
			w.proof.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			go func() {
				select {
				case <-s.done:
					cancel()
				case <-ctx.Done():
				}
			}()
			err = cleanup(ctx, w.spec)
			cancel()
			if err != nil {
				s.logSwarmCleanup("orphan cleanup was not confirmed: " + err.Error())
			}
			return
		}
	}
}

func (s *ownerServer) logSwarmCleanup(message string) {
	f, err := os.OpenFile(s.record.LogFile, os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		_, _ = fmt.Fprintln(f, "swarm:", message)
		_ = f.Close()
	}
}

// stopOrphan dials only the freshly generated, authenticated worker endpoint.
// It never retries a cancellation or closes a pane after an uncertain result.
func (s *ownerServer) stopOrphan(ctx context.Context, spec SwarmWatch) error {
	token, err := privatepath.ReadFile(spec.TokenFile, 0o600, 256)
	if err != nil {
		return err
	}
	var conn net.Conn
	for {
		conn, err = workerproto.Dial(ctx, spec.Endpoint)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("worker endpoint unavailable: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	session, err := workerproto.NewClientSessionWithToken(conn, strings.TrimSpace(string(token)))
	if err != nil {
		_ = conn.Close()
		return err
	}
	peer := workerproto.NewPeer(session, nil)
	go peer.Serve()
	defer peer.Close()
	var hello manager.WorkerHello
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil {
		return fmt.Errorf("worker identity unavailable: %w", err)
	}
	if hello.PID <= 0 || hello.PaneID == "" || permissions.Canonical(hello.Project) != permissions.Canonical(spec.Project) {
		return errors.New("worker identity does not match its registered project and pane")
	}
	return panecontrol.New(s.record.Socket).WithUnclaimed(s.record.Session, hello.PaneID, func() error {
		client, err := tuiosctl.Dial(ctx, tuiosctl.Options{Socket: s.record.Socket, Session: s.record.Session, Version: "golder-swarm-cleanup"})
		if err != nil {
			return err
		}
		defer client.Close()
		if err := verifyWorkerWindow(ctx, client, hello.PaneID); err != nil {
			return err
		}
		if err := computeruse.VerifyOperatorPanePeer(ctx, conn, client, hello.PaneID); err != nil {
			return fmt.Errorf("swarm: worker process cannot be bound to its pane: %w", err)
		}
		if err := peer.Call(ctx, workerproto.ChannelControl, "worker.cancel", nil, nil); err != nil {
			return fmt.Errorf("worker cancellation not confirmed: %w", err)
		}
		root := filepath.Join(s.home, "swarm", spec.SessionID)
		id, instance := s.record.Session+"/"+hello.PaneID, s.record.Instance+":"+hello.PaneID
		if err := manager.RecordOrphanReceipt(root, id, instance, spec.Endpoint, false); err != nil {
			return fmt.Errorf("worker stopped but its task record could not be saved: %w", err)
		}
		return exitWorkerPane(ctx, peer, client, hello.PaneID, func() error {
			return manager.RecordOrphanReceipt(root, id, instance, spec.Endpoint, true)
		})
	})
}

type swarmPaneClient interface {
	ListWindows(context.Context) (tuiosctl.WindowList, error)
	WaitFor(context.Context, tuiosctl.WaitParams) (tuiosctl.WaitResult, error)
	CloseWindow(context.Context, string) error
}

func verifyWorkerWindow(ctx context.Context, client swarmPaneClient, pane string) error {
	list, err := client.ListWindows(ctx)
	if err != nil || list.Total > len(list.Windows) {
		return errors.New("swarm: worker pane listing is unavailable or incomplete")
	}
	count := 0
	for _, window := range list.Windows {
		if window.WindowID == pane {
			count++
		}
	}
	if count != 1 {
		return errors.New("swarm: exact worker pane identity is unavailable")
	}
	return nil
}

// exitWorkerPane sends exactly one exit request after cancellation and
// only removes a surviving pane after the daemon confirms its process exited.
func exitWorkerPane(ctx context.Context, peer *workerproto.Peer, client swarmPaneClient, pane string, onExited func() error) error {
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.exit", nil, nil); err != nil {
		return fmt.Errorf("worker exit request was not confirmed: %w", err)
	}
	// The worker exits only after the acknowledged control connection closes.
	_ = peer.Close()
	list, err := client.ListWindows(ctx)
	if err != nil || list.Total > len(list.Windows) {
		return errors.New("worker pane state could not be verified")
	}
	present := false
	for _, window := range list.Windows {
		present = present || window.WindowID == pane
	}
	if !present {
		if onExited != nil {
			return onExited()
		}
		return nil // close-on-exit removed the exact pane
	}
	result, err := client.WaitFor(ctx, tuiosctl.WaitParams{Condition: "window-exit", Window: pane, Timeout: 5 * time.Second})
	if err != nil || !result.Matched || result.Window != pane {
		// close-on-exit may have removed the pane between the listing and wait.
		list, listErr := client.ListWindows(ctx)
		if listErr == nil && list.Total <= len(list.Windows) {
			present := false
			for _, window := range list.Windows {
				present = present || window.WindowID == pane
			}
			if !present {
				if onExited != nil {
					return onExited()
				}
				return nil
			}
		}
		return errors.New("worker process exit was not confirmed")
	}
	// Persist the confirmed process exit before closing the last pane: its
	// workspace daemon may stop as a consequence of the close itself.
	if onExited != nil {
		if err := onExited(); err != nil {
			return err
		}
	}
	list, err = client.ListWindows(ctx)
	if err != nil || list.Total > len(list.Windows) {
		return errors.New("worker pane state could not be revalidated after exit")
	}
	count := 0
	for _, window := range list.Windows {
		if window.WindowID == pane {
			count++
			if strings.TrimSpace(window.ForegroundCmd) != "" {
				return errors.New("worker pane has a foreground process after exit")
			}
		}
	}
	if count == 0 {
		return nil
	}
	if count != 1 {
		return errors.New("worker pane identity is ambiguous after exit")
	}
	if err := client.CloseWindow(ctx, pane); err != nil {
		return err
	}
	list, err = client.ListWindows(ctx)
	if err != nil || list.Total > len(list.Windows) {
		return errors.New("worker pane removal could not be confirmed")
	}
	for _, window := range list.Windows {
		if window.WindowID == pane {
			return errors.New("worker pane is still present after close")
		}
	}
	return nil
}

// VerifySwarmWorker binds the authenticated endpoint to the kernel process and
// exact pane before an automatic cancellation can affect it.
func VerifySwarmWorker(ctx context.Context, opts workspacecmd.Options, peer *workerproto.Peer, worker manager.Worker) error {
	client, err := tuiosctl.Dial(ctx, tuiosctl.Options{Socket: opts.Socket, Session: opts.Session, Version: "golder-swarm-cleanup"})
	if err != nil {
		return err
	}
	defer client.Close()
	if err := verifyWorkerWindow(ctx, client, worker.PaneID); err != nil {
		return err
	}
	var hello manager.WorkerHello
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil {
		return err
	}
	if hello.PID != worker.PID || hello.PaneID != worker.PaneID || permissions.Canonical(hello.Project) != permissions.Canonical(worker.Project) {
		return errors.New("swarm: worker identity changed")
	}
	return computeruse.VerifyOperatorPanePeer(ctx, peer.Conn(), client, worker.PaneID)
}

// FinishSwarmWorker is used after the owning controller has confirmed that the
// worker task stopped. The caller must serialize against pane claims.
func FinishSwarmWorker(ctx context.Context, opts workspacecmd.Options, peer *workerproto.Peer, pane string, onExited func() error) error {
	client, err := tuiosctl.Dial(ctx, tuiosctl.Options{Socket: opts.Socket, Session: opts.Session, Version: "golder-swarm-cleanup"})
	if err != nil {
		return err
	}
	defer client.Close()
	if err := verifyWorkerWindow(ctx, client, pane); err != nil {
		return err
	}
	if err := computeruse.VerifyOperatorPanePeer(ctx, peer.Conn(), client, pane); err != nil {
		return err
	}
	confirmed := false
	err = exitWorkerPane(ctx, peer, client, pane, func() error {
		if onExited != nil {
			if err := onExited(); err != nil {
				return err
			}
		}
		confirmed = true
		return nil
	})
	if err != nil && confirmed && ctx.Err() == nil {
		// A last-pane close may end the workspace before the fresh listing.
		// Never infer that from a timeout: both owned endpoints must be gone.
		_, _, running, probeErr := probeOwner(ctx, opts)
		if probeErr == nil && !running {
			return nil
		}
	}
	return err
}

// RegisterSwarmWatch registers a proof before asking the daemon to create a pane.
func RegisterSwarmWatch(ctx context.Context, opts workspacecmd.Options, spec SwarmWatch) error {
	record, err := readOwner(opts)
	if err != nil {
		return err
	}
	_, err = callOwnerRequest(ctx, record, ownerRequest{Action: "swarm-watch", Watch: &spec})
	return err
}

// DisarmSwarmWatch prevents an uncertain manual/normal stop from being retried
// later. The daemon still reports an unknown outcome if the owner dies mid-stop.
func DisarmSwarmWatch(ctx context.Context, opts workspacecmd.Options, endpoint, ownerLease string) error {
	record, err := readOwner(opts)
	if err != nil {
		return err
	}
	_, err = callOwnerRequest(ctx, record, ownerRequest{Action: "swarm-disarm", Watch: &SwarmWatch{Endpoint: endpoint, OwnerLease: ownerLease}})
	return err
}

// ForgetSwarmWatch removes a watch only after cleanup has completed or worker
// creation has been abandoned.
func ForgetSwarmWatch(ctx context.Context, opts workspacecmd.Options, endpoint, ownerLease string) error {
	record, err := readOwner(opts)
	if err == nil {
		_, err = callOwnerRequest(ctx, record, ownerRequest{Action: "swarm-forget", Watch: &SwarmWatch{Endpoint: endpoint, OwnerLease: ownerLease}})
	}
	if err != nil {
		// Closing the last pane can also stop the workspace. Only an
		// unambiguous stopped-owner probe makes a failed forget harmless.
		_, _, running, probeErr := probeOwner(ctx, opts)
		if probeErr == nil && !running {
			return nil
		}
	}
	return err
}
