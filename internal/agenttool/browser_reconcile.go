package agenttool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/filelock"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/tuiosctl"
)

type browserReconcileDeps struct {
	inspect func(context.Context, browserMetadata) (string, error)
	stopped func(context.Context, browserMetadata, func() error) error
	windows func(context.Context) (tuiosctl.WindowList, error)
	dead    func(string) bool
}

// reconcileBrowserRecords removes metadata only. It never quits a view or
// closes a pane, and treats missing/unauthorized/partial observations as
// unknown. This is intentionally separate from legacy empty-shell cleanup.
func (t *BrowserTool) reconcileBrowserRecords(ctx context.Context, d browserDiscovery) browserDiscovery {
	if t == nil || t.Control == nil || !t.allowControl || t.Control.InspectOnly || t.Control.TaskOwned ||
		t.Control.Mode != nil && t.Control.Mode.Mode() == permissions.ReadOnly {
		return d
	}
	conversation := t.Control.conversation()
	if conversation == "" {
		return d
	}
	cleanup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	deps := browserReconcileDeps{
		dead: browserEndpointDead,
		inspect: func(ctx context.Context, meta browserMetadata) (string, error) {
			opts, err := browserpoolOptionsForRecord(t.cwd, meta)
			if err != nil {
				return "unknown", err
			}
			return browserhost.InspectShared(ctx, opts, browserhost.ViewID(meta.ConversationID, meta.Instance), meta.BrowserID, meta.HubEpoch)
		},
		stopped: func(ctx context.Context, meta browserMetadata, fn func() error) error {
			opts, err := browserpoolOptionsForRecord(t.cwd, meta)
			if err != nil {
				return err
			}
			return browserhost.WithStoppedSharedHub(ctx, opts, browserhost.ViewID(meta.ConversationID, meta.Instance), fn)
		},
	}
	if t.newTuios != nil {
		deps.windows = func(ctx context.Context) (tuiosctl.WindowList, error) {
			client, err := t.newTuios(ctx)
			if err != nil {
				return tuiosctl.WindowList{}, err
			}
			defer client.Close()
			return client.ListWindows(ctx)
		}
	}
	return reconcileBrowserMetadata(cleanup, t.cwd, conversation, d, deps)
}

func reconcileBrowserMetadata(ctx context.Context, cwd, conversation string, d browserDiscovery, deps browserReconcileDeps) browserDiscovery {
	records, truncated := browserMetadataRecordsBounded(cwd)
	if d.Truncated || truncated {
		d.CleanupUnknown++
		return d
	}
	failed := make(map[string]bool, len(d.Failures))
	for _, failure := range d.Failures {
		failed[canonicalBrowserSocket(failure.Socket)] = true
	}
	live := make(map[string]string, len(d.Instances))
	for _, instance := range d.Instances {
		live[canonicalBrowserSocket(instance.Socket)] = instance.Info.BrowserID
	}
	var windows tuiosctl.WindowList
	windowsRead, windowsComplete := false, false
	removedSockets := make(map[string]bool)
	for _, meta := range records {
		if ctx.Err() != nil {
			d.CleanupUnknown++
			break
		}
		socket := canonicalBrowserSocket(meta.Socket)
		replaced := meta.BrowserID != "" && live[socket] != "" && live[socket] != meta.BrowserID && meta.HubEpoch != "" && meta.OwnerID != "" && meta.LeaseID != ""
		if meta.ConversationID != conversation || meta.Instance == "" || !failed[socket] && !replaced ||
			meta.UpdatedAt.IsZero() || time.Since(meta.UpdatedAt) < browserStalePaneGrace {
			continue
		}
		if meta.WindowID != "" {
			if !windowsRead {
				windowsRead = true
				if deps.windows != nil {
					var err error
					windows, err = deps.windows(ctx)
					windowsComplete = err == nil && windows.Total <= len(windows.Windows)
				}
			}
			if !windowsComplete {
				d.CleanupUnknown++
				continue
			}
			present := false
			for _, window := range windows.Windows {
				present = present || window.WindowID == meta.WindowID
			}
			if present {
				continue
			}
		}
		if !replaced && (deps.dead == nil || !deps.dead(meta.Socket)) {
			d.CleanupUnknown++
			continue
		}
		remove := func() error {
			removed, err := removeMatchingBrowserMetadata(cwd, meta)
			if err != nil {
				return err
			}
			if removed {
				d.RecordsCleaned++
				removedSockets[canonicalBrowserSocket(meta.Socket)] = true
			}
			return nil
		}
		state := "unknown"
		var err error
		if meta.HubEpoch != "" && meta.BrowserID != "" && deps.inspect != nil {
			state, err = deps.inspect(ctx, meta)
		}
		switch state {
		case "absent":
			err = remove()
		case "replaced":
			if replaced {
				err = remove() // immutable old-generation name, never the replacement
			} else {
				d.CleanupUnknown++
				continue
			}
		case "protected":
			d.CleanupProtected++
			continue
		case "live", "closing", "hub_changed":
			d.CleanupUnknown++
			continue
		default:
			if deps.stopped == nil {
				d.CleanupUnknown++
				continue
			}
			err = deps.stopped(ctx, meta, remove)
		}
		if err != nil {
			d.CleanupUnknown++
		}
	}
	if len(removedSockets) == 0 {
		return d
	}
	remaining, incomplete := browserMetadataRecordsBounded(cwd)
	if incomplete {
		d.Truncated = true
		return d
	}
	for _, meta := range remaining {
		delete(removedSockets, canonicalBrowserSocket(meta.Socket))
	}
	kept := d.Failures[:0]
	for _, failure := range d.Failures {
		if !removedSockets[canonicalBrowserSocket(failure.Socket)] {
			kept = append(kept, failure)
		}
	}
	d.Failures = kept
	return d
}

func browserpoolOptionsForRecord(cwd string, meta browserMetadata) (browserhost.SharedOptions, error) {
	if meta.ConversationID == "" || meta.Instance == "" || checkBrowserRecord(cwd, meta) != nil {
		return browserhost.SharedOptions{}, errors.New("invalid browser record")
	}
	return browserpool.Options(meta.Profile, browserLoginProfile(cwd, meta.PersistentProfile), "")
}

func removeMatchingBrowserMetadata(cwd string, expected browserMetadata) (bool, error) {
	if checkBrowserName(expected.Name) != nil || checkBrowserRecord(cwd, expected) != nil {
		return false, errors.New("invalid browser metadata identity")
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false, err
	}
	dir, err := filepath.EvalSymlinks(browserStateDir(root))
	if err != nil || !insidePath(root, dir) {
		return false, errors.New("browser metadata directory is unavailable")
	}
	path := filepath.Join(dir, expected.Name+".browser.json")
	unlock, err := filelock.TryAcquire(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	current, err := readBrowserMetadata(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !current.UpdatedAt.Equal(expected.UpdatedAt) {
		return false, errors.New("browser metadata changed during reconciliation")
	}
	current.UpdatedAt, expected.UpdatedAt = time.Time{}, time.Time{}
	if current != expected || checkBrowserRecord(root, current) != nil {
		return false, errors.New("browser metadata changed during reconciliation")
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}
