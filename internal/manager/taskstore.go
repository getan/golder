package manager

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
			if err := json.Unmarshal(data, &rows); err != nil {
				return nil, err
			}
			for _, task := range rows {
				s.tasks[task.ID] = task
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	for scanner.Scan() {
		var record taskRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return nil, err
		}
		if record.Seq <= s.seq {
			continue
		}
		s.seq = record.Seq
		s.tasks[record.Task.ID] = record.Task
	}
	return s, scanner.Err()
}

func (s *TaskStore) Get(id string) (Task, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	task, ok := s.tasks[id]
	return task, ok
}

func (s *TaskStore) List() []Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		out = append(out, task)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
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
	if err := file.Close(); err != nil {
		return Task{}, err
	}
	s.tasks[task.ID] = task
	return task, nil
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
