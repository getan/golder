package manager

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	BoardTextMax        = 16_000
	BoardPostLimit      = 20_000
	BoardSnapshotMax    = 600
	boardLogMaxBytes    = 8 << 20
	boardLogTargetBytes = 4 << 20
	boardCompactMinKeep = 256
	boardStateVersion   = 3
)

// BoardPost is one shared coordination message or an auto-mirrored task event.
type BoardPost struct {
	Seq       uint64    `json:"seq"`
	Time      time.Time `json:"time"`
	Author    string    `json:"author"`
	Text      string    `json:"text"`
	Channel   string    `json:"channel,omitempty"`
	Kind      string    `json:"kind,omitempty"`
	Mentions  []string  `json:"mentions,omitempty"`
	Refs      []uint64  `json:"refs,omitempty"`
	TaskID    string    `json:"taskId,omitempty"`
	Attempt   int       `json:"attempt,omitempty"`
	GroupID   string    `json:"groupId,omitempty"`
	BigTaskID string    `json:"bigTaskId,omitempty"`
	// BigTaskGoalSnapshot preserves the full big-task goal for historical
	// groups after the owning tasks have been pruned.
	BigTaskGoalSnapshot string `json:"bigTaskGoalSnapshot,omitempty"`
	// TaskGoalSnapshot preserves the owning task's goal title even after the
	// task record is pruned, so historical board groups keep their context.
	TaskGoalSnapshot string `json:"taskGoalSnapshot,omitempty"`
	EventID          string `json:"eventId,omitempty"`
}

// BoardRequest is the validated input for a user-visible board post.
type BoardRequest struct {
	Author              string `json:"author"`
	Text                string `json:"text"`
	Channel             string `json:"channel,omitempty"`
	Kind                string `json:"kind,omitempty"`
	TaskID              string `json:"taskId,omitempty"`
	Attempt             int    `json:"attempt,omitempty"`
	GroupID             string `json:"groupId,omitempty"`
	BigTaskID           string `json:"bigTaskId,omitempty"`
	BigTaskGoalSnapshot string `json:"bigTaskGoalSnapshot,omitempty"`
	// TaskGoalSnapshot is normally derived by the Manager from the task record.
	TaskGoalSnapshot string `json:"taskGoalSnapshot,omitempty"`
	EventID          string `json:"-"`
}

type boardState struct {
	Version  int               `json:"version"`
	Seq      uint64            `json:"seq"`
	Reads    map[string]uint64 `json:"reads,omitempty"`
	Mentions map[string]uint64 `json:"mentions"`
}

var (
	boardRefRE = regexp.MustCompile(`(^|[^A-Za-z0-9_&#])#([0-9]{1,6})\b`)
)

func parseBoardMentions(text string) []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		if i > 0 && isBoardMentionPrefix(text[i-1]) {
			continue
		}
		start := i + 1
		if start >= len(text) || !isASCIIAlphaNum(text[start]) {
			continue
		}
		end := start
		for end < len(text) && isBoardMentionChar(text[end]) {
			end++
		}
		name := strings.ToLower(text[start:end])
		if name == "" || len(name) > 48 || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// BoardMentionSteersWorker reports whether text names any worker audience
// (including @all) rather than only human/coordinator recipients.
func BoardMentionSteersWorker(text string) bool {
	for _, name := range parseBoardMentions(normalizeBoardText(text)) {
		switch name {
		case "you", "coordinator", "monitor":
		default:
			return true
		}
	}
	return false
}

func isBoardMentionPrefix(b byte) bool {
	return b == '@' || b == '#' || b == '.' || b == '/' || b == '-' ||
		b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_'
}

func isASCIIAlphaNum(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

func isBoardMentionChar(b byte) bool {
	return isASCIIAlphaNum(b) || b == '_' || b == '-'
}

func parseBoardRefs(text string) []uint64 {
	out := make([]uint64, 0, 4)
	seen := map[uint64]bool{}
	for _, match := range boardRefRE.FindAllStringSubmatch(text, -1) {
		ref := strings.TrimLeft(match[2], "0")
		if ref == "" {
			continue
		}
		var n uint64
		if _, err := fmt.Sscanf(ref, "%d", &n); err != nil || n == 0 || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func sanitizeBoardText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, text)
}

func cloneBoardPost(post BoardPost) BoardPost {
	post.Mentions = slices.Clone(post.Mentions)
	post.Refs = slices.Clone(post.Refs)
	return post
}

func cloneUint64Map(source map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

// TruncateUTF8 bounds a string by bytes without splitting a UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	limit := maxBytes - len(ellipsis)
	if limit <= 0 {
		return ""
	}
	end := 0
	for end < len(s) {
		_, size := utf8.DecodeRuneInString(s[end:])
		if size <= 0 || end+size > limit {
			break
		}
		end += size
	}
	return s[:end] + ellipsis
}

// BoardPostLine formats a board post for prompts and the UI.
func BoardPostLine(post BoardPost, max int) string {
	to := ""
	if len(post.Mentions) > 0 {
		to = " → " + strings.Join(prefixNames(post.Mentions), " ")
	}
	channel := ""
	if post.Channel != "" && post.Channel != "main" {
		channel = " [#" + post.Channel + "]"
	}
	body := post.Text
	if max > 0 {
		body = Brief(body, max)
	} else {
		body = Brief(body, BoardTextMax)
	}
	return fmt.Sprintf("#%d %s%s%s: %s", post.Seq, post.Author, to, channel, body)
}

// BoardPostGroupKey returns the automatic task-chain group for a post. Watchdog
// and monitor posts go to Swarm / General; task system events keep their task
// chain group like ordinary posts.
func BoardPostGroupKey(post BoardPost) string {
	if strings.EqualFold(strings.TrimSpace(post.Kind), "watchdog") ||
		strings.EqualFold(strings.TrimSpace(post.Author), "monitor") {
		return ""
	}
	if group := strings.TrimSpace(post.GroupID); group != "" {
		return group
	}
	return strings.TrimSpace(post.TaskID)
}

// BoardPostBigTaskKey returns the big-task block for a post. Watchdog/monitor
// and legacy posts with no task attribution go to Swarm / General (""). Old
// task/system posts without a BigTaskID fall back to their task-chain root or
// TaskID, so historical logs join the same block as their task.
func BoardPostBigTaskKey(post BoardPost) string {
	if strings.EqualFold(strings.TrimSpace(post.Kind), "watchdog") ||
		strings.EqualFold(strings.TrimSpace(post.Author), "monitor") {
		return ""
	}
	if big := strings.TrimSpace(post.BigTaskID); big != "" {
		return big
	}
	if group := BoardPostGroupKey(post); group != "" {
		return group
	}
	return ""
}

// BoardPostReadLine formats a board_read line with task and big-task labels.
// Ordinary prompt/UI lines still use BoardPostLine unchanged.
func BoardPostReadLine(post BoardPost, max int) string {
	tags := make([]string, 0, 4)
	if big := BoardPostBigTaskKey(post); big != "" {
		tags = append(tags, "bigTask "+Brief(big, 40))
	} else {
		tags = append(tags, "group Swarm/General")
	}
	if taskID := strings.TrimSpace(post.TaskID); taskID != "" {
		tags = append(tags, "task "+Brief(taskID, 40))
	}
	if group := BoardPostGroupKey(post); group != "" {
		tags = append(tags, "group "+Brief(group, 40))
	}
	goal := strings.TrimSpace(post.BigTaskGoalSnapshot)
	if goal == "" {
		goal = strings.TrimSpace(post.TaskGoalSnapshot)
	}
	if goal != "" {
		tags = append(tags, "goal "+Brief(goal, 120))
	}
	return "[" + strings.Join(tags, " · ") + "] " + BoardPostLine(post, max)
}

func prefixNames(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = "@" + name
	}
	return out
}

// BoardStore persists the append-only board and each reader's cursor.
type BoardStore struct {
	mu           sync.RWMutex
	path         string
	state        string
	posts        []BoardPost
	seq          uint64
	reads        map[string]uint64
	mentionReads map[string]uint64
	eventPosts   map[string]BoardPost
	compactAt    int64
}

func OpenBoardStore(path, statePath string) (*BoardStore, error) {
	return openBoardStore(path, statePath, false)
}

func openBoardStore(path, statePath string, repairTail bool) (*BoardStore, error) {
	b := &BoardStore{path: path, state: statePath, reads: map[string]uint64{}, mentionReads: map[string]uint64{}, eventPosts: map[string]BoardPost{}}
	if data, err := os.ReadFile(statePath); err == nil {
		var st boardState
		if err := json.Unmarshal(data, &st); err != nil {
			return nil, fmt.Errorf("manager: invalid board state: %w", err)
		}
		b.seq = st.Seq
		if st.Reads != nil {
			b.reads = st.Reads
		}
		if st.Version >= boardStateVersion {
			if st.Mentions != nil {
				b.mentionReads = st.Mentions
			}
		} else if st.Mentions != nil {
			b.mentionReads = st.Mentions
		} else {
			for name, seq := range b.reads {
				b.mentionReads[name] = seq
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	mode := os.O_RDONLY
	if repairTail {
		mode = os.O_RDWR
	}
	f, err := os.OpenFile(path, mode, 0)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64<<10)
	var offset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		trimmed := strings.TrimSpace(string(line))
		var post BoardPost
		parseErr := json.Unmarshal([]byte(trimmed), &post)
		if trimmed != "" && (parseErr != nil || post.Seq == 0) {
			if repairTail && errors.Is(readErr, io.EOF) {
				if err := f.Truncate(offset); err != nil {
					return nil, err
				}
				break
			}
			if parseErr == nil {
				return nil, fmt.Errorf("manager: invalid board log record at byte %d", offset)
			}
			return nil, fmt.Errorf("manager: invalid board log record at byte %d: %w", offset, parseErr)
		}
		offset += int64(len(line))
		if trimmed != "" {
			b.posts = append(b.posts, post)
			if post.EventID != "" {
				b.eventPosts[post.EventID] = post
			}
			if post.Seq > b.seq {
				b.seq = post.Seq
			}
		}
		if errors.Is(readErr, io.EOF) {
			if len(line) > 0 && line[len(line)-1] != '\n' && repairTail {
				af, appendErr := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if appendErr == nil {
					_, appendErr = af.Write([]byte("\n"))
					_ = af.Close()
				}
				if appendErr != nil {
					return nil, appendErr
				}
			}
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	if len(b.posts) > BoardPostLimit {
		b.posts = append([]BoardPost(nil), b.posts[len(b.posts)-BoardPostLimit:]...)
	}
	return b, nil
}

func (b *BoardStore) append(req BoardRequest) (BoardPost, error) {
	post, _, err := b.appendEvent(req)
	return post, err
}

func normalizeBoardText(text string) string {
	return TruncateUTF8(sanitizeBoardText(strings.TrimSpace(text)), BoardTextMax)
}

func (b *BoardStore) appendEvent(req BoardRequest) (BoardPost, bool, error) {
	text := normalizeBoardText(req.Text)
	if text == "" {
		return BoardPost{}, false, errors.New("manager: board post is empty")
	}
	author := strings.TrimSpace(req.Author)
	if author == "" {
		return BoardPost{}, false, errors.New("manager: board author is required")
	}
	channel := Brief(strings.ToLower(strings.TrimSpace(strings.TrimPrefix(req.Channel, "#"))), 64)
	if channel == "" {
		channel = "main"
	}
	kind := req.Kind
	if kind == "" {
		kind = "post"
	}
	groupID := Brief(strings.TrimSpace(req.GroupID), 80)
	bigTaskID := Brief(strings.TrimSpace(req.BigTaskID), 80)
	bigTaskGoal := Brief(strings.TrimSpace(req.BigTaskGoalSnapshot), BoardTextMax)
	goalSnapshot := Brief(strings.TrimSpace(req.TaskGoalSnapshot), 240)
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.EventID != "" {
		if existing, ok := b.eventPosts[req.EventID]; ok {
			return cloneBoardPost(existing), false, nil
		}
	}
	mentions := []string(nil)
	if kind == "post" {
		mentions = parseBoardMentions(text)
	}
	b.seq++
	post := BoardPost{
		Seq: b.seq, Time: time.Now().UTC(), Author: author, Text: text,
		Channel: channel, Kind: kind, TaskID: req.TaskID, Attempt: req.Attempt,
		GroupID: groupID, BigTaskID: bigTaskID, BigTaskGoalSnapshot: bigTaskGoal,
		TaskGoalSnapshot: goalSnapshot,
		Mentions:         mentions, Refs: parseBoardRefs(text), EventID: req.EventID,
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		b.seq--
		return BoardPost{}, false, err
	}
	data, err := json.Marshal(post)
	if err != nil {
		b.seq--
		return BoardPost{}, false, err
	}
	f, err := os.OpenFile(b.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		b.seq--
		return BoardPost{}, false, err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		b.seq--
		return BoardPost{}, false, err
	}
	if err := f.Close(); err != nil {
		b.seq--
		return BoardPost{}, false, err
	}
	b.posts = append(b.posts, post)
	if post.EventID != "" {
		b.eventPosts[post.EventID] = post
	}
	if len(b.posts) > BoardPostLimit {
		b.posts = append([]BoardPost(nil), b.posts[len(b.posts)-BoardPostLimit:]...)
	}
	if info, err := os.Stat(b.path); err == nil && info.Size() > boardLogMaxBytes &&
		(b.compactAt == 0 || info.Size()-b.compactAt >= 1<<20) {
		b.compactAt = info.Size()
		_ = b.compactLocked()
	}
	return cloneBoardPost(post), true, nil
}

func (b *BoardStore) compactLocked() error {
	keep := make([]bool, len(b.posts))
	for i, post := range b.posts {
		for _, mention := range post.Mentions {
			if mention == "all" {
				keep[i] = true
				continue
			}
			if read, ok := b.mentionReads[mention]; !ok || post.Seq > read {
				keep[i] = true
			}
		}
	}
	kept, bytes := 0, 0
	for i := len(b.posts) - 1; i >= 0; i-- {
		data, err := json.Marshal(b.posts[i])
		if err != nil {
			return err
		}
		if keep[i] || kept < boardCompactMinKeep || bytes < boardLogTargetBytes {
			keep[i] = true
			kept++
			bytes += len(data) + 1
		}
	}
	selected := make([]BoardPost, 0, kept)
	for i, post := range b.posts {
		if keep[i] {
			selected = append(selected, post)
		}
	}
	if len(selected) == len(b.posts) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(b.path), ".board-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	for _, post := range selected {
		data, err := json.Marshal(post)
		if err != nil {
			_ = tmp.Close()
			return err
		}
		if _, err := tmp.Write(append(data, '\n')); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, b.path); err != nil {
		return err
	}
	b.posts = selected
	eventPosts := make(map[string]BoardPost)
	for _, post := range selected {
		if post.EventID != "" {
			eventPosts[post.EventID] = post
		}
	}
	b.eventPosts = eventPosts
	return nil
}

func (b *BoardStore) tail(limit int) []BoardPost {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if limit <= 0 || limit > len(b.posts) {
		limit = len(b.posts)
	}
	out := make([]BoardPost, 0, limit)
	for _, post := range b.posts[len(b.posts)-limit:] {
		out = append(out, cloneBoardPost(post))
	}
	return out
}

func (b *BoardStore) unread(name string) []BoardPost {
	b.mu.RLock()
	defer b.mu.RUnlock()
	read := b.mentionReads[name]
	out := make([]BoardPost, 0, 8)
	for _, post := range b.posts {
		if post.Seq <= read || strings.EqualFold(post.Author, name) {
			continue
		}
		if slices.Contains(post.Mentions, name) || slices.Contains(post.Mentions, "all") {
			out = append(out, cloneBoardPost(post))
		}
	}
	return out
}

func (b *BoardStore) readPage(viewer string, since uint64, hasSince, mentionsOnly bool, limit, maxBytes int) ([]BoardPost, uint64, bool, uint64, error) {
	return b.readPageFiltered(viewer, since, hasSince, mentionsOnly, limit, maxBytes, nil)
}

// readPageFiltered reads a page with an optional manager-supplied attribution
// filter. Filtered reads are scoped queries and never consume the normal
// reading cursor, so one task's posts cannot silently swallow another task's.
func (b *BoardStore) readPageFiltered(viewer string, since uint64, hasSince, mentionsOnly bool, limit, maxBytes int, filter func(BoardPost) bool) ([]BoardPost, uint64, bool, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if hasSince && since > b.seq {
		return nil, b.seq, false, b.seq, nil
	}
	start := b.reads[viewer]
	if hasSince {
		start = since
	}
	if start > b.seq {
		start = b.seq
	}
	out := make([]BoardPost, 0, 16)
	hasMore := false
	used := 0
	for _, post := range b.posts {
		if post.Seq <= start {
			continue
		}
		if filter != nil && !filter(post) {
			continue
		}
		if mentionsOnly && !slices.Contains(post.Mentions, viewer) && !slices.Contains(post.Mentions, "all") {
			continue
		}
		if limit > 0 && len(out) >= limit {
			hasMore = true
			break
		}
		var data []byte
		var err error
		if maxBytes > 0 {
			data, err = json.Marshal(post)
			if err != nil {
				return nil, 0, false, b.seq, err
			}
			if len(out) > 0 && used+len(data) > maxBytes {
				hasMore = true
				break
			}
		}
		out = append(out, cloneBoardPost(post))
		if maxBytes > 0 {
			used += len(data)
		}
	}
	next := start
	if len(out) > 0 {
		next = out[len(out)-1].Seq
	} else if !hasMore && b.seq > next {
		next = b.seq
	}
	if !mentionsOnly && filter == nil && next > b.reads[viewer] {
		reads := cloneUint64Map(b.reads)
		reads[viewer] = next
		if err := b.persistCandidateLocked(reads, b.mentionReads); err != nil {
			return out, next, hasMore, b.seq, err
		}
		b.reads = reads
	}
	return out, next, hasMore, b.seq, nil
}

func (b *BoardStore) read(viewer string, since uint64, hasSince, mentionsOnly bool) ([]BoardPost, uint64) {
	out, next, _, _, _ := b.readPage(viewer, since, hasSince, mentionsOnly, 0, 0)
	return out, next
}

func (b *BoardStore) setRead(name string, seq uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if seq <= b.reads[name] && seq <= b.mentionReads[name] {
		return nil
	}
	reads := cloneUint64Map(b.reads)
	mentions := cloneUint64Map(b.mentionReads)
	if seq > reads[name] {
		reads[name] = seq
	}
	if seq > mentions[name] {
		mentions[name] = seq
	}
	if err := b.persistCandidateLocked(reads, mentions); err != nil {
		return err
	}
	b.reads, b.mentionReads = reads, mentions
	return nil
}

func (b *BoardStore) setMentionRead(name string, seq uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if seq <= b.mentionReads[name] {
		return nil
	}
	mentions := cloneUint64Map(b.mentionReads)
	mentions[name] = seq
	if err := b.persistCandidateLocked(b.reads, mentions); err != nil {
		return err
	}
	b.mentionReads = mentions
	return nil
}

func (b *BoardStore) persistStateLocked() error {
	return b.persistCandidateLocked(b.reads, b.mentionReads)
}

func (b *BoardStore) persistCandidateLocked(reads, mentions map[string]uint64) error {
	if reads == nil {
		reads = map[string]uint64{}
	}
	if mentions == nil {
		mentions = map[string]uint64{}
	}
	return writeJSONAtomic(b.state, boardState{Version: boardStateVersion, Seq: b.seq, Reads: reads, Mentions: mentions})
}

func (b *BoardStore) lastSeq() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.seq
}

func (b *BoardStore) readCursor(name string) uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.reads[name]
}

func (b *BoardStore) pages() []BoardPost {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := slices.Clone(b.posts)
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}
