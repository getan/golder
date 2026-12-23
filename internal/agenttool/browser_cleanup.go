package agenttool

// Cleaning up a browser pane whose socket has died.
//
// Older managed browser panes were opened with KeepOpen, so a crash or startup
// failure could leave a diagnostic or empty shell behind. Newly created managed
// browser panes use daemon-owned close-on-exit instead. This discovery cleanup
// remains for older panes and never treats an unavailable socket as proof that
// a running browser has exited.
//
// Discovery may close a pane only when it can prove the pane is an empty shell:
// there is a metadata record with the exact window id, the endpoint is
// actually gone, the record is not fresh (a launch race), and the daemon reports
// a shell as the foreground command. A live browser, an operator-claimed pane,
// an unknown foreground, or an incomplete window listing is left alone.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/tuiosctl"
)

const browserStalePaneGrace = 2 * time.Minute

// browserPaneCleaner is the part of the tuios client cleanup needs.
type browserPaneCleaner interface {
	ListWindows(context.Context) (tuiosctl.WindowList, error)
	CloseWindow(context.Context, string) error
}

// cleanupEmptyBrowserPanes closes dead empty-shell browser panes reported by
// discovery. It is best-effort: the caller's list result is returned even if
// tuios cannot be reached or an individual close fails.
func (t *BrowserTool) cleanupEmptyBrowserPanes(ctx context.Context, d browserDiscovery) browserDiscovery {
	if len(d.Failures) == 0 || t == nil || t.Control == nil || !t.allowControl ||
		t.Control.InspectOnly || t.Control.TaskOwned || t.newTuios == nil {
		return d
	}
	if t.Control.Mode != nil && t.Control.Mode.Mode() == permissions.ReadOnly {
		return d
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := t.newTuios(cleanupCtx)
	if err != nil {
		return d
	}
	defer c.Close()
	return cleanupEmptyBrowserPanes(cleanupCtx, t.cwd, d, c)
}

func cleanupEmptyBrowserPanes(ctx context.Context, cwd string, d browserDiscovery, c browserPaneCleaner) browserDiscovery {
	if len(d.Failures) == 0 || d.Truncated {
		return d
	}
	windows, err := c.ListWindows(ctx)
	if err != nil || windows.Total > len(windows.Windows) {
		// An incomplete listing cannot prove a pane is absent or which shell owns
		// it. Leave every stale record for the next scan.
		return d
	}
	byID := make(map[string]tuiosctl.Window, len(windows.Windows))
	for _, win := range windows.Windows {
		byID[win.WindowID] = win
	}
	records, truncated := browserMetadataRecordsBounded(cwd)
	if truncated {
		d.CleanupUnknown++
		return d
	}
	bySocket := make(map[string]browserMetadata, len(records))
	ambiguous := make(map[string]bool)
	for _, meta := range records {
		socket := canonicalBrowserSocket(meta.Socket)
		if _, exists := bySocket[socket]; exists {
			ambiguous[socket] = true
		}
		bySocket[socket] = meta
	}

	kept := make([]browserDiscoveryFailure, 0, len(d.Failures))
	for i, failure := range d.Failures {
		if i >= 8 {
			kept = append(kept, d.Failures[i:]...)
			break
		}
		socket := canonicalBrowserSocket(failure.Socket)
		meta, ok := bySocket[socket]
		if !ok || ambiguous[socket] || meta.WindowID == "" || !browserEndpointDead(meta.Socket) {
			kept = append(kept, failure)
			continue
		}
		if !meta.UpdatedAt.IsZero() && time.Since(meta.UpdatedAt) < browserStalePaneGrace {
			// A pane that is still starting must not be mistaken for an old shell.
			kept = append(kept, failure)
			continue
		}
		win, present := byID[meta.WindowID]
		if !present {
			// The pane is gone; its metadata is just a stale record. Drop both
			// the record and the failure so discovery stops probing it.
			if forgetBrowserPane(cwd, meta.WindowID) {
				d.RecordsCleaned++
			} else {
				d.CleanupUnknown++
				kept = append(kept, failure)
			}
			continue
		}
		if !browserPaneIsEmptyShell(win) {
			kept = append(kept, failure)
			continue
		}
		if err := c.CloseWindow(ctx, win.WindowID); err != nil {
			kept = append(kept, failure)
			continue
		}
		d.Cleaned++
		if forgetBrowserPane(cwd, win.WindowID) {
			d.RecordsCleaned++
		} else {
			d.CleanupUnknown++
			kept = append(kept, failure)
		}
	}
	d.Failures = kept
	return d
}

// browserEndpointDead reports a socket path that is definitively absent or a
// socket whose listener has gone. Permission errors and unknown filesystem
// states are not treated as proof.
func browserEndpointDead(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return false
	}
	return staleBrowserSocket(path)
}

// browserPaneIsEmptyShell recognizes the common interactive shells a kept-open
// pane falls back to after its browser exits. A live browser process, an
// operator-claimed pane, or an unrecognized foreground is never closed.
func browserPaneIsEmptyShell(win tuiosctl.Window) bool {
	if win.WindowID == "" || win.Own || win.ControlOrigin == "operator-claimed" {
		return false
	}
	fields := strings.Fields(win.ForegroundCmd)
	if len(fields) == 0 {
		return false
	}
	base := strings.ToLower(filepath.Base(fields[0]))
	base = strings.TrimPrefix(base, "-")
	switch base {
	case "sh", "bash", "zsh", "fish", "dash", "ksh", "tcsh", "csh", "nu", "elvish",
		"pwsh", "powershell", "powershell.exe", "cmd", "cmd.exe", "login":
		return true
	}
	return false
}

// browserMetadataRecordsBounded reads validated records without allowing
// repository content to redirect cleanup outside the workspace.
func browserMetadataRecordsBounded(cwd string) ([]browserMetadata, bool) {
	root, err := filepath.Abs(cwd)
	if err != nil {
		return nil, true
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	dir, err := filepath.EvalSymlinks(browserStateDir(root))
	if os.IsNotExist(err) {
		return nil, false
	}
	if err != nil || !insidePath(root, dir) {
		return nil, true
	}
	f, err := os.Open(dir)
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
	var out []browserMetadata
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".browser.json") {
			continue
		}
		meta, err := readBrowserMetadata(filepath.Join(dir, entry.Name()))
		if err != nil || entry.Name() != meta.Name+".browser.json" || checkBrowserRecord(root, meta) != nil {
			continue
		}
		out = append(out, meta)
	}
	return out, truncated
}
