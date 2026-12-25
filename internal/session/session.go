// Package session implements local JSONL session persistence and resume
// (US-024, #43). A session is stored as a single logically append-only JSONL file: the
// first line is a SessionHeader (schema version + metadata), and every
// subsequent line is one persisted message (user / assistant / toolResult),
// using the same "role"-discriminated encoding as agentcore.MessageList.
//
// The format is internally self-consistent and deliberately NOT wire-compatible
// with pi's session files (spec #16, session-format decision #5): golder owns the schema
// and versions it via SessionHeader.Version so future migrations have a hook.
//
// A persisted branch has two views: ContextMessages for model resume, and
// TranscriptMessages for replay without dropping the compacted history.
package session

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
)

// SchemaVersion is the current session file schema version. It is written into
// every SessionHeader and checked on read; an unknown (higher) version is a
// hard error so a newer file is never silently misread by an older binary.
//
// v2 adds the inline "compaction" message role (US-003): a compaction
// checkpoint persisted as one message line.
//
// v3 gives every persisted entry an id/parentId, forming a tree (US-005, #121)
// — the prerequisite for fork/clone/tree navigation. Each message line is
// wrapped as {"id","parentId","timestamp","message":{…}}. v1/v2 files (bare
// message lines) remain fully readable: readSession migrates them on load by
// synthesizing ids and chaining parentId to the previous entry, so old sessions
// still load and resume.
//
// v4 adds non-destructive compaction entries. A firstKeptEntryId on the entry
// wrapper means its summary projects a smaller model context, not that the
// original transcript was removed or reordered.
//
// v5 makes the JSONL file physically append-only. After the immutable header
// and entry lines, the writer may append small control records: a meta record
// carrying the latest mutable SessionHeader (UpdatedAt, Model, DisplayName,
// ArchivedAt, …) and message-update records for completed-turn footers. Older
// v1–v4 files remain readable and are migrated to v5 on their first write.
const SchemaVersion = 5

// sessionScanBufInit / sessionScanBufMax bound the line scanner used to read a
// session file. A single line holds one message, which can be large (a long
// tool result), so the max is raised well past bufio.Scanner's 64KiB default.
const (
	sessionScanBufInit = 64 * 1024
	sessionScanBufMax  = 16 * 1024 * 1024
)

// SessionMaxLoadBytes is the largest session file LoadEntries will read. A
// session above it is refused before a line is scanned, because the whole
// history and its redaction would otherwise occupy memory for minutes. The
// repair command streams such a file without loading it.
const SessionMaxLoadBytes = 256 << 20

// ErrSessionTooLarge reports a session file above SessionMaxLoadBytes.
var ErrSessionTooLarge = errors.New("session file is above the load limit")

// ErrSessionLineTooLong reports a line above the scanner's 16 MiB cap, which is
// what a single very large tool result looks like on disk.
var ErrSessionLineTooLong = errors.New("session has a line longer than 16 MiB")

// SessionHeader is the first line of a session file: schema version plus the
// metadata needed to list and resume a session without reading its messages.
type SessionHeader struct {
	// Version is the schema version (SchemaVersion at write time).
	Version int `json:"version"`
	// ID is the session identifier, also the file stem (see FileName).
	ID string `json:"id"`
	// CreatedAt is when the session file was created (RFC 3339, UTC).
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt is when the session was last appended to.
	UpdatedAt time.Time `json:"updatedAt"`
	// Model / Provider record what the session ran against, for display (the
	// /resume list, exports, /status's session section). They are history, not a
	// configuration: resuming a session serves it with the live provider/model of
	// the process doing the resuming, exactly as a launch does. Optional.
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// SystemPrompt is the system prompt the session ran under. Persisted so the
	// resumed context is faithful. Optional.
	SystemPrompt string `json:"systemPrompt,omitempty"`
	// BaseInstruction and AppendInstructions are the USER-AUTHORED halves of
	// SystemPrompt: --system-prompt's replacement text (empty when the default
	// guide was used) and the --append-system-prompt blocks. They are recorded
	// separately because a resumed session rebuilds its prompt: our own text
	// (guide, environment block, AGENTS.md, skills) describes the CURRENT binary
	// and working tree and is recomputed, while these two are the user's words
	// and are carried over verbatim. Optional and additive: sessions written
	// before these fields existed omit them and are rebuilt from the current
	// defaults.
	BaseInstruction    string   `json:"baseInstruction,omitempty"`
	AppendInstructions []string `json:"appendInstructions,omitempty"`
	// ParentSession is the id of the session this one was forked/cloned from
	// (US-006, #122). Empty for a session created from scratch. It records
	// lineage only; a fork is otherwise a fully independent session file.
	ParentSession string `json:"parentSession,omitempty"`
	// Cwd is the absolute working directory the session ran in, recorded so a
	// session can be attributed to a project (its stable project id derives from
	// this path). Used by /dream distillation to select the current project's
	// recent sessions (SPEC §5.3 / §11.3). Optional and additive: older schemas
	// omit it and still load; a session with an empty Cwd is treated as
	// unattributed and never matches a project-scoped distill.
	Cwd string `json:"cwd,omitempty"`
	// ContextFrom is the id of the session this one inherited its collapsed
	// context from (#480, "infinite context"). Empty when the session started
	// with no inherited checkpoint. Optional and additive: older schemas (v1/v2/v3)
	// omit it and still load.
	ContextFrom string `json:"contextFrom,omitempty"`
	// ContextWatermark is the message index up to which context was collapsed
	// into an inherited checkpoint (#480). Messages before this index live in the
	// checkpoint summary rather than the replayed transcript. Optional/additive.
	ContextWatermark int `json:"contextWatermark,omitempty"`
	// DisplayName is a person-assigned title. Empty preserves the historical
	// behavior where front-ends derive a title from the first user message.
	DisplayName string `json:"displayName,omitempty"`
	// ArchivedAt hides a session from ordinary recent lists without deleting its
	// transcript. Nil means active.
	ArchivedAt *time.Time `json:"archivedAt,omitempty"`
}

// Entry wraps one persisted message with the tree metadata introduced in schema
// v3 (US-005, #121): a stable ID plus the ParentID it descends from. A linear
// session is the degenerate tree where every entry's ParentID is the previous
// entry's ID; the first entry has an empty ParentID (a root). The wrapper is
// what lets a session fork/clone later — PathToLeaf walks the ParentID chain to
// reconstruct the linear conversation feeding any leaf.
type Entry struct {
	// ID is this entry's stable identifier (see newEntryID). Unique within a file.
	ID string
	// ParentID is the ID this entry descends from; empty for a root entry.
	ParentID string
	// Timestamp is when the entry was persisted (RFC 3339, UTC).
	Timestamp time.Time
	// Message is the wrapped agent message (user / assistant / toolResult / …).
	Message agentcore.Message
	// FirstKeptEntryID is set only on a compaction marker and refers to an
	// ancestor on the same branch. Older inline summaries leave it empty.
	FirstKeptEntryID string
}

// entryWire is the on-disk JSON shape of an Entry: the message is carried as a
// raw object so it round-trips through MessageList's role-discriminated decoder
// (agentcore.Message is a sealed interface with no default unmarshaler).
type entryWire struct {
	ID               string          `json:"id"`
	ParentID         string          `json:"parentId,omitempty"`
	Timestamp        time.Time       `json:"timestamp"`
	FirstKeptEntryID string          `json:"firstKeptEntryId,omitempty"`
	Message          json.RawMessage `json:"message"`
}

// v5 control-record kinds. Entries have no "type" field; a record with one of
// these kinds is interpreted by readSession instead of being decoded as Entry.
const (
	recordMeta            = "meta"
	recordEntryUpdate     = "entry_update"
	recordAssistantUpdate = "assistant_update"
	recordTransaction     = "transaction"
)

type recordEnvelope struct {
	Type string `json:"type"`
}

// transactionRecord commits a checkpoint as a single newline-terminated JSONL
// record. An interrupted write cannot expose a valid subset of its entries.
type transactionRecord struct {
	Type    string            `json:"type"`
	Records []json.RawMessage `json:"records"`
}

// metaRecord carries the latest header snapshot. It is deliberately a separate
// append rather than an in-place header edit, so appending needs no full-file
// temp/rename rewrite.
type metaRecord struct {
	Type   string        `json:"type"`
	Header SessionHeader `json:"header"`
}

// entryUpdateRecord patches one known entry (used by UpdateEntryMessage).
type entryUpdateRecord struct {
	Type    string          `json:"type"`
	EntryID string          `json:"entryId"`
	Message json.RawMessage `json:"message"`
}

// assistantUpdateRecord patches the nearest assistant ancestor of leafID at
// read time. The writer therefore does not need to scan the file to discover
// which persisted entry carries the completed-turn footer.
type assistantUpdateRecord struct {
	Type    string          `json:"type"`
	LeafID  string          `json:"leafId"`
	Message json.RawMessage `json:"message"`
}

type pendingEntryUpdate struct {
	entryID string
	leafID  string
	message agentcore.Message
}

// MarshalJSON emits the entry as {"id","parentId","timestamp","message":{…}}.
func (e Entry) MarshalJSON() ([]byte, error) {
	mb, err := json.Marshal(e.Message)
	if err != nil {
		return nil, fmt.Errorf("session: encode entry message: %w", err)
	}
	return json.Marshal(entryWire{ID: e.ID, ParentID: e.ParentID, Timestamp: e.Timestamp, FirstKeptEntryID: e.FirstKeptEntryID, Message: mb})
}

// UnmarshalJSON decodes an entry line, decoding the inner message with the same
// discriminated logic as agentcore.MessageList (by wrapping it in a one-element
// array).
func (e *Entry) UnmarshalJSON(data []byte) error {
	var w entryWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	e.ID = w.ID
	e.ParentID = w.ParentID
	e.Timestamp = w.Timestamp
	e.FirstKeptEntryID = w.FirstKeptEntryID
	if len(w.Message) == 0 {
		return fmt.Errorf("session: entry missing message")
	}
	var one agentcore.MessageList
	if err := json.Unmarshal([]byte("["+string(w.Message)+"]"), &one); err != nil {
		return fmt.Errorf("session: decode entry message: %w", err)
	}
	if len(one) != 1 {
		return fmt.Errorf("session: entry decoded to %d messages, want 1", len(one))
	}
	e.Message = one[0]
	return nil
}

// newEntryID returns a fresh 8-hex-character entry id (4 random bytes). This
// mirrors pi's generateEntryId (uuidv7().slice(-8)) in width; golder does not need
// the time-ordering of uuidv7 because entry order is already given by the
// ParentID chain, so a simple random id suffices and collisions within a single
// file are astronomically unlikely.
func newEntryID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read never fails in practice; fall back to a timestamp-derived
		// id so a session write never aborts on this path.
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

func recordKind(raw []byte) string {
	var env recordEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return ""
	}
	switch env.Type {
	case recordMeta, recordEntryUpdate, recordAssistantUpdate, recordTransaction:
		return env.Type
	default:
		return ""
	}
}

func decodeRecordMessage(raw json.RawMessage) (agentcore.Message, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("session: record missing message")
	}
	var one agentcore.MessageList
	if err := json.Unmarshal([]byte("["+string(raw)+"]"), &one); err != nil {
		return nil, fmt.Errorf("session: decode record message: %w", err)
	}
	if len(one) != 1 {
		return nil, fmt.Errorf("session: record decoded to %d messages, want 1", len(one))
	}
	return one[0], nil
}

// applyEntryUpdates folds v5 update records into the decoded tree. Entry
// updates target a known id; assistant updates walk the branch from leafID to
// its nearest assistant ancestor, exactly like the old in-place update did.
func applyEntryUpdates(entries []Entry, updates []pendingEntryUpdate) {
	if len(updates) == 0 || len(entries) == 0 {
		return
	}
	index := make(map[string]int, len(entries))
	for i := range entries {
		index[entries[i].ID] = i
	}
	for _, update := range updates {
		if update.entryID != "" {
			if i, ok := index[update.entryID]; ok {
				entries[i].Message = update.message
			}
			continue
		}
		for cur := update.leafID; cur != ""; {
			i, ok := index[cur]
			if !ok {
				break
			}
			if _, ok := entries[i].Message.(agentcore.AssistantMessage); ok {
				entries[i].Message = update.message
				break
			}
			cur = entries[i].ParentID
		}
	}
}

// PathToLeaf walks the ParentID chain from the entry identified by leafID back
// to its root and returns the entries in root→leaf order — the linear
// conversation that feeds the given leaf (US-005 acceptance criterion c). An
// empty leafID (or an unknown one) yields nil. If the chain references a missing
// parent the walk stops at the last resolvable ancestor rather than failing, so
// a partially corrupt file still yields the recoverable prefix.
func PathToLeaf(entries []Entry, leafID string) []Entry {
	if leafID == "" {
		return nil
	}
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	var rev []Entry
	seen := make(map[string]bool, len(entries))
	for id := leafID; id != ""; {
		e, ok := byID[id]
		if !ok || seen[id] {
			break // missing parent or a cycle: stop at the last good ancestor
		}
		seen[id] = true
		rev = append(rev, e)
		id = e.ParentID
	}
	// rev is leaf→root; reverse to root→leaf.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// FileName returns the on-disk file name for a session id (id + ".jsonl").
func FileName(id string) string { return id + ".jsonl" }

// TreeLine pairs one entry with its rendered display line, so a caller can print
// the tree AND map a 1-based selection index back to the entry it refers to (the
// slice order is the render order — a stable pre-order DFS). See RenderTreeLines.
type TreeLine struct {
	Entry Entry
	Text  string
	// Current is true for the entry whose id == leafID; callers render their own
	// tag for it (the REPL appends "← current", the TUI picker marks the row).
	Current bool
}

// treeMaxIndentCells caps how many 3-column indent cells a rendered line may
// carry. Indent only grows at real fork points (see RenderTreeLines), so this
// bound is only reachable with pathologically nested forks; lines deeper than
// the cap elide their outermost cells behind a "⋯" marker instead of growing.
const treeMaxIndentCells = 8

// RenderTreeLines renders the entry forest as human-readable lines for a pure
// line REPL — no TUI, no cursor control (US-007, #123). Each entry becomes one
// line in render order (element i ↔ the i-th printed line, so 1-based selector
// n → [n-1]); TreeLine.Current marks the entry behind leafID.
//
// Indentation is chain-compressed: a node with exactly one child continues that
// child in the same column (no connector, no extra indent), so a linear
// conversation — the common case — renders as a flat list and its width never
// grows with the message count. ├─/└─ connectors appear only where the tree
// actually forks, which keeps the indent proportional to the number of fork
// points on the path (capped at treeMaxIndentCells), never to session length.
// Roots (entries with an empty or dangling ParentID) anchor the forest;
// children are ordered by timestamp then id for stable output.
func RenderTreeLines(entries []Entry, leafID string) []TreeLine {
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		present[e.ID] = true
	}
	childrenOf := make(map[string][]Entry, len(entries))
	var roots []Entry
	for _, e := range entries {
		if e.ParentID == "" || !present[e.ParentID] {
			roots = append(roots, e)
		} else {
			childrenOf[e.ParentID] = append(childrenOf[e.ParentID], e)
		}
	}
	sortEntries(roots)
	for k := range childrenOf {
		sortEntries(childrenOf[k])
	}

	var lines []TreeLine
	// cells is the stack of open 3-column indent cells on the path to the
	// current node (one per fork level); connector is this node's own cell.
	var walk func(e Entry, cells []string, connector string)
	walk = func(e Entry, cells []string, connector string) {
		lines = append(lines, TreeLine{
			Entry:   e,
			Text:    joinTreeCells(cells) + connector + entrySummary(e),
			Current: e.ID == leafID,
		})

		if cell := treeContinuationCell(connector); cell != "" {
			cells = append(cells, cell)
		}
		kids := childrenOf[e.ID]
		switch {
		case len(kids) == 1:
			// Chain: the only child continues this node's column, so a linear
			// run of messages never indents.
			walk(kids[0], cells, "")
		case len(kids) > 1:
			// Fork: each child opens a ├─/└─ cell one column in.
			for i, k := range kids {
				walk(k, cells, treeConnector(i == len(kids)-1))
			}
		}
	}
	for _, r := range roots {
		walk(r, nil, "")
	}
	return lines
}

// treeConnector returns the 3-column cell drawn before a fork child's summary.
func treeConnector(last bool) string {
	if last {
		return "└─ "
	}
	return "├─ "
}

// treeContinuationCell returns the 3-column cell appended to the indent stack
// below a node: a vertical bar while later siblings still render (├─ row), a
// blank once this node is the last sibling (└─ row), and nothing for roots and
// chain nodes, which have no column of their own.
func treeContinuationCell(connector string) string {
	switch connector {
	case "├─ ":
		return "│  "
	case "└─ ":
		return "   "
	default:
		return ""
	}
}

// joinTreeCells renders the indent stack, collapsing the outermost cells behind
// a "⋯" marker once it exceeds treeMaxIndentCells so even pathologically nested
// forks keep their line width bounded.
func joinTreeCells(cells []string) string {
	if len(cells) <= treeMaxIndentCells {
		return strings.Join(cells, "")
	}
	keep := cells[len(cells)-(treeMaxIndentCells-1):]
	return "⋯  " + strings.Join(keep, "")
}

// sortEntries orders entries by timestamp, breaking ties by id so the render is
// deterministic even when entries share a timestamp (common within one turn).
func sortEntries(es []Entry) {
	sort.SliceStable(es, func(i, j int) bool {
		if !es[i].Timestamp.Equal(es[j].Timestamp) {
			return es[i].Timestamp.Before(es[j].Timestamp)
		}
		return es[i].ID < es[j].ID
	})
}

// entrySummary renders a one-line, role-tagged preview of an entry's message for
// the tree display (a full message would wrap and ruin the ASCII structure).
func entrySummary(e Entry) string {
	switch m := e.Message.(type) {
	case agentcore.UserMessage:
		return "user: " + treeOneLine(agentcore.ContentToText(m.Content))
	case agentcore.AssistantMessage:
		text := treeOneLine(agentcore.ContentToText(m.Content))
		calls := m.ToolCalls()
		if len(calls) > 0 {
			names := make([]string, len(calls))
			for i, c := range calls {
				names[i] = c.Name
			}
			tools := "[→ " + strings.Join(names, ", ") + "]"
			if text != "" {
				return "assistant: " + text + " " + tools
			}
			return "assistant " + tools
		}
		return "assistant: " + text
	case agentcore.ToolResultMessage:
		return "tool result: " + treeOneLine(agentcore.ContentToText(m.Content))
	case agentcore.CompactionMessage:
		return "compaction: " + treeOneLine(m.Summary)
	default:
		return e.Message.Role()
	}
}

// treeOneLine collapses a possibly multi-line message into a single trimmed,
// truncated line so tree rows stay on one physical line.
func treeOneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	const max = 72
	if len(s) > max {
		s = s[:max] + " …"
	}
	return s
}

// NewID returns a time-ordered session id: a UTC timestamp stem that sorts
// lexicographically by creation time (e.g. "20260710-142530-uniq"). The suffix
// disambiguates sessions created within the same second.
func NewID(now time.Time) string {
	return fmt.Sprintf("%s-%06d", now.UTC().Format("20060102-150405"), now.UTC().Nanosecond()/1000%1_000_000)
}

// Store persists sessions as JSONL files under a directory (typically
// ~/.golder/sessions). The zero value is unusable; construct with NewStore.
type Store struct {
	dir string
}

// NewStore returns a Store rooted at dir, creating the directory if needed.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("session: store dir must not be empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("session: create store dir: %w", err)
	}
	return &Store{dir: dir}, nil
}

// Dir returns the store's root directory.
func (s *Store) Dir() string { return s.dir }

// path returns the on-disk path for a session id.
func (s *Store) path(id string) string { return filepath.Join(s.dir, FileName(id)) }

// Save writes header and messages to a fresh session file, overwriting any
// existing file for the same id. The header's Version is forced to
// SchemaVersion; CreatedAt/UpdatedAt are left as the caller set them. Save is
// the whole-session write; Append adds messages to an existing file.
func (s *Store) Save(header SessionHeader, messages agentcore.MessageList) error {
	header.Version = SchemaVersion
	if header.ID == "" {
		return fmt.Errorf("session: header ID must not be empty")
	}
	redactHeader(&header)
	messages = redactMessageList(redact.SeamSession, messages)
	return s.atomicWrite(header.ID, func(w io.Writer) error {
		return writeSession(w, header, messages)
	})
}

// SaveEntries writes header plus the given entries verbatim — preserving each
// entry's id/parentId — to a fresh session file, overwriting any existing file
// for header.ID. Unlike Save (which generates fresh ids and a linear chain from
// a MessageList), SaveEntries persists an already-known tree, which is what Fork
// needs: it copies a path of existing entries into a new session file without
// disturbing their identifiers. The header's Version is forced to SchemaVersion.
func (s *Store) SaveEntries(header SessionHeader, entries []Entry) error {
	for i := range entries {
		entries[i].Message = redactMessage(redact.SeamSession, entries[i].Message)
	}
	return s.writeEntries(header, entries)
}

// writeEntries is the write half of SaveEntries: the schema stamp, the header
// redaction and the atomic rewrite. The caller owns message redaction, which is
// what lets AppendBranch skip the entries it just loaded (LoadEntries already
// redacted them) instead of scanning the whole history a second time.
func (s *Store) writeEntries(header SessionHeader, entries []Entry) error {
	header.Version = SchemaVersion
	if header.ID == "" {
		return fmt.Errorf("session: header ID must not be empty")
	}
	redactHeader(&header)
	return s.atomicWrite(header.ID, func(w io.Writer) error {
		return writeSessionEntries(w, header, entries)
	})
}

// atomicWrite writes a session file for id by streaming through write into a
// temp file and atomically renaming it into place, so a concurrent reader never
// sees a half-written file. It is the shared write plumbing behind Save and
// SaveEntries.
func (s *Store) atomicWrite(id string, write func(w io.Writer) error) error {
	tmp := s.path(id) + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("session: create %s: %w", tmp, err)
	}
	w := bufio.NewWriter(f)
	if err := write(w); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("session: flush %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("session: close %s: %w", tmp, err)
	}
	// Atomic replace so a reader never sees a half-written file.
	if err := os.Rename(tmp, s.path(id)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("session: commit %s: %w", id, err)
	}
	return nil
}

func encodeRecordLine(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// lastCompleteLineEnd locates the delimiter before an interrupted final write.
func lastCompleteLineEnd(f *os.File, size int64) (int64, error) {
	var buf [4096]byte
	for end := size; end > 0; {
		start := max(int64(0), end-int64(len(buf)))
		n, err := f.ReadAt(buf[:end-start], start)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

const transactionPrefix = `{"type":"transaction"`

func isTransactionTail(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	prefix := []byte(transactionPrefix)
	return bytes.HasPrefix(raw, prefix) || bytes.HasPrefix(prefix, raw)
}

// recoverTransactionTail removes only a recognizable interrupted transaction.
// It must run under the session writer's existing exclusive ownership.
func (s *Store) recoverTransactionTail(id string) error {
	f, err := os.OpenFile(s.path(id), os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	end, err := lastCompleteLineEnd(f, info.Size())
	if err != nil {
		return fmt.Errorf("session: cannot recover incomplete tail: %w", err)
	}
	if end == 0 {
		return errors.New("session: incomplete tail has no complete header")
	}
	probe := make([]byte, min(int64(len(transactionPrefix)), info.Size()-end))
	if _, err := f.ReadAt(probe, end); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !isTransactionTail(probe) {
		return fmt.Errorf("session: incomplete trailing record is not a transaction")
	}
	return f.Truncate(end)
}

// appendRecordLines is the v5 physical append primitive. All new lines are
// encoded before the file is opened, written with O_APPEND, and rolled back to
// the original size if the write fails mid-record.
func (s *Store) appendRecordLines(id string, lines ...[]byte) error {
	path := s.path(id)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("session: open %s for append: %w", id, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("session: stat %s: %w", id, err)
	}
	start := info.Size()
	var buf bytes.Buffer
	if start > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], start-1); err != nil {
			f.Close()
			return fmt.Errorf("session: inspect %s: %w", id, err)
		}
		if last[0] != '\n' {
			f.Close()
			return fmt.Errorf("session: incomplete trailing record in %s; refusing append", id)
		}
	}
	for _, line := range lines {
		buf.Write(line)
	}
	data := buf.Bytes()
	for len(data) > 0 {
		n, err := f.Write(data)
		if err == nil && n == 0 {
			err = io.ErrShortWrite
		}
		if err != nil {
			_ = f.Truncate(start)
			f.Close()
			return fmt.Errorf("session: append %s: %w", id, err)
		}
		data = data[n:]
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("session: sync %s: %w", id, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("session: close %s: %w", id, err)
	}
	return nil
}

func (s *Store) appendRecords(id string, records ...any) error {
	items := make([]json.RawMessage, 0, len(records))
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("session: encode %s: %w", id, err)
		}
		items = append(items, line)
	}
	line, err := encodeRecordLine(transactionRecord{Type: recordTransaction, Records: items})
	if err != nil {
		return fmt.Errorf("session: encode transaction %s: %w", id, err)
	}
	if err := s.recoverTransactionTail(id); err != nil {
		return fmt.Errorf("session: recover %s before append: %w", id, err)
	}
	if len(line) >= sessionScanBufMax {
		// A transaction must remain readable under the per-line limit. For a
		// larger checkpoint preserve atomicity by writing the original log plus
		// ordinary records through the existing atomic replacement path.
		return s.atomicWrite(id, func(w io.Writer) error {
			f, err := os.Open(s.path(id))
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.Copy(w, f); err != nil {
				return err
			}
			for _, item := range items {
				if _, err := w.Write(append(item, '\n')); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return s.appendRecordLines(id, line)
}

func metaRecordFor(header SessionHeader) metaRecord {
	header.Version = SchemaVersion
	redactHeader(&header)
	return metaRecord{Type: recordMeta, Header: header}
}

func (s *Store) appendEntriesAndMeta(id string, header SessionHeader, entries []Entry) error {
	records := make([]any, 0, len(entries)+1)
	for _, e := range entries {
		records = append(records, e)
	}
	records = append(records, metaRecordFor(header))
	return s.appendRecords(id, records...)
}

// ensureWritableSchema migrates a legacy v1-v4 session once so subsequent
// operations can use the v5 append log. It returns the current header and
// whether the file existed.
func (s *Store) ensureWritableSchema(id string) (SessionHeader, bool, error) {
	header, err := s.loadHeader(id)
	if errors.Is(err, os.ErrNotExist) {
		return SessionHeader{}, false, nil
	}
	if err != nil {
		return SessionHeader{}, false, err
	}
	if header.Version > SchemaVersion {
		return SessionHeader{}, true, fmt.Errorf("session: file schema version %d newer than supported %d", header.Version, SchemaVersion)
	}
	if header.Version == SchemaVersion {
		return header, true, nil
	}
	legacyHeader, entries, _, err := s.loadEntriesStreaming(id)
	if err != nil {
		return SessionHeader{}, true, err
	}
	if err := s.writeEntries(legacyHeader, entries); err != nil {
		return SessionHeader{}, true, err
	}
	legacyHeader.Version = SchemaVersion
	return legacyHeader, true, nil
}

// writeSession emits the header line followed by one entry line per message.
// Each message is wrapped in an Entry: ids are generated fresh and ParentID is
// chained to the previous entry so a linear session is persisted as a linear
// tree (schema v3). The chain is what PathToLeaf later walks.
func writeSession(w io.Writer, header SessionHeader, messages agentcore.MessageList) error {
	enc := json.NewEncoder(w)
	if err := enc.Encode(header); err != nil {
		return fmt.Errorf("session: encode header: %w", err)
	}
	now := time.Now().UTC()
	parentID := ""
	for i, m := range messages {
		e := Entry{ID: newEntryID(), ParentID: parentID, Timestamp: now, Message: m}
		if err := enc.Encode(e); err != nil {
			return fmt.Errorf("session: encode message[%d]: %w", i, err)
		}
		parentID = e.ID
	}
	return nil
}

// writeSessionEntries emits the header line followed by the given entries
// verbatim, preserving their ids and parentIds. It is the whole-tree counterpart
// to writeSession (which synthesizes a fresh linear chain from a MessageList).
func writeSessionEntries(w io.Writer, header SessionHeader, entries []Entry) error {
	enc := json.NewEncoder(w)
	if err := enc.Encode(header); err != nil {
		return fmt.Errorf("session: encode header: %w", err)
	}
	for i, e := range entries {
		if err := enc.Encode(e); err != nil {
			return fmt.Errorf("session: encode entry[%d]: %w", i, err)
		}
	}
	return nil
}

// Load reads a session file and returns its header and messages. It validates
// the schema version (an unknown version is rejected) and decodes each entry
// line, returning the messages in file order (root→leaf for a linear session).
// Old v1/v2 files (bare message lines) are migrated transparently. Load is the
// linear view; LoadEntries exposes the id/parentId tree metadata.
func (s *Store) Load(id string) (SessionHeader, agentcore.MessageList, error) {
	header, entries, err := s.LoadEntriesStreaming(id)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	msgs := make(agentcore.MessageList, len(entries))
	for i, e := range entries {
		msgs[i] = e.Message
	}
	return header, msgs, nil
}

// LoadEntries reads a session file and returns its header plus the tree entries
// (id/parentId + message) in file order. v1/v2 files are migrated on load:
// every bare message line is wrapped in an Entry with a synthesized id and its
// ParentID chained to the previous entry, so old sessions load and resume
// exactly as they did before (US-005 acceptance criterion b/d).
func (s *Store) LoadEntries(id string) (SessionHeader, []Entry, error) {
	f, err := os.Open(s.path(id))
	if err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: open %s: %w", id, err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > SessionMaxLoadBytes {
		return SessionHeader{}, nil, fmt.Errorf("session %s: %w (%d bytes); run golder session repair %s", id, ErrSessionTooLarge, fi.Size(), id)
	}
	header, entries, err := readSession(f)
	if err != nil {
		if errors.Is(err, ErrSessionLineTooLong) {
			return SessionHeader{}, nil, fmt.Errorf("session %s: %w; run golder session repair %s", id, err, id)
		}
		return SessionHeader{}, nil, err
	}
	redactHeader(&header)
	for i := range entries {
		entries[i].Message = redactMessage(redact.SeamSession, entries[i].Message)
	}
	return header, entries, nil
}

// redactHeader scrubs the user-authored/session-level text that bypasses the
// message pipeline (the system prompt and the two instruction halves).
func redactHeader(header *SessionHeader) {
	r := redact.Default()
	if r == nil || header == nil {
		return
	}
	header.SystemPrompt = r.Text(redact.SeamSession, "", header.SystemPrompt)
	header.BaseInstruction = r.Text(redact.SeamSession, "", header.BaseInstruction)
	header.DisplayName = r.Text(redact.SeamSession, "", header.DisplayName)
	for i := range header.AppendInstructions {
		header.AppendInstructions[i] = r.Text(redact.SeamSession, "", header.AppendInstructions[i])
	}
}

func redactMessageList(seam redact.Seam, msgs agentcore.MessageList) agentcore.MessageList {
	for i, message := range msgs {
		clean, changed := omitComputerImages(message)
		if changed {
			copied := append(agentcore.MessageList(nil), msgs...)
			copied[i] = clean
			for j := i + 1; j < len(copied); j++ {
				copied[j], _ = omitComputerImages(copied[j])
			}
			msgs = copied
			break
		}
	}
	r := redact.Default()
	if r == nil {
		return msgs
	}
	return r.Messages(seam, msgs)
}

func redactMessage(seam redact.Seam, m agentcore.Message) agentcore.Message {
	m, _ = omitComputerImages(m)
	r := redact.Default()
	if r == nil {
		return m
	}
	return r.Message(seam, m)
}

// Computer screenshots may contain unrelated private desktop content. They are
// available to the live model turn, but session persistence replaces their image
// blocks with text without mutating the live context or breaking tool pairing.
func omitComputerImages(message agentcore.Message) (agentcore.Message, bool) {
	var result agentcore.ToolResultMessage
	switch m := message.(type) {
	case agentcore.ToolResultMessage:
		result = m
	case *agentcore.ToolResultMessage:
		if m == nil {
			return message, false
		}
		result = *m
	default:
		return message, false
	}
	if result.ToolName != "computer" {
		return message, false
	}
	content := make(agentcore.ContentList, 0, len(result.Content))
	changed := false
	for _, block := range result.Content {
		switch block.(type) {
		case agentcore.ImageContent, *agentcore.ImageContent:
			content = append(content, agentcore.NewTextContent("[Computer screenshot omitted from persisted session.]"))
			changed = true
		default:
			content = append(content, block)
		}
	}
	if !changed {
		return message, false
	}
	result.Content = content
	return result, true
}

// readSession decodes a session stream: header line first, then entries. For
// schema v3 each line is an Entry ({id,parentId,timestamp,message}). For older
// v1/v2 files each line is a bare message; readSession migrates them by
// synthesizing ids and chaining parentId to the previous entry.
func readSession(r io.Reader) (SessionHeader, []Entry, error) {
	sc := bufio.NewScanner(r)
	// Session lines can be large (long tool results); grow the buffer well past
	// the default 64KB token cap.
	sc.Buffer(make([]byte, 0, sessionScanBufInit), sessionScanBufMax)
	sc.Split(scanSessionLine)

	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			if errors.Is(err, bufio.ErrTooLong) {
				return SessionHeader{}, nil, fmt.Errorf("session: read header: %w", ErrSessionLineTooLong)
			}
			return SessionHeader{}, nil, fmt.Errorf("session: read header: %w", err)
		}
		return SessionHeader{}, nil, fmt.Errorf("session: empty file (no header)")
	}
	var header SessionHeader
	if err := json.Unmarshal(sc.Bytes(), &header); err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: parse header: %w", err)
	}
	if header.Version == 0 {
		return SessionHeader{}, nil, fmt.Errorf("session: header missing version")
	}
	if header.Version > SchemaVersion {
		return SessionHeader{}, nil, fmt.Errorf("session: file schema version %d newer than supported %d", header.Version, SchemaVersion)
	}
	// v3+ lines are wrapped entries; v1/v2 lines are bare messages that we migrate.
	wrapped := header.Version >= 3

	var entries []Entry
	var updates []pendingEntryUpdate
	parentID := ""
	var applyRecord func([]byte, int) error
	applyRecord = func(raw []byte, line int) error {
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		if kind := recordKind(raw); kind != "" {
			switch kind {
			case recordTransaction:
				var rec transactionRecord
				if err := json.Unmarshal(raw, &rec); err != nil {
					return fmt.Errorf("session: parse transaction line %d: %w", line, err)
				}
				for _, item := range rec.Records {
					if recordKind(item) == recordTransaction {
						return fmt.Errorf("session: nested transaction on line %d", line)
					}
					if err := applyRecord(item, line); err != nil {
						return err
					}
				}
			case recordMeta:
				var rec metaRecord
				if err := json.Unmarshal(raw, &rec); err != nil {
					return fmt.Errorf("session: parse meta line %d: %w", line, err)
				}
				if rec.Header.ID != "" && rec.Header.ID != header.ID {
					return fmt.Errorf("session: meta line %d belongs to session %q", line, rec.Header.ID)
				}
				header = rec.Header
			case recordEntryUpdate:
				var rec entryUpdateRecord
				if err := json.Unmarshal(raw, &rec); err != nil {
					return fmt.Errorf("session: parse entry update line %d: %w", line, err)
				}
				msg, err := decodeRecordMessage(rec.Message)
				if err != nil {
					return fmt.Errorf("session: line %d: %w", line, err)
				}
				updates = append(updates, pendingEntryUpdate{entryID: rec.EntryID, message: msg})
			case recordAssistantUpdate:
				var rec assistantUpdateRecord
				if err := json.Unmarshal(raw, &rec); err != nil {
					return fmt.Errorf("session: parse assistant update line %d: %w", line, err)
				}
				msg, err := decodeRecordMessage(rec.Message)
				if err != nil {
					return fmt.Errorf("session: line %d: %w", line, err)
				}
				updates = append(updates, pendingEntryUpdate{leafID: rec.LeafID, message: msg})
			}
			return nil
		}
		var e Entry
		if wrapped {
			if err := json.Unmarshal(raw, &e); err != nil {
				return fmt.Errorf("session: parse entry line %d: %w", line, err)
			}
		} else {
			// Migrate a bare v1/v2 message line: reuse MessageList's discriminated
			// decoding, then synthesize the tree metadata (id + parentId chain).
			var one agentcore.MessageList
			if err := json.Unmarshal([]byte("["+string(raw)+"]"), &one); err != nil {
				return fmt.Errorf("session: parse message line %d: %w", line, err)
			}
			if len(one) != 1 {
				return fmt.Errorf("session: message line %d decoded to %d messages, want 1", line, len(one))
			}
			e = Entry{ID: legacyEntryID(line), ParentID: parentID, Timestamp: header.UpdatedAt, Message: one[0]}
		}
		entries = append(entries, e)
		parentID = e.ID
		return nil
	}
	for line := 2; sc.Scan(); line++ {
		raw := sc.Bytes()
		if header.Version >= 5 && len(raw) > 0 && raw[len(raw)-1] != '\n' && isTransactionTail(raw) {
			// A torn final transaction is not committed; the preceding prefix is
			// still readable. A later append refuses this tail rather than hiding it.
			break
		}
		if err := applyRecord(raw, line); err != nil {
			return SessionHeader{}, nil, err
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return SessionHeader{}, nil, fmt.Errorf("session: %w", ErrSessionLineTooLong)
		}
		return SessionHeader{}, nil, fmt.Errorf("session: scan: %w", err)
	}
	applyEntryUpdates(entries, updates)
	return header, entries, nil
}

// scanSessionLine retains the delimiter so readSession can distinguish a torn
// EOF record from corruption in a complete newline-terminated record.
func scanSessionLine(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// List returns the headers of all sessions in the store, sorted by UpdatedAt
// descending (most recently used first). Files that fail to parse are skipped
// rather than failing the whole listing, so one corrupt session does not hide
// the rest.
func (s *Store) List() ([]SessionHeader, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("session: read store dir: %w", err)
	}
	var headers []SessionHeader
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		h, err := s.loadHeader(id)
		if err != nil {
			continue // skip unreadable/corrupt session
		}
		headers = append(headers, h)
	}
	sort.Slice(headers, func(i, j int) bool {
		return headers[i].UpdatedAt.After(headers[j].UpdatedAt)
	})
	return headers, nil
}

// loadHeader reads the first header line plus, for v5 files, the small meta
// record at the tail when present. The tail read is O(1) and keeps List cheap
// while reflecting UpdatedAt/DisplayName/ArchivedAt appended without rewrite.
func (s *Store) loadHeader(id string) (SessionHeader, error) {
	f, err := os.Open(s.path(id))
	if err != nil {
		return SessionHeader{}, err
	}
	defer f.Close()
	fi, statErr := f.Stat()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, sessionScanBufInit), sessionScanBufMax)
	if !sc.Scan() {
		return SessionHeader{}, fmt.Errorf("session: empty file")
	}
	var header SessionHeader
	if err := json.Unmarshal(sc.Bytes(), &header); err != nil {
		return SessionHeader{}, err
	}
	if header.Version == 0 {
		return SessionHeader{}, fmt.Errorf("session: missing version")
	}
	if statErr == nil && header.Version >= 5 {
		if rec, ok := readLastMetaRecord(f, fi.Size()); ok &&
			(rec.Header.ID == "" || rec.Header.ID == header.ID) {
			header = rec.Header
		}
	}
	return header, nil
}

func readLastMetaRecord(f *os.File, size int64) (metaRecord, bool) {
	const initialTail = 256 << 10
	if size <= 0 {
		return metaRecord{}, false
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return metaRecord{}, false
	}
	if last[0] != '\n' {
		end, err := lastCompleteLineEnd(f, size)
		if err != nil || end == 0 {
			return metaRecord{}, false
		}
		size = end
	}
	for n := min(int64(initialTail), size); ; n = min(n*2, min(size, int64(sessionScanBufMax))) {
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, size-n); err != nil && !errors.Is(err, io.EOF) {
			return metaRecord{}, false
		}
		end := len(bytes.TrimRight(buf, "\n\r \t"))
		if end == 0 {
			return metaRecord{}, false
		}
		start := bytes.LastIndexByte(buf[:end], '\n') + 1
		line := buf[start:end]
		// Do not interpret an arbitrary nested object in an entry as session
		// metadata. When the tail window starts mid-line, inspect the real line
		// prefix before trusting the metadata marker in the suffix.
		if start == 0 && n < size {
			lineStart, err := lastCompleteLineEnd(f, size-1)
			if err != nil {
				return metaRecord{}, false
			}
			var prefix [32]byte
			count, err := f.ReadAt(prefix[:], lineStart)
			if err != nil && !errors.Is(err, io.EOF) {
				return metaRecord{}, false
			}
			if !bytes.HasPrefix(prefix[:count], []byte(transactionPrefix)) &&
				!bytes.HasPrefix(prefix[:count], []byte(`{"type":"meta"`)) {
				return metaRecord{}, false
			}
		} else if kind := recordKind(line); kind != recordTransaction && kind != recordMeta {
			return metaRecord{}, false
		}
		const marker = `{"type":"meta","header":`
		if i := bytes.LastIndex(line, []byte(marker)); i >= 0 {
			var rec metaRecord
			if err := json.NewDecoder(bytes.NewReader(line[i:])).Decode(&rec); err == nil {
				return rec, true
			}
		}
		if start > 0 || n == size || n >= sessionScanBufMax {
			return metaRecord{}, false
		}
	}
}

// Append adds messages to an existing session file and bumps its UpdatedAt to
// updatedAt. It is the incremental-persistence primitive: a driver that wants to
// grow a session turn-by-turn appends only the newly produced messages rather
// than rewriting the whole file itself. If the session does not exist it is an
// error — use Save to create one first.
//
// v5 appends only the new entries and a small meta record. Updating UpdatedAt
// no longer rewrites the previous transcript.
func (s *Store) Append(id string, updatedAt time.Time, messages agentcore.MessageList) error {
	header, entries, err := s.LoadEntriesStreaming(id)
	if err != nil {
		return err
	}
	header.UpdatedAt = updatedAt
	newEntries, _ := extendEntries(nil, LatestLeaf(entries), messages)
	if header.Version != SchemaVersion {
		combined := make([]Entry, 0, len(entries)+len(newEntries))
		combined = append(combined, entries...)
		combined = append(combined, newEntries...)
		return s.writeEntries(header, combined)
	}
	return s.appendEntriesAndMeta(id, header, newEntries)
}

// AppendBranch appends messages as a chain descending from parentLeafID,
// preserving every existing entry — and therefore any other branches — in the
// session file (US-007, #123). Like Append, it preserves entry IDs, but the
// caller can continue from a historical entry rather than the latest leaf.
//
// Each message becomes a fresh entry (new id, ParentID chained to the previous
// one, first chained to parentLeafID). An empty parentLeafID roots the new chain.
// On an existing v5 file only the new entries and a meta record are physically
// appended; legacy files are migrated once. It returns the id of the new leaf —
// the last appended entry — so the caller can track the active branch. If the
// session file does not yet exist it is created (the fresh-session first-turn
// case).
func (s *Store) AppendBranch(header SessionHeader, parentLeafID string, messages agentcore.MessageList) (string, error) {
	if header.ID == "" {
		return "", fmt.Errorf("session: header ID must not be empty")
	}
	header.Version = SchemaVersion
	newEntries, leaf := extendEntries(nil, parentLeafID, messages)
	current, existed, err := s.ensureWritableSchema(header.ID)
	if err != nil {
		return "", err
	}
	if !existed {
		if err := s.writeEntries(header, newEntries); err != nil {
			return "", err
		}
		return leaf, nil
	}
	// The caller's long-lived header may predate a rename or archive operation.
	// Those fields are owned by the metadata operations, not by a checkpoint.
	header.DisplayName = current.DisplayName
	header.ArchivedAt = current.ArchivedAt
	if err := s.appendEntriesAndMeta(header.ID, header, newEntries); err != nil {
		return "", err
	}
	return leaf, nil
}

// UpdateEntryMessage replaces one entry's message in place. It is used for
// metadata that is only known after the assistant message was already
// checkpointed (the completed-turn footer). The entry must currently hold an
// assistant message; touching a tool result or user turn would corrupt the
// conversation.
func (s *Store) UpdateEntryMessage(id, entryID string, message agentcore.Message) error {
	header, entries, err := s.LoadEntriesStreaming(id)
	if err != nil {
		return err
	}
	for i := range entries {
		if entries[i].ID != entryID {
			continue
		}
		if _, ok := entries[i].Message.(agentcore.AssistantMessage); !ok {
			return fmt.Errorf("session: entry %s is not an assistant message", entryID)
		}
		clean := redactMessage(redact.SeamSession, message)
		header.UpdatedAt = time.Now().UTC()
		if header.Version != SchemaVersion {
			entries[i].Message = clean
			return s.writeEntries(header, entries)
		}
		raw, err := json.Marshal(clean)
		if err != nil {
			return fmt.Errorf("session: encode updated message: %w", err)
		}
		return s.appendRecords(id,
			entryUpdateRecord{Type: recordEntryUpdate, EntryID: entryID, Message: raw},
			metaRecordFor(header),
		)
	}
	return fmt.Errorf("session: entry %s not found", entryID)
}

// UpdateLastAssistant replaces the nearest assistant entry on the branch that
// ends at leafID. It is the footer's write path: the final assistant may be
// followed by a tool result or a settled `!` command, so the active leaf is not
// necessarily the assistant entry that carries the stats.
func (s *Store) UpdateLastAssistant(id, leafID string, message agentcore.Message) error {
	if leafID == "" {
		return fmt.Errorf("session: empty leaf id")
	}
	header, existed, err := s.ensureWritableSchema(id)
	if err != nil {
		return err
	}
	if !existed {
		return fmt.Errorf("session: open %s: %w", id, os.ErrNotExist)
	}
	raw, err := json.Marshal(redactMessage(redact.SeamSession, message))
	if err != nil {
		return fmt.Errorf("session: encode updated assistant message: %w", err)
	}
	header.UpdatedAt = time.Now().UTC()
	return s.appendRecords(id,
		assistantUpdateRecord{Type: recordAssistantUpdate, LeafID: leafID, Message: raw},
		metaRecordFor(header),
	)
}

func extendEntries(entries []Entry, parent string, messages agentcore.MessageList) ([]Entry, string) {
	now := time.Now().UTC()
	for _, m := range messages {
		// The entries LoadEntries returned are already redacted; only the new
		// messages need the scan. Redacting them all again here was the second
		// full-history pass in an append.
		e := Entry{
			ID: newEntryID(), ParentID: parent, Timestamp: now,
			Message: redactMessage(redact.SeamSession, m),
		}
		entries = append(entries, e)
		parent = e.ID
	}
	return entries, parent
}

// Fork creates a new session whose contents are the linear path from the root
// down to leafID in the source session, copied verbatim (each entry keeps its
// id/parentId). The new session gets a fresh id (derived from now) and its
// header carries ParentSession = sourceID so the lineage is recorded. It returns
// the new session's header and its entries.
//
// This is the primitive behind /fork and /clone (US-006, #122):
//
//   - /clone passes the current leaf id → the entire current conversation is
//     duplicated into an independent session (position "at").
//   - /fork passes a historical user message's PARENT id → the new session holds
//     everything up to but excluding that message, so the user re-prompts from
//     that point on a fresh branch (position "before").
//
// Because the copy lands in a brand-new file, appending to either the source or
// the fork never touches the other — the two branches are fully isolated. An
// empty leafID copies nothing but the header (an empty new session rooted at the
// source), which is the correct behavior for forking before the very first
// message.
func (s *Store) Fork(sourceID, leafID string, now time.Time) (SessionHeader, []Entry, error) {
	srcHeader, entries, err := s.LoadEntriesStreaming(sourceID)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	path := PathToLeaf(entries, leafID)
	newHeader := SessionHeader{
		ID:                 NewID(now),
		CreatedAt:          now,
		UpdatedAt:          now,
		Model:              srcHeader.Model,
		Provider:           srcHeader.Provider,
		SystemPrompt:       srcHeader.SystemPrompt,
		BaseInstruction:    srcHeader.BaseInstruction,
		AppendInstructions: srcHeader.AppendInstructions,
		ParentSession:      sourceID,
	}
	// path comes from LoadEntries, so its messages are already redacted.
	if err := s.writeEntries(newHeader, path); err != nil {
		return SessionHeader{}, nil, err
	}
	return newHeader, path, nil
}
