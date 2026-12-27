package manager

import (
	"strconv"
	"sync"
	"time"
)

// Lease is an attempt-scoped write authorization, not an exclusive repository
// lock. Multiple workers may edit the same project concurrently.
type Lease struct {
	ID             string    `json:"id"`
	Repo           string    `json:"repo"`
	TaskID         string    `json:"taskId"`
	WorkerID       string    `json:"workerId"`
	WorkerInstance string    `json:"workerInstance,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	ExpiresAt      time.Time `json:"expiresAt"`
	CleanupHold    bool      `json:"cleanupHold,omitempty"`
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
		if !lease.CleanupHold && !lease.ExpiresAt.IsZero() && !now.Before(lease.ExpiresAt) {
			delete(s.leases, id)
		}
	}
	for _, lease := range s.leases {
		if lease.Repo == repo && lease.TaskID == taskID && lease.WorkerID == workerID && lease.WorkerInstance == instance {
			return lease, nil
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
	if lease, ok := s.leases[id]; ok && !lease.CleanupHold {
		delete(s.leases, id)
	}
	s.mu.Unlock()
}

// HoldCleanup restores or pins the exact task lease without a TTL. Only
// trusted cleanup confirmation may eventually clear this hold.
func (s *LeaseStore) HoldCleanup(lease Lease) {
	if lease.ID == "" {
		return
	}
	s.mu.Lock()
	if existing, ok := s.leases[lease.ID]; ok {
		lease = existing
	}
	lease.CleanupHold = true
	lease.ExpiresAt = time.Time{}
	s.leases[lease.ID] = lease
	s.mu.Unlock()
}

func (s *LeaseStore) ReleaseWorker(workerID string) {
	s.mu.Lock()
	for id, lease := range s.leases {
		if lease.WorkerID == workerID && !lease.CleanupHold {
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
		if !lease.CleanupHold && !lease.ExpiresAt.IsZero() && !now.Before(lease.ExpiresAt) {
			delete(s.leases, id)
			continue
		}
		out = append(out, lease)
	}
	return out
}
