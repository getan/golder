package session

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
)

// Legacy files had no IDs. Two loads must agree on the parent to append to,
// including when an old session is resumed and saved for the first time.
func legacyEntryID(line int) string { return fmt.Sprintf("legacy-%d", line) }

// LatestLeaf is the last written entry. Navigating a historical branch only
// changes the live cursor; a subsequent append makes that branch the latest.
func LatestLeaf(entries []Entry) string {
	if len(entries) == 0 {
		return ""
	}
	return entries[len(entries)-1].ID
}

// ContextMessages projects a single root-to-leaf path into the model context.
// The latest valid marker wins. Its retained messages remain in their original
// positions in the log, even when they straddle older compaction markers.
// Legacy inline summaries have no marker and are ordinary context messages.
func ContextMessages(path []Entry) agentcore.MessageList {
	return messagesOf(contextEntries(path))
}

func contextEntries(path []Entry) []Entry {
	var active []Entry
	for _, e := range path {
		if e.FirstKeptEntryID == "" || e.Message.Role() != agentcore.RoleCompaction {
			active = append(active, e)
			continue
		}
		m, ok := e.Message.(agentcore.CompactionMessage)
		cut := len(active) - m.KeptCount
		if !ok || m.KeptCount <= 0 || cut <= 0 || active[cut].ID != e.FirstKeptEntryID {
			// A broken reference (e.g. a repaired/imported file) must never
			// hide history or pull entries from a sibling branch.
			continue
		}
		active = append([]Entry{e}, active[cut:]...)
	}
	return active
}

// TranscriptMessages returns the conversation on path without the new model
// context markers. Historical inline summaries are kept: their original text
// was not preserved by old versions and the summary may be all that remains.
func TranscriptMessages(path []Entry) agentcore.MessageList {
	var msgs agentcore.MessageList
	for _, e := range path {
		if e.FirstKeptEntryID == "" || e.Message.Role() != agentcore.RoleCompaction {
			msgs = append(msgs, e.Message)
		}
	}
	return msgs
}

func messagesOf(entries []Entry) agentcore.MessageList {
	var msgs agentcore.MessageList
	for _, e := range entries {
		msgs = append(msgs, e.Message)
	}
	return msgs
}

// LoadTranscript reads the most recently written branch's actual conversation,
// not the compacted model context or a mix of sibling branches.
func (s *Store) LoadTranscript(id string) (SessionHeader, agentcore.MessageList, error) {
	h, entries, err := s.LoadEntriesStreaming(id)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	return h, TranscriptMessages(PathToLeaf(entries, LatestLeaf(entries))), nil
}

// AppendCompaction atomically grows the log by the not-yet-persisted raw tail
// and one summary marker. No retained message is copied or overwritten.
// persisted counts messages in the old model context (not JSONL entries).
func (s *Store) AppendCompaction(header SessionHeader, leaf string, persisted int, tail agentcore.MessageList, summary agentcore.CompactionMessage) (string, error) {
	if err := ValidateID(header.ID); err != nil {
		return "", err
	}
	storedHeader, entries, err := s.LoadEntriesStreaming(header.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	path := PathToLeaf(entries, leaf)
	active := contextEntries(path)
	if (leaf != "" && len(path) == 0) || len(active) != persisted {
		return "", fmt.Errorf("session: compaction cursor does not match the saved branch")
	}
	cut := len(active) + len(tail) - summary.KeptCount
	if cut <= 0 || summary.KeptCount <= 0 {
		return "", fmt.Errorf("session: invalid compaction retained tail")
	}
	firstNew := len(entries)
	entries, parent := extendEntries(entries, leaf, tail)
	var firstKept string
	if cut < len(active) {
		firstKept = active[cut].ID
	} else {
		firstKept = entries[firstNew+cut-len(active)].ID
	}
	marker := Entry{
		ID: newEntryID(), ParentID: parent, Timestamp: time.Now().UTC(),
		Message: redactMessage(redact.SeamSession, summary), FirstKeptEntryID: firstKept,
	}
	if storedHeader.Version != SchemaVersion {
		if err := s.writeEntries(header, append(entries, marker)); err != nil {
			return "", err
		}
		return marker.ID, nil
	}
	header.DisplayName = storedHeader.DisplayName
	header.ArchivedAt = storedHeader.ArchivedAt
	newEntries := make([]Entry, 0, len(entries)-firstNew+1)
	newEntries = append(newEntries, entries[firstNew:]...)
	newEntries = append(newEntries, marker)
	if err := s.appendEntriesAndMeta(header.ID, header, newEntries); err != nil {
		return "", err
	}
	return marker.ID, nil
}
