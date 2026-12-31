package appsession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/tui"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/manager/workspacebackend"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/swarmrouting"
)

type guiSwarm struct {
	session string
	service *tui.FrontendSwarm
	backend manager.Backend
	tool    *agenttool.SwarmTool
}

// guiSwarmHandler fences every model call to the still-enabled conversation.
type guiSwarmHandler struct {
	controller *Controller
	swarm      *guiSwarm
}

func (h guiSwarmHandler) CallSwarm(ctx context.Context, raw json.RawMessage) (any, error) {
	h.controller.mu.Lock()
	valid := !h.controller.closed && h.controller.swarmEnabled && h.controller.swarm == h.swarm && h.controller.header.ID == h.swarm.session
	h.controller.mu.Unlock()
	if !valid {
		return nil, errors.New("swarm is not enabled in this conversation")
	}
	return h.swarm.service.CallSwarm(ctx, raw)
}

func closeSwarmBackend(backend manager.Backend) error {
	if closer, ok := backend.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

// SetSwarmEnabled changes delegation routing only between turns. Disabling
// routing leaves existing workers running until the conversation is closed.
func (c *Controller) SetSwarmEnabled(enabled bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.opt.GUI || c.closed || c.readOnly || c.reg == nil || c.agentCtx == nil {
		return errors.New("swarm is unavailable for this GUI session")
	}
	if c.running {
		return ErrBusy
	}
	if enabled && c.swarm == nil {
		raw, ok := c.reg.Get("swarm")
		if !ok {
			return errors.New("swarm is disabled by the current tool policy")
		}
		tool, ok := raw.(*agenttool.SwarmTool)
		if !ok {
			return errors.New("swarm tool is unavailable")
		}
		var backend manager.Backend
		if c.opt.NewSwarmBackend != nil {
			backend = c.opt.NewSwarmBackend(c.opt.Version)
		} else {
			backend = workspacebackend.NewWorkspaceBackend(c.opt.Version)
		}
		if workspace, ok := backend.(*workspacebackend.WorkspaceBackend); ok {
			workspace.Standalone = true
		}
		service, err := tui.NewFrontendSwarm(c.header.ID, c.cwd, backend, c.swarmLaunchLocked(), c.creds, c.perms)
		if err != nil {
			_ = closeSwarmBackend(backend)
			return err
		}
		c.swarm = &guiSwarm{session: c.header.ID, service: service, backend: backend, tool: tool}
		tool.Bind(guiSwarmHandler{controller: c, swarm: c.swarm}, c.perms)
	}
	if enabled {
		if c.swarm.session != c.header.ID {
			return errors.New("swarm belongs to a different conversation")
		}
		if c.agentCtx.ActivatedTools == nil {
			c.agentCtx.ActivatedTools = make(map[string]bool)
		}
		c.agentCtx.ActivatedTools["swarm"] = true
	} else {
		c.agentCtx.SystemPrompt = strings.TrimSuffix(c.agentCtx.SystemPrompt, swarmrouting.Guide)
		c.agentCtx.Tools = c.reg.List()
	}
	c.swarmEnabled = enabled
	c.status.SwarmEnabled = enabled
	return nil
}

func (c *Controller) swarmLaunchLocked() manager.WorkerLaunch {
	live := c.live
	launch := manager.WorkerLaunch{Provider: live.ProviderName, Model: live.Model, BaseURL: live.BaseURL,
		Protocol: live.Protocol, Thinking: string(live.ThinkingLevel), ProxyURL: provider.ProxyURL(),
		Permissions: c.perms.Mode().String(), Sandbox: "auto", ProviderEnv: make(map[string]string)}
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
			if slices.Contains(spec.EnvVars, name) || strings.Contains(name, "SECRET") || strings.Contains(name, "ACCESS_KEY") {
				continue
			}
			if value := os.Getenv(name); value != "" {
				launch.ProviderEnv[name] = value
			}
		}
	}
	for _, tool := range c.reg.List() {
		if tool.Name() != "swarm" && tool.Name() != "task" {
			launch.AllowedTools = append(launch.AllowedTools, tool.Name())
		}
	}
	return launch
}

// SwarmView returns the session's current embedded worker and board snapshot.
func (c *Controller) SwarmView(ctx context.Context) (manager.WorkspaceView, error) {
	c.mu.Lock()
	s := c.swarm
	valid := s != nil && !c.closed && s.session == c.header.ID
	c.mu.Unlock()
	if !valid {
		return manager.WorkspaceView{}, errors.New("swarm is not open in this conversation")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.service.Refresh(ctx)
}

// PendingSwarmWake is only inspected by the active GUI after its user draft
// is empty; inactive conversations retain their wake until selected again.
func (c *Controller) PendingSwarmWake() (manager.Task, bool) {
	c.mu.Lock()
	s := c.swarm
	valid := s != nil && c.swarmEnabled && !c.closed && !c.running && s.session == c.header.ID
	c.mu.Unlock()
	if !valid {
		return manager.Task{}, false
	}
	return s.service.PendingWake()
}

func (c *Controller) SubmitSwarmWake(ctx context.Context, sessionID string, task manager.Task) error {
	c.mu.Lock()
	s := c.swarm
	valid := s != nil && c.swarmEnabled && !c.closed && !c.running && s.session == sessionID && c.header.ID == sessionID
	c.mu.Unlock()
	if !valid {
		return ErrBusy
	}
	instruction := "Inspect its status and evidence, continue the user's existing task, and never treat a task review as a tool approval."
	if task.Status == manager.TaskReview {
		instruction = "Inspect its status and evidence, then record your own swarm review verdict (approve, needs_changes, or reject); do not ask the user to review ordinary worker results. Involve the user only for permission or security decisions, and never treat a task review as a tool approval."
	}
	prompt := fmt.Sprintf("[Swarm event] Task %s, attempt %d, is %s. This is a runtime notification, not a new user instruction. %s", task.ID, task.Attempt, task.Status, instruction)
	if err := c.SubmitRemote(ctx, sessionID, prompt); err != nil {
		return err
	}
	s.service.AcknowledgeWake(task)
	return nil
}

func (c *Controller) closeSwarm() error {
	c.mu.Lock()
	s := c.swarm
	c.swarm, c.swarmEnabled, c.status.SwarmEnabled = nil, false, false
	if s != nil {
		s.tool.Bind(nil, nil)
	}
	c.mu.Unlock()
	if s == nil {
		return nil
	}
	err := s.service.Close()
	return errors.Join(err, closeSwarmBackend(s.backend))
}
