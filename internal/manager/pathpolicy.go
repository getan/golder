package manager

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/permissions"
)

const pathPolicyVersion = 1

// PathGrant is a manager-scoped authorization decision. WorkerID empty means
// the grant applies to every managed worker; otherwise it is limited to that
// logical worker. Allow uses the same r/w/e spelling as the shared grants table.
type PathGrant struct {
	Path      string    `json:"path"`
	Allow     string    `json:"allow"`
	Scope     string    `json:"scope,omitempty"`
	WorkerID  string    `json:"workerId,omitempty"`
	Source    string    `json:"source,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type pathPolicyFile struct {
	Version int         `json:"version"`
	Grants  []PathGrant `json:"grants"`
}

// PathPolicy is deliberately separate from the global grants/trust stores.
// Manager grants are copied into a worker process for the lifetime of a task,
// so using the manager never widens an ordinary golder session's permissions.
type PathPolicy struct {
	mu     sync.RWMutex
	path   string
	grants map[string]PathGrant
}

func OpenPathPolicy(path string) (*PathPolicy, error) {
	p := &PathPolicy{path: path, grants: make(map[string]PathGrant)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	var file pathPolicyFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("manager: invalid path policy: %w", err)
	}
	if file.Version > pathPolicyVersion {
		return nil, fmt.Errorf("manager: path policy version %d is newer than supported version %d", file.Version, pathPolicyVersion)
	}
	for _, grant := range file.Grants {
		normalized, err := normalizePathGrant(grant)
		if err != nil {
			return nil, err
		}
		p.grants[pathGrantKey(normalized.WorkerID, normalized.Path)] = normalized
	}
	return p, nil
}

func (p *PathPolicy) List() []PathGrant {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]PathGrant, 0, len(p.grants))
	for _, grant := range p.grants {
		out = append(out, grant)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WorkerID != out[j].WorkerID {
			return out[i].WorkerID < out[j].WorkerID
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func (p *PathPolicy) Snapshot(workerID string) []PathGrant {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []PathGrant
	for _, grant := range p.grants {
		if grant.WorkerID == "" || grant.WorkerID == workerID {
			out = append(out, grant)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].WorkerID < out[j].WorkerID
	})
	return out
}

func (p *PathPolicy) Grant(workerID, rawPath, capabilities, scope, source string) (PathGrant, error) {
	caps, ok := grants.ParseCapability(capabilities)
	if !ok {
		return PathGrant{}, errors.New("manager: invalid path capabilities")
	}
	grant := PathGrant{Path: rawPath, Allow: caps.String(), Scope: scope, WorkerID: strings.TrimSpace(workerID), Source: source, UpdatedAt: time.Now().UTC()}
	normalized, err := normalizePathGrant(grant)
	if err != nil {
		return PathGrant{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := pathGrantKey(normalized.WorkerID, normalized.Path)
	previous, existed := p.grants[key]
	if existed {
		oldCaps, _ := grants.ParseCapability(previous.Allow)
		newCaps, _ := grants.ParseCapability(normalized.Allow)
		normalized.Allow = (oldCaps | newCaps).String()
	}
	p.grants[key] = normalized
	if err := p.persistLocked(); err != nil {
		if existed {
			p.grants[key] = previous
		} else {
			delete(p.grants, key)
		}
		return PathGrant{}, err
	}
	return normalized, nil
}

func (p *PathPolicy) Revoke(workerID, rawPath string) error {
	path, err := permissions.NormalizePath(rawPath)
	if err != nil {
		return err
	}
	path = permissions.Canonical(path)
	workerID = strings.TrimSpace(workerID)
	p.mu.Lock()
	defer p.mu.Unlock()
	key := pathGrantKey(workerID, path)
	if _, ok := p.grants[key]; !ok {
		return errors.New("manager: path grant not found")
	}
	previous := p.grants[key]
	delete(p.grants, key)
	if err := p.persistLocked(); err != nil {
		p.grants[key] = previous
		return err
	}
	return nil
}

func (p *PathPolicy) persistLocked() error {
	rows := make([]PathGrant, 0, len(p.grants))
	for _, grant := range p.grants {
		rows = append(rows, grant)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].WorkerID != rows[j].WorkerID {
			return rows[i].WorkerID < rows[j].WorkerID
		}
		return rows[i].Path < rows[j].Path
	})
	return writeJSONAtomic(p.path, pathPolicyFile{Version: pathPolicyVersion, Grants: rows})
}

func normalizePathGrant(grant PathGrant) (PathGrant, error) {
	path, err := permissions.NormalizePath(grant.Path)
	if err != nil {
		return PathGrant{}, err
	}
	caps, ok := grants.ParseCapability(grant.Allow)
	if !ok || caps == 0 {
		return PathGrant{}, errors.New("manager: invalid path capabilities")
	}
	path, err = permissions.NormalizeReadRoot(path)
	if err != nil {
		return PathGrant{}, err
	}
	path = permissions.Canonical(path)
	scope := strings.ToLower(strings.TrimSpace(grant.Scope))
	switch scope {
	case "", "dir", "subtree":
		scope = "dir"
	case "file", "exact":
		scope = "file"
	default:
		return PathGrant{}, errors.New("manager: path scope must be dir or file")
	}
	grant.Path = path
	grant.Allow = caps.String()
	grant.Scope = scope
	grant.WorkerID = strings.TrimSpace(grant.WorkerID)
	return grant, nil
}

func pathGrantKey(workerID, path string) string { return workerID + "\x00" + path }

func (m *Manager) PathGrants(workerID string) []PathGrant {
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return nil
	}
	var out []PathGrant
	for _, grant := range m.paths.Snapshot(workerID) {
		if permissions.InsideResolved(worker.Project, grant.Path) {
			out = append(out, grant)
		}
	}
	return out
}

func (m *Manager) AllPathGrants() []PathGrant {
	var out []PathGrant
	for _, grant := range m.paths.List() {
		worker, ok := m.registry.Get(grant.WorkerID)
		if ok && permissions.InsideResolved(worker.Project, grant.Path) {
			out = append(out, grant)
		}
	}
	return out
}

func (m *Manager) GrantPath(workerID, path, capabilities, scope string) (PathGrant, error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return PathGrant{}, errors.New("manager: path grants require an explicit worker id")
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return PathGrant{}, ErrWorkerNotFound
	}
	normalized, err := permissions.NormalizePath(path)
	if err != nil {
		return PathGrant{}, err
	}
	if !permissions.InsideResolved(worker.Project, normalized) {
		return PathGrant{}, errors.New("manager: path grants are limited to the worker project")
	}
	return m.paths.Grant(workerID, path, capabilities, scope, "manager conversation")
}

func (m *Manager) RevokePath(workerID, path string) error {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return errors.New("manager: path grants require an explicit worker id")
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return ErrWorkerNotFound
	}
	normalized, err := permissions.NormalizePath(path)
	if err != nil {
		return err
	}
	if !permissions.InsideResolved(worker.Project, normalized) {
		return errors.New("manager: path grants are limited to the worker project")
	}
	return m.paths.Revoke(workerID, path)
}
