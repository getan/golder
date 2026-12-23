package appsession

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browserpool"
)

type browserOwnerScope struct{ project, conversation, owner string }
type ownedBrowserKey struct{ socket, browserID, leaseID string }

type browserOwnerLease interface {
	Release(context.Context) browserpool.ReleaseResult
	Observe(context.Context) (string, error)
	StopHeartbeat()
}

type ownedBrowser struct {
	lease      browserOwnerLease
	identity   browserpool.ViewIdentity
	cancel     context.CancelFunc
	unregister func()
	project    string
	owner      string
}

var ownedBrowsers = struct {
	sync.Mutex
	scopes map[browserOwnerScope]map[ownedBrowserKey]*ownedBrowser
}{scopes: make(map[browserOwnerScope]map[ownedBrowserKey]*ownedBrowser)}

// RegisterOwnedSharedBrowser binds a hub-issued owner capability to its GUI
// conversation. Discovery never calls this: a reconnect has no owner lease.
func RegisterOwnedSharedBrowser(project, conversation, owner, instance string, opts browserhost.SharedOptions, view *browserhost.RemoteView) error {
	if project == "" || conversation == "" || owner == "" || view == nil {
		return errors.New("native browser owner identity is incomplete")
	}
	project, err := filepath.Abs(project)
	if err != nil {
		return err
	}
	life, cancel := context.WithCancel(context.Background())
	lease, err := browserpool.NewViewLease(life, opts, conversation, instance, view)
	if err != nil {
		cancel()
		return err
	}
	scope := browserOwnerScope{project: filepath.Clean(project), conversation: conversation, owner: owner}
	key := ownedBrowserKey{socket: browserOperatorSocket(view.Socket), browserID: view.BrowserID, leaseID: view.OwnerLabel}
	ownedBrowsers.Lock()
	if ownedBrowsers.scopes[scope] == nil {
		ownedBrowsers.scopes[scope] = make(map[ownedBrowserKey]*ownedBrowser)
	}
	if ownedBrowsers.scopes[scope][key] != nil {
		ownedBrowsers.Unlock()
		// The same owner label must never name two independent capabilities.
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		result := lease.Release(ctx)
		stop()
		cancel()
		return errors.Join(errors.New("duplicate browser owner label"), result.Err)
	}
	unregister, _ := registerBrowserOperator(view.Socket, view.BrowserID, sharedBrowserOperator{view}, false)
	entry := &ownedBrowser{lease: lease, identity: lease.Identity, cancel: cancel, unregister: unregister, project: scope.project, owner: owner}
	ownedBrowsers.scopes[scope][key] = entry
	ownedBrowsers.Unlock()
	go watchOwnedBrowser(life, scope, key, entry)
	return nil
}

// AbortOwnedBrowserLease rolls back only the exact launch whose later
// readiness/metadata stage failed. It never closes another acquired owner.
func AbortOwnedBrowserLease(ctx context.Context, project, conversation, owner, leaseID string) (browserpool.ReleaseResult, bool) {
	if project == "" || conversation == "" || owner == "" || leaseID == "" {
		return browserpool.ReleaseResult{State: browserpool.ReleaseUnknown, Err: errors.New("browser owner identity is incomplete")}, false
	}
	project, err := filepath.Abs(project)
	if err != nil {
		return browserpool.ReleaseResult{State: browserpool.ReleaseUnknown, Err: err}, false
	}
	scope := browserOwnerScope{project: filepath.Clean(project), conversation: conversation, owner: owner}
	ownedBrowsers.Lock()
	var selected *ownedBrowser
	var selectedKey ownedBrowserKey
	for key, entry := range ownedBrowsers.scopes[scope] {
		if key.leaseID == leaseID {
			selected, selectedKey = entry, key
			break
		}
	}
	if selected != nil {
		delete(ownedBrowsers.scopes[scope], selectedKey)
		if len(ownedBrowsers.scopes[scope]) == 0 {
			delete(ownedBrowsers.scopes, scope)
		}
	}
	ownedBrowsers.Unlock()
	if selected == nil {
		return browserpool.ReleaseResult{State: browserpool.ReleaseUnknown, Err: errors.New("browser launch owner is unavailable")}, false
	}
	results := releaseOwnedBrowsers(ctx, map[ownedBrowserKey]*ownedBrowser{selectedKey: selected})
	return results[0], true
}

// An explicit local browser close can end the view before its conversation.
// Observe the exact generation and retire only this registration; never send a
// second close or infer exit from an unavailable socket.
func watchOwnedBrowser(ctx context.Context, scope browserOwnerScope, key ownedBrowserKey, entry *ownedBrowser) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		probe, cancel := context.WithTimeout(ctx, time.Second)
		state, err := entry.lease.Observe(probe)
		cancel()
		if err != nil || state != "absent" && state != "replaced" && state != "hub_changed" {
			continue
		}
		ownedBrowsers.Lock()
		current := ownedBrowsers.scopes[scope][key]
		if current == entry {
			delete(ownedBrowsers.scopes[scope], key)
			if len(ownedBrowsers.scopes[scope]) == 0 {
				delete(ownedBrowsers.scopes, scope)
			}
		}
		ownedBrowsers.Unlock()
		if current == entry {
			entry.unregister()
			entry.lease.StopHeartbeat()
			entry.cancel()
			if state == "absent" {
				_, _ = agenttool.ForgetBrowserViewRecord(entry.project, entry.identity, entry.owner)
			}
		}
		return
	}
}

// ReleaseOwnedBrowserSession removes only owner handles created by this GUI for
// the exact project and conversation. The result distinguishes a detached
// co-owner, a protected view, and an unconfirmed close.
func ReleaseOwnedBrowserSession(ctx context.Context, project, conversation, owner string) []browserpool.ReleaseResult {
	if project == "" || conversation == "" || owner == "" {
		return nil
	}
	project, err := filepath.Abs(project)
	if err != nil {
		return nil
	}
	scope := browserOwnerScope{project: filepath.Clean(project), conversation: conversation, owner: owner}
	ownedBrowsers.Lock()
	entries := ownedBrowsers.scopes[scope]
	delete(ownedBrowsers.scopes, scope)
	ownedBrowsers.Unlock()
	return releaseOwnedBrowsers(ctx, entries)
}

func (c *Controller) releaseOwnedBrowserScope(project, conversation string, tools []agentcore.AgentTool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, owner := range agenttool.BrowserOwnerIDs(tools) {
		for _, result := range ReleaseOwnedBrowserSession(ctx, project, conversation, owner) {
			if result.Err != nil || result.State == browserpool.ReleaseProtected || result.State == browserpool.ReleaseBusy {
				c.warnf("browser owner cleanup: %s", result.State)
			}
		}
	}
}

// ReleaseAllOwnedBrowsers is a process-shutdown fallback; controllers normally
// release their own scope first. It never touches discovered or pane-only views.
func ReleaseAllOwnedBrowsers(ctx context.Context) []browserpool.ReleaseResult {
	ownedBrowsers.Lock()
	scopes := ownedBrowsers.scopes
	ownedBrowsers.scopes = make(map[browserOwnerScope]map[ownedBrowserKey]*ownedBrowser)
	ownedBrowsers.Unlock()
	var results []browserpool.ReleaseResult
	for _, entries := range scopes {
		results = append(results, releaseOwnedBrowsers(ctx, entries)...)
	}
	return results
}

func releaseOwnedBrowsers(ctx context.Context, entries map[ownedBrowserKey]*ownedBrowser) []browserpool.ReleaseResult {
	ordered := make([]*ownedBrowser, 0, len(entries))
	for _, entry := range entries {
		entry.unregister()
		entry.lease.StopHeartbeat()
		entry.cancel()
		ordered = append(ordered, entry)
	}
	results := make([]browserpool.ReleaseResult, len(ordered))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for i, entry := range ordered {
		wg.Go(func() {
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				results[i] = browserpool.ReleaseResult{State: browserpool.ReleaseNotDispatched, Err: ctx.Err()}
				return
			}
			result := entry.lease.Release(ctx)
			if result.State == browserpool.ReleaseClosed {
				removed, err := agenttool.ForgetBrowserViewRecord(entry.project, entry.identity, entry.owner)
				result.MetadataRemoved = removed
				if err != nil {
					result.Err = errors.Join(result.Err, err)
				}
			}
			results[i] = result
		})
	}
	wg.Wait()
	return results
}
