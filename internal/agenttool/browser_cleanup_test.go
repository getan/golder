package agenttool

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getan/golder/internal/tuiosctl"
)

type fakeBrowserPaneCleaner struct {
	windows []tuiosctl.Window
	total   int
	closed  []string
}

func (f *fakeBrowserPaneCleaner) ListWindows(context.Context) (tuiosctl.WindowList, error) {
	total := f.total
	if total == 0 {
		total = len(f.windows)
	}
	return tuiosctl.WindowList{Total: total, Windows: f.windows}, nil
}

func (f *fakeBrowserPaneCleaner) CloseWindow(_ context.Context, id string) error {
	f.closed = append(f.closed, id)
	return nil
}

func TestCleanupEmptyBrowserPanes(t *testing.T) {
	old := time.Now().Add(-10 * time.Minute)
	cases := []struct {
		name       string
		foreground string
		origin     string
		updated    time.Time
		wantClose  bool
	}{
		{name: "stale shell", foreground: "zsh", updated: old, wantClose: true},
		{name: "stale login shell", foreground: "-zsh", updated: old, wantClose: true},
		{name: "live browser", foreground: "golder", updated: old},
		{name: "operator claimed", foreground: "zsh", origin: "operator-claimed", updated: old},
		{name: "unknown foreground", foreground: "node", updated: old},
		{name: "fresh launch", foreground: "zsh", updated: time.Now()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := shortRoot(t)
			dir := browserStateDir(root)
			if err := ensureBrowserDir(dir); err != nil {
				t.Fatal(err)
			}
			socket := filepath.Join(dir, "browser.sock")
			metaPath := browserMetadataPath(root, "browser")
			if err := writeBrowserMetadataRecord(metaPath, browserMetadata{
				Name: "browser", Socket: socket, WindowID: "w1", Program: "golder",
				BrowserID: "browser-1", UpdatedAt: tc.updated,
			}); err != nil {
				t.Fatal(err)
			}
			d := browserDiscovery{Failures: []browserDiscoveryFailure{
				{Socket: socket, Error: "connection refused"},
			}}
			cleaner := &fakeBrowserPaneCleaner{windows: []tuiosctl.Window{{
				WindowID: "w1", ForegroundCmd: tc.foreground, ControlOrigin: tc.origin,
			}}}

			got := cleanupEmptyBrowserPanes(context.Background(), root, d, cleaner)
			if tc.wantClose {
				if len(cleaner.closed) != 1 || cleaner.closed[0] != "w1" {
					t.Fatalf("closed = %v, want [w1]", cleaner.closed)
				}
				if got.Cleaned != 1 || len(got.Failures) != 0 {
					t.Fatalf("cleaned=%d failures=%+v, want one close and no failure", got.Cleaned, got.Failures)
				}
				if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
					t.Fatalf("metadata survived a close: %v", err)
				}
				return
			}
			if len(cleaner.closed) != 0 || got.Cleaned != 0 || len(got.Failures) != 1 {
				t.Fatalf("cleaned=%d failures=%+v closed=%v, want the pane left alone", got.Cleaned, got.Failures, cleaner.closed)
			}
		})
	}
}

func TestCleanupEmptyBrowserPanesIgnoresIncompleteWindowList(t *testing.T) {
	root := shortRoot(t)
	dir := browserStateDir(root)
	if err := ensureBrowserDir(dir); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "browser.sock")
	if err := writeBrowserMetadataRecord(browserMetadataPath(root, "browser"), browserMetadata{
		Name: "browser", Socket: socket, WindowID: "w1", Program: "golder",
		UpdatedAt: time.Now().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	d := browserDiscovery{Failures: []browserDiscoveryFailure{{Socket: socket}}}
	cleaner := &fakeBrowserPaneCleaner{
		windows: []tuiosctl.Window{{WindowID: "w1", ForegroundCmd: "zsh"}},
		total:   2, // one window omitted: absence/matching cannot be proved
	}
	got := cleanupEmptyBrowserPanes(context.Background(), root, d, cleaner)
	if len(cleaner.closed) != 0 || got.Cleaned != 0 || len(got.Failures) != 1 {
		t.Fatalf("incomplete listing cleaned a pane: closed=%v cleaned=%d failures=%d", cleaner.closed, got.Cleaned, len(got.Failures))
	}
}
