package agenttool

import (
	"context"
	"errors"
	"fmt"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/browserpool"
)

func (pane browserPane) sharedLease(ownerID string) (browserhost.SharedOptions, browserpool.ViewIdentity, error) {
	if !pane.TrustedLaunch || ownerID == "" || pane.OwnerID != ownerID || pane.ConversationID == "" || pane.Instance == "" || pane.Profile == "" || pane.HubEpoch == "" || pane.LeaseID == "" || pane.BrowserID == "" {
		return browserhost.SharedOptions{}, browserpool.ViewIdentity{}, errors.New("browser pane has no exact in-process owner lease; inspect it manually")
	}
	opts, err := browserpool.Options(pane.Profile, browserLoginProfile(pane.Root, pane.PersistentProfile), "")
	if err != nil {
		return browserhost.SharedOptions{}, browserpool.ViewIdentity{}, err
	}
	id := browserhost.ViewID(pane.ConversationID, pane.Instance)
	if canonicalBrowserSocket(pane.Socket) != canonicalBrowserSocket(browserhost.ViewSocket(opts.RuntimeDir, id)) {
		return browserhost.SharedOptions{}, browserpool.ViewIdentity{}, errors.New("browser pane endpoint no longer matches its view")
	}
	identity := browserpool.ViewIdentity{Conversation: pane.ConversationID, Instance: pane.Instance, ViewID: id, Socket: pane.Socket,
		BrowserID: pane.BrowserID, HubEpoch: pane.HubEpoch, LeaseID: pane.LeaseID}
	return opts, identity, nil
}

// releaseSharedPaneOwner submits exactly one owner release after an in-process
// launch record and the exact pane have been verified. A co-owned view is left
// unchanged when the pane is still running; no fallback quit or force follows.
func releaseSharedPaneOwner(ctx context.Context, pane browserPane, ownerID string, requireSingle bool) (browserhost.SharedOptions, browserpool.ViewIdentity, string, error) {
	opts, identity, err := pane.sharedLease(ownerID)
	if err != nil {
		return opts, identity, "unknown", err
	}
	state, err := browserhost.ReleaseSharedOwner(ctx, opts, identity.ViewID, identity.BrowserID, identity.HubEpoch, identity.LeaseID, requireSingle)
	if err != nil {
		return opts, identity, "unknown", fmt.Errorf("browser owner release outcome is unknown; inspect before retrying: %w", err)
	}
	return opts, identity, state, nil
}
