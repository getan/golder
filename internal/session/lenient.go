package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
)

// loadEntriesStreaming reads the session tree without checking the total file
// size. A line above the scanner's cap becomes a placeholder that preserves its
// tree metadata, while the file itself is left untouched. This is the loader
// for resume and all runtime write paths; strict LoadEntries is intentionally
// limited to operations such as export and repair that need the complete file.
func (s *Store) loadEntriesStreaming(id string) (SessionHeader, []Entry, int, error) {
	if id == "" {
		return SessionHeader{}, nil, 0, errors.New("session: empty id")
	}
	f, err := os.Open(s.path(id))
	if err != nil {
		return SessionHeader{}, nil, 0, fmt.Errorf("session: open %s: %w", id, err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	raw, _, cut, err := readBoundedLine(br, sessionScanBufMax)
	if err != nil && !errors.Is(err, io.EOF) {
		return SessionHeader{}, nil, 0, fmt.Errorf("session: read header: %w", err)
	}
	if cut || len(bytes.TrimSpace(raw)) == 0 {
		return SessionHeader{}, nil, 0, errors.New("session: header line is empty or oversized")
	}
	var header SessionHeader
	if err := json.Unmarshal(bytes.TrimSpace(raw), &header); err != nil {
		return SessionHeader{}, nil, 0, fmt.Errorf("session: parse header: %w", err)
	}
	if header.Version == 0 {
		return SessionHeader{}, nil, 0, errors.New("session: header missing version")
	}
	if header.Version > SchemaVersion {
		return SessionHeader{}, nil, 0, fmt.Errorf("session: file schema version %d newer than supported %d", header.Version, SchemaVersion)
	}
	wrapped := header.Version >= 3

	entries := make([]Entry, 0, 256)
	var updates []pendingEntryUpdate
	parent := ""
	skipped := 0
	for line := 2; ; line++ {
		raw, total, cut, err := readBoundedLine(br, sessionScanBufMax)
		if errors.Is(err, io.EOF) && len(raw) == 0 {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return SessionHeader{}, nil, 0, fmt.Errorf("session: read line %d: %w", line, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		if header.Version >= 5 && !cut && raw[len(raw)-1] != '\n' && isTransactionTail(raw) {
			break // interrupted final append; retain the last committed prefix
		}
		items := []json.RawMessage{raw}
		if !cut && recordKind(bytes.TrimSpace(raw)) == recordTransaction {
			var tx transactionRecord
			if err := json.Unmarshal(raw, &tx); err != nil {
				return SessionHeader{}, nil, 0, fmt.Errorf("session: parse transaction line %d: %w", line, err)
			}
			items = tx.Records
		}
		for _, raw := range items {
			if !cut {
				trimmed := bytes.TrimSpace(raw)
				if kind := recordKind(trimmed); kind != "" {
					switch kind {
					case recordMeta:
						var rec metaRecord
						if err := json.Unmarshal(trimmed, &rec); err != nil {
							return SessionHeader{}, nil, 0, fmt.Errorf("session: parse meta line %d: %w", line, err)
						}
						if rec.Header.ID != "" && rec.Header.ID != header.ID {
							return SessionHeader{}, nil, 0, fmt.Errorf("session: meta line %d belongs to session %q", line, rec.Header.ID)
						}
						header = rec.Header
					case recordEntryUpdate:
						var rec entryUpdateRecord
						if err := json.Unmarshal(trimmed, &rec); err != nil {
							return SessionHeader{}, nil, 0, fmt.Errorf("session: parse entry update line %d: %w", line, err)
						}
						msg, err := decodeRecordMessage(rec.Message)
						if err != nil {
							return SessionHeader{}, nil, 0, fmt.Errorf("session: line %d: %w", line, err)
						}
						updates = append(updates, pendingEntryUpdate{entryID: rec.EntryID, message: redactMessage(redact.SeamSession, msg)})
					case recordAssistantUpdate:
						var rec assistantUpdateRecord
						if err := json.Unmarshal(trimmed, &rec); err != nil {
							return SessionHeader{}, nil, 0, fmt.Errorf("session: parse assistant update line %d: %w", line, err)
						}
						msg, err := decodeRecordMessage(rec.Message)
						if err != nil {
							return SessionHeader{}, nil, 0, fmt.Errorf("session: line %d: %w", line, err)
						}
						updates = append(updates, pendingEntryUpdate{leafID: rec.LeafID, message: redactMessage(redact.SeamSession, msg)})
					}
					continue
				}
			}
			var e Entry
			if cut {
				id, parentID, ts := oversizedMeta(raw)
				if id == "" {
					id = newEntryID()
				}
				if parentID == "" {
					parentID = parent
				}
				if ts.IsZero() {
					ts = time.Now().UTC()
				}
				e = Entry{
					ID: id, ParentID: parentID, Timestamp: ts,
					Message: agentcore.UserMessage{
						RoleField: agentcore.RoleUser,
						Content: agentcore.ContentList{agentcore.NewTextContent(
							fmt.Sprintf("[oversized message skipped during load: %d bytes]", total))},
					},
				}
				skipped++
			} else if wrapped {
				if err := json.Unmarshal(bytes.TrimSpace(raw), &e); err != nil {
					return SessionHeader{}, nil, 0, fmt.Errorf("session: parse entry line %d: %w", line, err)
				}
			} else {
				var one agentcore.MessageList
				if err := json.Unmarshal([]byte("["+string(bytes.TrimSpace(raw))+"]"), &one); err != nil {
					return SessionHeader{}, nil, 0, fmt.Errorf("session: parse message line %d: %w", line, err)
				}
				if len(one) != 1 {
					return SessionHeader{}, nil, 0, fmt.Errorf("session: message line %d decoded to %d messages, want 1", line, len(one))
				}
				e = Entry{ID: legacyEntryID(line), ParentID: parent, Timestamp: header.UpdatedAt, Message: one[0]}
			}
			e.Message = redactMessage(redact.SeamSession, e.Message)
			entries = append(entries, e)
			parent = e.ID
		}
	}
	redactHeader(&header)
	applyEntryUpdates(entries, updates)
	return header, entries, skipped, nil
}

// LoadEntriesLenient is the diagnostic form of the streaming loader. Resume
// callers can report how many oversized lines were replaced in memory without
// rewriting the session.
func (s *Store) LoadEntriesLenient(id string) (SessionHeader, []Entry, int, error) {
	return s.loadEntriesStreaming(id)
}

// LoadEntriesStreaming loads the session tree for runtime use. Unlike
// LoadEntries, it does not reject a file merely because its total size exceeds
// SessionMaxLoadBytes; individual oversized lines are represented by metadata
// preserving placeholders. The skipped count is intentionally omitted for
// callers that only need the tree.
func (s *Store) LoadEntriesStreaming(id string) (SessionHeader, []Entry, error) {
	header, entries, _, err := s.loadEntriesStreaming(id)
	return header, entries, err
}
