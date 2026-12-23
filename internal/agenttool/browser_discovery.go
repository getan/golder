package agenttool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserbinding"
	"github.com/getan/golder/internal/browserctl"
)

const maxBrowserCandidates = 32

type browserInstance struct {
	Socket   string          `json:"socket"`
	Selected bool            `json:"selected"`
	Info     browserctl.Info `json:"info"`
}

type browserDiscoveryFailure struct {
	Socket string `json:"socket"`
	Error  string `json:"error"`
}

type browserDiscovery struct {
	Instances []browserInstance         `json:"instances"`
	Failures  []browserDiscoveryFailure `json:"unavailable,omitempty"`
	Truncated bool                      `json:"truncated,omitempty"`
	// Cleaned is the number of dead empty-shell browser panes this scan closed.
	Cleaned          int `json:"-"`
	RecordsCleaned   int `json:"-"`
	CleanupUnknown   int `json:"-"`
	CleanupProtected int `json:"-"`
}

func canonicalBrowserSocket(path string) string {
	if path == "" {
		return ""
	}
	if pipe, ok := canonicalPipeEndpoint(path); ok {
		return pipe
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// validBrowserMetadataEndpoint accepts a filesystem socket only when it is in
// one of this workspace's browser directories. A named pipe is accepted only
// when the record's own conversation/instance identity derives that exact pipe,
// so repository metadata cannot point discovery at another local pipe.
func validBrowserMetadataEndpoint(root string, meta browserMetadata) bool {
	if _, ok := canonicalPipeEndpoint(meta.Socket); ok {
		return checkSessionBrowserRecord(root, meta) == nil
	}
	return validBrowserSocketLocation(root, meta.Socket)
}

// Discover only two shallow workspace directories, not profile directories or
// arbitrary machine-wide sockets. The explicitly configured endpoint is also
// included (it may deliberately live outside the workspace).
//
// A browser whose socket had to move out of the workspace (see browser_paths.go)
// is found through the small metadata record .golder/browser keeps for it, and
// only when that record names a socket golder could have created for this
// workspace — a repository cannot redirect discovery elsewhere.
func browserCandidatePaths(cwd, selected string) ([]string, bool) {
	paths := make([]string, 0, maxBrowserCandidates)
	seen := map[string]bool{}
	truncated := false
	add := func(path string) {
		abs := canonicalBrowserSocket(path)
		if !seen[abs] {
			seen[abs] = true
			paths = append(paths, abs)
		}
	}
	if selected != "" {
		add(selected)
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return paths, false
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return paths, false
	}
	for _, dir := range []string{filepath.Join(root, ".golder", "browser"), filepath.Join(root, ".golder")} {
		// A workspace entry must not redirect discovery into another directory.
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || !insidePath(root, real) {
			continue
		}
		f, err := os.Open(real)
		if err != nil {
			continue
		}
		// Bound filesystem work as well as probes, even in a huge directory.
		entries, _ := f.ReadDir(256)
		_ = f.Close()
		if len(entries) == 256 {
			truncated = true
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			switch {
			case strings.HasSuffix(entry.Name(), ".sock"):
				if entry.Type()&os.ModeSocket == 0 {
					continue // never follow a symlink or probe a regular file
				}
				if len(paths) == maxBrowserCandidates {
					return paths, true
				}
				add(filepath.Join(real, entry.Name()))
			case strings.HasSuffix(entry.Name(), ".browser.json"):
				meta, err := readBrowserMetadata(filepath.Join(real, entry.Name()))
				if err != nil || !validBrowserMetadataEndpoint(root, meta) {
					continue
				}
				if len(paths) == maxBrowserCandidates {
					return paths, true
				}
				add(meta.Socket)
			}
		}
	}
	return paths, truncated
}

// BrowserWorkspaceAvailable is a cheap registration check. Liveness is checked
// by list/open, not while serializing the tool schema.
func BrowserWorkspaceAvailable(cwd string) bool {
	paths, _ := browserCandidatePaths(cwd, "")
	return len(paths) != 0
}

// BrowserWorkspaceSocketPaths returns the bounded, validated browser endpoints
// discoverable from a workspace, including short runtime sockets named by its
// owner-only metadata records. GUI rendering uses the same discovery boundary
// as the browser tool instead of scanning only literal .sock directory entries.
func BrowserWorkspaceSocketPaths(cwd string) []string {
	paths, _ := browserCandidatePaths(cwd, "")
	return append([]string(nil), paths...)
}

func discoverBrowsers(ctx context.Context, cwd, selected string) browserDiscovery {
	paths, truncated := browserCandidatePaths(cwd, selected)
	return discoverBrowserPaths(ctx, paths, truncated, selected)
}

func discoverBrowserPaths(ctx context.Context, paths []string, truncated bool, selected string) browserDiscovery {
	out := browserDiscovery{Instances: []browserInstance{}, Truncated: truncated}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	selected = canonicalBrowserSocket(selected)
	for _, path := range paths {
		if ctx.Err() != nil {
			out.Truncated = true
			break
		}
		c, err := browserctl.Dial(path) // retain permission checks for every probe
		if err == nil {
			probe, stop := context.WithTimeout(ctx, 500*time.Millisecond)
			var info browserctl.Info
			info, err = c.Info(probe)
			stop()
			c.CloseIdleConnections()
			if err == nil && (info.APIVersion != browserctl.APIVersion || info.BrowserID == "") {
				err = fmt.Errorf("endpoint is not a compatible %s browser", browserctl.APIVersion)
			}
			if err == nil {
				// Capability schemas are not needed in an instance/tab listing.
				info.Capabilities = nil
				out.Instances = append(out.Instances, browserInstance{Socket: path, Selected: path == selected, Info: info})
				continue
			}
		}
		out.Failures = append(out.Failures, browserDiscoveryFailure{Socket: path, Error: err.Error()})
	}
	return out
}

func (t *BrowserTool) socketPath() string {
	if binding := t.Control.binding(); binding != nil {
		if !t.allowControl && binding.Snapshot().Revision == 0 {
			records, truncated := sessionBrowserRecordsBounded(t.cwd, t.Control.conversation())
			if !truncated && len(records) == 1 {
				binding.Restore(browserbinding.Endpoint{Socket: records[0].Socket, BrowserID: records[0].BrowserID})
			}
		}
		return binding.Snapshot().Endpoint.Socket
	}
	t.tabMu.Lock()
	path := t.boundSocket
	t.tabMu.Unlock()
	if path != "" {
		return path // an explicit attachment overrides the startup environment
	}
	return browserSocket()
}

func (t *BrowserTool) discovery(ctx context.Context) browserDiscovery {
	if t.discover != nil {
		return t.discover(ctx)
	}
	if t.Control != nil && t.Control.conversation() != "" {
		return t.scopedDiscovery(ctx)
	}
	return discoverBrowsers(ctx, t.cwd, t.socketPath())
}

// clearMissingSelection forgets a browser whose socket has disappeared. The
// close path removes the socket and the on-disk record, but the tool's
// session-local selection is memory: without this, list would keep advertising
// a dead selected_socket until the next open or restart.
//
// It deliberately clears only golder's session selection. KITTY_BROWSE_SOCKET
// is an explicit choice by the person launching the process, so a missing path
// there is reported, never silently discarded.
func (t *BrowserTool) clearMissingSelection(d browserDiscovery) {
	// A list that discovered another live browser must not discard an explicit
	// selection and silently switch: the person may be about to attach it.
	// Clearing is for the case this was written for: the selected browser is
	// gone and nothing else is live.
	if len(d.Instances) != 0 || d.Truncated {
		return
	}
	if binding := t.Control.binding(); binding != nil {
		state := binding.Snapshot()
		if _, err := os.Stat(state.Endpoint.Socket); state.Endpoint.Socket != "" && os.IsNotExist(err) {
			binding.Clear(state)
		}
		return
	}
	t.tabMu.Lock()
	bound := t.boundSocket
	if bound != "" {
		if _, err := os.Stat(bound); os.IsNotExist(err) {
			t.boundSocket, t.boundBrowser, t.lastTab, t.lastTargetID = "", "", "", ""
		}
	}
	t.tabMu.Unlock()

	if browserctl.SocketFromEnv() != "" {
		return
	}
	selected := browserSocket()
	if selected == "" {
		return
	}
	if _, err := os.Stat(selected); !os.IsNotExist(err) {
		return
	}
	browserSocketMu.Lock()
	if browserSocketOverride == selected {
		browserSocketOverride = ""
	}
	browserSocketMu.Unlock()
}

func (t *BrowserTool) bind(instance browserInstance) {
	if binding := t.Control.binding(); binding != nil {
		binding.Select(browserbinding.Endpoint{Socket: instance.Socket, BrowserID: instance.Info.BrowserID})
		return
	}
	t.tabMu.Lock()
	if t.boundBrowser != instance.Info.BrowserID || canonicalBrowserSocket(t.boundSocket) != canonicalBrowserSocket(instance.Socket) {
		t.lastTab, t.lastTargetID = "", "" // refs and tab choices belong to the previous browser
	}
	t.boundSocket, t.boundBrowser = instance.Socket, instance.Info.BrowserID
	t.tabMu.Unlock()
}

func (t *BrowserTool) checkBinding(info browserctl.Info) error {
	t.tabMu.Lock()
	id := t.boundBrowser
	t.tabMu.Unlock()
	if binding := t.Control.binding(); binding != nil {
		id = binding.Snapshot().Endpoint.BrowserID
	}
	if id != "" && id != info.BrowserID {
		return fmt.Errorf("selected socket now serves browser %q, not attached browser %q; call list then attach explicitly", info.BrowserID, id)
	}
	return nil
}

func (t *BrowserTool) listInstances(ctx context.Context) agentcore.AgentToolResult {
	d := t.discovery(ctx)
	d = t.reconcileBrowserRecords(ctx, d)
	d = t.cleanupEmptyBrowserPanes(ctx, d)
	t.clearMissingSelection(d)
	return t.listInstancesResult(d)
}

func (t *BrowserTool) listInstancesResult(d browserDiscovery) agentcore.AgentToolResult {
	// Discovery may reveal a saved-profile identity for consent, not its
	// signed-in page titles/URLs to an agent that has not been approved.
	d.Instances = append([]browserInstance(nil), d.Instances...)
	for i := range d.Instances {
		if t.checkProfileAccess(d.Instances[i].Info) != nil {
			d.Instances[i].Info.Tabs = nil
			d.Instances[i].Info.ActiveTabID = ""
			d.Instances[i].Info.ExplicitSelection = nil
		}
	}
	out := map[string]any{"instances": d.Instances, "unavailable": d.Failures, "truncated": d.Truncated,
		"selected_socket": t.socketPath(), "hint": "Use attach with the browserId from instances[].info to select an instance. list never switches browsers."}
	if d.Cleaned > 0 {
		out["cleaned"] = d.Cleaned
	}
	if d.RecordsCleaned > 0 {
		out["records_cleaned"] = d.RecordsCleaned
	}
	if d.CleanupUnknown > 0 {
		out["cleanup_unknown"] = d.CleanupUnknown
	}
	if d.CleanupProtected > 0 {
		out["cleanup_protected"] = d.CleanupProtected
	}
	// Keep the original tab-list shape for an already selected live endpoint.
	for _, instance := range d.Instances {
		if instance.Selected {
			out["browser"], out["backend"], out["tabs"] = instance.Info.BrowserID, instance.Info.Backend, instance.Info.Tabs
			if err := t.checkBinding(instance.Info); err != nil {
				out["selection_error"] = err.Error()
			}
		}
	}
	details := map[string]any{"instances": len(d.Instances)}
	if d.Cleaned > 0 {
		details["cleaned"] = d.Cleaned
	}
	if d.RecordsCleaned > 0 {
		details["records_cleaned"] = d.RecordsCleaned
	}
	if d.CleanupUnknown > 0 {
		details["cleanup_unknown"] = d.CleanupUnknown
	}
	if d.CleanupProtected > 0 {
		details["cleanup_protected"] = d.CleanupProtected
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(tuiosJSON(out))},
		Details: details,
	}
}

func (t *BrowserTool) attach(ctx context.Context, id string) (agentcore.AgentToolResult, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return browserError(fmt.Errorf("attach needs browser: the browserId from list")), nil
	}
	d := t.discovery(ctx) // re-probe, don't trust a cached inventory or supplied path
	for _, instance := range d.Instances {
		if instance.Info.BrowserID == id {
			if err := t.checkProfileAccess(instance.Info); err != nil {
				return browserError(err), nil
			}
			t.bind(instance)
			return agentcore.AgentToolResult{
				Content: agentcore.ContentList{agentcore.NewTextContent(tuiosJSON(map[string]any{
					"attached": id, "socket": instance.Socket, "tabs": instance.Info.Tabs,
				}))},
				Details: map[string]any{"browser": id, "socket": instance.Socket},
			}, nil
		}
	}
	return browserError(fmt.Errorf("browser %q is not among the live discovered instances; call list again", id)), nil
}
