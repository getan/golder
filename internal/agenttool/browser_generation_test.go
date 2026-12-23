package agenttool

import (
	"os"
	"testing"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserpool"
)

func TestForgetBrowserViewRecordNeverRemovesReplacementOrOtherOwner(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := shortRoot(t)
	if err := ConfigureEmbeddedBrowser(os.Args[0]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigureEmbeddedBrowser("") })
	guard := NewControlGuard(root)
	ConfigureBrowserSession([]agentcore.AgentTool{&BrowserTool{Control: guard}}, "session-a")
	spec, err := controlledBrowserSpec(guard, root, "browser", "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	id := browserhost.ViewID(spec.ConversationID, spec.Instance)
	identity := browserpool.ViewIdentity{Conversation: spec.ConversationID, Instance: spec.Instance, ViewID: id, Socket: spec.Socket, BrowserID: "browser-a", HubEpoch: "hub-a", LeaseID: "lease-a"}
	write := func(browserID, epoch, owner string) string {
		t.Helper()
		name := browserGenerationRecordName(id, browserID, epoch, owner, "lease-a")
		meta := browserMetadata{Name: name, Socket: spec.Socket, Profile: spec.Profile, PersistentProfile: spec.PersistentProfile,
			ConversationID: spec.ConversationID, Instance: spec.Instance, BrowserID: browserID, HubEpoch: epoch, OwnerID: owner, LeaseID: "lease-a"}
		path := browserMetadataPath(root, name)
		if err := writeBrowserMetadata(path, meta); err != nil {
			t.Fatal(err)
		}
		return path
	}
	old := write("browser-a", "hub-a", "owner-a")
	replacement := write("browser-b", "hub-a", "owner-a")
	otherOwner := write("browser-a", "hub-a", "owner-b")
	removed, err := ForgetBrowserViewRecord(root, identity, "owner-a")
	if err != nil || !removed {
		t.Fatalf("remove old generation: %v %v", removed, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old record survived: %v", err)
	}
	for _, path := range []string{replacement, otherOwner} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("another generation or owner was removed: %v", err)
		}
	}
	removed, err = ForgetBrowserViewRecord(root, identity, "owner-a")
	if err != nil || removed {
		t.Fatalf("repeated removal = %v %v", removed, err)
	}
}

func TestSharedPaneLeaseRequiresTrustedOwnerAndExactEndpoint(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := shortRoot(t)
	if err := ConfigureEmbeddedBrowser(os.Args[0]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigureEmbeddedBrowser("") })
	guard := NewControlGuard(root)
	ConfigureBrowserSession([]agentcore.AgentTool{&BrowserTool{Control: guard}}, "session-a")
	spec, err := controlledBrowserSpec(guard, root, "browser", "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	pane := browserPane{Root: root, ConversationID: spec.ConversationID, Instance: spec.Instance, Profile: spec.Profile,
		PersistentProfile: spec.PersistentProfile, Socket: spec.Socket, BrowserID: "browser-a", HubEpoch: "hub-a", LeaseID: spec.LeaseID, OwnerID: guard.id}
	if _, _, err := pane.sharedLease(guard.id); err == nil {
		t.Fatal("untrusted metadata became owner authority")
	}
	pane.TrustedLaunch = true
	if _, _, err := pane.sharedLease("another-guard"); err == nil {
		t.Fatal("another guard released the pane's owner")
	}
	if _, _, err := pane.sharedLease(guard.id); err != nil {
		t.Fatalf("exact owner rejected: %v", err)
	}
	pane.Socket += ".replacement"
	if _, _, err := pane.sharedLease(guard.id); err == nil {
		t.Fatal("changed endpoint was accepted")
	}
}
