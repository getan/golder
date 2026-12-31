package tui

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/swarmlease"
)

// FrontendSwarm exposes the existing session-scoped Swarm controller to other
// frontends without changing the TUI's own lifecycle or dispatch paths.
type FrontendSwarm struct {
	controller *swarmController
	owner      *swarmlease.Lease
	wakeMu     sync.Mutex
	pending    map[string]manager.Event
	notified   map[string]bool
}

func NewFrontendSwarm(sessionID, project string, backend manager.Backend, launch manager.WorkerLaunch, creds *provider.CredentialStore, perms *permissions.State) (*FrontendSwarm, error) {
	if backend == nil || perms == nil {
		return nil, errors.New("swarm: backend and permission state are required")
	}
	ownerDir := golderhome.File("swarm/owners")
	if ownerDir == "" {
		return nil, errors.New("swarm: owner directory is unavailable")
	}
	ownerDir, err := filepath.Abs(ownerDir)
	if err != nil {
		return nil, err
	}
	// The workspace backend resolves the state root's existing symlink prefix.
	// Its owner-watch validation must see the exact same canonical directory.
	ownerDir = permissions.Canonical(ownerDir)
	owner, err := swarmlease.New(ownerDir)
	if err != nil {
		return nil, err
	}
	if owned, ok := backend.(interface {
		SetSwarmOwner(*swarmlease.Lease, string)
	}); ok {
		owned.SetSwarmOwner(owner, sessionID)
	} else {
		owner.Close()
		return nil, errors.New("swarm: backend cannot bind an owner lifetime")
	}
	controller, err := newSwarmController(sessionID, project, backend)
	if err != nil {
		owner.Close()
		return nil, err
	}
	controller.perms = perms
	controller.standalone = true
	controller.updateLaunch(launch, creds)
	return &FrontendSwarm{controller: controller, owner: owner}, nil
}

func (s *FrontendSwarm) UpdateLaunch(launch manager.WorkerLaunch, creds *provider.CredentialStore) {
	s.controller.updateLaunch(launch, creds)
}

func (s *FrontendSwarm) CallSwarm(ctx context.Context, raw json.RawMessage) (any, error) {
	return s.controller.CallSwarm(ctx, raw)
}

func (s *FrontendSwarm) Refresh(ctx context.Context) (manager.WorkspaceView, error) {
	err := s.controller.core.SyncRegistry(ctx)
	if _, syncErr := s.controller.core.SyncPending(ctx); err == nil {
		err = syncErr
	}
	s.controller.sweepExpiredWorkers(ctx)
	s.controller.sweepExpiredTasks(ctx)
	return s.controller.scheduleView(), err
}

func (s *FrontendSwarm) View() manager.WorkspaceView { return s.controller.scheduleView() }

// PendingWake mirrors TUI's task-settlement wake filtering without consuming a
// notification until the frontend has successfully started the next turn.
func (s *FrontendSwarm) PendingWake() (manager.Task, bool) {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.pending == nil {
		s.pending = make(map[string]manager.Event)
	}
	for range 64 {
		select {
		case event, ok := <-s.controller.core.WakeEvents():
			if !ok {
				return manager.Task{}, false
			}
			if event.TaskID != "" && len(s.pending) < 64 {
				s.pending[event.TaskID] = event
			}
		default:
			goto drained
		}
	}
drained:
	for id, event := range s.pending {
		task, ok := s.controller.core.Task(id)
		if !ok || task.Attempt != event.Attempt || task.WorkerInstance != event.Instance ||
			(task.Status != manager.TaskReview && task.Status != manager.TaskBlocked && task.Status != manager.TaskFailed) ||
			s.controller.wasObserved(task) || s.notified[swarmTaskStateKey(task)] {
			delete(s.pending, id)
			continue
		}
		return task, true
	}
	return manager.Task{}, false
}

func (s *FrontendSwarm) AcknowledgeWake(task manager.Task) {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.notified == nil || len(s.notified) >= 512 {
		s.notified = make(map[string]bool)
	}
	s.notified[swarmTaskStateKey(task)] = true
	if event, ok := s.pending[task.ID]; ok && event.Attempt == task.Attempt && event.Instance == task.WorkerInstance {
		delete(s.pending, task.ID)
	}
}

func (s *FrontendSwarm) Close() error {
	err := s.controller.Shutdown()
	s.owner.Close()
	return err
}

// InstallFrontendSwarmRouting applies precisely the same routing and execution
// guard used by TUI to a frontend's run configuration.
func InstallFrontendSwarmRouting(cfg *runtime.RunConfig) { installSwarmRouting(cfg) }

// FrontendSwarmRefreshInterval bounds GUI polling without changing TUI refresh.
const FrontendSwarmRefreshInterval = 10 * time.Second
