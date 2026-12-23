package agenttool

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserbinding"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/filelock"
)

// ConfigureBrowserSession binds broker tools before a conversation starts or
// changes. Neither model arguments nor workspace metadata supply the identity.
// The returned binding is also held by the GUI controller, not reconstructed
// from tool results. Reconfiguring the same conversation preserves its binding.
func ConfigureBrowserSession(tools []agentcore.AgentTool, id string) *browserbinding.Binding {
	seen := map[*ControlGuard]bool{}
	var binding *browserbinding.Binding
	for _, raw := range tools {
		var g *ControlGuard
		switch t := raw.(type) {
		case *BrowserTool:
			g = t.Control
		case *WorkspaceTool:
			g = t.Control
		case *TuiosTool:
			g = t.Control
		}
		if g == nil || seen[g] {
			continue
		}
		seen[g] = true
		g.mu.Lock()
		if g.browserSession != id {
			if g.continuations != nil {
				g.continuations.Close()
				g.continuations = nil
			}
			g.browserSession = id
			g.browserBinding = nil
			g.browsers = map[string]controlledBrowser{}
			g.browserTakeovers = map[string]browserTakeover{}
			g.browserProfiles = nil
		}
		if binding == nil {
			binding = g.browserBinding
			if binding == nil {
				binding = browserbinding.New(id)
			}
		}
		g.browserBinding = binding
		g.mu.Unlock()
	}
	for _, raw := range tools {
		if t, ok := raw.(*BrowserTool); ok {
			t.tabMu.Lock()
			if t.boundSession != id {
				t.boundSession = id
				t.boundSocket, t.boundBrowser, t.lastTab, t.lastTargetID = "", "", "", ""
			}
			t.tabMu.Unlock()
		}
	}
	if binding == nil {
		binding = browserbinding.New(id)
	}
	return binding
}

// BrowserOwnerIDs identifies only the session-local guards actually owned by
// these tools. It is host bookkeeping, not a model-supplied authorization.
func BrowserOwnerIDs(tools []agentcore.AgentTool) []string {
	seen := make(map[*ControlGuard]bool)
	var ids []string
	for _, raw := range tools {
		var guard *ControlGuard
		switch t := raw.(type) {
		case *BrowserTool:
			guard = t.Control
		case *WorkspaceTool:
			guard = t.Control
		case *TuiosTool:
			guard = t.Control
		}
		if guard != nil && !seen[guard] && guard.id != "" {
			seen[guard] = true
			ids = append(ids, guard.id)
		}
	}
	return ids
}

func (g *ControlGuard) conversation() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.browserSession
}

func (g *ControlGuard) binding() *browserbinding.Binding {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.browserBinding
}

func (g *ControlGuard) selectBrowser(socket string) {
	if binding := g.binding(); binding != nil {
		endpoint := browserbinding.Endpoint{Socket: socket}
		g.mu.Lock()
		for id, browser := range g.browsers {
			if browser.socket == canonicalBrowserSocket(socket) {
				endpoint.BrowserID = id
				break
			}
		}
		g.mu.Unlock()
		binding.Select(endpoint)
	} else {
		setBrowserSocket(socket)
	}
}

func (t *BrowserTool) scopedDiscovery(ctx context.Context) browserDiscovery {
	paths, truncated := browserSessionSocketInventory(t.cwd, t.Control.conversation())
	return discoverBrowserPaths(ctx, paths, truncated, t.socketPath())
}

func sessionBrowserRecords(cwd, conversation string) []browserMetadata {
	records, _ := sessionBrowserRecordsBounded(cwd, conversation)
	return records
}

func sessionBrowserRecordsBounded(cwd, conversation string) ([]browserMetadata, bool) {
	if conversation == "" {
		return nil, false
	}
	dir := browserStateDir(cwd)
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, true
	}
	real, err := filepath.EvalSymlinks(dir)
	if os.IsNotExist(err) {
		return nil, false
	}
	if err != nil || !insidePath(root, real) {
		return nil, true
	}
	f, err := os.Open(real)
	if err != nil {
		return nil, true
	}
	const maxRecordsScanned = 2048
	entries, readErr := f.ReadDir(maxRecordsScanned + 1)
	_ = f.Close()
	truncated := len(entries) > maxRecordsScanned || readErr != nil && !errors.Is(readErr, io.EOF)
	if len(entries) > maxRecordsScanned {
		entries = entries[:maxRecordsScanned]
	}
	var records []browserMetadata
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".browser.json") {
			continue
		}
		meta, err := readBrowserMetadata(filepath.Join(real, entry.Name()))
		if err != nil || entry.Name() != meta.Name+".browser.json" || meta.ConversationID != conversation || checkBrowserRecord(cwd, meta) != nil {
			continue
		}
		records = append(records, meta)
	}
	sort.SliceStable(records, func(i, j int) bool {
		return records[i].UpdatedAt.After(records[j].UpdatedAt)
	})
	unique := make([]browserMetadata, 0, min(len(records), maxBrowserCandidates))
	seen := make(map[string]bool)
	for _, meta := range records {
		key := canonicalBrowserSocket(meta.Socket) + "\x00" + meta.BrowserID + "\x00" + meta.HubEpoch
		if seen[key] {
			continue
		}
		if len(unique) == maxBrowserCandidates {
			truncated = true
			break
		}
		seen[key] = true
		unique = append(unique, meta)
	}
	return unique, truncated
}

// BrowserSessionSocketPaths is also used by GUI discovery: a session sees only
// its own views, never another GUI/TUI conversation's project-default browser.
func BrowserSessionSocketPaths(cwd, conversation string) []string {
	paths, _ := browserSessionSocketInventory(cwd, conversation)
	return paths
}

func browserSessionSocketInventory(cwd, conversation string) ([]string, bool) {
	var paths []string
	seen := make(map[string]bool)
	records, truncated := sessionBrowserRecordsBounded(cwd, conversation)
	for _, meta := range records {
		socket := canonicalBrowserSocket(meta.Socket)
		if !seen[socket] {
			seen[socket] = true
			paths = append(paths, socket)
		}
	}
	return paths, truncated
}

// ConnectSessionBrowser restores an operator surface only for this trusted
// controller's conversation and a validated derived endpoint.
func ConnectSessionBrowser(ctx context.Context, cwd, conversation, socket string) (*browserhost.RemoteView, error) {
	for _, meta := range sessionBrowserRecords(cwd, conversation) {
		if canonicalBrowserSocket(meta.Socket) != canonicalBrowserSocket(socket) {
			continue
		}
		opts, err := browserpool.Options(meta.Profile, browserLoginProfile(cwd, meta.PersistentProfile), "")
		if err != nil {
			return nil, err
		}
		view, err := browserhost.ReconnectShared(ctx, opts, browserhost.ViewID(conversation, meta.Instance))
		if err != nil {
			return nil, err
		}
		if meta.BrowserID == "" || view.BrowserID != meta.BrowserID || meta.HubEpoch != "" && view.HubEpoch != meta.HubEpoch {
			continue
		}
		return view, nil
	}
	return nil, fmt.Errorf("browser is not part of this conversation")
}

// SessionBrowserObserver captures a validated view generation before an
// explicit close. The returned function only observes; it carries no close or
// owner capability and cannot switch to a replacement at the same socket.
func SessionBrowserObserver(cwd, conversation, socket, browserID string) (func(context.Context) (string, error), error) {
	if conversation == "" || socket == "" || browserID == "" {
		return nil, errors.New("browser observation identity is incomplete")
	}
	records, truncated := sessionBrowserRecordsBounded(cwd, conversation)
	if truncated {
		return nil, errors.New("browser inventory is incomplete")
	}
	var selected *browserMetadata
	for i := range records {
		meta := &records[i]
		if canonicalBrowserSocket(meta.Socket) != canonicalBrowserSocket(socket) || meta.BrowserID != browserID || meta.HubEpoch == "" {
			continue
		}
		if selected != nil && (selected.HubEpoch != meta.HubEpoch || selected.Instance != meta.Instance) {
			return nil, errors.New("browser generation is ambiguous")
		}
		selected = meta
	}
	if selected == nil {
		return nil, errors.New("browser generation cannot be verified")
	}
	opts, err := browserpool.Options(selected.Profile, browserLoginProfile(cwd, selected.PersistentProfile), "")
	if err != nil {
		return nil, err
	}
	id, epoch := browserhost.ViewID(conversation, selected.Instance), selected.HubEpoch
	return func(ctx context.Context) (string, error) {
		return browserhost.InspectShared(ctx, opts, id, browserID, epoch)
	}, nil
}

func sessionSpec(g *ControlGuard, cwd string, spec paneSpec) (paneSpec, error) {
	id := g.conversation()
	if id == "" {
		return spec, nil
	}
	if !spec.Embedded && !NativeBrowserLauncherAvailable() {
		return paneSpec{}, fmt.Errorf("session-isolated browser views require Golder's embedded browser host")
	}
	opts, err := browserpool.Options(spec.Profile, browserLoginProfile(cwd, spec.PersistentProfile), spec.ProxyServer)
	if err != nil {
		return paneSpec{}, err
	}
	instance := spec.Name + "/" + spec.PersistentProfile
	viewID := browserhost.ViewID(id, instance)
	spec.ConversationID, spec.Instance = id, instance
	spec.LeaseID = rand.Text()
	spec.Socket = browserhost.ViewSocket(opts.RuntimeDir, viewID)
	spec.RecordName = "view-" + viewID
	for i := range spec.Argv {
		if spec.Argv[i] == "-control-socket" && i+1 < len(spec.Argv) {
			spec.Argv[i+1] = spec.Socket
		}
	}
	if spec.Embedded {
		last := len(spec.Argv) - 1
		args := append([]string{}, spec.Argv[:last]...)
		args = append(args, "-golder-session", id, "-golder-instance", instance, "-golder-lease", spec.LeaseID, "-golder-state-root", filepath.Dir(filepath.Dir(opts.StateDir)))
		spec.Argv = append(args, spec.Argv[last])
	}
	return spec, nil
}

func checkSessionBrowserRecord(root string, meta browserMetadata) error {
	profile, err := persistentBrowserProfile(root, meta.PersistentProfile, false)
	if err != nil {
		return err
	}
	opts, err := browserpool.Options(profile, browserLoginProfile(root, meta.PersistentProfile), "")
	if err != nil {
		return err
	}
	id := browserhost.ViewID(meta.ConversationID, meta.Instance)
	name := "view-" + id
	if meta.OwnerID != "" || meta.HubEpoch != "" || meta.LeaseID != "" {
		if meta.OwnerID == "" || meta.BrowserID == "" || meta.HubEpoch == "" || meta.LeaseID == "" {
			return errors.New("browser record has an incomplete owner generation")
		}
		name = browserGenerationRecordName(id, meta.BrowserID, meta.HubEpoch, meta.OwnerID, meta.LeaseID)
	}
	if meta.Name != name || canonicalBrowserSocket(meta.Profile) != canonicalBrowserSocket(profile) || canonicalBrowserSocket(meta.Socket) != canonicalBrowserSocket(browserhost.ViewSocket(opts.RuntimeDir, id)) {
		return fmt.Errorf("browser record does not match its conversation view")
	}
	return nil
}

func browserGenerationRecordName(viewID, browserID, hubEpoch, ownerID, leaseID string) string {
	sum := sha256.Sum256([]byte(browserID + "\x00" + hubEpoch + "\x00" + ownerID + "\x00" + leaseID))
	return fmt.Sprintf("view-%s-%x", viewID, sum[:12])
}

func leaseIDForRecord(hubEpoch, leaseID string) string {
	if hubEpoch == "" {
		return ""
	}
	return leaseID
}

// browserGenerationRecord derives an immutable metadata name only after the
// private hub confirms the exact endpoint generation. When confirmation is
// unavailable, the legacy record remains discoverable but is never treated as
// sufficient proof for automatic view cleanup.
func browserGenerationRecord(ctx context.Context, cwd string, spec paneSpec, browserID, ownerID string) (string, string) {
	if spec.ConversationID == "" || spec.Instance == "" || spec.LeaseID == "" || browserID == "" || ownerID == "" {
		return spec.RecordName, ""
	}
	opts, err := browserpool.Options(spec.Profile, browserLoginProfile(cwd, spec.PersistentProfile), spec.ProxyServer)
	if err != nil {
		return spec.RecordName, ""
	}
	id := browserhost.ViewID(spec.ConversationID, spec.Instance)
	view, err := browserhost.ReconnectShared(ctx, opts, id)
	if err != nil || view.BrowserID != browserID || view.HubEpoch == "" || canonicalBrowserSocket(view.Socket) != canonicalBrowserSocket(spec.Socket) {
		return spec.RecordName, ""
	}
	return browserGenerationRecordName(id, browserID, view.HubEpoch, ownerID, spec.LeaseID), view.HubEpoch
}

// ForgetBrowserViewRecord removes only the immutable generation/owner record
// after its lease has confirmed the exact view absent. Legacy records lack an
// epoch and owner and are never removed by this path.
func ForgetBrowserViewRecord(cwd string, identity browserpool.ViewIdentity, ownerID string) (bool, error) {
	if cwd == "" || identity.Conversation == "" || identity.Instance == "" || identity.BrowserID == "" || identity.HubEpoch == "" || identity.LeaseID == "" || ownerID == "" {
		return false, errors.New("browser metadata identity is incomplete")
	}
	viewID := browserhost.ViewID(identity.Conversation, identity.Instance)
	if identity.ViewID != viewID {
		return false, errors.New("browser metadata view identity changed")
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false, err
	}
	dir, err := filepath.EvalSymlinks(browserStateDir(cwd))
	if err != nil || !insidePath(root, dir) {
		return false, errors.New("browser metadata directory is unavailable")
	}
	name := browserGenerationRecordName(viewID, identity.BrowserID, identity.HubEpoch, ownerID, identity.LeaseID)
	path := filepath.Join(dir, name+".browser.json")
	unlock, err := filelock.TryAcquire(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	meta, err := readBrowserMetadata(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if checkBrowserRecord(root, meta) != nil || meta.Name != name || meta.ConversationID != identity.Conversation || meta.Instance != identity.Instance || meta.BrowserID != identity.BrowserID || meta.HubEpoch != identity.HubEpoch || meta.LeaseID != identity.LeaseID || meta.OwnerID != ownerID || canonicalBrowserSocket(meta.Socket) != canonicalBrowserSocket(identity.Socket) {
		return false, errors.New("browser metadata no longer matches the closed view")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return false, err
	}
	return true, nil
}
