package managercmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/session"
	"github.com/getan/golder/internal/toolworker"
)

const defaultWorkerTemplate = "read-only"

// managerProject resolves the default once, so a relative argument and a local
// file tool always refer to the same project, even after a session is resumed.
func managerProject(cwd, explicit string) (string, error) {
	var project string
	var err error
	if explicit != "" {
		project, err = localDirectory(cwd, explicit)
	} else if cwd == "" {
		return "", errors.New("cannot resolve the current project directory")
	} else {
		project, err = localDirectory(cwd, session.ProjectRoot(permissions.Canonical(cwd)))
	}
	if err != nil {
		return "", err
	}
	state := golderhome.Dir()
	if permissions.InsideResolved(project, state) || permissions.InsideResolved(state, project) {
		return "", errors.New("start Manager in a project directory separate from Golder's private state, or pass --project DIR")
	}
	return project, nil
}

func localDirectory(base, raw string) (string, error) {
	if strings.Contains(raw, "://") {
		return "", errors.New("use an existing local directory, not a repository URL")
	}
	abs, err := permissions.AbsAgainst(base, raw)
	if err != nil {
		return "", err
	}
	resolved := permissions.Canonical(abs)
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%q is not an existing local directory", raw)
	}
	return resolved, nil
}

func projectTools(m *manager.Manager, project string, mode *permissions.State) []agentcore.AgentTool {
	tools := run.ProjectFileTools(project, nil)
	for i, tool := range tools {
		tools[i] = projectFileTool{AgentTool: tool, manager: m, project: project, repo: session.ProjectRoot(project), mode: mode}
	}
	// The manager does first-line work itself, so its shell runs ordinary
	// commands (git, tests, builds) exactly as an ordinary session does.
	return append(tools, run.ManagedSessionTools(project, false)...)
}

// projectFileTool is a hard boundary, not a permission prompt. The standard
// file tools can honour extra grants in a normal session; the manager cannot
// use such grants to widen its own project scope or bypass a worker's lease.
type projectFileTool struct {
	agentcore.AgentTool
	manager *manager.Manager
	project string
	repo    string
	mode    *permissions.State
}

// RequiresOperatorConfirmation follows the live mode. Outside ask, consent.go
// denies every tool that declares this requirement, so a static true would leave
// the manager unable to write at all in auto mode.
func (t projectFileTool) RequiresOperatorConfirmation() bool {
	return t.Name() == "apply_patch" && (t.mode == nil || t.mode.Mode() == permissions.Ask)
}

func (t projectFileTool) PrepareCall(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
	return args, t.checkPaths(args)
}

func (t projectFileTool) checkPaths(args json.RawMessage) error {
	if permissions.Canonical(t.project) != t.project {
		return errors.New("the manager project moved; restart Manager before using its file tools")
	}
	paths := judge.TouchedPaths(t.Name(), args)
	if !t.RequiresOperatorConfirmation() {
		// The judge normalizes paths for display. Check the actual spellings
		// passed to the file tools, whose arguments can contain spaces.
		var input struct{ Path json.RawMessage }
		if err := json.Unmarshal(args, &input); err != nil {
			return err
		}
		var single string
		if len(input.Path) == 0 || json.Unmarshal(input.Path, &single) == nil {
			paths = []string{single}
		} else if err := json.Unmarshal(input.Path, &paths); err != nil {
			return err
		}
	}
	if len(paths) == 0 {
		if t.RequiresOperatorConfirmation() {
			return errors.New("supply a valid patch with targets inside the manager project")
		}
		paths = []string{"."}
	}
	for _, path := range paths {
		target := path
		if !filepath.IsAbs(target) {
			target = filepath.Join(t.project, target)
		}
		if !permissions.InsideResolved(t.project, target) {
			return fmt.Errorf("%q is outside the manager project", path)
		}
		for _, spelling := range []string{target, permissions.Canonical(target)} {
			if _, denied := judge.CredentialPathReason(spelling); denied {
				return errors.New("credential material is outside the manager tool scope")
			}
			if _, denied := judge.SecretPathReason(spelling); denied {
				return errors.New("protected state is outside the manager tool scope")
			}
		}
	}
	return nil
}

func (t projectFileTool) Execute(ctx context.Context, id string, args json.RawMessage, update agentcore.ToolUpdateFunc) (result agentcore.AgentToolResult, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	ctx = agenttool.WithProjectOnly(ctx)
	if !t.RequiresOperatorConfirmation() {
		if err := t.checkPaths(args); err != nil {
			return result, err
		}
		return t.AgentTool.Execute(ctx, id, args, update)
	}
	if !agentcore.OperatorConfirmedFor(ctx, id, t.Name(), args) {
		return result, errors.New("a direct manager patch requires exact operator confirmation")
	}
	err = t.manager.WithProjectWrite(ctx, t.repo, func() error {
		if err := t.checkPaths(args); err != nil {
			return err
		}
		// Use a per-call recorder for the file sandbox's write handshake. Do
		// not expose /rewind for these writes: it could undo a worker's later
		// changes outside the patch lease and without rechecking the diff.
		worker := *t.AgentTool.(*toolworker.Tool)
		worker.Snap = agenttool.NewFileSnapshotRecorder()
		native := *worker.Original.(*agenttool.ApplyPatchTool)
		native.Snap = worker.Snap
		worker.Original = &native
		var runErr error
		result, runErr = worker.Execute(ctx, id, args, update)
		return runErr
	})
	return result, err
}
