// This file holds PersistTurn, the session-tree persistence step shared by the
// REPL loop and the /goal autonomous loop. It reads and advances a session's
// mutable cursor state through the Host contract, so a command need not import
// the concrete replDeps aggregate to persist the tail of a turn.
package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/session"
)

// PersistTurn appends the messages produced since the last persist as a new
// branch descending from the host's current leaf, advancing the leaf and the
// persisted-message cursor. Growing the tree with AppendBranch (rather than a
// full linear Save) is what lets a later /tree leaf-switch fork the on-disk
// history instead of clobbering it. If nothing new was produced it is a no-op:
// rewriting the file would regenerate entry ids and flatten the tree.
func PersistTurn(out io.Writer, h Host) {
	leaf, err := PersistTail(h.Store(), liveHeader(h), h.CurLeaf(), h.Persisted(), h.AgentCtx().Messages)
	if err != nil {
		fmt.Fprintf(out, "golder: session save failed: %v\n", err)
		return
	}
	h.SetCurLeaf(leaf)
	h.SetPersisted(len(h.AgentCtx().Messages))
}

// PersistTail appends without changing previous entries. A stale cursor is an
// error, never a reason to replace the transcript with the current window.
func PersistTail(store *session.Store, header session.SessionHeader, leaf string, persisted int, msgs agentcore.MessageList) (string, error) {
	if persisted < 0 || persisted > len(msgs) {
		return "", fmt.Errorf("session: persistence cursor does not match the live context")
	}
	if persisted == len(msgs) {
		return leaf, nil
	}
	header.UpdatedAt = time.Now().UTC()
	return store.AppendBranch(header, leaf, msgs[persisted:])
}

// PersistCompaction records the summary on the active branch and only then
// moves the persistence cursor to the smaller window.
func PersistCompaction(h Host, before agentcore.MessageList, summary agentcore.CompactionMessage) error {
	leaf, err := PersistCompactionTail(h.Store(), liveHeader(h), h.CurLeaf(), h.Persisted(), before, summary)
	if err != nil {
		return err
	}
	h.SetCurLeaf(leaf)
	h.SetPersisted(summary.KeptCount + 1)
	return nil
}

// PersistCompactionTail is the shared implementation for interactive and
// headless sessions. It commits any unpersisted messages with the marker.
func PersistCompactionTail(store *session.Store, header session.SessionHeader, leaf string, persisted int, before agentcore.MessageList, summary agentcore.CompactionMessage) (string, error) {
	if persisted < 0 || persisted > len(before) {
		return "", fmt.Errorf("session: compaction cursor does not match the live context")
	}
	header.UpdatedAt = time.Now().UTC()
	return store.AppendCompaction(header, leaf, persisted, before[persisted:], summary)
}

func liveHeader(h Host) session.SessionHeader {
	header := h.Header()
	if live := h.Live(); live != nil {
		header.Model = live.Model
		header.Provider = live.ProviderName
	}
	return header
}
