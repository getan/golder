package manager

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
)

var ErrTaskNotFound = errors.New("manager: task not found")

type taskRecord struct {
	Seq  uint64    `json:"seq"`
	Time time.Time `json:"time"`
	Kind EventKind `json:"kind"`
	Task Task      `json:"task"`
}

type taskSnapshot struct {
	Seq   uint64 `json:"seq"`
	Tasks []Task `json:"tasks"`
}

type TaskStore struct {
	mu       sync.RWMutex
	path     string
	snapshot string
	tasks    map[string]Task
	seq      uint64
}

func OpenTaskStore(path, snapshot string) (*TaskStore, error) {
	return openTaskStore(path, snapshot, false)
}

// Only the manager holding the writer lock may repair an incomplete append.
// A concurrent read-only view simply ignores the uncommitted trailing bytes.
func openTaskStore(path, snapshot string, repairTail bool) (*TaskStore, error) {
	s := &TaskStore{path: path, snapshot: snapshot, tasks: make(map[string]Task)}
	if data, err := os.ReadFile(snapshot); err == nil {
		var snap taskSnapshot
		if err := json.Unmarshal(data, &snap); err == nil && snap.Tasks != nil {
			s.seq = snap.Seq
			for _, task := range snap.Tasks {
				s.tasks[task.ID] = task
			}
		} else {
			// Backward compatibility with the first draft's bare task array.
			var rows []Task
			if json.Unmarshal(data, &rows) == nil {
				for _, task := range rows {
					s.tasks[task.ID] = task
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	mode := os.O_RDONLY
	if repairTail {
		mode = os.O_RDWR
	}
	file, err := os.OpenFile(path, mode, 0)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	var offset int64
	for {
		line, err := readTaskLine(reader)
		if errors.Is(err, io.EOF) {
			if repairTail && len(line) != 0 {
				if err := file.Truncate(offset); err != nil {
					return nil, err
				}
			}
			return s, nil
		}
		if err != nil {
			return nil, err
		}
		var record taskRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("manager: invalid task log record at byte %d: %w", offset, err)
		}
		offset += int64(len(line))
		if record.Seq <= s.seq {
			continue
		}
		s.seq = record.Seq
		s.tasks[record.Task.ID] = record.Task
	}
}

func readTaskLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(line)+len(part) > 32<<20 {
			return nil, errors.New("manager: task log record exceeds 32 MiB")
		}
		line = append(line, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

func (s *TaskStore) Get(id string) (Task, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	task, ok := s.tasks[id]
	return cloneTask(task), ok
}

func (s *TaskStore) List() []Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		out = append(out, cloneTask(task))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func (s *TaskStore) Append(kind EventKind, task Task) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	task.UpdatedAt = time.Now().UTC()
	record := taskRecord{Seq: s.seq, Time: task.UpdatedAt, Kind: kind, Task: task}
	data, err := json.Marshal(record)
	if err != nil {
		return Task{}, err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return Task{}, err
	}
	file, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Task{}, err
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return Task{}, err
	}
	// The lease and attempt must survive a crash before a worker can receive
	// the dispatch. Frequent progress events do not force the disk to flush.
	if kind == EventTaskDispatching || kind == EventTaskAssigned {
		if err := file.Sync(); err != nil {
			_ = file.Close()
			return Task{}, err
		}
	}
	if err := file.Close(); err != nil {
		return Task{}, err
	}
	s.tasks[task.ID] = cloneTask(task)
	return task, nil
}

func cloneTask(task Task) Task {
	task.WorkerCursors = maps.Clone(task.WorkerCursors)
	task.UsageByWorker = maps.Clone(task.UsageByWorker)
	task.PathGrants = slices.Clone(task.PathGrants)
	task.WorktreeGrants = slices.Clone(task.WorktreeGrants)
	task.Progress.FilesChanged = slices.Clone(task.Progress.FilesChanged)
	task.Evidence = slices.Clone(task.Evidence)
	task.Review = cloneReview(task.Review)
	task.ReviewHistory = slices.Clone(task.ReviewHistory)
	for i := range task.ReviewHistory {
		task.ReviewHistory[i] = cloneReview(task.ReviewHistory[i])
	}
	task.Advice = slices.Clone(task.Advice)
	task.BoardNotes = slices.Clone(task.BoardNotes)
	if task.Progress.ActiveTools != nil {
		task.Progress.ActiveTools = maps.Clone(task.Progress.ActiveTools)
	}
	task.Questions = slices.Clone(task.Questions)
	for i := range task.Questions {
		task.Questions[i].Options = slices.Clone(task.Questions[i].Options)
	}
	task.Explanations = slices.Clone(task.Explanations)
	return task
}

func cloneReview(review Review) Review {
	review.Comments = slices.Clone(review.Comments)
	review.RequestedEvidence = slices.Clone(review.RequestedEvidence)
	return review
}

func (s *TaskStore) Snapshot() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

// Remove forgets one task by rewriting the snapshot. The append-only log is
// left intact; replay skips records at or below the snapshot sequence, so a
// discarded task never reappears after restart.
func (s *TaskStore) Remove(id string) (Task, bool, error) {
	if id == "" {
		return Task{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[id]
	if !ok {
		return Task{}, false, nil
	}
	delete(s.tasks, id)
	if err := s.snapshotLocked(); err != nil {
		s.tasks[id] = task
		return Task{}, false, err
	}
	return task, true, nil
}

// PrunePolicy bounds the task history. A manager that never forgets grows
// without limit: every progress event appends a record, and the snapshot keeps
// every task it ever saw.
type PrunePolicy struct {
	// Keep is how many settled tasks to retain, newest first. Zero disables the
	// count bound.
	Keep int
	// MaxAge drops settled tasks last updated longer ago than this. Zero
	// disables the age bound.
	MaxAge time.Duration
}

// DefaultPrunePolicy keeps a useful recent history without unbounded growth.
const (
	defaultPruneKeep   = 200
	defaultPruneMaxAge = 7 * 24 * time.Hour
)

// DefaultPrunePolicy is what the manager applies when it opens a store.
func DefaultPrunePolicy() PrunePolicy {
	return PrunePolicy{Keep: defaultPruneKeep, MaxAge: defaultPruneMaxAge}
}

// settled reports whether a task is finished, and therefore prunable. A task
// that can still move — queued, running, blocked, review — is never dropped:
// dropping it would lose work someone is waiting on.
func settled(status TaskStatus) bool {
	switch status {
	case TaskDone, TaskFailed, TaskDismissed:
		return true
	}
	return false
}

// Prune drops settled tasks beyond the policy and returns how many went.
//
// The log file is left alone. Replay skips every record at or below the
// snapshot sequence, so rewriting the snapshot is what actually forgets a task;
// appending a tombstone first would only make the log grow to record a deletion
// from a file that is never re-read past the snapshot.
func (s *TaskStore) Prune(now time.Time, policy PrunePolicy) (int, error) {
	if policy.Keep <= 0 && policy.MaxAge <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var winners []Task
	for _, task := range s.tasks {
		if settled(task.Status) {
			winners = append(winners, task)
		}
	}
	// Newest first, so the count bound keeps the most recent outcomes.
	sort.Slice(winners, func(i, j int) bool {
		if winners[i].UpdatedAt.Equal(winners[j].UpdatedAt) {
			return winners[i].ID > winners[j].ID
		}
		return winners[i].UpdatedAt.After(winners[j].UpdatedAt)
	})

	drop := make(map[string]struct{})
	for i, task := range winners {
		if policy.Keep > 0 && i >= policy.Keep {
			drop[task.ID] = struct{}{}
			continue
		}
		if policy.MaxAge > 0 && now.Sub(task.UpdatedAt) > policy.MaxAge {
			drop[task.ID] = struct{}{}
		}
	}
	if len(drop) == 0 {
		return 0, nil
	}
	for id := range drop {
		delete(s.tasks, id)
	}
	return len(drop), s.snapshotLocked()
}

// snapshotLocked writes the snapshot while the caller holds the lock.
func (s *TaskStore) snapshotLocked() error {
	rows := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		rows = append(rows, cloneTask(task))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return writeJSONAtomic(s.snapshot, taskSnapshot{Seq: s.seq, Tasks: rows})
}
