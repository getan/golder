package manager

import (
	"context"
	"errors"
	"path/filepath"
)

// WithProjectWrite reserves the same write boundary used by delegated tasks
// for one synchronous local edit. No worker or task is created. The reservation
// has no timer: it must not expire while the edit is still writing.
func (m *Manager) WithProjectWrite(ctx context.Context, project string, write func() error) error {
	if !filepath.IsAbs(project) {
		return errors.New("manager: local write requires an absolute project path")
	}
	repo, err := canonicalRepo(project)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("manager: session closed")
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	lease, err := m.leases.acquire(repo, m.nextID("local-edit"), "", "", 0)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	m.projectWrites.Add(1)
	m.mu.Unlock()
	defer m.projectWrites.Done()
	defer m.leases.Release(lease.ID)
	return write()
}
