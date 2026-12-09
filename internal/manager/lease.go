package manager

import (
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/getan/golder/internal/permissions"
)

var ErrLeaseBusy = errors.New("manager: repository write lease is busy")

type Lease struct {
	ID             string    `json:"id"`
	Repo           string    `json:"repo"`
	TaskID         string    `json:"taskId"`
	WorkerID       string    `json:"workerId"`
	WorkerInstance string    `json:"workerInstance,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	ExpiresAt      time.Time `json:"expiresAt"`
}

type LeaseStore struct {
	mu     sync.Mutex
	leases map[string]Lease
	nextID uint64
}

func NewLeaseStore() *LeaseStore {
	return &LeaseStore{leases: make(map[string]Lease)}
}

func (s *LeaseStore) Acquire(repo, taskID, workerID string, ttl time.Duration) (Lease, error) {
	return s.acquire(repo, taskID, workerID, "", ttl)
}

func (s *LeaseStore) acquire(repo, taskID, workerID, instance string, ttl time.Duration) (Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for id, lease := range s.leases {
		if !lease.ExpiresAt.IsZero() && !now.Before(lease.ExpiresAt) {
			delete(s.leases, id)
		}
	}
	for _, lease := range s.leases {
		if permissions.InsideResolved(lease.Repo, repo) || permissions.InsideResolved(repo, lease.Repo) {
			if lease.Repo == repo && lease.TaskID == taskID && lease.WorkerID == workerID && lease.WorkerInstance == instance {
				return lease, nil
			}
			return Lease{}, ErrLeaseBusy
		}
	}
	s.nextID++
	lease := Lease{ID: "lease-" + time.Now().Format("20060102T150405.000000000") + "-" + strconv.FormatUint(s.nextID, 10), Repo: repo, TaskID: taskID, WorkerID: workerID, WorkerInstance: instance, CreatedAt: now}
	if ttl != 0 {
		lease.ExpiresAt = now.Add(ttl)
	}
	s.leases[lease.ID] = lease
	return lease, nil
}

func (s *LeaseStore) Release(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	delete(s.leases, id)
	s.mu.Unlock()
}

func (s *LeaseStore) ReleaseWorker(workerID string) {
	s.mu.Lock()
	for id, lease := range s.leases {
		if lease.WorkerID == workerID {
			delete(s.leases, id)
		}
	}
	s.mu.Unlock()
}

func (s *LeaseStore) List() []Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	out := make([]Lease, 0, len(s.leases))
	for id, lease := range s.leases {
		if !lease.ExpiresAt.IsZero() && !now.Before(lease.ExpiresAt) {
			delete(s.leases, id)
			continue
		}
		out = append(out, lease)
	}
	return out
}
