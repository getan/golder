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
	if kind == EventTaskAssigned {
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
	task.PathGrants = slices.Clone(task.PathGrants)
	task.Progress.FilesChanged = slices.Clone(task.Progress.FilesChanged)
	task.Evidence = slices.Clone(task.Evidence)
	task.Review = cloneReview(task.Review)
	task.ReviewHistory = slices.Clone(task.ReviewHistory)
	for i := range task.ReviewHistory {
		task.ReviewHistory[i] = cloneReview(task.ReviewHistory[i])
	}
	task.Advice = slices.Clone(task.Advice)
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
	rows := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		rows = append(rows, task)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return writeJSONAtomic(s.snapshot, taskSnapshot{Seq: s.seq, Tasks: rows})
}
