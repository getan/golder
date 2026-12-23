package agenttool

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/tuiosctl"
)

func TestReconcileBrowserMetadataIsConservative(t *testing.T) {
	for _, tc := range []struct {
		name         string
		state        string
		window       string
		truncated    bool
		replacedLive bool
		windows      tuiosctl.WindowList
		stopped      bool
		wantRemove   bool
	}{
		{name: "native absent", state: "absent", wantRemove: true},
		{name: "protected", state: "protected"},
		{name: "replaced", state: "replaced"},
		{name: "stale generation beside replacement", state: "replaced", replacedLive: true, wantRemove: true},
		{name: "live", state: "live"},
		{name: "truncated", state: "absent", truncated: true},
		{name: "pane present", state: "absent", window: "pane-a", windows: tuiosctl.WindowList{Total: 1, Windows: []tuiosctl.Window{{WindowID: "pane-a"}}}},
		{name: "incomplete panes", state: "absent", window: "pane-a", windows: tuiosctl.WindowList{Total: 1}},
		{name: "pane absent", state: "absent", window: "pane-a", wantRemove: true},
		{name: "stopped hub", state: "unknown", stopped: true, wantRemove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOLDER_HOME", t.TempDir())
			root := shortRoot(t)
			if err := ConfigureEmbeddedBrowser(os.Args[0]); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ConfigureEmbeddedBrowser("") })
			g := NewControlGuard(root)
			ConfigureBrowserSession([]agentcore.AgentTool{&BrowserTool{Control: g}}, "session-a")
			spec, err := controlledBrowserSpec(g, root, "browser", "about:blank")
			if err != nil {
				t.Fatal(err)
			}
			viewID := browserhost.ViewID(spec.ConversationID, spec.Instance)
			name := browserGenerationRecordName(viewID, "browser-a", "hub-a", g.id, spec.LeaseID)
			meta := browserMetadata{Name: name, Socket: spec.Socket, Profile: spec.Profile, PersistentProfile: spec.PersistentProfile,
				ConversationID: spec.ConversationID, Instance: spec.Instance, BrowserID: "browser-a", HubEpoch: "hub-a", OwnerID: g.id, LeaseID: spec.LeaseID,
				WindowID: tc.window, UpdatedAt: time.Now().Add(-10 * time.Minute).UTC()}
			path := browserMetadataPath(root, name)
			if err := writeBrowserMetadataRecord(path, meta); err != nil {
				t.Fatal(err)
			}
			d := browserDiscovery{Failures: []browserDiscoveryFailure{{Socket: spec.Socket}}, Truncated: tc.truncated}
			if tc.replacedLive {
				d.Failures = nil
				d.Instances = []browserInstance{{Socket: spec.Socket, Info: browserctl.Info{BrowserID: "browser-b"}}}
			}
			deps := browserReconcileDeps{
				dead:    func(string) bool { return true },
				inspect: func(context.Context, browserMetadata) (string, error) { return tc.state, nil },
				windows: func(context.Context) (tuiosctl.WindowList, error) { return tc.windows, nil },
				stopped: func(_ context.Context, _ browserMetadata, fn func() error) error {
					if !tc.stopped {
						return errors.New("hub state unknown")
					}
					return fn()
				},
			}
			got := reconcileBrowserMetadata(context.Background(), root, "session-a", d, deps)
			_, statErr := os.Stat(path)
			if tc.wantRemove != os.IsNotExist(statErr) {
				t.Fatalf("removed=%v stat=%v result=%+v", tc.wantRemove, statErr, got)
			}
			if tc.wantRemove && (got.RecordsCleaned != 1 || len(got.Failures) != 0) {
				t.Fatalf("cleanup was not reported: %+v", got)
			}
		})
	}
}

func TestReconcileDoesNotRemoveChangedRecord(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := shortRoot(t)
	if err := ConfigureEmbeddedBrowser(os.Args[0]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigureEmbeddedBrowser("") })
	g := NewControlGuard(root)
	ConfigureBrowserSession([]agentcore.AgentTool{&BrowserTool{Control: g}}, "session-a")
	spec, err := controlledBrowserSpec(g, root, "browser", "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	id := browserhost.ViewID(spec.ConversationID, spec.Instance)
	name := browserGenerationRecordName(id, "browser-a", "hub-a", g.id, spec.LeaseID)
	meta := browserMetadata{Name: name, Socket: spec.Socket, Profile: spec.Profile, PersistentProfile: spec.PersistentProfile,
		ConversationID: spec.ConversationID, Instance: spec.Instance, BrowserID: "browser-a", HubEpoch: "hub-a", OwnerID: g.id, LeaseID: spec.LeaseID,
		UpdatedAt: time.Now().Add(-10 * time.Minute).UTC()}
	path := browserMetadataPath(root, name)
	if err := writeBrowserMetadataRecord(path, meta); err != nil {
		t.Fatal(err)
	}
	deps := browserReconcileDeps{dead: func(string) bool { return true }, inspect: func(context.Context, browserMetadata) (string, error) {
		meta.UpdatedAt = time.Now().UTC()
		if err := writeBrowserMetadataRecord(path, meta); err != nil {
			t.Fatal(err)
		}
		return "absent", nil
	}}
	d := reconcileBrowserMetadata(context.Background(), root, "session-a", browserDiscovery{Failures: []browserDiscoveryFailure{{Socket: spec.Socket}}}, deps)
	if d.RecordsCleaned != 0 || d.CleanupUnknown == 0 {
		t.Fatalf("changed record was removed: %+v", d)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("replacement record missing: %v", err)
	}
}
