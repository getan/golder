package tui

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/hostcompat"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/resourcepolicy"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/seatbelt"
)

// swarmController belongs to one conversation. Close detaches it for a session
// switch; Shutdown additionally stops workers created by this controller.
type swarmController struct {
	core       *manager.Manager
	project    string
	sessionID  string
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	launch     manager.WorkerLaunch
	creds      *provider.CredentialStore
	perms      *permissions.State
	observed   map[string]bool
	created    map[string]string
	calls      sync.WaitGroup
	pending    int
	closed     bool
	closeDone  chan struct{}
	refresh    chan struct{}
	closeErr   error
	schedules  *workerSchedules
	watchdog   manager.WatchdogState
	boardLimit int
	// standalone is set only by non-TUI frontends whose window is not the
	// inherited terminal pane, even if they inherited multiplexer variables.
	standalone bool
}

func newSwarmController(sessionID, project string, backend manager.Backend) (*swarmController, error) {
	if sessionID == "" || sessionID == "." || sessionID == ".." || filepath.Base(sessionID) != sessionID || strings.ContainsAny(sessionID, `/\\`) {
		return nil, errors.New("invalid session identity")
	}
	// A nested working directory is an actual security boundary. Expanding it
	// to the repository root would give workers access the owner did not grant.
	project = permissions.Canonical(project)
	if project == "" {
		return nil, errors.New("cannot resolve the current project")
	}
	if info, err := os.Stat(project); err != nil || !info.IsDir() {
		return nil, errors.New("current project is not an existing directory")
	}
	if state := golderhome.Dir(); state == "" || permissions.InsideResolved(project, state) || permissions.InsideResolved(state, project) {
		return nil, errors.New("start swarm in a project separate from Golder's private state directory")
	}
	if backend == nil {
		return nil, errors.New("swarm backend is unavailable")
	}
	root := golderhome.File(filepath.Join("swarm", sessionID))
	core, err := manager.NewManager(root, backend)
	if err != nil {
		return nil, err
	}
	if err := core.RequireRevalidation(); err != nil {
		_ = core.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &swarmController{core: core, project: project, sessionID: sessionID, ctx: ctx, cancel: cancel, closeDone: make(chan struct{}), refresh: make(chan struct{}, 1), boardLimit: 120}
	c.schedules = newWorkerSchedules(c)
	return c, nil
}

func (c *swarmController) Close() error {
	return c.close(false)
}

func (c *swarmController) Shutdown() error {
	return c.close(true)
}

func (c *swarmController) close(stopWorkers bool) error {
	c.mu.Lock()
	if c.closed {
		done := c.closeDone
		c.mu.Unlock()
		<-done
		return c.closeErr
	}
	c.closed = true
	c.launch = manager.WorkerLaunch{}
	c.creds = nil
	c.perms = nil
	c.cancel()
	c.mu.Unlock()
	if c.schedules != nil {
		<-c.schedules.done
	}
	c.calls.Wait()
	var err error
	if stopWorkers {
		for id, instance := range c.created {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			stopErr := c.core.StopOwnedWorkerInstance(ctx, id, instance)
			cancel()
			if stopErr != nil && !errors.Is(stopErr, manager.ErrWorkerNotFound) {
				err = errors.Join(err, fmt.Errorf("swarm worker %s: %w", id, stopErr))
			}
		}
	}
	err = errors.Join(err, c.core.Close())
	c.mu.Lock()
	c.closeErr = err
	close(c.closeDone)
	c.mu.Unlock()
	return err
}

// sweepExpiredWorkers runs the same session-scoped cleanup as the background
// refresh. Active tasks and workers with conversation-owned schedules are
// protected; idle workers inside the reuse window stay reusable.
func (c *swarmController) sweepExpiredWorkers(ctx context.Context) manager.WorkerSweepResult {
	return c.sweepExpiredWorkersAt(ctx, time.Now())
}

// sweepExpiredTasks closes old blocked/failed tasks whose worker can no longer
// advance them. Reviews stay deliverable until an operator decides, and live
// workers protect their blocked/review tasks.
func (c *swarmController) sweepExpiredTasks(ctx context.Context) int {
	if c == nil || c.core == nil {
		return 0
	}
	tasks, err := c.core.DismissOrphans(ctx, manager.DismissOrphansRequest{MinAge: manager.OrphanDismissMinAge})
	if err != nil {
		return 0
	}
	return len(tasks)
}

func (c *swarmController) notifyRefresh() {
	if c == nil {
		return
	}
	select {
	case c.refresh <- struct{}{}:
	default:
	}
}

func (c *swarmController) sweepExpiredWorkersAt(ctx context.Context, now time.Time) manager.WorkerSweepResult {
	opts := manager.DefaultWorkerSweepOptions()
	opts.Keep = func(worker manager.Worker) bool {
		return c.schedules != nil && c.schedules.protects(worker.ID)
	}
	result := c.core.SweepWorkers(ctx, now, opts)
	if len(result.Reaped) > 0 {
		c.mu.Lock()
		for _, id := range result.Reaped {
			delete(c.created, id)
		}
		c.mu.Unlock()
	}
	return result
}

func (c *swarmController) discardQueuedIfUnassigned(ctx context.Context, taskID string) error {
	task, ok := c.core.Task(taskID)
	if !ok || task.Status != manager.TaskQueued || task.Attempt != 0 || task.WriteScope.LeaseID != "" {
		return nil
	}
	_, err := c.core.DiscardQueuedTask(ctx, taskID)
	return err
}

func (c *swarmController) updateLaunch(launch manager.WorkerLaunch, creds *provider.CredentialStore) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		launch.ProviderEnv = maps.Clone(launch.ProviderEnv)
		launch.AllowedTools = slices.Clone(launch.AllowedTools)
		c.launch, c.creds = launch, creds
	}
}

func (s *runSession) updateSwarmLaunch() {
	if s == nil || s.swarm == nil || s.live == nil {
		return
	}
	live := s.live
	launch := manager.WorkerLaunch{Provider: live.ProviderName, Model: live.Model, BaseURL: live.BaseURL,
		Protocol: live.Protocol, Thinking: string(live.ThinkingLevel), ProxyURL: provider.ProxyURL(),
		Permissions: s.perms.Mode().String(), Sandbox: "auto", ProviderEnv: make(map[string]string)}
	switch seatbelt.ModeFromEnv() {
	case seatbelt.ModeOff:
		launch.Sandbox = "off"
	case seatbelt.ModeEnforce:
		launch.Sandbox = "enforce"
	}
	if spec, ok := provider.LookupProviderSpec(live.ProviderName); ok {
		if !provider.IsSpecialAuthProvider(spec) {
			launch.BaseURL = provider.ResolveBaseURL(spec, live.BaseURL, os.Getenv)
		}
		for _, name := range provider.WorkerProviderEnvNames(spec) {
			// The selected credential is resolved at dispatch, never copied from
			// another provider's environment or exposed to a worker shell.
			if slices.Contains(spec.EnvVars, name) || strings.Contains(name, "SECRET") || strings.Contains(name, "ACCESS_KEY") {
				continue
			}
			if value := os.Getenv(name); value != "" {
				launch.ProviderEnv[name] = value
			}
		}
	}
	if s.reg != nil {
		for _, tool := range s.reg.List() {
			if tool.Name() != "swarm" && tool.Name() != "task" {
				launch.AllowedTools = append(launch.AllowedTools, tool.Name())
			}
		}
	}
	s.swarm.updateLaunch(launch, s.creds)
}

func (c *swarmController) CallSwarm(ctx context.Context, raw json.RawMessage) (value any, err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("session closed")
	}
	c.calls.Add(1)
	c.mu.Unlock()
	defer c.calls.Done()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer func() { stop(); cancel() }()
	var args struct {
		Action, Name, Goal, Brief, Mode, WorkspaceMode, TaskID, BigTaskID, WorkerID, Instance, QuestionID, Message, Text, Channel, Verdict, ScheduleID, Group string
		Attempt                                                                                                                                               int
		Since                                                                                                                                                 uint64
		MentionsOnly                                                                                                                                          bool
		Comments                                                                                                                                              []string
	}
	if json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid action")
	}
	if swarmActionMutates(args.Action) {
		defer func() {
			if err == nil {
				c.notifyRefresh()
			}
		}()
	}
	switch args.Action {
	case "status":
		return c.statusView(), nil
	case "schedule_list":
		return c.schedules.snapshot(args.WorkerID), nil
	case "schedule_delete":
		if args.WorkerID == "" || args.ScheduleID == "" {
			return nil, errors.New("schedule_delete requires workerId and scheduleId")
		}
		if !c.schedules.delete(args.WorkerID, args.ScheduleID) {
			return nil, errors.New("schedule not found or dispatch is already in progress")
		}
		return map[string]string{"workerId": args.WorkerID, "scheduleId": args.ScheduleID, "status": "deleted"}, nil
	case "discard_queued":
		if args.TaskID != "" {
			task, err := c.core.DiscardQueuedTask(ctx, args.TaskID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"discarded": []string{task.ID}, "count": 1}, nil
		}
		tasks, err := c.core.DiscardOrphanQueuedTasks(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(tasks))
		for _, task := range tasks {
			ids = append(ids, task.ID)
		}
		return map[string]any{"discarded": ids, "count": len(ids)}, nil
	case "board_post":
		if strings.TrimSpace(args.Text) == "" || len(args.Text) > manager.BoardTextMax {
			return nil, errors.New("board_post requires bounded text")
		}
		post, notified, warnings, err := c.core.BoardPost(ctx, manager.BoardRequest{
			Author: "coordinator", Text: args.Text, Channel: args.Channel, Kind: "post", TaskID: args.TaskID,
		})
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"post": post, "seq": post.Seq, "notified": notified,
			"taskId": post.TaskID, "groupId": post.GroupID, "bigTaskId": post.BigTaskID,
			"bigTaskGoalSnapshot": post.BigTaskGoalSnapshot, "taskGoalSnapshot": post.TaskGoalSnapshot,
		}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
		return out, nil
	case "board_read":
		posts, next, hasMore, last, err := c.core.BoardReadFiltered("coordinator", args.Since, args.Since > 0, args.MentionsOnly, manager.BoardReadFilter{
			BigTaskID: args.BigTaskID, TaskID: args.TaskID, Group: args.Group,
		}, 80, 50_000)
		if err != nil {
			return nil, err
		}
		lines := make([]string, len(posts))
		for i, post := range posts {
			lines[i] = manager.BoardPostReadLine(post, 0)
		}
		text := strings.Join(lines, "\n")
		if text == "" {
			text = "(nothing new)"
		}
		return map[string]any{
			"text": text, "last": last, "nextCursor": next, "hasMore": hasMore, "count": len(posts), "posts": posts,
		}, nil
	case "spawn":
		goal := strings.TrimSpace(args.Goal)
		if goal == "" {
			goal = strings.TrimSpace(args.Brief)
		}
		if strings.TrimSpace(args.Name) == "" || goal == "" || len(goal) > 4096 {
			return nil, errors.New("spawn requires a worker name and bounded goal")
		}
		if args.Mode == "" {
			args.Mode = "read"
		}
		if args.Mode != "read" && args.Mode != "write" {
			return nil, errors.New("mode must be read or write")
		}
		workspaceMode := args.WorkspaceMode
		if workspaceMode == "" {
			workspaceMode = manager.WorkspaceModeShared
		}
		if workspaceMode != manager.WorkspaceModeShared && workspaceMode != manager.WorkspaceModeWorktree {
			return nil, errors.New("workspaceMode must be shared or worktree")
		}
		if workspaceMode == manager.WorkspaceModeWorktree && args.Mode != "write" {
			return nil, errors.New("workspaceMode=worktree is only available for write workers")
		}
		c.sweepExpiredWorkers(ctx)
		c.sweepExpiredTasks(ctx)
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, errors.New("session closed")
		}
		active := c.pending
		tasks := c.core.Tasks()
		for _, worker := range c.core.Workers() {
			if manager.WorkerCountsTowardLimit(worker) || manager.WorkerHasActiveTask(tasks, worker.ID) {
				active++
			}
		}
		if active >= runtime.MaxSubagents() {
			c.mu.Unlock()
			return nil, errors.New("worker limit reached; reuse or stop an existing worker")
		}
		c.pending++
		launch, creds, perms := c.launch, c.creds, c.perms
		launch.OwnerSchedule = c.handleWorkerSchedule
		launch.ProviderEnv, launch.AllowedTools = maps.Clone(c.launch.ProviderEnv), slices.Clone(c.launch.AllowedTools)
		c.mu.Unlock()
		defer func() { c.mu.Lock(); c.pending--; c.mu.Unlock() }()
		var resourceNotices []string
		if err := resourcepolicy.Acquire(ctx, "worker "+args.Name, func(message string) {
			resourceNotices = append(resourceNotices, message)
			fmt.Fprintln(os.Stderr, "golder: "+message)
		}); err != nil {
			return nil, err
		}
		if perms != nil {
			mode := perms.Mode()
			if mode == permissions.ReadOnly {
				return nil, errors.New("worker creation is unavailable in read-only mode")
			}
			launch.Permissions = mode.String()
			launch.ResolvePermissions = func() string {
				if c.ctx.Err() != nil {
					return ""
				}
				return perms.Mode().String()
			}
		}
		if creds != nil {
			launch.APIKey = creds.GetAPIKey(ctx, launch.Provider)
			selected := launch.Provider
			launch.ResolveAPIKey = func(ctx context.Context) string { return creds.GetAPIKey(ctx, selected) }
		}
		if spec, ok := provider.LookupProviderSpec(launch.Provider); ok && launch.APIKey != "" {
			if launch.ProviderEnv == nil {
				launch.ProviderEnv = make(map[string]string)
			}
			for _, name := range spec.EnvVars {
				launch.ProviderEnv[name] = launch.APIKey
			}
		}
		template := "read-only"
		if args.Mode == "write" {
			template = "coding"
		}
		createReq := manager.CreateWorkerRequest{Name: args.Name, Project: c.project, Template: template, Launch: &launch, WorkspaceMode: workspaceMode}
		if c.standalone || hostcompat.Resolve(os.Getenv).Multiplexer != hostcompat.MuxGolder {
			digest := sha256.Sum256([]byte(c.sessionID + "\x00" + args.Name))
			createReq.Workspace = fmt.Sprintf("sw-%x", digest[:10])
			createReq.RequireNewWorkspace = true
		}
		worker, err := c.core.CreateWorker(ctx, createReq)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.created == nil {
			c.created = make(map[string]string)
		}
		c.created[worker.ID] = worker.WorkerInstance
		c.mu.Unlock()
		out := map[string]any{"workerId": worker.ID, "instance": worker.WorkerInstance, "status": worker.Status,
			"providerReadiness": worker.ProviderState, "providerIssue": worker.ProviderIssue, "dispatchable": worker.Dispatchable(),
			"project": worker.Project, "workspaceMode": worker.WorkspaceMode}
		if worker.WorktreeBranch != "" {
			out["worktree"] = worker.Worktree
			out["worktreeBranch"] = worker.WorktreeBranch
			out["worktreeBase"] = worker.WorktreeBase
		}
		if len(resourceNotices) > 0 {
			out["resourceNotice"] = strings.Join(resourceNotices, "; ")
		}
		if !worker.Dispatchable() {
			return out, nil
		}
		if err := c.checkWorkerBinding(worker.ID, worker.WorkerInstance); err != nil {
			return nil, fmt.Errorf("worker %s was created but not assigned: %w", worker.ID, err)
		}
		req := manager.CreateTaskRequest{Goal: goal, Mode: args.Mode, WorkspaceNote: manager.WorkerWorkspaceNote(worker)}
		if args.Mode == "write" {
			req.Repo = worker.Project
		}
		task, err := c.core.CreateTask(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("worker %s created, but task creation failed: %w", worker.ID, err)
		}
		assigned, err := c.core.AssignTaskInstance(ctx, task.ID, worker.ID, worker.WorkerInstance)
		if err != nil {
			cleanupErr := c.discardQueuedIfUnassigned(ctx, task.ID)
			if cleanupErr != nil {
				return nil, fmt.Errorf("worker %s and task %s created, but assignment failed: %w (queued task cleanup failed: %v)", worker.ID, task.ID, err, cleanupErr)
			}
			return nil, fmt.Errorf("worker %s and task %s created, but assignment failed: %w", worker.ID, task.ID, err)
		}
		out["taskId"], out["attempt"], out["taskStatus"] = assigned.ID, assigned.Attempt, assigned.Status
		return out, nil
	case "assign":
		goal := strings.TrimSpace(args.Goal)
		if goal == "" {
			goal = strings.TrimSpace(args.Brief)
		}
		if args.WorkerID == "" || args.Instance == "" || goal == "" || len(goal) > 4096 {
			return nil, errors.New("assign requires workerId, instance and a bounded goal")
		}
		worker, err := c.core.EnsureWorkerDispatchable(ctx, args.WorkerID, args.Instance)
		if err != nil {
			c.notifyRefresh()
			return nil, err
		}
		if err := c.checkWorkerBinding(args.WorkerID, args.Instance); err != nil {
			return nil, err
		}
		mode, err := manager.ResolveWorkerTaskMode(worker, args.Mode)
		if err != nil {
			return nil, err
		}
		args.Mode = mode
		if name := strings.TrimSpace(args.Name); name != "" && name != worker.Name {
			renamed, err := c.core.RenameWorkerInstance(ctx, args.WorkerID, args.Instance, name)
			if err != nil {
				return nil, err
			}
			worker = renamed
		}
		req := manager.CreateTaskRequest{Goal: goal, Mode: args.Mode, WorkspaceNote: manager.WorkerWorkspaceNote(worker)}
		if args.Mode == "write" {
			req.Repo = worker.Project
		}
		task, err := c.core.CreateTask(ctx, req)
		if err != nil {
			return nil, err
		}
		assigned, err := c.core.AssignTaskInstance(ctx, task.ID, args.WorkerID, args.Instance)
		if err != nil {
			cleanupErr := c.discardQueuedIfUnassigned(ctx, task.ID)
			if cleanupErr != nil {
				return nil, fmt.Errorf("task %s was queued but not assigned: %w (queued task cleanup failed: %v)", task.ID, err, cleanupErr)
			}
			return nil, fmt.Errorf("task %s was queued but not assigned: %w", task.ID, err)
		}
		return assigned, nil
	case "rename":
		if args.WorkerID == "" || args.Instance == "" || strings.TrimSpace(args.Name) == "" {
			return nil, errors.New("rename requires workerId, instance and name")
		}
		if err := c.checkWorkerBinding(args.WorkerID, args.Instance); err != nil {
			return nil, err
		}
		worker, err := c.core.RenameWorkerInstance(ctx, args.WorkerID, args.Instance, strings.TrimSpace(args.Name))
		if err != nil {
			return nil, err
		}
		return map[string]any{"workerId": worker.ID, "instance": worker.WorkerInstance, "name": worker.Name,
			"status": worker.Status, "dispatchable": worker.Dispatchable()}, nil
	case "wait":
		if args.TaskID == "" {
			return nil, errors.New("wait requires taskId")
		}
		wait, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		task, err := c.core.Wait(wait, args.TaskID)
		if errors.Is(err, context.DeadlineExceeded) {
			worker, ok := c.core.WorkersByID(task.Assignee)
			return swarmWaitSnapshot(task, worker, ok, time.Now()), nil
		}
		if err == nil {
			c.markObserved(task)
		}
		return task, err
	case "send":
		return c.core.SendMessageAttempt(ctx, args.TaskID, "send", args.Message, args.Attempt, args.Instance)
	case "answer":
		if args.Attempt < 1 || args.Instance == "" || args.QuestionID == "" {
			return nil, errors.New("answer requires a question, attempt and worker instance")
		}
		return c.core.AnswerQuestion(ctx, manager.AnswerRequest{TaskID: args.TaskID, QuestionID: args.QuestionID,
			Answer: args.Message, Attempt: args.Attempt, WorkerInstance: args.Instance})
	case "review":
		if args.Attempt < 1 || args.Instance == "" || len(args.Comments) > 8 {
			return nil, errors.New("review requires an attempt, worker instance and at most eight comments")
		}
		return c.core.ReviewTask(ctx, args.TaskID, manager.ReviewRequest{Verdict: args.Verdict, Attempt: args.Attempt, WorkerInstance: args.Instance, Comments: args.Comments})
	case "reopen":
		task, ok := c.core.Task(args.TaskID)
		if !ok {
			return nil, manager.ErrTaskNotFound
		}
		if err := c.checkWorkerBinding(task.Assignee, args.Instance); err != nil {
			return nil, err
		}
		return c.core.ReopenTaskAttempt(ctx, args.TaskID, args.Attempt, args.Instance)
	case "stop":
		if args.WorkerID == "" || args.Instance == "" {
			return nil, errors.New("stop requires workerId and instance")
		}
		if err := c.core.StopWorkerInstance(ctx, args.WorkerID, args.Instance); err != nil {
			return nil, err
		}
		return map[string]string{"workerId": args.WorkerID, "status": "stopped"}, nil
	default:
		return nil, errors.New("unknown action")
	}
}

func swarmWaitSnapshot(task manager.Task, worker manager.Worker, hasWorker bool, now time.Time) map[string]any {
	out := map[string]any{"taskId": task.ID, "status": task.Status, "waiting": true}
	if hasWorker {
		out["workerStatus"] = worker.Status
		if !worker.LastSeenAt.IsZero() {
			out["heartbeatSecondsAgo"] = max(0, int(now.Sub(worker.LastSeenAt).Seconds()))
		}
	}
	if task.Progress.LastTool != "" {
		out["lastTool"] = task.Progress.LastTool
	}
	activeTool := task.Progress.ActiveTool
	if name, elapsed := manager.TaskActiveToolElapsed(task, now); name != "" {
		activeTool = name
		out["toolElapsedSeconds"] = max(0, int(elapsed.Seconds()))
	}
	if activeTool != "" {
		out["activeTool"] = activeTool
	}
	lastProgress := task.Progress.LastProgressAt
	if lastProgress.IsZero() {
		lastProgress = task.UpdatedAt
	}
	if !lastProgress.IsZero() {
		out["lastProgressSecondsAgo"] = max(0, int(now.Sub(lastProgress).Seconds()))
	}
	if stalled, elapsed, warning := manager.TaskStallInfo(task, now); stalled {
		out["stalled"] = true
		out["stalledSeconds"] = max(0, int(elapsed.Seconds()))
		out["warning"] = warning
	}
	return out
}

func (c *swarmController) checkWorkerBinding(workerID, instance string) error {
	worker, ok := c.core.WorkersByID(workerID)
	if !ok || instance == "" || worker.WorkerInstance != instance {
		return errors.New("worker instance changed; inspect status before retrying")
	}
	if worker.WorkspaceMode == manager.WorkspaceModeWorktree && worker.WorktreeSource != c.project {
		return errors.New("worktree belongs to another project; create a new worker")
	}
	c.mu.Lock()
	launch, perms := c.launch, c.perms
	c.mu.Unlock()
	if perms != nil && worker.PermissionMode != perms.Mode().String() {
		return errors.New("session permissions changed; create a new worker with the current policy")
	}
	if worker.Provider != launch.Provider || worker.Model != launch.Model {
		return errors.New("session provider or model changed; create a new worker for the current route")
	}
	return nil
}

func swarmTaskStateKey(task manager.Task) string {
	return fmt.Sprintf("%s/%d/%s/%s", task.ID, task.Attempt, task.WorkerInstance, manager.TaskStateKey(task))
}

func (c *swarmController) markObserved(task manager.Task) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.observed == nil || len(c.observed) >= 512 {
		c.observed = make(map[string]bool)
	}
	c.observed[swarmTaskStateKey(task)] = true
}

func (c *swarmController) wasObserved(task manager.Task) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.observed[swarmTaskStateKey(task)]
}

func (s *runSession) attachSwarm(c *swarmController) error {
	if s == nil || s.reg == nil || s.agentCtx == nil || s.perms == nil {
		return errors.New("session tools are unavailable")
	}
	if c == nil || c.ctx.Err() != nil {
		return errors.New("swarm session was closed")
	}
	tool, ok := s.reg.Get("swarm")
	if !ok {
		return errors.New("swarm is disabled by the current tool policy")
	}
	swarm, ok := tool.(*agenttool.SwarmTool)
	if !ok {
		return errors.New("swarm tool is unavailable")
	}
	s.swarm, s.swarmMode = c, true
	c.mu.Lock()
	c.perms = s.perms
	c.mu.Unlock()
	s.updateSwarmLaunch()
	swarm.Bind(c, s.perms)
	if s.agentCtx.ActivatedTools == nil {
		s.agentCtx.ActivatedTools = make(map[string]bool)
	}
	s.agentCtx.ActivatedTools["swarm"] = true
	return nil
}

// shutdownSwarm is only used when this TUI exits, not when switching sessions.
func (s *runSession) shutdownSwarm() error {
	if s == nil {
		return nil
	}
	var err error
	if s.swarm != nil {
		err = s.swarm.Shutdown()
	}
	s.closeSwarm()
	if s.swarmOwner != nil {
		s.swarmOwner.Close()
		s.swarmOwner = nil
	}
	return err
}

func (s *runSession) closeSwarm() {
	if s == nil {
		return
	}
	if s.swarmLifeCancel != nil {
		s.swarmLifeCancel()
		s.swarmLifeCancel = nil
	}
	if s.swarm == nil {
		return
	}
	if tool, ok := s.reg.Get("swarm"); ok {
		if swarm, ok := tool.(*agenttool.SwarmTool); ok {
			swarm.Bind(nil, nil)
		}
	}
	_ = s.swarm.Close()
	s.swarm, s.swarmMode = nil, false
	if s.agentCtx != nil && s.reg != nil {
		s.agentCtx.SystemPrompt = strings.TrimSuffix(s.agentCtx.SystemPrompt, swarmRoutingGuide)
		s.agentCtx.Tools = s.reg.List()
	}
}

var _ agenttool.SwarmHandler = (*swarmController)(nil)
var _ agentcore.AgentTool = (*agenttool.SwarmTool)(nil)

func (c *swarmController) postBoardAsUser(ctx context.Context, text, channel string, general bool) (manager.BoardPost, []string, []string, error) {
	taskID := ""
	if general {
		taskID = "general"
	}
	return c.core.BoardPost(ctx, manager.BoardRequest{Author: "you", Text: text, Channel: channel, Kind: "post", TaskID: taskID})
}

func swarmActionMutates(action string) bool {
	switch action {
	case "spawn", "assign", "rename", "send", "answer", "review", "reopen", "stop", "discard_queued", "schedule_delete", "board_post":
		return true
	}
	return false
}

// watchdogProbe reports whether an alert is due without consuming it. When no
// alert is due it still commits quiet-clock/signature state so stale issues
// clear promptly.
func (c *swarmController) watchdogProbe(now time.Time, view manager.WorkspaceView) string {
	c.mu.Lock()
	state := c.watchdog
	c.mu.Unlock()
	observed := manager.ObserveWatchdog(now, view, state)
	c.mu.Lock()
	c.watchdog = observed
	c.mu.Unlock()
	return manager.WatchdogDue(now, view, observed)
}

// watchdogCommit consumes one due alert and records a watchdog board post.
func (c *swarmController) watchdogCommit(now time.Time, view manager.WorkspaceView) string {
	c.mu.Lock()
	state := c.watchdog
	c.mu.Unlock()
	next, alert := manager.AcknowledgeWatchdog(now, view, state)
	c.mu.Lock()
	c.watchdog = next
	c.mu.Unlock()
	if alert != "" {
		ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
		defer cancel()
		_, _, _, _ = c.core.BoardPost(ctx, manager.BoardRequest{Author: "monitor", Text: alert, Kind: "watchdog"})
	}
	return alert
}
